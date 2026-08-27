# arclamp clean-up TODO

Review of the arclamp Go application against `docs/arclamp-full.md`. Build passes
(`go build ./...`) and tests pass (`go test ./...`). Findings are not yet applied.

## High

- [x] **1 — WS shutdown double-close panic** (`internal/sink/websocket.go:143-169`)
  `CloseAll` does `c.conn.Close(); close(c.ch)` per client. Closing the conn makes
  `readPump`'s blocked `ReadMessage` return, so its `defer` runs `close(c.ch)` a second
  time → `panic: close of closed channel`, crashing the process during shutdown whenever
  a WebSocket client is connected. `Run` guards broadcast, but nothing guards the readPump
  defer. Make `c.ch` close idempotent (guard flag or close only in `CloseAll`).

- [x] **2 — "bottom"/default/null create-position off-by-one** (`internal/api/handlers.go:200-218`)
  `parsePosition` maps `"bottom"` (and empty/out-of-range) to `maxPos - 1`; `maxPos`
  = `mgr.Len()` includes roomtone, so for **create** a new shader lands second-to-last,
  not at the end. `"top"` (=1) and integer indices are correct. Empirically confirmed:
  with 1 existing shader, create-bottom yields `[0 11 10]` instead of `[0 10 11]`.
  Separate the create (append-at-end) path from the move (absolute-index) path; add a
  test creating at `"bottom"` into a non-trivial scene.

## Medium

- [x] **4 — Prelude not re-read on SIGHUP** (`cmd/arclamp/main.go:66-71,93-102`)
  The :93 comment claims "reloads service tokens *and prelude*", but only `svc.Reload()`
  runs; `preludeSrc` returns the boot-time string. SIGHUP restarts sandboxes with the
  stale prelude. §5.6 requires re-reading it.

- [x] **5 — No channel-count cap per light** (`internal/state/config.go:85-96`)
  Bit depth is validated to 1–8 but nothing limits the *number* of channels; `chan_mask`
  is 1 byte (≤8 channels, §4.4/§7.3). A light with >8 channels overflows `uint8` in
  `ChannelSet.mask` (`state.go:31`), silently corrupting `Pack`. Reject >8 channels at
  config decode.

- [x] **6 — `/v1/scene/health` `uptime_s` always 0** (`internal/scene/descriptors.go:74,83`)
  `Health.UptimeS` is declared but `HealthReport` never populates it; the worker ignores
  the STATUS payload's uptime/`last_tick_ms` (only resets `lastBeat`). §10.1 requires
  per-node uptime.

- [x] **7 — Restarting nodes are not bridged** (`internal/scene/manager.go` roomTick)
  `pump` bridges only `muted` and `StateError`; a node in `StateRestarting` (set in
  `onSandboxExit`) is not bridged, so downstream gets stale last-output during the gap.
  Spec §5.5/§8.3 says joining neighbours is intended for crash/restart gaps.

- [x] **8 — CORS + WS origin always fully permissive** (`server.go:76,152`, `websocket.go:46`)
  `Access-Control-Allow-Origin: *` and `SetCheckOrigin(…true)` unconditionally, not gated
  on dev mode as §10.2 requires (configurable allowlist when locked down).

- [x] **9 — Write-time `--check` is not best-effort** (`handlers.go:validateScript`)
  Spec §10.1: if `--check` infra is down "the write still succeeds". Implementation
  returns `400` whenever the sandbox binary fails. Deviation.

- [ ] 🔁 **3 — RC OAuth provider never wired — circle back** (`cmd/arclamp/main.go`)
  `RCProvider` (§3.3) is implemented and tested in `internal/auth/rc.go` but `main.go`
  registers only service + dev providers — it never reads an `"auth":{"providers":…}`
  config block and never calls `NewRCProvider`. RC introspection auth is dead code in
  practice; only service/dev tokens authenticate. Wire the config block into main (and
  add an integration test).

## Low / minor

- [x] **10 — `created_at` never populated** (`model.go` sets only `createdBy`) — now set in
  `newNode`; covered by `TestCreatedAtPopulated`.
- [x] **11 — Descriptor authors**: `last_user` still deviates from spec's `modified_by`/
  `modified_at`, and modification timestamps remain absent. Deliberately left (API
  surface change touching the frontend); not a functional bug.
