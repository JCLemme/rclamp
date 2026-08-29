#!/usr/bin/env python3
"""Host driver for the RC base-station firmware.

Configures the radio (channel / PHY rate / bandwidth / power) and streams
LightUpdatePackets, which the base station wraps in vendor-IE beacons for the
bulbs. Framing matches main/protocol_cmd.h (CRC16-CCITT + COBS + 0x00).

Run inside the project's nix devShell (provides pyserial):
    nix develop --command python3 host/basestation.py --port <PORT> ping

CLI examples:
    basestation.py channel 11
    basestation.py rate 6M
    basestation.py send --entry 7:255,0,0,0,0 --repeat 2      # LightUpdateV2 (0x03)
    basestation.py send --legacy --dfu 7 --repeat 5           # legacy 0x01, old bulbs only
    basestation.py precise --id 7 --color 1.0,0.5,0,0,0       # PreciseLightUpdate (0x02)
    basestation.py cmd dfu --id 7                             # BulbCommand (0x04)
    basestation.py cmd reboot --id 8 --bounds 3               # bulbs 8..11
    basestation.py cmd setconfig --id 7 --key 0x10 --value 01ff
    basestation.py keepalive --interval 1000 --entry 7:255,0,0,0,0
    basestation.py status
    basestation.py bench --pps 500 --secs 10        # stream test traffic
"""
import argparse
import glob
import struct
import sys
import time

try:
    import serial
except ImportError:
    sys.exit("pyserial missing — run via: nix develop --command python3 host/basestation.py ...")

# ---- protocol constants (mirror main/protocol_cmd.h) ----
CMD_PING, CMD_SET_CHANNEL, CMD_SET_RATE, CMD_SET_BW = 0x01, 0x02, 0x03, 0x04
CMD_SET_TXPOWER, CMD_SEND, CMD_SET_KEEPALIVE, CMD_GET_STATUS, CMD_STOP = 0x05, 0x06, 0x07, 0x08, 0x09
EVT_PONG, EVT_ACK, EVT_ERR, EVT_STATUS, EVT_LOG, EVT_SCAN = 0x81, 0x82, 0x83, 0x84, 0x85, 0x86
ERR_NAMES = {1: "bad_crc", 2: "unknown_cmd", 3: "bad_arg", 4: "too_long", 5: "queue_full", 6: "radio"}

# rate name -> wifi_phy_rate_t code (from esp_wifi_types_generic.h)
RATES = {
    "1M": 0x00, "2M": 0x01, "5.5M": 0x02, "11M": 0x03,
    "48M": 0x08, "24M": 0x09, "12M": 0x0A, "6M": 0x0B,
    "54M": 0x0C, "36M": 0x0D, "18M": 0x0E, "9M": 0x0F,
    "MCS0": 0x10, "MCS7": 0x17,
}


def crc16_ccitt(data):
    crc = 0xFFFF
    for byte in data:
        crc ^= byte << 8
        for _ in range(8):
            crc = ((crc << 1) ^ 0x1021) & 0xFFFF if (crc & 0x8000) else (crc << 1) & 0xFFFF
    return crc


def cobs_encode(data):
    out = bytearray()
    idx = 0
    while True:
        z = data.find(0, idx)
        if z == -1:
            block = data[idx:]
        else:
            block = data[idx:z]
        while len(block) >= 254:
            out.append(0xFF)
            out += block[:254]
            block = block[254:]
        out.append(len(block) + 1)
        out += block
        if z == -1:
            return bytes(out)
        idx = z + 1
        if idx == len(data):        # trailing zero => empty final block
            out.append(1)
            return bytes(out)


def cobs_decode(data):
    out = bytearray()
    i = 0
    n = len(data)
    while i < n:
        code = data[i]
        i += 1
        if code == 0:
            return None
        out += data[i:i + code - 1]
        i += code - 1
        if code != 0xFF and i < n:
            out.append(0)
    return bytes(out)


# ---- vendor-IE payload builders (tag byte first, after the OUI) ----
CMD_DFU, CMD_SETCONFIG, CMD_REBOOT = 0x00, 0x01, 0x02   # BulbCommand cmd codes


