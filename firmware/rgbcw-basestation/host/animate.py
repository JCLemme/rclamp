#!/usr/bin/env python3
"""Stream a smooth brightness animation to a bulb via the base station.

Ramps all five channels together between 0 and 255 on a fixed cycle, at a fixed
packet rate, forever (until Ctrl-C). Default: triangle wave (0->255->0) over a
2 s cycle at 500 pps.

    nix develop --command python3 host/animate.py --port /dev/cu.usbmodem1101 --id 1
"""
import argparse
import os
import sys
import time

sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))
from basestation import Basestation, light_update_v2_packet, RATES


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("--port", required=True)
    ap.add_argument("--id", type=int, default=1)
    ap.add_argument("--pps", type=float, default=500.0)
    ap.add_argument("--cycle", type=float, default=2.0, help="seconds for a full 0->255->0")
    ap.add_argument("--channel", type=int, default=1)
    ap.add_argument("--rate", default="6M")
    ap.add_argument("--wave", choices=["triangle", "sawtooth"], default="triangle")
    args = ap.parse_args()

    bs = Basestation(args.port)
    print("ping:", bs.ping(), flush=True)
    bs.set_channel(args.channel)
    bs.set_rate(RATES[args.rate])
    bs.set_keepalive(b"", 0)          # clear any latched keepalive; the stream drives it now
    print(f"animating bulb {args.id}: {args.wave} 0..255 over {args.cycle}s at {args.pps:.0f} pps "
          f"(ch {args.channel}, {args.rate})", flush=True)

    interval = 1.0 / args.pps
    t0 = time.perf_counter()
    next_send = t0
    sent = 0
    last_report = t0
    try:
        while True:
            now = time.perf_counter()
            phase = ((now - t0) % args.cycle) / args.cycle       # 0..1
            if args.wave == "triangle":
                level = 1.0 - abs(2.0 * phase - 1.0)             # 0..1..0
            else:
                level = phase                                    # 0..1 (snap back)
            v = round(255 * level)
            bs.send(light_update_v2_packet([(args.id, v, v, v, v, v)]))
            sent += 1

            if now - last_report >= 5.0:
                st = bs.status()
                print(f"  t={now-t0:6.1f}s sent={sent} rate={sent/(now-t0):.0f}pps "
                      f"level={v:3d} base_tx={st['tx_total']} dropped={st['dropped']}", flush=True)
                last_report = now

            next_send += interval
            while time.perf_counter() < next_send:
                pass
    except KeyboardInterrupt:
        bs.send(light_update_v2_packet([(args.id, 0, 0, 0, 0, 0)]), repeat=3)
        print(f"\nstopped after {sent} packets; bulb {args.id} set to 0.", flush=True)
    finally:
        bs.close()


if __name__ == "__main__":
    main()