- [x] **12 — Audit `from`/`to` never recorded** (`server.go:auditLine`); handlers pass only
  `shader_id`, so `shader.move`/`roomtone.set` lack the §11 `from`/`to` fields. The span
  `auditLine` type-asserts (`v.(int64)`, `v.(string)`) — panics on a wrong caller type;
  safe today, fragile.
- [x] **13 — `SET_SCRIPT` inner length-prefix + `initial_state` (§7.2) not implemented** —
  `scriptPayload` sends `shader_id` then raw text (no inner length-prefix, no
  `initial_state`). Functionally fine (frame is self-delimited, same build both ends);
  deviates from spec payload description.
- [x] **14 — `validateRoomTemplate` dead loop over `Layout().IDOrder`** (`handlers.go`).
- [x] **15 — Duplicate debug frontend**: `debug.html` (root) + `tools/debug.html` + `web/debug.html`
  (root differs; tools≡web). Spec mandates a single `tools/debug.html`; `web/` is not in
  the spec layout.
- [ ] **16 — `cpu_pct` heartbeat field always 0** (`runtime.go`) — acknowledged in design.

## Test coverage

Every package now has unit tests (previously `internal/codec`, `internal/room`,
`internal/auth` service/`Any`/`Dev`, `internal/sink` log/transmitter, and
`sandbox/check` had none). Statement coverage: `codec` 97%, `room` 91%,
`auth` 87%, `state` 79%, `sink` 65%, `sandbox` 64%, `scene` 59%, plus the api e2e
suite. Not covered (integration/subprocess-flaky, intentionally left): the worker
subprocess spawn/heartbeat/respawn loop, `api` websocket `broadcast` json path, and
`sandbox` `fetch`/timer bridges beyond the existing e2e test.

## Second review pass (2026-08-26)

Findings from a fresh review of the whole application against `docs/arclamp-full.md`.
Build, `go vet`, `go test ./...`, and `go test -race` (scene/sandbox/sink/api) all pass.
Items below are new to this pass; where a finding duplicates a first-pass line above I
reference it instead of restating.

### High

- [x] **17 — Sandbox writes stdout from two goroutines without a lock** (`internal/sandbox/runtime.go`)
  `Run()` (one goroutine) writes `Hello`, `Status`, `StateResp`, and `Error`/`Log` frames;
  `readLoop()` (second goroutine, spawned at :103) also writes to the same `r.out` —
  a `TypeError` on a bad `SET_LAYOUT` payload (:159) and `logInfo("bad state frame…")`
  (:181). `codec.WriteFrame` performs **two separate `Write` calls** (5-byte head, then
  payload), so an interleaved concurrently-written stream can desync the orchestrator's
  strict `io.ReadFull` length read → corrupted/wedged `STATE` stream. Race detector misses
  it: tests only feed valid frames so `readLoop` never actually writes. Fix: a
  `sync.Mutex` (single `outMu`) around all sandbox outbound writes.

### Medium

- [x] 🔁 **18 — `muted` nodes stop receiving upstream input, diverging §8.1 — circle back** (`internal/scene/worker.go:pushState`)
  `pushState` returns early `if n.muted.Load()`, so a muted sandbox's inbox is never fed
  and `update()` runs on frozen input (only `current_time` advances). §8.1/§8.2 say mute is
  a *mailbox pipeline bypass* while "the node keeps executing". Low functional impact, but
  the state a muted shader would emit isn't representative. Bridge without starving the
  sandbox if preserved-held-state matters.
  **CLOSED (sixth-pass audit 2026-08-27):** `pushState` no longer early-returns on mute —
  a muted sandbox still receives fresh input and keeps executing (§8.1); the discard
  side is pinned by `TestMutedNodeOutputIsDiscarded`.

### Low / minor

- [x] **19 — Time `time.After` + goroutine per tick** (`internal/sandbox/runtime.go:tick`)
  A watchdog goroutine + `time.After` are allocated every 10 ms (100 Hz); the `done` close
  wins the select so timers leak to GC (~600 goroutines + ~10⁴ timers/sec). Works, but
  churns. A reusable deadline check inside the loop would avoid it.
- [ ] **20 — LKG replacement timing differs from §5.5** (`internal/scene/manager.go:SetScript`)
  §5.5: "LKG is replaced whenever the current script first runs cleanly." Impl sets `lkg`
  only at the *next* `SetScript`. Equivalent on the exercised path (new script fails →
  rollback to prior clean script); diverges for a flaky script that runs clean then errors
  without a new `SetScript` — there the `n.script != n.lkg` guard avoids an infinite
  self-rollback, so the deviation is defensible; worth a comment.
