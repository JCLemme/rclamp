# rc-base-firmware

Base-station firmware for the RC light system (ESP32-S3). It takes **tagged
light-protocol packets from the host over USB** (LightUpdateV2,
PreciseLightUpdate, BulbCommand, or the legacy LightUpdate) and announces them
as raw 802.11 **beacons** carrying the vendor IE (OUI `52 43 68`, the packet's
only IE) that the [bulbs](../rc-bulb-firmware) pick up in promiscuous mode. The radio
(channel / PHY rate / bandwidth / TX power) is configured live from the host.

Design rationale and the measurements behind the defaults are in
[../rf-tx-probe/RESULTS.md](../rf-tx-probe/RESULTS.md).

## Architecture

```
host ──USB(UART)──► hostlink ──► txpump ──► radio ──► 802.11 beacon ──► bulbs
                    (COBS+CRC)   (windowed   (esp_wifi_
                                 tx-done      80211_tx)
                                 gated pump)
```

- **hostlink** — framed binary command protocol (COBS + CRC16). Parses commands,
  configures the radio, hands packets to the pump, emits replies/events.
- **beacon** — wraps a LightUpdatePacket in an 802.11 beacon (inverse of the
  bulb's parser; wire constants in `wire.h` **must match the bulb**).
- **txpump** — one task (pinned off the wifi core) owns all transmits. Keeps ≤4
  frames in flight, gated on the tx-done callback, retrying transient NO_MEM.
  This is what keeps loss at the RF floor instead of the ~7% a naive sender hits.
  Holds an optional idle **keepalive** frame so bulbs never hit their fallback.
- **radio** — STA started but never associated, power-save off, fixed channel.

Key defaults (`main/config.h`): channel **1** (match the bulb), rate **6M**
(`0x0B` — best all-round from the probe: ~1133 pps ceiling, ~0.3% loss).

The host link transport is selectable via `HOSTLINK_TRANSPORT` in `config.h`,
behind `hostlink_io.c` (the protocol itself is transport-agnostic):

- `HOSTLINK_USJ` (**default**) — the S3's built-in **native USB** (USB-Serial-JTAG),
  no bridge chip. Command round-trip ~0.18 ms (vs ~0.46 ms over a UART bridge).
  Flash over the native port's ROM download mode, or over a UART bridge if the
  board has one.
- `HOSTLINK_UART` — dev-board USB-UART bridge on UART0 @ 921600 (needs a bridge chip).
- `HOSTLINK_TINYUSB` — native USB-OTG CDC via TinyUSB (not yet implemented; would
  shave a little more latency).

The host side (`basestation.py` / pyserial) is identical either way — native USB
CDC also presents as a `/dev/cu.usbmodem*` serial port.

## Host command protocol

Each message is `[type][payload][crc16-le]`, CRC16-CCITT over type+payload, then
COBS-encoded and terminated with `0x00`. Codes in `main/protocol_cmd.h`
(mirrored in `host/basestation.py`). Config commands ACK; `SEND` is
fire-and-forget (no per-packet ACK) and only reports backpressure — use
`GET_STATUS` for health. `SEND` carries the vendor-IE payload verbatim (a
tagged packet: `0x02` PreciseLightUpdate, `0x03` LightUpdateV2, `0x04`
BulbCommand, or the deprecated `0x01` LightUpdate); the device is agnostic to
its contents.

## Build / flash (toolchain via nix devShell — nothing installed system-wide)

```sh
nix develop --command idf.py set-target esp32s3   # first time only
nix develop --command idf.py build
nix develop --command idf.py -p /dev/cu.usbmodemXXXX flash
```

## Host usage

```sh
nix develop --command python3 host/basestation.py --port /dev/cu.usbmodemXXXX ping
nix develop --command python3 host/basestation.py channel 11
nix develop --command python3 host/basestation.py rate 6M      # or 11M, 24M, 54M, 1M...
nix develop --command python3 host/basestation.py send --entry 7:255,0,0,0,0 --repeat 2
nix develop --command python3 host/basestation.py precise --id 7 --color 1.0,0.5,0,0,0
nix develop --command python3 host/basestation.py cmd dfu --id 7
nix develop --command python3 host/basestation.py cmd setconfig --id 7 --key 0x10 --value 01ff
nix develop --command python3 host/basestation.py send --legacy --dfu 7 --repeat 5   # old-firmware bulbs
nix develop --command python3 host/basestation.py keepalive --interval 1000 --entry 7:0,0,0,255,0
nix develop --command python3 host/basestation.py status
nix develop --command python3 host/basestation.py bench --pps 500 --secs 10
```

Or drive it from Python via the `Basestation` class in `host/basestation.py`.

## Status

Host↔device protocol, radio config, streaming, keepalive, and stop are all
bench-verified on hardware. End-to-end reception is verified too: a second S3
running the **bulb's actual `protocol.c` parser** (see ../rc-bulb-emulator)
received the base station's beacons on air and extracted the right colours
(including picking the correct bulb id out of a multi-entry packet) and DFU
triggers — 100/100 frames with `repeat=2`, zero drops. So the wire format is
confirmed compatible with real bulb code.

Measured at 500 Hz (base → emulator, ch 11): **0% loss at 11M, ~0.1–0.4% at
6M**, zero queue drops. Latency: host↔base command **round-trip ~0.46 ms
median** (sub-ms) over the UART bridge; firmware-internal submit→transmit
**~12 µs avg**. So host-command → on-air is well under 1 ms even before native USB.

Remaining: confirm against an actual **ESP8266** bulb (only the receiver
sensitivity differs; the parser is identical), and a cleaner absolute USB→air
latency (needs native USB or a logic-analyzer GPIO probe).
