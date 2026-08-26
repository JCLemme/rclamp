# RFC — Integrating the radio and broadcast drivers into arclamp

Date: 2026-08-26
Status: Draft for discussion (no edits applied yet)

## 1. What exists today

**Backend (module `arclamp`, `backend/`)** is a simulation-only lighting controller.
Sandboxes (v8go) compute a `state.State` → pipeline → sinks. The transmitter sink is an
explicit stub seam designed for "when the specs arrive":

- `sink.Transmitter` interface: `Write(ctx, msg []byte) error` — raw bytes, encoding left to
  the driver (`sink/transmitter.go`).
- `sink.TransmitterSink` consumes `*state.State` and `encodeRelay` packs it to bytes (a
  stub payload).
- `LogTransmitter` is the only driver (prints `tx N bytes: …`).
- Wired in `cmd/arclamp/main.go:80-81`, skipped under `--dry-run`.
- Physical model: `lights.json` — named lights with **1- or 2-byte id**, ordered channel
  maps per light type (**arbitrary** channel names/depths, `id_width` 1|2).

**The drivers (`radio/`, `broadcast/`)** — untracked, at repo root, outside any module.
Confirmed they were ripped from another project:

- `broadcast/*.go` import `stelle/internal/radio` — the **`stelle` project's module
  path**, not `radio/` as laid out here.
- `radio/serial.go` imports `go.bug.st/serial`, a **new external dependency** not in
  `backend/go.mod`/`go.sum`.
- No `go.mod`, no `go.work`, no module anywhere referencing them.

### `radio/` (layer 1, firmware protocol)

Typed client for one base station over USB serial. COBS + CRC16 framing; config commands
request/response, `Send` fire-and-forget. Full device control: `Ping`/`SetChannel`/
`SetRate`/`SetBandwidth`/`SetTxPower`/`Stop`/`SetIdentity`/`Send`/`SetKeepalive`/`Status`/
`Close`, discovery (`Discover`, `FindByName`), and binary packet builders. Packet builders
cover exactly:

- `Color` = **R, G, B, WW, CW** (5 × 8-bit channels — no "brightness", no arbitrary channel
  set).
- `BuildLightUpdateV2` (0x03) per-bulb colours; `BuildPreciseLightUpdate` (0x02, float32);
  `BuildBulbCommand` (0x04) for enter-DFU/set-config/reboot; legacy `BuildLightUpdate`
  (0x01) for old-firmware DFU.

### `broadcast/` (layer 2, logical→radio)