def light_update_packet(entries, control_flags=0, control_data=0):
    """Legacy LightUpdate (0x01) — ignored by current bulb firmware; only
    useful to DFU bulbs still on old firmware. entries: (id, r, g, b, ww, cw)."""
    body = bytes([0x01, control_flags, control_data, len(entries)])
    for e in entries:
        body += bytes(e)
    return body


def light_update_v2_packet(entries):
    """LightUpdateV2 (0x03). entries: list of (id, r, g, b, ww, cw)."""
    body = bytes([0x03, len(entries)])
    for e in entries:
        body += bytes(e)
    return body


def precise_light_update_packet(bulb_id, channels):
    """PreciseLightUpdate (0x02): one bulb, five little-endian f32 channels."""
    return bytes([0x02, bulb_id]) + struct.pack("<5f", *channels)


def bulb_command_packet(seq, id_start, id_bounds, cmd, data=b""):
    """BulbCommandPacket (0x04), addressed to ids id_start..id_start+id_bounds.
    Bulbs act only on a seq above the highest seen since power-on, so repeats
    of the same packet are safe but each new command needs a higher seq."""
    return bytes([0x04]) + struct.pack("<I", seq) + bytes([id_start, id_bounds, cmd]) + data


def set_config_data(key, value):
    """Payload for CMD_SETCONFIG: key (u16 LE), length (u8), value."""
    if len(value) > 255:
        raise ValueError(f"config value too long: {len(value)} bytes (max 255)")
    return struct.pack("<HB", key, len(value)) + value


def parse_entry(spec):
    """'id:r,g,b,ww,cw' -> (id, r, g, b, ww, cw)."""
    bulb_id, colors = spec.split(":")
    vals = [int(x) for x in colors.split(",")]
    if len(vals) != 5:
        raise ValueError(f"entry '{spec}' needs 5 color values (r,g,b,ww,cw)")
    out = [int(bulb_id)] + vals
    for v in out:
        if not 0 <= v <= 255:
            raise ValueError(f"value out of range in '{spec}'")
    return tuple(out)


class Basestation:
    def __init__(self, port, baud=921600, reply_timeout=2.0):
        self.reply_timeout = reply_timeout
        # Short serial read timeout: reads return promptly with whatever is
        # buffered; the logical reply_timeout governs how long we wait overall.
        self.s = serial.Serial(port, baud, timeout=0.05, dsrdtr=False, rtscts=False)
        time.sleep(1.2)               # settle after any open-triggered reset
        self.s.reset_input_buffer()
        self._acc = bytearray()

    def close(self):
        self.s.close()

    # ---- framing ----
    def _write(self, type_, payload=b""):
        msg = bytes([type_]) + payload
        crc = crc16_ccitt(msg)
        msg += bytes([crc & 0xFF, crc >> 8])
        self.s.write(cobs_encode(msg) + b"\x00")
        self.s.flush()

    def _read_frame(self, timeout):
        deadline = time.time() + timeout
        while time.time() < deadline:
            if b"\x00" in self._acc:
                raw, _, rest = self._acc.partition(b"\x00")
                self._acc = bytearray(rest)
                if not raw:
                    continue
                dec = cobs_decode(raw)
                if not dec or len(dec) < 3:
                    continue
                if crc16_ccitt(dec[:-2]) != (dec[-2] | (dec[-1] << 8)):
                    continue
                return dec[0], dec[1:-2]
            # Read what's actually waiting (or block for just 1 byte) so replies
            # are picked up promptly instead of waiting out the serial timeout.
            waiting = self.s.in_waiting
            chunk = self.s.read(waiting if waiting else 1)
            if chunk:
                self._acc += chunk
        return None, None

    def _txn(self, type_, payload=b"", timeout=None):
        """Send a command, await its ACK/ERR/reply. Raises on ERR/timeout."""
        if timeout is None:
            timeout = self.reply_timeout
        self._write(type_, payload)
        deadline = time.time() + timeout
        while time.time() < deadline:
            t, p = self._read_frame(deadline - time.time())
            if t is None:
                break
            if t == EVT_LOG:
                print("  [dev]", p.decode(errors="replace"))
                continue
            if t == EVT_ERR:
                code, cmd = (p + b"\0\0")[0], (p + b"\0\0")[1]
                raise RuntimeError(f"device error {ERR_NAMES.get(code, code)} (cmd 0x{cmd:02x})")
            if t == EVT_ACK and p and p[0] == type_:
                return None
            if t in (EVT_PONG, EVT_STATUS):
                return p
        raise TimeoutError(f"no reply to cmd 0x{type_:02x}")

    # ---- commands ----
    def ping(self):
        p = self._txn(CMD_PING)
        return {"fw": p[0] | (p[1] << 8), "proto": p[2], "max_ie_payload": p[3]}

    def set_channel(self, ch):      self._txn(CMD_SET_CHANNEL, bytes([ch]))
    def set_rate(self, code):       self._txn(CMD_SET_RATE, bytes([code]))
    def set_bandwidth(self, bw):    self._txn(CMD_SET_BW, bytes([bw]))
    def set_txpower(self, qdbm):    self._txn(CMD_SET_TXPOWER, bytes([qdbm]))
    def stop(self):                 self._txn(CMD_STOP)

    def send(self, ie_payload, repeat=1):
        """Fire-and-forget: no ACK on success (streaming path)."""
        self._write(CMD_SEND, bytes([repeat & 0xFF, repeat >> 8]) + ie_payload)

    def set_keepalive(self, ie_payload, interval_ms):
        self._txn(CMD_SET_KEEPALIVE, bytes([interval_ms & 0xFF, interval_ms >> 8]) + ie_payload)

    def status(self):
        p = self._txn(CMD_GET_STATUS)
        u32 = lambda o: int.from_bytes(p[o:o + 4], "little")
        st = {
            "channel": p[0], "rate": p[1], "qdepth": p[2] | (p[3] << 8),
            "tx_total": u32(4), "tx_err": u32(8), "tx_fail": u32(12), "dropped": u32(16),
        }
        if len(p) >= 36:   # firmware-internal submit->transmit latency (us)
            st["lat_us"] = {"last": u32(20), "min": u32(24), "max": u32(28), "avg": u32(32)}
        return st