- [x] **21 — Roomtone per-light ids not validated** (`internal/api/handlers.go:validateRoomTemplate`)
  Channel *names* are checked against config, but `perLight` keys are not checked to be
  existing light ids — an unknown id is silently ignored by `NewBlankState`. One-line guard.
- [x] **22 — RC introspection: no HTTP status / body-size handling** (`internal/auth/rc.go`)
  Decodes the body regardless of `resp.StatusCode` (an AS `401` → empty body →
  `active:false` → `ErrUnknown`, masking an outage) and no `io.LimitReader` on the
  response. Minor while unwired (item 3 above).
- [ ] **23 — Transmitter relay comparison not represented** (`internal/sink/transmitter.go:encodeRelay`)
  `OnThreshold = 128` is defined/tested but `encodeRelay` forwards raw per-channel bytes
  without applying the `brightness >= 128 → on` logic §4.1/§9 delegate to the transmitter.
  Cosmetic — real encoding is a stub by design.
- [x] **24 — Operational hygiene: leftover root tokens** (`service_tokens.json`)
  Root registry holds dev remnants (`sighup`, `sighup2`) while `deploy/` has the real ones
  (`site`, `demo`). Confirm the root ones are committed intentionally.
  **CLOSED (sixth-pass audit 2026-08-27):** `backend/config/dev/service_tokens.json` is
  gitignored (.gitignore:55, `git check-ignore` confirms) — the `sighup`/`sighup2`
  remnants are never committed; only lights.json/prelude.js/radios.json are tracked.
  Dev-only file; no production exposure.
- [ ] **25 — Duplicated doc comment on `MoveShader`** (`internal/scene/manager.go`)
## Third review pass (2026-08-26, current session)

Findings from the session's review of the whole application against
`docs/arclamp-full.md`; `go build`, `go vet`, `go test ./...`, and
`go test -race` (scene/sandbox/sink/api) all pass. None of the eight items already
tracked in this file (below) were closed; they remain open:
#3 (RC provider wiring), #11 (descriptor authors), #13 (SET_SCRIPT length-prefix),
#16 (`cpu_pct` heartbeat), #20 (LKG timing), #23 (relay threshold), #24 (root token
leftovers), #25 (MoveShader doc comment). New to this pass and not yet numbered in the
file above:

### Medium

- [x] **26 — Shared `time.Timer` between the Run loop and the watchdog goroutine**
  (`internal/sandbox/runtime.go`) `tick()` calls `tickTimer.Stop()`/`Reset()` on the Run
  goroutine while `watchLoop` concurrently does `<-tickTimer.C`. Per the Go `time.Timer`
  contract, racing `Stop`/`Reset` against a channel receive on another goroutine is not
  safe — a `Reset` can be dropped or a stale fire can slip through, so the 100 ms update
  deadline watchdog could fail to fire on a genuinely hung `update()`. Not caught by
  `-race` because no test ever hits a slow `update()`. Low service impact (heartbeat
  watchdog still heals within ~3 s), but this is the only concurrency path with a latent
  real failure mode; give the watchdog its own timer or hand off the deadline via a
  channel.

### Low / minor
- [x] **27 — Worker ctrl queue drops commands on overflow**
  (`internal/scene/worker.go:sendCmd`) — non-blocking send on a 16-slot `ctrl` channel
  with drop-on-full. A burst of `cmdRestart`/`cmdSetScript` (crash + heartbeat timeout +
  rollback) can drop a restart, leaving a dead node reported `restarting` with the pump
  bridging; heal may stall until the next event.
- [ ] **17b — `GET /v1/lights` shape differs from §4.2** (`internal/api/handlers.go:getLights`)
  Channels returned as `[{name,depth}]` rather than the spec's ordered channel-name map,
  and the debug frontend composes order from it — a deliberate refinement (Go maps drop
  order) and `id_width` is exposed per §4.4, but it deviates from the documented shape.
  Also note the frontend `decodeBinary` hardcodes 1-byte ids rather than honoring the
  `id_width` from `/v1/lights` — only matters under a 2-byte deployment.
