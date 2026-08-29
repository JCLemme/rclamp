# RFC — Bulb Protocol v2: ramp updates, range selectors, reduced-refresh operation

Status: **Draft for discussion** · Owner: arclamp base + rc-bulb-firmware · Scope: wire format, base-side scheduler, bulb-side playback, rollout

## 1. Problem

The base station drives 55 bulbs by broadcasting ~500 raw 802.11 frames/sec (a full
LightUpdateV2 snapshot every 10 ms wake: 5 frames × 11 entries). The bulbs are
event-driven: every received packet addressed to a bulb immediately re-paints it.

Live measurements (instrumented base, `tx_pauses` ring, this deployment):

| Layer | Measured | Meaning |
|---|---|---|
| Host serial writes | 500 pps, median gap 1.97 ms | host is even |
| Pump arrival (`arr_*`) | avg 2000 µs, max 5.5 ms | even ingestion |
| Handoff (`lat`, `wait`) | 13 µs / 5 µs | instant |
| **On-air tx-done (`tx_pauses`)** | **5–75 ms gaps 1–2×/sec** | **EDCA/CCA/NAV deferral on a contended ch 11** |

The channel (Recurse Center + neighbours, ~5 APs per 2.4 GHz channel) forces the
wifi driver to defer. The visible artifact is ~1 stutter/sec of 1–3 ticks plus a
post-pause backlog batch (5–10 frames drain together), i.e. **lay-away from a busy
medium, not loss** (txerr 0.2%, dropped 0).

We cannot bypass CCA/EDCA on the ESP32-S3 (source-verified: raw TX rides the normal
net80211 output path; no public CCA/backoff override; the only hooks are
802.11ax-only and compiled out). The remaining lever is to **transmit less and give
each bulb a lookahead buffer**.

## 2. Goals / non-goals

Goals:

1. **Cut medium-access attempts** ~3.5× (500 → ≤~150 pps) so EDCA pauses become rarer.
2. **Make missed packets self-healing** — a bulb that loses a packet converges to
   the correct color within ≤ refresh+ramp without base-side state or acks.
3. **Multi-bulb range selectors** ("bulbs 3–45 → warm") in the color path.
4. Backward compatible: old bulbs keep working unchanged; new base can talk to either.
5. Fully host-testable wire format (the bulb parser is pure C; no SDK needed to validate).
6. A deployment feature flag so rollout is zero-risk and reversible.

Non-goals:

- Removing the EDCA floor entirely (impossible); guaranteeing zero visual impact under
  pathological loss; latency-free snap scenes (they get an explicit SNAP mode instead);
  frames larger than the ESP8266 RX budget (measurement gate, §7).

## 3. Constraints found in rc-bulb-firmware (cloned: `waltermin/rc-bulb-firmware`)

These shape the design; the RFC is written against them.

- **The bulb has no render loop.** `main/controller.c`: one task blocks on a queue;
  every received addressed packet → `pwm_output_set()` immediately. The "100 Hz
  cadence" is the base's send rate, not anything in the bulb. → Ramp playback is new
  controller machinery (ticker + interpolator), not just a parser branch.
