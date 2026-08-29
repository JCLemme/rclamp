# RFC — Base-station channel scanner (clear-channel autodetect)

Status: Draft · Owner: arclamp base firmware · Scope: firmware-only (base), Plus a Go-side trigger; no bulb changes.

## 1. Problem

The light groups the base onto a fixed channel. Today choosing a channel is manual (radios.json `channel`), and the natural candidate in a busy 2.4 GHz room is not obvious: the one clean-ish channel is 13, which the base's `set_channel` rejects (`ESP_ERR_INVALID_ARG` — see the ch-13 investigation). Channels 4/8/9 are empty AND legal (inside default country 1–11). Choosing among them by hand is guesswork; we want the **base to measure the channels itself** and report which are clear, so an operator (or the backend) picks confidently — and later, auto-migrates.

## 2. Goals / non-goals

Goals:
- Firmware-side **channel survey** over the legal band (1–13, but only report the ones the base may actually use: those inside the effective country range).
- Per-channel metrics: frame count, per-channel airtime utilization estimate, RSSI, AP census (the measure firmware already collects all of this).
- Report to the host on demand; keep the light-control path untouched.
- Grounded in the *systems that already exist*: hostlink status payload is append-only; the measure firmware proved the survey logic on this radio.

Non-goals:
- Auto-migration of the fleet (separate; needs bulb-side coordination).
- Anything that alters the runtime light path.
- 5 GHz.

## 3. Design

### 3.1 What "clear" means

A channel is usable for our raw-TX light traffic if:
- it is **settable** on this base (inside the effective country → default "01" = 1..11; a future country override widens this),
- it is **quiet**: low frames/sec **and** low airtime (both matter — many tiny beacons ≠ one long frame), ideally below thresholds tunable via config,
- it has **no strong competing AP** (e.g. no AP with RSSI > -70 dBm; a single weak AP is fine).

### 3.2 Firmware: a scan mode owned by the hostlink task

- New hostlink command `CMD_SCAN (0x0B)`, payload `[chan_start u8][chan_end u8][dwell_ms u16]` (all bounds-checked: clamp start/end to the settable range 1..11, dwell 100..5000).
- The hostlink task (already serializes everything) drives the survey **synchronously**: for each channel `esp_wifi_set_channel(ch)`, read the result (a failed set = channel not settable → flag it), sniff for `dwell_ms`, accumulate `chan_stat_t` (frames/bytes/mgmt/data/rssi/airtime) plus a small AP table.
- Emit one `EVT_SCAN (0x86)` per channel when done:
  `[ch][settable][frames][bytes][airtime_us][rssi_avg][rssi_max][ap_count]` then `EVT_ACK(0x0B)` at the end.
- The sniffing reuses the **promiscuous RX path already proven** in the measure firmware (`wifi_promiscuous_filter_t MGMT|DATA` + rx callback + `rate_bps` airtime accounting). The base doesn't currently run a sniffer in production — enable promiscuous with the callback **inside the scan command** and disable afterwards? — NO: promiscuous-with-callback is what enables 12/13 and is harmless to always-on; but to keep the light path untouched, we make the scan **turn on the sniffer at command start and leave it on** (same as measure). Confirm no impact on the continuous TX path (the measure firmware TX'd at 500–1500 pps while sniffing; RX is cheap/reuse).
- The whole scan is **synchronous in the hostlink task**, so the light path (txpump + wifi TX) keeps running; the only effect is the radio hops briefly — the lights' bulbs will miss a few updates during a scan (dwell × 11 channels). Keep dwell short (default 200 ms → ~2.5 s total) and make dwell a caller parameter; the operator chooses the disruption.

### 3.3 Wiring: firmware → hostlink → Go

- `radio.h/.c`: `radio_set_channel` already returns the real `esp_err_t` (that's how we found 0x102); expose `radio_channel_settable(ch)` = `radio_set_channel(ch) == ESP_OK` (restores the previous channel after probing).
- `hostlink.c`: `CMD_SCAN` handler + `EVT_SCAN` event (append-only codes: commands 0x0A used, EVTs 0x85 used → CMD_SCAN 0x0B, EVT_SCAN 0x86). Payload: append-only status unaffected.
- Go `radio/proto.go`: `ScanResult` struct + `Scan()` method (send CMD_SCAN with range+dwell, read `EVT_SCAN` lines). `parseScan` decodes the fixed layout.
- Go `broadcast.Station` (or a one-off): `Station.ScanChannels()` → `[]ChannelScan`, called by `radioctl` (new `scan` subcommand: `radioctl --port ... scan 1..11 --dwell 200`) and surfaced via the health endpoint (a `scan` field populated on demand). **Not** wired into the steady-state loop.

### 3.4 The auto-detect decision ("autodetect clear channels")

Two layers, both optional:
- **Manual**: `radioctl scan` prints a per-channel table; the operator picks (e.g. ch 8) and it persists (existing `set-channel` + NVS).
- **Auto** (future, separate RFC): at startup, the backend runs a scan and, if the configured channel is busy and a settable channel is significantly quieter, proposes/flips to it — needs the bulb-fleet re-tune first (SetConfig per bulb), so it's a migration story, not a firmware change.

## 4. Deliverables

1. `CMD_SCAN`/`EVT_SCAN` + hostlink synchronous survey (firmware).
2. Radio support (`radio_channel_settable`), reuse of measurer sniff accounting.
3. Go: `Scan()`/parse + `radioctl scan` CLI + health surfacing.
4. Tests: firmware host tests for the parser; Go parser unit tests (byte-exact vectors mirroring instr_test.go).
5. Manual bench: `radioctl scan` on the bench base; verify it matches the measure survey (4/8/9 empty, 11 busy).

## 5. Risks / notes

- **Lights flicker/notice during a scan**: the base hops off the serving channel for each dwell. Default 200 ms × 11 = ~2.5 s of browsing; bulbs keep last color and re-target when the base returns. Keep dwell short; run scans during non-show moments.
- **Sniffer-on permanently**: adds RX processing in the wifi task; measure firmware proved TX coexists, but quantify lightly.
- **Country behavior**: report `settable=false` for 12/13 under default "01"; if a future country override allows them, they'd auto-appear as candidates (no code change).
- **Airtime/RSSI thresholds** are heuristics; bake conservative defaults, keep them constants in config.h so tuning is a build-time tweak.

## 6. Rollout

1. Firmware build (flag-gated? NO — this is a normal feature; but keep it off the default light path: only active when invoked).
2. Flash via runbook (backup-first; the storage boots the previous state).
3. `radioctl scan` on bench, compare with the measure-survey ground truth.
4. Optionally `radioctl scan` on prod during low-traffic hours, pick ch 8, migrate bulbs (bulb SetConfig fleet op) — separate.