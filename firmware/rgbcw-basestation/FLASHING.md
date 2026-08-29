# Base-station firmware: edit → build → flash runbook (for the agent)

Operational guide for changing `firmware/rgbcw-basestation/` (the ESP32-S3 base
that talks to the lights over raw 802.11 beacons) and getting the result onto
the live base at `arclight`. Follow every step; the flash path touches
production hardware.

---

## 0. Non-negotiables (safety contract)

- **NEVER flash without explicit, plain-language permission from the user** —
  per session, per flash. Past permission does not carry over. Flashing stops
  the light stream for ~40 s (service stop + write + restart) and modifies the
  device that runs the room.
- **Always back up the current flash first** (see §4). Rollback must be possible
  at the moment of write, not reconstructed after.
- **Never edit via the `edit` tool** (AGENTS.md: it corrupts files). Use
  `write` (full-file) or Python/sed for surgical changes; ALWAYS re-read the
  changed section afterward.
- Keep the build warning-free (`idf.py build` grep for `error|warning` must be 0).
- If anything about the channel/Air behaves unexpectedly: measure first
  (`tx_pauses`, `arr_*`, `lat_*` via the health endpoint), revert if a change
  made it worse, and report numbers — not vibes.

---

## 1. Where things live

**Build host (this machine, Linux/arm64):**
- ESP-IDF **v5.5** installed at `~/esp/esp-idf` (toolchain via `./install.sh esp32s3`;
  python env at `~/.espressif/python_env/idf5.5_py3.13_env`).
- Firmware tree: `firmware/rgbcw-basestation/`
  - `main/config.h` — tunables (HOSTLINK transport, TX_QUEUE_DEPTH, TX_INFLIGHT_WINDOW,
    DEFAULT_CHANNEL/RATE).
  - `main/txpump.c/.h` — the TX pump (queue → in-flight gate → `radio_tx`).
  - `main/hostlink.c` — USB command protocol; contains the `CMD_GET_STATUS` payload
    (append-only layout — see §7).
  - `main/radio.c` — wifi bring-up / raw inject.
  - `main/wire.h` — 802.11 constants; `MAX_IE_PAYLOAD 200u` caps payloads (raise for
    bigger packets; `esp_wifi_80211_tx` permits up to 1500-byte frames).
  - `sdkconfig` — **build artifact**; `idf.py` regenerates/extends it. It shows as
    `M` in git after any build; leave unstaged unless the change is intentional.
- Build: from `firmware/rgbcw-basestation`:
  ```sh
  . ~/esp/esp-idf/export.sh
  idf.py build   # artifacts: build/rc-base-firmware.bin (app), bootloader/, partition_table/
  ```

**The Pi (`arclight`, `recurse@`):**
- Base: `ESP32-S3` on `/dev/ttyACM0` (MAC `14:c1:9f:41:81:68`), 16 MB flash, app at `0x10000`.
- `arclamp.service` (systemd, user `arclamp`, group `dialout`) OWNS the serial
  port while running. `radioctl` needs the service **stopped** (else "Serial port busy").
- esptool: **Debian's `esptool` package is BROKEN** (missing stub `.json`). Use the
  venv install: `/tmp/espenv/bin/esptool` (v4.12). ⚠ `/tmp` is tmpfs → the venv
  dies on reboot; recreate with `python3 -m venv /tmp/espenv && /tmp/espenv/bin/pip install esptool`.
- USB-Serial-JTAG flaky with the stub loader → always pass **`--no-stub`**.
- Staging/backups: `/tmp/fwflash/` on the Pi (tmpfs — copy backups elsewhere if
  you care after a reboot: also fetch the rollback image to this machine).

**Backend (separate deploys):** Go code in `backend/`, shipped by `scripts/deploy.sh`
(builds arclamp/sandbox/radioctl, glibc-check, rsync to `/opt/arclamp`). On this box
Go builds need `TMPDIR=/home/agent/.gotmp GOCACHE=/home/agent/.gocache` (the `/tmp`
tmpfs fills up). `deploy.sh` restarts the service — it is itself a prod action.