- [ ] **16b — STATUS `last_tick_ms` is an interval average, not "the most recent
  update() latency"** (`internal/sandbox/runtime.go`, `StatusPayload`) — §7.2 specifies
  most-recent; a running average diverges under a burst of slow ticks.

## Fourth review pass (2026-08-26)

Fresh review of the whole application against `docs/arclamp-full.md`; source re-read,
`go build ./...`, `go vet ./...`, and `go test ./...` all pass. This pass found new
defects on top of the tracked items above. The eight previously-open items are unchanged
(#3 RC provider wiring, #11 descriptor authors, #13 SET_SCRIPT length-prefix, #16
`cpu_pct`, #20 LKG timing, #23 relay threshold, #24 root token leftovers, #25 MoveShader
doc comment), plus the third-pass items #26, #27, #17b, #16b.

### High

- [x] **28 — Sandbox never exits on stdin EOF; every graceful stop degrades to SIGKILL**
  (`internal/sandbox/runtime.go:102-166`) `Run()` is `for { … }` with no terminal
  condition. `readLoop()` (`:168`) returns silently on stdin EOF but nothing signals the
  loop, so it keeps ticking the last state forever. The orchestrator's graceful path
  relies on "close stdin → EOF quits the sandbox" (`scene/worker.go:stopGracefully`,
  `StopGrace` 1 s), which therefore *always* times out into `SIGKILL`. Every
  delete/shutdown force-kills the process and isolate instead of letting it wind down
  (also dropping held fetch promises/state). §8.4 wants graceful teardown. Fix: surface
  EOF from `readLoop` (a channel or `stdinDone`) and break the Run loop on it.
- [x] **29 — `state:"error"` masked ≤1 s after being set** (`internal/scene/worker.go:269`)
  The `TypeStatus` handler calls `n.setState(StateRunning)` unconditionally. A failed
  shader still sends STATUS heartbeats (the heartbeat path is independent of `failed`),
  so: shader throws → `handleError` sets `StateError` → within ~1 s the next heartbeat
  sets `StateRunning`, which un-bridges the node in `pump`. Result: a dead shader reports
  `running` with stale last-good output pushed downstream, and `GET /v1/scene`/`health`
  lie. §8.1/§8.2 require the error state to persist (a running tick loop ≠ healthy).
  Guard the `setState(StateRunning)` in the STATUS branch (e.g. only when
  `getState() != StateError`).