- `Orchestrator`: desired-colour table, latest-wins non-blocking `Set`, per-light routing,
  seq-managed BulbCommand, per-broadcaster pacing (shallow-queue regulator), reconnect,
  connect by **memorized identity** (base's `Name`), `Stats`,
  `TriggerDFU/SetConfig/Reboot/TriggerLegacyDFU`.
- `Station`: one radio. `BulbBinding{Light string, ID uint8}` maps a logical light →
  on-air bulb id.
- `DiscoverGlobs` for serial-port discovery (default is **macOS** `/dev/cu.usbmodem*`).

## 2. Integration mismatches (will block a naive drop-in)

| # | Mismatch | Evidence | Consequence |
|---|---|---|---|
| M1 | **Module/import path** | `stelle/internal/radio`; drivers not in any module; `go.bug.st/serial` not pinned | Won't compile in this repo; needs layout + go.mod/go.sum; the bare `stelle/` path is a ripping artifact |
| M2 | **Physical model**: 5-channel RGBCW `Color` vs. arbitrary-channel config incl. **PAR30** (`brightness`) | `radio.Color{R,G,B,WW,CW}`; PAR30 `on/off` + `brightness≥128` have no wire slot | The `brightness`/on-off spotlight has **no achievable representation** on this radio protocol |
| M3 | **ID width**: backend `id_width` 1|2 bytes (≤65535) | `radio.Entry.ID` and `BulbBinding.ID` are **`uint8` (0–255)** | Lights with id > 255 can't be addressed; must constrain or chunk-route |
| M4 | **State→driver shape**: backend ships `*state.State` (complete, name-keyed channels) | driver wants a per-light latest-`Color` | `Transmitter.Write([]byte)` seam is the wrong abstraction — no header info; a proper sink must derive `Color` from state |
| M5 | **Station/radio config absent** | Broadcaster needs base-boundary identity, per-base channel/rate/bw/tx, and bulb-binding table at runtime | `lights.json` has no notion of radios/stations/bulb ids — needs a new deployment config |
| M6 | **Port globs** default to macOS | Backend runs **linux/arm64** (`/dev/ttyACM*`) | Set `DiscoverGlobs`; `radio.Discover` default is `cu.usbmodem*` |
| M7 | **Channel→color mapping ambiguity** | backend `cold`(7000K)/`warm`(2800K) vs `Color.CW/WW` | Need an explicit mapping (likely cold→CW, warm→WW) — verify with firmware |

## 3. Recommended integration plan

### Step A — Repackage the drivers into the backend module

- Move `radio/` and `broadcast/` into the backend module (e.g. `backend/internal/radio`
  and `backend/internal/broadcast`), and rewrite the `stelle/internal/radio` import to
  the new package path. A **single-repo, single-module** integration (matching the boring
  standard) rather than a second module + `go.work`.
- Add `go.bug.st/serial` to `backend/go.mod` (latest; cross-platform, works on
  linux/arm64). Run `go mod tidy`.
- Confirm `go build ./...` and `go test ./...` (radio's `proto_test.go` is byte-exact
  protocol tests — keep them).

### Step B — New deployment config for radios

Leave `lights.json` untouched. Add a separate config (e.g. `radios.json`) describing:

- per-base: **identity name**, serial-port globs, radio config (`channel`, `rate`,
  `bandwidth`, `tx_power`),
- **bulb bindings**: `light_id → {base, bulb_id}` (the light→broadcaster index),
- pacing tuning (optional) if defaults don't fit.

Parse in `main()` to construct `[]*broadcast.Station` → `broadcast.New(...)`.
Set `DiscoverGlobs` to `/dev/ttyACM*` (Linux) via config.

### Step C — replace the transmitter sink with a broadcast-backed driver

Cleanest cutover:

- Add a `RadioSink` (or extend `TransmitterSink`) that consumes `*state.State` and calls
  `orch.Set(map)`, dropping the byte-encoder seam since the broadcast natively accepts
  logical ids.

State→colour mapping (per `state.State`):

- For each light, resolve `channel` values from the config layout, build a
  `broadcast.Color` (R=red, G=green, B=blue; cold/warm→CW/WW per an explicit rule).
- Lights with no colour mapping (e.g. PAR30 `brightness`) → **skipped** (or mapped if
  firmware speaks a relay path — **open question**, see §4).

Lifecycle:

- Wire `orch.Start(ctx)` + `orch.Stop()` around the server; keep `--dry-run` (register the
  radio sink only when not dry-run). The broadcast's pacing/coalescing + non-blocking
  `Set` fits the backend fan-out (100 Hz latest-state pump) with no extra throttle.
- Optionally expose `broadcast.Stats()` → `/v1` health endpoint.

### Step D — gate admission with a small test

- Unit test mapping `state.State` → `orch.Set` colour map (including the
  brightness-light skip / id-range skip) + a radios-config parse test. Keep existing
  transmitter tests.

### Step E — cleanup (drivers are non-conceded)

- Rename `stelle/internal/radio` import → local path (M1).
- Decide Linux `/dev/ttyACM*` default or require config glob (M6).
- Unify duplicated `Discover` logic (`radio.Discover` vs `broadcaster.tryConnect`).
- Document the colour/bulb-id mapping where the config lives.

## 4. Open questions for the developer

These are design decisions I can't answer from code — they gate M2/M3/M7, block real
hardware decorum, and need an authoritative answer:

1. **How are PAR30 / `brightness` lights (on/off relays) addressed on the radio system?**
   The protocol only carries R/G/B/? / CW per bulb. Is there a relay/on-off opcode, or are
   these bulbs out-of-band (a separate TX)? If out-of-band, this sink skips them and they
   are (still) not physical.
2. **Exact colour mapping** `cold`↔`CW`, `warm`↔`WW` — which backend channel maps to which
   wire code.
3. **Max light id** in the deployment — does it actually fit uint8 (8-bit bulb id)? If a
   2-byte deployment is planned, the driver's bulb id type needs widening.
4. **Scope of DFU/Reboot/SetConfig** — are these paths (already implemented by the
   broadcast) needed from the backend API in v1, or is transmit-only fine?

## 5. Verify & risk snapshot

- **Verified by code-reading**: the two driver layers are complete and self-consistent
  (proto framing, builders, pacing, reconnect, seq semer). Byte-exact protocol tests exist.
  Only external dep is `go.bug.st/serial`.
- **Cannot verify here**: on-air behaviour (needs real hardware), the `Color.CW/WW`
  mapping, and the PAR30 question.
- **Not done** (per instruction): no edits made.

---

## 6. Decisions log (2026-08-26, debated & resolved)

1. **Model limitation is accepted.** The radio driver is RGBCW-only today; arbitrary-channel
   + PAR30/brightness support is future. The radio sink **logs and ignores** lights that
   are not RGBCW (non-colour channels, or id > 255). `id_width` is honored by the backend
   data model only; the radio treats it as `uint8` bulb id and ignores the flag for now.
2. **Colour mapping locked.** Backend `cold` -> driver `CW` (Cold White); backend `warm` ->
   driver `WW` (Warm White). R/G/B map 1:1.
3. **Layout decided.** `radio/` -> `backend/internal/radio`, `broadcast/` ->
   `backend/internal/broadcast`. Single backend module; the `stelle/internal/radio`
   import is rewritten to the local path once. No second module, no `go.work`.
4. **Seam shape decided.** A `RadioSink` sits between the backend and the broadcast: it
   consumes `*state.State`, filters to RGBCW lights, maps channels to `radio.Color`
   (cold->CW, warm->WW), and calls `orch.Set(...)`. It replaces the byte-blob
   `Transmitter.Write([]byte)` seam in the colour path. `LogTransmitter` stays only for
   `--dry-run`/log-only mode. Rationale: `Write([]byte)` has already discarded the channel
   semantics the mapping sink needs to do its job.
5. **DFU/SetConfig/Reboot are NOT exposed over the HTTP backend.** The workflow is
   `stop backend -> run radioctl manually -> restart backend`. The broadcast methods
   remain implemented but dormant on the colour path (nothing in `cmd/arclamp` calls them);
   they are reachable from the CLI instead.

## 7. `radioctl` -- standalone CLI exercising the full driver

Sits in `backend/cmd/radioctl/`. Talks **directly** to a base over serial (no broadcast,
no backend config, no HTTP side-channel). `stop backend -> radioctl -> restart backend`.

### Target selection

Every command takes a base address plus optional `--port`:

```
radioctl --port /dev/ttyACM0 <cmd> ...     # --port: bypass discovery by name
radioctl --base NAME <cmd> ...             # --base: discover by memorized identity
```

- `--port` gives a direct serial path (used when a base isn't named yet or naming is
  unknown).
- `--base NAME` resolves via `radio.FindByName` (serial discovery).
- Exactly one of `--port` / `--base` is required.

### Command surface (one subcommand per driver function)

| Subcommand | Driver fn / builder | Args |
|---|---|---|
| `ping` | `Ping` | print `FW`, `Proto`, `MaxIEPayload`, `Name` |
| `set-channel` | `SetChannel` | `--num` |
| `set-rate` | `SetRate` | `--rate` |
| `set-bandwidth` | `SetBandwidth` | `--bw` |
| `set-txpower` | `SetTxPower` | `--qdbm` (0.25 dBm units) |
| `stop` | `Stop` | |
| `identify` | `SetIdentity` | `--name` (persists base name) |
| `keepalive` | `SetKeepalive` | `--ms` + a built IE payload (light/other) |
| `status` | `Status` | print channel/rate/qd/tx stats |
| `light` | `BuildLightUpdateV2` | `--id <bulb> --r --g --b --ww --cw` (uint8 each) |
| `precise` | `BuildPreciseLightUpdate` | same as `light` but float32 |
| `dfu` | `BuildEnterDFU` | `--id`, `--repeat` |
| `legacy-dfu` | `BuildLightUpdate` (tag 0x01) | `--id`, `--repeat` |
| `reboot` | `BuildReboot` | `--id`, `--repeat` |
| `config` | `BuildSetConfig` | `--id --key <u16> --value <hex>` |
| `send` | `Device.Send` | raw hex IE payload, `--repeat` (fallback) |

**Every BulbCommand uses a fresh wall-clock-seeded seq** (the broadcast's `seq` trick),
so the CLI's seq stays above prior runs even across backend stop/restart -- bulbs dedupe on
seq, so `--repeat` remains safe.

`config` key is `uint16` (`--key`); `value` is parsed from hex (`--value AA:BB` or `AABB`) --
no catalog needed; the operator supplies the key.

## 8. Resolved open questions

- Decisions-log item 5 + section 7 close §4.4 (DFU/SetConfig backend exposure): they go to
  `radioctl`, not HTTP.
- Remaining pending (non-blocking): the actual base-naming *conventions* and the *meaning*
  of specific `config` keys -- both are just runtime values the operator passes, so nothing
  blocks implementation. `keepalive`'s IE payload can be supplied manually as hex.

- `precise` is a driver-exercise tool only: the backend colour path emits `uint8` channels
  and cannot produce float32 colors, so `precise` exists solely to prove the float32
  builder on hardware. Keep unless considered dead weight.
- `--port` is the fast path (no 300ms open-reset settle per port); `--base NAME`
  discovery scans every glob match sleeping ~300ms each. On Linux `/dev/ttyACM*` that
  makes name discovery slow with many ports. Both are kept: `--port` for direct, `--base`
  for convenience.

## 9. PENDING DISCUSSION - radio channel / rate / bandwidth, and multiple radios

Not decided yet; the two options under debate are:

- **(a) Compile-time constants** - pin channel/rate/bandwidth/tx-power in Go source, or
- **(b) config file** - express them in a deployment config alongside radios.json.

The driver is already parameterized (`radio.Device.SetChannel/SetRate/SetBandwidth/
SetTxPower`, and each Station applies per-radio values), so nothing about the driver
forces compile-time: the question is purely where the *chosen values* live.

The system is already multi-radio capable: `Broadcaster` runs `[]*Station` and
`Station(name)` routes per identity, so "N radios" requires no structural change - it
only asks for per-base configuration values.

### Provisional recommendation leaning (b) config file, with enum-typed constants

- Channel/rate/bandwidth are hardware-provisioning properties of a physical install, not
  code invariants; reaching them via a per-base config avoids a recompile to re-channel a
  radio, which matters on a live rig.
- Multiple radios => each base naturally carries its own channel/rate/bandwidth/tx-power
  entry in the config (radios.json), which folds naturally into bags the current
  Station already reads.
- The *value sets* (wifi_phy_rate_t for `Rate`, HT20/HT40 for bandwidth) are still declared
  as typed constants/enum in the driver (compile-time), so config strings map onto a pinned
  set. Only the *chosen* value is runtime config.
- Keep clear in the config: rate set by operator is the on-air PHY ceiling; the runtime
  pacer adapts pps below it (already how `worker` behaves), so the config is an upper
  bound, not a fixed rate.

The open sub-question for the debate: whether a single global default + per-base overrides
is the shape, and how many radios we genuinely expect (1 vs many structs in radios.json).

### Fleet estimate (2026-08-26)

- ~2-3 radios, ~200 bulbs total, but **not for a while**. Confirms multi-radio is a real
  requirement, so per-base radio settings are needed (not a single compile-time constant);
  also confirms the broadcast's `[]*Station` model is the right shape.

### Config-file clarification (what gets loaded)

`--config` is the backend's *existing* flag for the logical light model
(`cmd/arclamp/main.go`): `-config lights.json`. There is **no radios file today**; nothing
in the backend knows about radios. The current boot-loaded files are:

| File | Flag | Content | Loaded when |
|---|---|---|---|
| `lights.json` | `-config` | light ids, channel layouts (logical model) | boot |
| `service_tokens.json` | `-tokens` | auth token hashes | boot + SIGHUP |
| `prelude.js` | `-prelude` | injected shader JS | boot + SIGHUP |

`radios.json` would be a NEW file, loaded once at boot next to `lights.json` (new `-radios`
flag, or a path derived from `-config`'s directory). Separate from `lights.json`; both
static, both boot-loaded, no hot reload (matching the existing `lights.json` contract).

### radios.json shape (provisional)

- one global default block for channel/rate/bandwidth/tx-power,
- per-base override, keyed by base-identity name,
- per-base bulb bindings: light -> on-air bulb id,
- per-base serial-port globs (Linux `/dev/ttyACM*`).

The open sub-questions (still under debate in section 9):
- whether to keep the global-default convenience vs. always-per-base,
- whether channel/rate/bw/tx live in the same radios.json as bindings (recommended: yes,
  both static and boot-loaded; folding keeps one file) or a separate file with a different
  reload cadence.


### RESOLVED - channel/rate/bandwidth + config shape

- **Load-once, config file** (not compile-time constants). 2-3 radios / ~200 bulbs makes
  per-base values mandatory; a single compile-time constant cannot serve radios on different
  channels. The driver is already parameterized and the broadcast runs N broadcasters,
  so nothing forces compile-time.
- **Infrastructure argument (decided):** radios are "infrastructure" - physically changing
  them requires getting on a ladder. The right bar for reload is "can you change it without
  touching the box", not "can it theoretically hot-swap". Since you cannot change a radio
  without physical access, radios load-once at boot like lights. A restart is the correct
  moment both for a physical change and a config change.
- Therefore `radios.json` is boot-load-once, no hot reload, consistent with `lights.json`.
  Both are static infra. No split RF/bindings files - they have the same lifecycle, so they
  live together in `radios.json` with the bindings. The light->bulb routing topology and
  the RF settings share a single boot-loaded config.
- RF settings = a per-base override over a global default in `radios.json`. Typed enums
  (wifi_phy_rate_t, HT20/HT40) stay compile-time in the driver; only the chosen value is
  config. Operator-set rate is the PHY ceiling; the pacer adapts below it at runtime.
- Bulb bindings always live per-base (a bulb belongs to exactly one base). Validation: with
  ~200 bulbs across 2-3 radios, per-base on-air bulb id allocation (uint8, 0-255) must be
  checked so two bases don't reuse the same on-air id against overlapping coverage.


## 10. TESTING / RUNNING WITHOUT A RADIO

Resolved by the driver's design + `--dry-run`; two modes:

1. **Pure simulation / CI (no radios):** run the backend with `--dry-run`. The radio sink
   is not registered at all - today's LogSink-only behavior, zero regression.
2. **Live rig, zero radios connected:** run normally (no `--dry-run`). The broadcast
   tolerates no connected bases gracefully: each Station worker does
   `if d == nil { continue }` (state stays in the table), `connManager` retries with
   backoff (200ms -> 3s) forever, and reconnects when a base appears. Desired colours are
   retained and resent on reconnect. So the backend stays up; only the final radio sink is
   inert. Unplugging a base mid-run hits the same reconnect path.

No new no-radio code path is needed - the driver's reconnect/retain design covers it.

**Health signalling (scoped):** `broadcast.Stats()` reports per-station
connected/port/tx-drain, so an operator can tell "simulating" from "radio gone". For v1:
log connect/disconnect (via existing sinks), and defer a `/v1` stats endpoint until the
fleet build-out. Nothing required to run headless.

### RADIO HEALTH (concrete, piggyback on existing endpoint)

No new endpoint. `GET /v1/scene/health` (currently returns `[]Health`, the per-shader-node
runtime status) gains a `radios` field: an array populated from `broadcast.Stats()`
(one entry per Station: name, connected, port, channel, rate, qdepth, tx/drain).

- Wiring: `api.Server` gets a reference to the broadcast (a `Stats()` provider func),
  and `getHealth` returns e.g.
  `{ "nodes": [ ...existing HealthReport... ], "radios": [ {base},{base} ] }`.
- Scope: a `radios` array alongside the per-node array. The existing per-node array keeps
  its shape (`HealthReport`), so the endpoint stays backward-compatible for shader nodes
  while exposing radio liveness. Connect/disconnect is additionally logged via the existing
  sinks for operators.
- Driver side unchanged: `broadcast.Stats()` already reports connected/port/tx-drain,
  so the endpoint is a thin projection, not new instrumentation. Deferred mock fields
  (e.g. per-base uptime) stay out; keep it to what Stats() already knows.

### --dry-run scope (clarified with radios)

Current behavior: "log states only; skip ws/transmitter sinks" (main.go:46). Skips the
websocket sink + transmitter sink; keeps LogSink, auth, HTTP API, audit, roomtone,
sandboxes, and the pipeline.

**With radios, dry-run must skip more than the radio sink - it must skip radio
IMPLEMENTATION entirely.** If main.go always constructs + starts the broadcast,
dry-run would still scan serial ports (300ms open-settle per port) and retry-connect in
the background - pure noise on a simulator. Correct rule: if `--dry-run`, do not build or
start the broadcast (no discovery, no port opens, no connection attempts); register
neither the radio sink nor the broadcast lifecycle. The LogSink carries the state
stream alone.

Implications to carry through:

- KEEP: LogSink (the point of dry-run), sandboxes, auth, roomtone, HTTP/health, audit.
- SKIP unconditionally in dry-run: ws sink, radio sink, broadcast/broadcaster
  construction and Start.
- `GET /v1/scene/health` returns `radios: []` (or omits it) when no orchestration is
  built. Add an explicit `"dry_run": true` to the health payload so clients can
  distinguish "simulating, radios not built" from "live rig, all bases disconnected"
  (which shows radio entries with connected:false). This requires no radio code at all --
  a dry-run run never instantiates the broadcast, so `radios: []` + dry_run:true is
  honest, not a lie.

---

## 11. IMPLEMENTATION STATUS (2026-08-26, Steps A-D + radioctl done)

The RFC's earlier sections (§1 mismatches, §2, §3 plan) document the design and the original
driver state. Below is what is now DONE versus pending.

### DONE

- **Packages moved into the backend module**: `radio/` -> `backend/internal/radio`,
  `broadcast/` -> `backend/internal/broadcast`. Git tracked both as renames (history intact).
- **Import path fixed**: the two `stelle/internal/radio` imports become
  `arclamp/internal/radio` (module `arclamp`). No `stelle` references remain.
- **Dependency added**: `go.bug.st/serial v1.8.0` (plus indirect `golang.org/x/sys v0.43.0`).
- **Go version bumped**: `serial v1.8.0` requires go >= 1.25.0, so `backend/go.mod` went
  `go 1.24.4` -> `go 1.25.0` (toolchain go1.25.0 auto-downloaded). Project-wide toolchain
  bump; pinning an older `serial` (v1.7.x) would stay on 1.24.4 if preferred.
- **Published names settled**: package `broadcast`; type `Broadcaster` (aggregate, was the
  original `Orchestrator`), type `Station` (one radio, was the original `Broadcaster`).
- **Verification**: `go build ./...`, `go vet ./...`, `go test ./...` all pass. `internal/radio`
  proto tests run byte-exact; `internal/broadcast` has no tests yet.
- **Build environment note**: /tmp is a ~2.9G tmpfs ~98% full; the v8go cgo compile needed
  GOTMPDIR/TMPDIR pointed at $HOME (78G free) to build. Not committed.

### DONE (Steps B, C, D + radioctl + health)

- **radios.json config + parsing (Step B)**: new `internal/radios` package loads a
  boot-time `radios.json` (global RF default + per-base overrides, discovery globs,
  light->bulb bindings) and builds `[]*broadcast.Station`. New `-radios` flag in
  `cmd/arclamp`. Example at `backend/deploy/radios.json`. Linux `/dev/ttyACM*` glob default.
- **RadioSink + lifecycle (Step C)**: `sink.RadioSink` consumes `*state.State`, maps
  RGBCW channels (red/green/blue->R/G/B, cold->CW, warm->WW), drops non-RGBCW lights
  (PAR30 `brightness`) and ids > 255, and calls `orch.SetLights`. Replaces the byte-blob
  `Transmitter` seam on the colour path. `main.go` builds/Starts the broadcast in live
  mode only; `--dry-run` registers neither the ws sink nor any radio implementation
  (LogSink + LogTransmitter only). `orch.Stop()` on shutdown.
- **radioctl CLI (section 7)**: `cmd/radioctl`, all driver fns (ping/status/config/send/
  light/precise/dfu/reboot/legacy-dfu/config/keepalive/set-*). `--port` direct path or
  `--base` discovery; BulbCommands use a wall-clock-seeded fresh seq.
- **Radio health (section 10)**: `GET /v1/scene/health` now returns `{nodes, radios,
  dry_run}`. `radios` is a projection of `broadcast.Stats()` per station; `dry_run:true`
  with `radios:[]` in simulation. Backward-compatible: the per-node `nodes` array keeps
  its `Health` shape.
- **Tests**: `internal/radios` config parse/resolve tests, `sink.RadioSink` mapping
  (RGBCW, brightness-skip, id-range-skip, cold->CW), `internal/broadcast` unit tests
  (SetLights/snapshot, station lookup, command routing, rebind, seq). API health payload
  tests (live + dry-run shapes).

### NOT DONE (unchanged, deferred)

- Nothing structural remains (see §9's fleet/radio-count planning).