---

## 2. Standard loop: change → build → flash

1. Edit firmware sources (Python/`write`, never `edit`), `idf.py build`, confirm 0 warnings.
2. Stage + ship the built app:
   ```sh
   cp build/rc-base-firmware.bin /tmp/fwflash/rc-<name>.bin
   scp /tmp/fwflash/rc-<name>.bin recurse@arclight:/tmp/fwflash/
   ```
3. Stop the service (releases the serial port):
   ```sh
   ssh recurse@arclight "sudo systemctl stop arclamp && sleep 1"
   ```
   The bulbs hold last-seen color; no host traffic flows during the flash.
4. **Back up current flash** (see §4) — always, before every write.
5. Flash the app (only app image for firmware-only changes; bootloader/partition
   only if those changed):
   ```sh
   ssh recurse@arclight "sudo /tmp/espenv/bin/esptool --port /dev/ttyACM0 --baud 460800 \
     --before default_reset --after hard_reset --no-stub --chip esp32s3 write_flash \
     --flash_mode dio --flash_size 16MB --flash_freq 80m \
     0x10000 /tmp/fwflash/rc-<name>.bin"
   ```
   Expect `Wrote ... bytes` + `Hash of data verified.` — that hash check IS the
   verification; a mismatch aborts.
6. Restart + health-verify:
   ```sh
   ssh recurse@arclight "sudo systemctl start arclamp && sleep 6 && sudo systemctl is-active arclamp"
   ```
   Then confirm the radio reconnected and transmits (see §5). If it fails:
   restart, check `journalctl -u arclamp -n 40`, and roll back (§6).

First-ever flash from a clean env also writes bootloader@0x0 + partition@0x8000.

---

## 3. Editing rules for the firmware sources

- **Status payload is append-only and backward compatible.** Offset space is
  fixed; new fields go AFTER existing ones, and the Go parser (`parseStatus`,
  `backend/internal/radio/proto.go`) reads them only when the payload is long
  enough. Bump `r[]` size in `hostlink.c` and keep the Go side lenient
  (short payload = zero/absent fields). Add a `parseStatus` unit test when
  extending (`backend/internal/radio/instr_test.go`).
- Instrumentation lives in `txpump.c` (atomic u32 accumulators written from the
  pump/wifi-task context; reset via `txpump_stop`). New counters: declare, reset
  in `lat_reset`, update in the right context, expose via a getter, map through
  `hostlink.c` → `proto.go` → `broadcaster.go` Stats → `api/server.go`
  RadioHealth → `main.go` mapping. Mirrors: firmware `txpump.h` and Go `Stats`.
- `wire.h` `MAX_IE_PAYLOAD` bounds every packet; `hostlink.c` `MSG_MAX` must fit
  the largest status/payload you emit.
- Keep `idf.py build` at 0 warnings before flashing.

---

## 4. Backup procedure (before EVERY flash)

```sh
ssh recurse@arclight "sudo /tmp/espenv/bin/esptool --port /dev/ttyACM0 --before default_reset \
  --after hard_reset --no-stub read_flash 0x0 0x110000 /tmp/fwflash/backup-current.bin \
  && sudo md5sum /tmp/fwflash/backup-current.bin"
```
- Full 0x0–0x110000 image (bootloader+ptable+app): ~80 s. Fetch it home:
  `scp recurse@arclight:/tmp/fwflash/backup-current.bin /tmp/fwflash/`.
- Faster app-only snapshot: `esptool ... read_flash 0x10000 0x100000 /tmp/fwflash/backup-app.bin`.
- Note the md5; compare after write if paranoid.
- Known-good images already on the Pi: `backup-current.bin` (original full image,
  md5 `2311f9bc7aad6b3792ca65d88850e7b9`), `backup-flash1.bin` (original app),
  `rc-baseline.bin` (current: instrumented baseline, window 4 / queue 16).