- **ESP8266 promiscuous RX caps the frame.** `PROTO_MAX_ENTRIES 11u` ("ESP8266
  firmware / beacon-size limit"); a full 11-entry v2 packet is ~110 B total. → Big
  lookahead frames are physically out; the win must come from range entries + fewer
  refreshes, not larger frames.
- **Range addressing already exists.** `protocol.c parse_bulb_command` uses
  `[bulb_id_start u8][bulb_id_bounds u8]` inclusive range. Reuse the idiom.
- **Only commands carry seq.** Colors are idempotent apply-on-seen; `repeat=2` on a
  color packet is already safe. Ramp repeats must be idempotent the same way.
- **FreeRTOS tick = 10 ms** (SDK default 100 Hz) — one tick == one scene tick. The
  controller's 1000 ms queue timeout becomes 1 tick to host the ramp ticker.
- **Fallback**: `CFG_FALLBACK_MS` (15 s default) reverts to default when no addressed
  packet arrives. Ramp servicing must keep refreshing the timer.
- **OTA is fleet-capable**: DFU AP + TCP push + SHA-256 + otadata flip + rollback
  guard; `tools/dfu_fleet.py`, `push_dfu.py` exist. A bulb firmware change is
  shippable per-group without touching a fixture.
- **Channel is remotely retunable** (`CFG_TAG_WIFI_CHANNEL` + `sniffer_apply_channel`) —
  the frequency lever needs no flashing.

## 4. Wire format

New packet tag **`0x05` — RampUpdateV2**.

```
struct RampUpdateV2 {
    u8 packet_tag;          // 0x05
    u8 entry_count;         // 0..PROTO_MAX_RAMP_ENTRIES
    RampEntry entries[entry_count];
}

struct RampEntry {
    u8 bulb_id_start;   // address range: bulbs [start, start + bounds]
    u8 bulb_id_bounds;  // 0 => single bulb (same idiom as BulbCommand)
    u8 target_r;        // ABSOLUTE target, u8 => [0,1] = /255
    u8 target_g;
    u8 target_b;
    u8 target_ww;
    u8 target_cw;
    u8 duration_ticks;  // 0 = SNAP: apply now, cancel any ramp
                        // 1..255 = ramp from current position over N 10-ms ticks
}   // 8 bytes
```

Constants (bulb `protocol.h`, mirrors in base `wire.h`):

- `PROTO_TAG_RAMP_UPDATE_V2 0x05u`
- `PROTO_RAMP_ENTRY_SIZE 8u`
- `PROTO_RAMP_HDR_SIZE 2u`
- `PROTO_MAX_RAMP_ENTRIES 8u` (see §7 for the conservative-budget rationale; do not
  raise until the RX cap is measured)

Addressing + semantics:

- `bulb_id_start`/`bulb_id_bounds` = inclusive range, computed in 32-bit to avoid u8
  wrap (copy the BulbCommand pattern). `bounds=0` → single bulb.
- **Targets are absolute** — never deltas. A bulb that missed packets re-aims from
  wherever it is to the announced absolute target; it can never "freeze wrong".
- **Idempotent, no seq**: a ramp is an absolute instruction "target T over N ticks
  from my current position". Repeats (base `repeat=2`, retransmits) are no-ops if
  they announce the same target+duration while (or after) playing. A *new* target
  re-arms from the current position.
- `duration_ticks = 0` is **SNAP**: cancel any running ramp, apply `target` this tick
  (the discrete-op path; also the hard re-anchor).

Frame budget (math):

| case | IE payload | total frame | per refresh cycle |
|---|---|---|---|
| today's v2 11-entry worst case | 68 B | ~110 B | 5 frames / 10 ms |
| **ramp worst case** (55 unique bulbs) | 8×8+2 = 66 B | ~110 B | 7 frames / 50 ms |
| **ramp uniform run** (1 range entry) | 10 B | ~52 B | 1 frame / 50 ms |
| backstop snapshot (tag 0x03) | 68 B | ~110 B | 1 frame / 250 ms |

Ramp worst case stays under today's frame size — no RX-budget regression by
construction.

## 5. Base-side design (arclamp-new)

### 5.1 Builder + grouping (`backend/internal/radio`)

- `type RampEntry struct { Start, Bounds uint8; Color Color; Dur uint8 }`
  (reuse `Color`; `Dur` in ticks).
- `BuildRampUpdate(entries []RampEntry) []byte` → `[0x05, count, entries...]`,
  chunked by caller to ≤ `radio.MaxRampEntriesPerPacket` (8).
- **Run grouping**: sort bulbs by id; coalesce contiguous ids sharing an identical
  target+duration into one `RampEntry{Start, Bounds, ...}` (e.g. bulbs 3–45 → one
  entry). Non-uniform gradient bulbs emit individual entries (Bounds=0).

### 5.2 Scheduler / pacer (broadcaster worker)

- **Refresh cadence: one ramp cycle per 5 ticks (50 ms)** instead of a full snapshot
  every tick. From the mailbox state: per-bulb `target` = latest desired color,
  `duration_ticks = 5` (converge in ~50 ms).
- Layout per cycle: build entries → group runs → chunk to ≤8 → send frames at the
  metronome's even spacing (existing 500-pps-fixed pacing still applies; fewer
  frames).