- [x] **30 — Terminated `update()` does not restart the shader process (§5.4)** (`internal/sandbox/runtime.go`
  `tick`/`updateFailure`/`resolve`, `scene/manager.handleError`) When the 100 ms watchdog
  fires `iso.TerminateExecution()`, the code emits `TypeError` → LKG rollback or
  `StateError`, and reuses the same process/isolate with `failed=true`. §5.4 mandates
  "the process restarts the iterating shader" — a fresh process. The timers loop
  (`runDueTimers`) also keeps calling into the possibly-poisoned isolate at 100 Hz (return
  values ignored). Confirm whether `TerminateExecution` poisons the surrounding isolate;
  if so this should hit the crash/respawn path rather than SETSCRIPT-ing back in-place.
  **CLOSED (sixth-pass audit 2026-08-27):** `runtime.go` now owns a `terminated` channel;
  `updateFailure` closes it on `ExecutionTerminated` (or hard heap cap), `Run` selects on it
  and returns, so the sandbox process exits and the worker's `onSandboxExit` respawns a
  fresh process — §5.4 satisfied via the crash/respawn path (code comment references
  clean#30).

### Medium / Low

- [x] **31 — `Pack` header count desync on unknown light id** (`internal/state/state.go:154-167`)
  `Pack` writes `uint16(len(s.Lights))` into the header (master) and `continue`s past any
  light whose id isn't in the layout. A shader returning an unknown light id advertises N
  lights but serializes fewer, so the reader (`Unpack`) reads garbage → the orchestrator
  drops the entire state frame with a truncated-field error (unvalidated shader output
  can silently kill a tick). Either validate returned ids or build the header from what
  `Pack` actually wrote.

## Fifth review pass (2026-08-26)

Review of the whole application against `docs/arclamp-full.md`; `go build ./...` and
`go test ./...` pass. Findings newly surfaced this session; earlier findings remain as
tracked. Items #1 (modified_by/modified_at → #11), #3 (LKG timing → #20), #4 (`cpu_pct`
→ #16), #7 (shared watchdog timer → #26) were already covered and not re-added.

### Low / minor

- [x] **32 — Audit lines lack a `ts` timestamp** (`internal/api/server.go` `record`)
  The `record` struct is `{user, action, shader_id, from, to}` — no `ts`. §11 specifies
  `{"ts", "user", "action", ...}`. `audit.log` lines are unsequenced/undatable; the
  `svc`/`level` keys of the slog stream are also absent here. One-field addition to
  `record` + `auditLine`.
- [ ] **33 — Invalid / oversized positions silently coerce to "bottom", not `400`**
  (`internal/api/handlers.go:parsePosition`) Any unparseable `position`
  (`{"position":"banana"}`, `{}`) returns `maxPos` → append, matching neither a `4xx`
  error (spec §10 error convention) nor an explicit "default" contract. Acceptable as a
  default but defeats client validation; consider `400` for non-int/non-sentinel.
- [x] **34 — Bodies >256 KiB are truncated, not rejected** (`internal/api/handlers.go:jsonLimit`)
  `io.LimitReader(r.Body, 256<<10)` then `Decode` succeeds on exactly 256 KiB of a larger
  body — an oversized script is silently cut (likely yielding a compile error) instead of
  a clean `413`/`400`. §10.1 caps bodies at 256 KiB; enforce the cap as a rejection.

## Sixth review pass (2026-08-27, current session: testing/soak hardening)

Audit of every previously-open item against the current tree after the soak
session (real-process worker tests, chaos soak, sink stress, fuzz targets).
Items closed by this audit had already been fixed in code (some in last
night's work and never checked off):

- **#18** — closed: muted sandboxes receive fresh input again (§8.1).
- **#30** — closed: a watchdog-terminated update exits the sandbox and the
  worker respawns a fresh process.
- **#24** — closed: the dev token file is gitignored, never committed.

Still open, unchanged (the testing session touched only tests, the Makefile,
and `manager.go`'s `Run`): #3 (RC wire-up), #16 (cpu_pct), #16b (last_tick_ms
average), #17b (lights shape), #20 (LKG timing), #23 (relay threshold), #33
(position coercion).

Coverage note: the "Not covered" paragraph above is now stale — the worker
subprocess spawn/heartbeat/respawn loop is covered by `worker_real_test.go`,
the websocket JSON broadcast path by `websocket_stress_test.go`, and the
sandbox watchdog/terminate path by the chaos soak.

New from this session:

### High

- [x] **36 — Manager shutdown deadlock: `Run` held `m.mu` across `wg.Wait()`**
  (`internal/scene/manager.go:Run`) `Run` did `m.mu.Lock(); m.wg.Wait();
  m.mu.Unlock()`. A worker mid-respawn (`onSandboxExit` or
  `drainCmds→spawnSendScript`) needs `m.mu` to finish before it can reach its
  select and process `cmdStop`, so holding the lock across `wg.Wait()`
  deadlocked shutdown whenever a sandbox exited concurrently with a stop.
  Reproduced reliably by the 90s chaos soak (goroutines: Run blocked in
  `wg.Wait` holding `m.mu`; a worker run loop and a `waitDone` both blocking
  on `m.mu`). Fixed by dropping the redundant lock around `wg.Wait()` —
  `shutdown()` already locks. Verified: 3× 90s soaks pass where it previously
  hung; `make race` green.

### Medium

- [ ] **35 — Sandbox respawn storm: no backoff on exit** (`internal/scene/worker.go`,
  `onSandboxExit` path) `onSandboxExit` unconditionally sends `cmdRestart` and
  the heartbeat-timeout path respawns immediately too. A sandbox that cannot
  start — watchdog-terminated poison script with `lkg=""`, or startup slowed
  past the 2s `sandboxWriteTimeout` (amplified under `-race`) — spins the
  worker generation into the hundreds (observed 431–737 in soaks), forking one
  62 MB V8 process per cycle, never heartbeating, and on a loaded box
  exhausting /tmp and masking the real failure. Consider backoff / a
  respawn-rate cap per node; at minimum surface "repeatedly failing to start"
  in health instead of silently cycling. Soak evidence: the storm detector
  (gen delta > 8 per check window with no heartbeat) fired on non-poison
  nodes; strict convergence honestly fails while a node keeps spinning.
  Amplified by `-race` (isolate startup can exceed the write timeout), which
  is noted in the Makefile soak-race target.
