# Plan: Master-Beat Synchronized Sandbox Rendering

Status: Prototype behind a config flag. Default (flag off) = today's
free-running-clock behavior. No production change / no deploy until the flag
run is reviewed and enabled by explicit request.

## Problem: why gradients look stepped

Per stage there are two + independent 10ms clocks (pump, worker push loop,
sandbox render loop). Nothing aligns their phases, so:

- Each stage's output waits a random 0..10ms for the next stage to wake
  (end-to-end latency ~45ms mean, ~61ms p99; per-hop mean roundtrip ~4.5ms =
  half a beat of arbitrary phase wait).
- Occasionally a stage's tick slips (GC/scheduler), drops the in-flight frame
  (latest-value), and the light sees a 20ms gap. Four stages compound to ~13%
  of deliveries 20ms+ late, ~66-72 lost beats/5s (measured by the jitter
  harness, 4-shader chain, 5s window).

Gradient levels are discrete 10ms ticks (4000ms/255 levels ≈ 15.6ms/level),
so each level can only hold 10 or 20ms; the phase slips decide which, which
the eye reads as jitter/stepping.

Measured ground truth (harness): `update()` inside V8 is <1ms (STATUS
last_tick_ms = 0 every heartbeat second); Go-side roundtrip p50 ~4.5-5ms.
Throughput is NOT the bottleneck — clock alignment is.

## Goal: master-beat sync, without freezing downstream or sibling rooms

The manager pump (the 10ms master) broadcasts a beat to EVERY sandbox every
tick, in parallel. Each sandbox renders on that beat against its latest
latched input + its own timers — regardless of whether input changed.

- Not input-edge triggered: a stopped upstream does NOT pause downstream.
- Not serialized into one wave: processes stay concurrent.
- Slow shader: its own output cadence drops (its lights only); siblings keep
  100Hz on the master beat, untouched channels thread through via
  `state.Merge`.
- Stalled upstream: a node still gets the beat, still renders, keeps its last
  value; a stationary final state does not spam the lights (pump already
  dedups sink emissions to seq changes).

## Design / code change

- Manager pump: keep as the single clock (no worker push-loop ticker).
- Worker (`internal/scene/worker.go`): the node's independent 10ms push fetch
  becomes "push latest on master-beat"; keep a slow keep-alive. Same mailbox
  latest-value decoupling; no buffering.
- Sandbox (`internal/sandbox/runtime.go`): pivotal. Render on the master beat
  (a master-origin STATE frame / beat signal) instead of re-running
  update() on its own free-running `TickInterval`. Keep a separate loop for
  timers + heartbeats. When beat arrives, latch latest input, run update(),
  emit STATE_RESP immediately.
- Manager pump: unchanged as the sole clock; master beat delivered via the
  existing STATE fanout mechanism.
- Config flag (e.g. `sync_sandbox` / beat mode), default OFF. Existing
  behavior restored with flag off.

## Verification

- Jitter harness A/B (the instrumented chain already in place):
  current vs master-beat, same 4-shader chain, same window:
  - per-node update round-trip
  - per-node cadence (target 10.00ms, no 20ms p99 spikes)
  - per-node staleness (target: e2e latency ≈ sum of compute, ~5-10ms,
    p99 collapse from 61ms)
  - delivered cadence / dropped beats (target: ~0 drops)
- Correctness tests below (see audit) — extend, don't replace.

## Non-goals / guards

- No deploy, no prod change, default flag off.
- Slow shaders never freeze siblings or downstream: only their own lights'
  rate degrades. Master-beat + latest-value + state.Merge keep this.

## Resolved decisions (committed as bac07ed / 378e9a8)

- Beat wire: the existing STATE frame carries the beat — the pump sends one
  STATE per tick via a cmdBeat to every worker, and the sandbox renders
  edge-triggered on STATE arrival, idling between beats.
- Timers: serviced by the sandbox's own 1ms idle poll between beats (not on
  master beats), so a sub-10ms setInterval is preserved.

Note: under master-beat the pump's final-mailbox seq advances once per beat
even for a static scene (the sink fanout keys on seq change), so the earlier
claim that "the pump already dedups sink emissions to seq changes" no longer
holds -- a decision on whether the light driver should be kept at a constant
100Hz / receive one emite per beat is outstanding.