- **SNAP paths**: discrete ops (blackout, snap effects, muted transitions) → entries
  with `Dur=0`, sent immediately.
- **Backstop**: every 250 ms interleave one existing tag 0x03 snapshot frame
  (unchanged builder, old parser) — a hard absolute re-anchor for any bulb that lost
  long, and keeps old firmware bulbs alive.
- `MAX_IE_PAYLOAD` stays 200 (no growth needed — frames stay ~110 B).
- Keepalive as-is; it only runs when the scene is idle.

### 5.3 Throughput / contention analysis

| mode | refresh | frames/cycle | pps |
|---|---|---|---|
| today | 100 Hz snapshots | 5 | 500 |
| v2 worst (full gradient) | 20 Hz | 7 | ~144 (+ backstop ~4) |
| v2 typical (uniform/range) | 20 Hz | 1–2 | ~44 (+ backstop) |

EDCA attempts drop 3.5–10× → proportionally fewer pauses. Lookahead: each bulb has
~50 ms of play ahead; a pause ≤ ~30–40 ms is absorbed by the playing ramp; a pause
≥ 50 ms (rare tail) costs at most one refresh, self-healed. `repeat=2` on ramp
frames halves per-frame loss (measured single-frame loss ~0.2% → ~0.04% for both
copies).

### 5.4 Capability / rollout

No runtime negotiation exists (BulbCommand is set-only; no read). Use a **deployment
feature flag**:

- `radios.json` station field `bulb_v2: true` → base runs the ramp scheduler.
- Default `false` → base keeps today's snapshot behavior byte-for-byte.
- Mixed fleet: v2 base still interleaves 0x03 backstop, so old bulbs never starve;
  operator flips the flag after migrating the fleet.

## 6. Bulb-side design (rc-bulb-firmware)

### 6.1 Parser (pure C, host-tested)

- `protocol.h`: tag 0x05, `RampEntry`, `PROTO_RAMP_*` constants.
- `protocol.c`: `parse_ramp_update()` following the v2/precise pattern
  (bounds-checked, INVALID on truncation), dispatching from the existing `switch`.
- `bulb_parse_result_t` additions (only set when addressed to my_id):
  `bool has_ramp; float r,g,b,ww,cw; /* target */ uint8_t dur;`
  A `Dur=0` entry sets `has_ramp=true, dur=0` (SNAP).
- `sniffer.c`: ramp addressed to me → `controller_notify_ramp(target[5], dur)`.

### 6.2 Controller — ramp state machine (new)

- `ctrl_msg_t` gains `MSG_RAMP { float target[5]; uint8_t dur; }`.
- Controller loop: queue timeout 1000 ms → **1 tick (10 ms)**; each wake:
  1. drain queue (APPLY → snap: cancel ramp, `pwm_output_set`, update `last_seen`;
     RAMP → § below; others unchanged);
  2. if a ramp is active: `remaining--`; if `remaining == 0` →
     `pwm_output_set(target)`, deactivate; else
     `pos[k] = start[k] + (target[k]-start[k]) * (1 - remaining/total)` (float;
     monotone, no u8-rounding drift), `pwm_output_set(pos)`; `last_seen = now`.
- **Re-arm / idempotency rule** (STATELESS, no seq):
  - active && same target (all 5 channels equal) && same total → treat as a repeat:
    keep playing, just update `last_seen`.
  - otherwise (different target, or not active) → re-arm: `start = current position`,
    `total = dur`, `remaining = dur`.
  - `dur == 0` handled as SNAP above (cancels ramp).