---

## 5. Post-flash verification

- Service active + serial owned: `sudo fuser -v /dev/ttyACM0` → `arclamp`.
- Radio health needs a bearer token (mint → reload dance, §8):
  `GET /v1/scene/health` → radios[0]:
  - `connected:true`, `name:"room-chief"`, `channel`/`rate` match config
  - `drain` ≈ 500 pps, `qdepth:0`, `dropped:0` (baseline)
  - `lat_avg_us` ≈ 13 (instant handoff), `wait_max_us` ≈ 5
  - `arr_avg_us` ≈ 2000 (even arrival)
  - `txdone_max_us` / `tx_pauses` reflect the CHANNEL, not firmware quality —
    do not treat pause growth as a regression unless it correlates with your change.
- Lights visually: ask the user before judging artifacts.

---

## 6. Rollback

```sh
# full image (everything, safest):
ssh recurse@arclight "sudo /tmp/espenv/bin/esptool --port /dev/ttyACM0 --before default_reset \
  --after hard_reset --no-stub --chip esp32s3 write_flash --flash_mode dio \
  --flash_size 16MB --flash_freq 80m 0x0 /tmp/fwflash/backup-current.bin"
# app-only (firmware-code rollbacks):
#   ... write_flash ... 0x10000 /tmp/fwflash/backup-flash1.bin
ssh recurse@arclight "sudo systemctl start arclamp"   # then §5 verify
```
Backend rollback is `git checkout <commit>` + `scripts/deploy.sh` (still a prod
restart; get permission).

---

## 7. Status payload layout (instrumented, bytes 0..141)

```
0   channel       4   tx_total     8   tx_err       12  tx_fail
16  dropped       20  lat_last     24  lat_min      28  lat_max
32  lat_avg       36  arr_last     40  arr_min      44  arr_max
48  arr_avg       52  txd_last     56  txd_min      60  txd_max
64  txd_avg       68  wait_last    72  wait_max
76  pause count   77..141  ≤16 × u32 pause gaps (≥5 ms tx-done gaps, µs)
```
Go parse is lenient: <36 → old base, 36..75 → latency+arr+txd+wait, ≥77 → pauses.

---

## 8. Token dance for the health endpoint

The server loads the token registry at (re)start/`systemctl reload`. Order:
```sh
TOKEN=$(ssh recurse@arclight "sudo -u arclamp /opt/arclamp/bin/arclamp token mint \
  --tokens /opt/arclamp/etc/service_tokens.json --token-key /opt/arclamp/etc/token.key \
  --expires 15m --tags verify <name>" | grep '^arclamp-')
ssh recurse@arclight "sudo systemctl reload arclamp"   # server now knows TOKEN
curl -s -H "Authorization: Bearer $TOKEN" http://arclight:8080/v1/scene/health
```
Revoke afterwards: `arclamp token revoke <id>` (same flags). Tokens auto-expire.

---

## 9. Known traps (all hit once, all solved)

- `edit` tool corrupts files → Python/`write` only, then re-read.
- Debian `esptool` package broken → venv at `/tmp/espenv`; dies on reboot → recreate.
- USJ needs `--no-stub`; stub loader dies mid-transfer ("Packet content transfer stopped").
- `radioctl` on a busy port → stop the service first; the backend reconnects instantly,
  so stop the whole service when you need the port.
- Flashing while the service runs → port contention; always `systemctl stop` first.
- `systemctl reload` is the right way to pick up new tokens (no restart);
  `deploy.sh` restart is separate.
- `sdkconfig` gets touched by any build — leave it unstaged.
- /tmp tmpfs fills on this box (stale Go builds/Chromium) → Go builds need
  `TMPDIR=/home/agent/.gotmp GOCACHE=/home/agent/.gocache`.
- Bulb firmware is a SEPARATE repo (`rc-bulb-firmware`, not in this workspace);
  base-only changes here cannot alter what bulbs parse. Protocol changes need the
  bulb side + the base `wire.h` in sync.