def main():
    ports = sorted(glob.glob("/dev/cu.usbmodem*") + glob.glob("/dev/cu.usbserial*"))
    ap = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    ap.add_argument("--port", default=ports[0] if ports else None)
    ap.add_argument("--baud", type=int, default=921600)
    sub = ap.add_subparsers(dest="cmd", required=True)
    sub.add_parser("ping")
    p = sub.add_parser("channel"); p.add_argument("n", type=int)
    p = sub.add_parser("rate");    p.add_argument("rate", help="name (e.g. 6M, 11M) or raw code")
    p = sub.add_parser("bw");      p.add_argument("bw", type=int, choices=[1, 2], help="1=HT20 2=HT40")
    p = sub.add_parser("power");   p.add_argument("qdbm", type=int, help="max tx power in 0.25 dBm (8..84)")
    p = sub.add_parser("send")
    p.add_argument("--entry", action="append", default=[], help="id:r,g,b,ww,cw (repeatable)")
    p.add_argument("--legacy", action="store_true", help="emit legacy 0x01 instead of LightUpdateV2")
    p.add_argument("--dfu", type=int, help="legacy DFU for this bulb id (requires --legacy)")
    p.add_argument("--repeat", type=int, default=1)
    p = sub.add_parser("precise", help="PreciseLightUpdate (0x02): one bulb, f32 channels")
    p.add_argument("--id", type=int, required=True)
    p.add_argument("--color", required=True, help="r,g,b,ww,cw as floats")
    p.add_argument("--repeat", type=int, default=1)
    p = sub.add_parser("cmd", help="BulbCommand (0x04): dfu / reboot / setconfig")
    p.add_argument("action", choices=["dfu", "reboot", "setconfig"])
    p.add_argument("--id", type=int, required=True, help="first bulb id addressed")
    p.add_argument("--bounds", type=int, default=0, help="ids past --id also addressed (0 = just --id)")
    p.add_argument("--seq", type=lambda s: int(s, 0), help="command seq (default: unix time)")
    p.add_argument("--key", type=lambda s: int(s, 0), help="setconfig: config key (u16)")
    p.add_argument("--value", help="setconfig: value as hex bytes (e.g. 01ff)")
    p.add_argument("--repeat", type=int, default=3)
    p = sub.add_parser("keepalive")
    p.add_argument("--entry", action="append", default=[])
    p.add_argument("--interval", type=int, default=1000, help="ms; 0 clears")
    sub.add_parser("status")
    sub.add_parser("stop")
    p = sub.add_parser("bench", help="stream rotating colors to exercise the pump")
    p.add_argument("--id", type=int, default=1); p.add_argument("--pps", type=int, default=500)
    p.add_argument("--secs", type=float, default=10.0); p.add_argument("--repeat", type=int, default=1)
    args = ap.parse_args()
    if not args.port:
        sys.exit("no serial port found; pass --port")

    bs = Basestation(args.port, args.baud)
    try:
        if args.cmd == "ping":
            print(bs.ping())
        elif args.cmd == "channel":
            bs.set_channel(args.n); print(f"channel set to {args.n}")
        elif args.cmd == "rate":
            code = RATES.get(args.rate.upper() if args.rate.upper() in RATES else args.rate,
                             None)
            if code is None:
                code = RATES.get(args.rate)
            if code is None:
                code = int(args.rate, 0)
            bs.set_rate(code); print(f"rate set to {args.rate} (code 0x{code:02x})")
        elif args.cmd == "bw":
            bs.set_bandwidth(args.bw); print(f"bandwidth set (bw={args.bw})")
        elif args.cmd == "power":
            bs.set_txpower(args.qdbm); print(f"tx power set ({args.qdbm/4:.2f} dBm)")
        elif args.cmd == "send":
            entries = [parse_entry(s) for s in args.entry]
            if args.dfu is not None and not args.legacy:
                sys.exit("--dfu is legacy-only (new firmware uses `cmd dfu`); add --legacy")
            if args.legacy:
                cf, cd = (1, args.dfu) if args.dfu is not None else (0, 0)
                pkt = light_update_packet(entries, cf, cd)
            else:
                pkt = light_update_v2_packet(entries)
            bs.send(pkt, args.repeat)
            kind = "legacy 0x01" if args.legacy else "V2"
            print(f"sent {kind} ({len(entries)} entries, dfu={args.dfu}, repeat={args.repeat})")
        elif args.cmd == "precise":
            channels = [float(x) for x in args.color.split(",")]
            if len(channels) != 5:
                sys.exit("--color needs 5 float values (r,g,b,ww,cw)")
            bs.send(precise_light_update_packet(args.id, channels), args.repeat)
            print(f"sent precise (bulb {args.id}, {channels}, repeat={args.repeat})")
        elif args.cmd == "cmd":
            seq = args.seq if args.seq is not None else int(time.time())
            if args.action == "setconfig":
                if args.key is None or args.value is None:
                    sys.exit("setconfig needs --key and --value")
                data = set_config_data(args.key, bytes.fromhex(args.value))
                pkt = bulb_command_packet(seq, args.id, args.bounds, CMD_SETCONFIG, data)
            else:
                code = CMD_DFU if args.action == "dfu" else CMD_REBOOT
                pkt = bulb_command_packet(seq, args.id, args.bounds, code)
            bs.send(pkt, args.repeat)
            print(f"sent {args.action} (ids {args.id}..{args.id + args.bounds}, "
                  f"seq={seq}, repeat={args.repeat})")
        elif args.cmd == "keepalive":
            entries = [parse_entry(s) for s in args.entry]
            pkt = light_update_v2_packet(entries) if entries else b""
            bs.set_keepalive(pkt, args.interval)
            print(f"keepalive {'cleared' if args.interval == 0 else f'every {args.interval} ms'}")
        elif args.cmd == "status":
            print(bs.status())
        elif args.cmd == "stop":
            bs.stop(); print("stopped (idle)")
        elif args.cmd == "bench":
            interval = 1.0 / args.pps
            n = int(args.pps * args.secs)
            t0 = time.time()
            for i in range(n):
                r = (i * 7) & 0xFF
                bs.send(light_update_v2_packet([(args.id, r, 255 - r, (i * 3) & 0xFF, 0, 0)]), args.repeat)
                while time.time() < t0 + (i + 1) * interval:
                    pass
            dt = time.time() - t0
            print(f"streamed {n} packets in {dt:.1f}s ({n/dt:.0f} pps)")
            print("device status:", bs.status())
    finally:
        bs.close()


if __name__ == "__main__":
    main()
