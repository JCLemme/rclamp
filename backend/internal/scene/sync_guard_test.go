package scene

import (
	"context"
	"testing"
	"time"

	"arclamp/internal/measure"
)

// sync_guard_test.go locks in the two isolation properties the master-beat
// sync implementation MUST preserve, as behavioral regression guards. They
// were authored against the free-running-clock design as its yardstick, and
// now validate the landed master-beat rendering (commit: scene: master-beat
// synchronized rendering):
//
//  1. TestSyncSlowShaderDoesNotBlockDownstream — a slow shader must degrade
//     only its own stage's rate; downstream stages keep ~100Hz cadence and
//     never stall behind it.
//  2. TestSyncStalledUpstreamDoesNotPauseDownstream — a leading shader that
//     stops refreshing must not pause downstream: later stages keep their own
//     ~100Hz render cadence.
//
// Both run the real Manager + real sandbox processes (via worker_real_test.go's
// TestMain build). Assertions use the measure probe with wide margins so they
// are liveness/behavior guards, not flaky timing thresholds.
//
// In a naive input-edge-synchronized design — a node renders only when a NEW
// upstream frame arrives — both tests FAIL: downstream stalls to the slow/
// static branch's rate. That is exactly the failure master-beat sync avoids.

// slowBurnShader blocks update() for ~40ms (well under the 100ms sandbox
// watchdog deadline) each tick, simulating a genuinely slow shader. Its own
// cadence collapses; downstream must not follow it down.
const slowBurnShader = `
function update(prev, current_time, initial_time) {
  const t0 = Date.now();
  while (Date.now() - t0 < 40) {}
  return { lights: [{ id: 1, channels: { red: 7 } }] };
}
`

// stalledUpstreamShader returns a constant every tick: a "dead" upstream branch.
const stalledUpstreamShader = `
function update(prev, current_time, initial_time) {
  return { lights: [{ id: 1, channels: { red: 99 } }] };
}
`

// probeNode finds a node's measurement snapshot by shader id.
func probeNode(t *testing.T, p *measure.Probe, id int64) measure.NodeStats {
	t.Helper()
	for _, n := range p.Nodes() {
		if n.ID == id {
			return n
		}
	}
	t.Fatalf("no probe stats recorded for node %d", id)
	return measure.NodeStats{}
}

// chainRun boots a real manager, adds the scripts in order (after Run so
// workers inherit the cancellable context), attaches a sink probe, and waits
// for steady state. Returns manager, shader ids, sink, and cancel.
func chainRun(t *testing.T, scripts []string, probe *measure.Probe, sink *measure.SinkProbe) (*Manager, []int64, *measure.SinkProbe, context.CancelFunc) {
	t.Helper()
	m := realManager(t)
	m.probe = probe
	cancel := runManager(t, m)
	time.Sleep(50 * time.Millisecond) // let Run initialize m.ctx before AddShader

	var ids []int64
	for _, s := range scripts {
		id, err := m.AddShader("js", s, 1, "sync", Initial{})
		if err != nil {
			cancel()
			t.Fatalf("AddShader: %v", err)
		}
		ids = append(ids, id)
	}
	m.RegisterSink(sink)

	settled := func() bool {
		for _, id := range ids {
			if ok, _ := outBoxRead(m, id); !ok {
				return false
			}
		}
		return true
	}
	poll(t, 10*time.Second, "sync chain never reached steady state", settled)
	return m, ids, sink, cancel
}

// TestSyncSlowShaderDoesNotBlockDownstream: a slow mid-chain shader degrades
// only its own stage; downstream keeps rendering at ~100Hz (10ms) and the sink
// keeps receiving. It must not serialize downstream behind the slow tick.
func TestSyncSlowShaderDoesNotBlockDownstream(t *testing.T) {
	probe := measure.NewProbe()
	// fast -> slow -> downstream; plus a sink.
	m, ids, sink, cancel := chainRun(t,
		[]string{passthroughShader, slowBurnShader, passthroughShader},
		probe, measure.NewSinkProbe("sync-slow-sink", pumpInterval))

	time.Sleep(2 * time.Second) // measurement window
	cancel()

	slow := probeNode(t, probe, ids[1])
	down := probeNode(t, probe, ids[2])

	// The slow shader is genuinely slow by its OUTPUT cadence (its ~40ms burn
	// collapses its ~100Hz to ~25Hz). The probe Update metric does not isolate
	// a slow leader's compute because push coalescing overwrites the push
	// timestamp (that is itself part of the observed behavior); cadence is the
	// clean signal here.
	sc := slow.Cadence.Summary()
	t.Logf("slow node state=%s cadence n=%d p50=%v p99=%v", nodeState(m, ids[1]), sc.Count, sc.P50, sc.P99)
	if sc.Count == 0 || sc.P50 < 20*time.Millisecond {
		t.Errorf("slow shader cadence p50 = %v over %d samples; shader not actually slow", sc.P50, sc.Count)
	}

	// Downstream must NOT stall: output cadence stays near ~100Hz (~10ms, the
	// master rate) despite a ~40ms upstream stage. If a sync design serialized on input arrival, this
	// would track the slow shader's ~40ms cadence instead.
	if c := down.Cadence.Summary(); c.Count < 20 || c.P50 > 25*time.Millisecond {
		t.Errorf("downstream cadence p50 = %v over %d samples; downstream stalled behind slow shader", c.P50, c.Count)
	}

	// Sink keeps receiving on a regular cadence.
	if r := sink.Result(); r.Cadence.Count() < 20 {
		t.Errorf("sink received only %d deliveries; pipeline stalled after slow shader", r.Cadence.Count())
	}
}

// TestSyncStalledUpstreamDoesNotPauseDownstream: a leading shader whose output
// is static must not pause downstream — later stages still render on their own
// cadence and keep advancing.
func TestSyncStalledUpstreamDoesNotPauseDownstream(t *testing.T) {
	probe := measure.NewProbe()
	m, ids, _, cancel := chainRun(t,
		[]string{stalledUpstreamShader, passthroughShader, passthroughShader},
		probe, measure.NewSinkProbe("sync-stalled-sink", pumpInterval))

	time.Sleep(2 * time.Second)
	cancel()

	// Downstream nodes must keep rendering even though the first upstream
	// branch is static.
	for _, id := range ids[1:] {
		n := probeNode(t, probe, id)
		if c := n.Cadence.Summary(); c.Count < 20 {
			t.Errorf("node %d stopped rendering behind a static upstream (only %d renders)", id, c.Count)
		}
	}
	// Whole chain still alive (no deadlock).
	for _, id := range ids {
		if st := nodeState(m, id); st != StateRunning {
			t.Errorf("node %d in state %s; pipeline deadlock?", id, st)
		}
	}
}