- **Fallback**: any addressed packet (snap or ramp, including idempotent repeats)
  refreshes `last_seen` (same as today). If the base is truly dead >15 s the bulb
  reverts to default — unchanged, correct.

### 6.3 PWM cost

`pwm_output_set` runs at up to 100 Hz already (packet rate today); a 10-ms ticker is
the same rate, bounded by `PROTO_MAX_RAMP_ENTRIES`-per-cycle volume. No hot-path
concern; gamma/perceptual curve work is per-channel and unchanged.

## 7. Open questions / gates (resolve before freezing)

1. **ESP8266 RX length ceiling.** `PROTO_MAX_ENTRIES 11` implies a hard RX budget
   (~110 B total / ~128 B buffer). Measure the true max accepted IE payload on the
   bench (or from ESP8266_RTOS_SDK source) before locking
   `PROTO_MAX_RAMP_ENTRIES 8`. If the ceiling is bigger, entries-per-frame can rise.
2. **10-ms ticker on the ESP8266** with the kit's CPU — confirm the controller loop
   + PWM at 100 Hz stays within timing/IRQ budget (bench, not assumed).
3. **Range + differing start colors**: a shared target from different starts is
   correct by construction (each bulb re-aims from its own position). Confirm the
   base groups only *equal target+duration* runs so a gradient never collapses into
   a uniform range entry.
4. **`repeat=2` re-arm semantics**: mid-play repeats of an identical ramp must not
   restart the clock (rule in §6.2 covers: same target+total → keep playing).
   Unit-test this specifically.
5. **Mixed-fleet behavior**: old bulbs ignore 0x05 (INVALID → no effect) — verify
   they still get the 0x03 backstop and never starve.

## 8. Validation plan

1. **Base side (this repo)**: `BuildRampUpdate` + run-grouping + chunking unit tests
   (byte-exact vectors, mirrors `proto_test.go`); metronome test updated for the
   5-tick refresh cadence; `radios.json` flag parsing.
2. **Bulb parser (bulb repo)**: host unit tests (`test/test_protocol.c` pattern) —
   vectors for SNAP, range, repeat-idempotency (via re-parse), truncation, wrong-OUI,
   addressed/not-addressed.
3. **Controller sim (this repo, no silicon)**: a small host model of the ramp state
   machine fed packet-loss patterns (0%, 0.2%, 5%) → assert convergence to target
   within refresh+duration and no freeze.
4. **Live bench** (one dev bulb + base): drive ramps, observe smoothness; measure
   base `tx_pauses`/pps under v2 cadence and confirm attempted-rate reduction.
5. **Fleet**: DFU-push new firmware per group (`tools/dfu_fleet.py`); flip
   `bulb_v2` per deployment; watch lights; rollback = flip flag back (base-only).

## 9. Milestones

1. RFC agrees (this doc).
2. Base: builder + grouping + flag + tests (this repo, no hardware).
3. Bulb: parser patch + host tests (bulb repo, no hardware).
4. Gate §7.1/§7.2 measurements.
5. Bulb: controller ticker + ramp state machine + bench validation on one bulb.
6. Fleet DFU rollout + flag flip; measure; rollback path rehearsed.

## 10. Summary

- New `0x05 RampUpdateV2`: absolute-target ramps with range selectors, SNAP mode,
  no seq (idempotent), staying inside the ESP8266 frame budget.
- Base: 20 Hz refresh (vs 100), run-grouping, 0x03 backstop, deployment flag → 3.5–10×
  fewer medium-access attempts and ≥ 50 ms per-bulb lookahead.
- Bulb: new 10-ms ticker + interpolator; every missed packet self-heals by re-aiming
  to the next absolute target; repeats are no-ops.
- Rollout: flag-default-off; fleet OTA; reversible without touching base beyond config.