package scene

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"os"
	"strings"
	"testing"
	"time"

	"arclamp/internal/measure"
	"arclamp/internal/state"
)

// jitter_test.go is the instrumented jitter harness: it boots one real Manager
// with real sandbox processes, strings a chain of shaders together (roomtone ->
// sine gradient -> repaint -> passthrough -> passthrough) over 128 sample
// lights, and reports, from the gated probe spine + a sink probe, why a
// "smooth" gradient comes out stepped:
//
//   - per-node shader update round-trips (push -> STATE_RESP; what actually
//     gates each stage),
//   - per-node output cadence and end-to-end staleness,
//   - input frames coalesced/skipped upstream of each shader,
//   - sink-end delivery cadence (the frame rate the lights really get), its
//     jitter (stddev), end-to-end latency, and dropped frames,
//   - the pump's own observed beat (roomtone mailbox advance) as ground truth.
//
// Everything is a report; the only assertions are liveness (the chain produces
// output and advances) so the test is a faithful measurement, not a flaky
// threshold. Run longer with ARCLAMP_JITTER=<dur> (default 3s; "0" skips).

// jitterConfig drives 128 br30 sample lights (ids 1..128). Building it in code
// keeps the harness self-contained instead of importing the 2-light unit
// sceneTestConfig.
func jitterConfig() []byte {
	var b strings.Builder
	b.WriteString(`{"id_width":1,"light_types":[{"name":"br30","channels":["red","green","blue","cold","warm"]}],"lights":[`)
	for i := 1; i <= 128; i++ {
		if i > 1 {
			b.WriteByte(',')
		}
		fmt.Fprintf(&b, `{"id":%d,"type":"br30"}`, i)
	}
	b.WriteString(`]}`)
	return []byte(b.String())
}

// sineGradShader renders a 128-light gradient that is a smooth sinusoid in
// both time (~0.25 Hz) and space (a phase walk across the light array), so any
// visible stepping is the pipeline's quantization, not the shader.
const sineGradShader = `
const N = 128;
function update(prev, current_time, initial_time) {
  const t = (current_time % 100000) / 1000;
  const lights = [];
  for (let i = 0; i < N; i++) {
    const phase = (2 * Math.PI * i) / N;
    const level = Math.floor(127.5 * (1 + Math.sin(2 * Math.PI * 0.25 * t + phase)));
    lights.push({ id: i + 1, channels: { warm: level } });
  }
  return { lights: lights };
}
`

// repaintShader clones every channel each tick (a realistic "mixing" stage).
const repaintShader = `
function update(prev, current_time, initial_time) {
  const lights = prev.lights.map(l => ({ id: l.id, channels: Object.assign({}, l.channels) }));
  return { lights: lights };
}
`

// passthroughShader identifies; pure forwarding stage.
const passthroughShader = `
function update(prev, current_time, initial_time) {
  return { lights: prev.lights };
}
`

// jitterManager builds a Manager wired to the real sandbox binary over the
// 128-light jitterConfig (prelude empty, as in realManager).
func jitterManager(t *testing.T) *Manager {
	t.Helper()
	var cfg state.Config
	raw := jitterConfig()
	if err := json.Unmarshal(raw, &cfg); err != nil {
		t.Fatal(err)
	}
	if len(cfg.Lights) != 128 {
		t.Fatalf("jitter config lights = %d, want 128", len(cfg.Lights))
	}
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	return New(&cfg, raw, sandboxBin, func() string { return "" }, logger)
}

// jitterWindow returns the measurement window from ARCLAMP_JITTER ("" or "1" ->
// default 3s; "0" -> skip sentinel 0).
func jitterWindow(t *testing.T) time.Duration {
	t.Helper()
	v := os.Getenv("ARCLAMP_JITTER")
	if v == "" || v == "1" {
		return 3 * time.Second
	}
	if v == "0" {
		return 0
	}
	d, err := time.ParseDuration(v)
	if err != nil {
		t.Fatalf("bad ARCLAMP_JITTER %q: %v", v, err)
	}
	return d
}

// TestJitterPipeline runs roomtone -> sine gradient -> repaint -> passthrough
// x2 over 128 lights and reports everything the probe spine + sink probe
// measure.
func TestJitterPipeline(t *testing.T) {
	window := jitterWindow(t)
	if window == 0 {
		t.Skip("jitter harness skipped (ARCLAMP_JITTER=0)")
	}
	m := jitterManager(t)
	m.probe = measure.NewProbe()
	// Run first so workers spawned below inherit the cancellable context (an
	// AddShader before Run would bind them to context.Background() and leak
	// sandboxes past cancel).
	cancel := runManager(t, m)
	time.Sleep(50 * time.Millisecond) // let Run initialize m.ctx

	var ids []int64
	for _, script := range []string{sineGradShader, repaintShader, passthroughShader, passthroughShader} {
		id, err := m.AddShader("js", script, 1, "jitter", Initial{})
		if err != nil {
			t.Fatalf("AddShader: %v", err)
		}
		ids = append(ids, id)
	}
	// Let the pump + every sandbox reach steady state before measuring.
	settled := func() bool {
		for _, id := range ids {
			if ok, _ := outBoxRead(m, id); !ok {
				return false
			}
		}
		return true
	}
	poll(t, 10*time.Second, "chain never reached steady state", settled)
	time.Sleep(200 * time.Millisecond) // drain startup skew before timing
	// The sink joins once the chain is steady: from before, it would time
	// the sandboxes' cold start.
	sink := measure.NewSinkProbe("jitter-sink", pumpInterval)
	m.RegisterSink(sink)

	// Sample the roomtone mailbox and the tail mailbox, measure, resample.
	_, startRoom := m.boxes[0].Get()
	_, startSeq := m.boxes[len(m.boxes)-1].Get()
	time.Sleep(window)
	var endRoom, endSeq uint64
	if _, s := m.boxes[0].Get(); s > startRoom {
		endRoom = s
	}
	if _, s := m.boxes[len(m.boxes)-1].Get(); s > startSeq {
		endSeq = s
	}
	cancel()

	var buf bytes.Buffer
	fmt.Fprintf(&buf, "jitter run: 4-shader chain (128-light sine#grad->repaint->pass->pass) over %s, pump=%s\n",
		window.Round(time.Millisecond), pumpInterval)
	measure.ReportNodeTable(&buf, probeNodes(m.probe))
	fmt.Fprintln(&buf)
	measure.ReportSink(&buf, sink.Result())
	// Ground truth: the roomtone mailbox is Set once per pump tick; its
	// advance over the window is the pump's actual beat.
	fmt.Fprintf(&buf, "ground truth: roomtone seq +%d over %s (~%d Hz pump beat); final mailbox +%d (advancing=%t)\n",
		endRoom-startRoom, window.Round(time.Millisecond), 1000*int(endRoom-startRoom)/int(window/time.Millisecond),
		endSeq-startSeq, endSeq > startSeq)

	// Reporting is the point, so always show it; the assertions below are
	// liveness-only so the test never betrays a measurement run.
	t.Log("\n" + buf.String())

	if endSeq <= startSeq {
		t.Fatalf("pipeline stalled: final mailbox did not advance")
	}
	if r := sink.Result(); r.Cadence.Count() == 0 {
		t.Fatalf("sink probe recorded no deliveries")
	}
}

// probeNodes unwraps the probe's stable node snapshot.
func probeNodes(p *measure.Probe) []measure.NodeStats {
	if p == nil {
		return nil
	}
	return p.Nodes()
}
