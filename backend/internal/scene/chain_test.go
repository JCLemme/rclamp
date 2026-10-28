package scene

import (
	"context"
	"fmt"
	"os"
	"sync"
	"testing"
	"time"

	"arclamp/internal/state"
)

// chain_test.go covers how frames are made (chain.go), with real sandboxes.
// How well the chain keeps up depends on the machine: a starved one holds
// frames, as any frame clock would. So what's structural is always checked,
// and the timing bounds only with ARCLAMP_TIMING=1 (on an idle machine);
// otherwise they're logged, so a busy CI runner can't fail a deploy on them.

// timing reports a missed timing bound: fatal with ARCLAMP_TIMING=1, else
// logged.
func timing(t *testing.T, format string, args ...any) {
	t.Helper()
	if os.Getenv("ARCLAMP_TIMING") == "1" {
		t.Fatalf(format, args...)
	}
	t.Logf("timing (not enforced without ARCLAMP_TIMING=1): "+format, args...)
}

// timeShader writes, to a channel of light 1, the time it's rendering for
// (current_time, mod 1000 so a float32 holds it exactly), after busy-waiting
// busyMS on every render, or on the render numbered onlyOn alone when it's
// positive.
func timeShader(channel string, busyMS, onlyOn int) string {
	return fmt.Sprintf(`
let n = 0;
function update(prev, current_time, initial_time) {
  n++;
  if (%d > 0 && (%d <= 0 || n === %d)) { const end = Date.now() + %d; while (Date.now() < end) {} }
  return { lights: [{ id: 1, channels: { %s: current_time %% 1000 } }] };
}
`, busyMS, onlyOn, onlyOn, busyMS, channel)
}

// stampFrame is a frame the room sent: its stamp, and light 1's channels.
type stampFrame struct {
	stamp int64
	ch    map[string]float32
}

// stampSink keeps every frame the room sends.
type stampSink struct {
	mu     sync.Mutex
	frames []stampFrame
}

func (s *stampSink) Name() string { return "stamps" }

func (s *stampSink) Run(ctx context.Context, in <-chan *state.State) error {
	for {
		select {
		case <-ctx.Done():
			return nil
		case st := <-in:
			f := stampFrame{stamp: st.InitialTime}
			for _, l := range st.Lights {
				if l.ID == 1 {
					f.ch = l.Channels
				}
			}
			s.mu.Lock()
			s.frames = append(s.frames, f)
			s.mu.Unlock()
		}
	}
}

// since is the frames sent with a stamp after t.
func (s *stampSink) since(t time.Time) []stampFrame {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []stampFrame
	for _, f := range s.frames {
		if f.stamp > t.UnixMilli() {
			out = append(out, f)
		}
	}
	return out
}

// stack runs a manager with a stampSink and puts the scripts in, bottom
// first, each prepared, then lets the chain settle.
func stack(t *testing.T, scripts ...string) (*Manager, *stampSink) {
	t.Helper()
	m := managerWithBin(t, sandboxBin)
	sk := &stampSink{}
	m.RegisterSink(sk)
	runManager(t, m)
	poll(t, 5*time.Second, "the room sent nothing", func() bool { return len(sk.since(time.Time{})) > 0 })
	for _, s := range scripts {
		p, err := m.PrepareShader(TypeJS, s, "test", Initial{})
		if err != nil {
			t.Fatal(err)
		}
		m.Transact(func(tx *Tx) { tx.AddPrepared(p, tx.Len()) })
	}
	time.Sleep(time.Second)
	return m, sk
}

// TestChainMakesAFrameInOneFrame: however deep the scene, every shader in a
// frame rendered for that frame's time, and the frame went out stamped with
// it, on the frame grid, with none held.
func TestChainMakesAFrameInOneFrame(t *testing.T) {
	m, sk := stack(t, timeShader("red", 0, 0), timeShader("green", 0, 0), timeShader("blue", 0, 0), timeShader("cold", 0, 0))
	heldBefore := m.FrameStats().Held
	from := time.Now()
	time.Sleep(2 * time.Second)
	frames := sk.since(from)
	held := m.FrameStats().Held - heldBefore

	var skewed, offGrid int
	for _, f := range frames {
		if f.stamp%10 != 0 {
			offGrid++
		}
		want := float32(f.stamp % 1000)
		for _, c := range []string{"red", "green", "blue", "cold"} {
			if f.ch[c] != want {
				skewed++
				break
			}
		}
	}
	t.Logf("%d frames in 2s; %d with a shader on another frame's time; %d held", len(frames), skewed, held)
	if offGrid > 0 {
		t.Fatalf("%d frames stamped off the 10 ms grid", offGrid)
	}
	if len(frames) < 10 {
		t.Fatalf("only %d frames in 2s, want about 200", len(frames))
	}
	// A beat-by-beat pipeline has every frame skewed, the bottom three frames
	// behind the top; this chain, on an idle machine, next to none.
	if skewed > len(frames)/20 {
		timing(t, "%d of %d frames had a shader on another frame's time, want under 5%%", skewed, len(frames))
	}
	if held > 10 {
		timing(t, "%d frames held in 2s, want next to none", held)
	}
}

// TestChainSlowShaderGoesAsync: a shader slower than a frame goes async, and
// the shaders above it go on rendering every frame on time, from what it made
// last, instead of being held up every other frame.
func TestChainSlowShaderGoesAsync(t *testing.T) {
	m, sk := stack(t, timeShader("red", 0, 0), timeShader("green", 15, 0), timeShader("cold", 0, 0))
	m.mu.Lock()
	async := m.nodes[2].async
	m.mu.Unlock()
	if !async {
		t.Fatal("a 15 ms shader isn't async")
	}
	heldBefore := m.FrameStats().Held
	from := time.Now()
	time.Sleep(2 * time.Second)
	frames := sk.since(from)
	held := m.FrameStats().Held - heldBefore

	var late int
	for _, f := range frames {
		if f.ch["cold"] != float32(f.stamp%1000) {
			late++
		}
	}
	t.Logf("%d frames in 2s; the top late in %d; %d held", len(frames), late, held)
	// Waiting on the slow shader would hold every other frame, 100 in 2s.
	if held > 10 {
		timing(t, "%d frames held in 2s behind a slow async shader, want next to none", held)
	}
	if late > len(frames)/20 {
		timing(t, "the top shader was late in %d of %d frames, want under 5%%", late, len(frames))
	}
}

// TestChainOneOffOverrunHoldsAFrame: one slow render holds the frame it was
// for at most, and the chain carries on.
func TestChainOneOffOverrunHoldsAFrame(t *testing.T) {
	// The overrun is the middle shader's 300th render: after warming up and
	// settling, a couple of seconds in.
	m, sk := stack(t, timeShader("red", 0, 0), timeShader("green", 25, 300), timeShader("cold", 0, 0))
	heldBefore := m.FrameStats().Held
	from := time.Now()
	time.Sleep(3 * time.Second)
	held := m.FrameStats().Held - heldBefore
	frames := sk.since(from)
	t.Logf("%d frames in 3s; %d held", len(frames), held)
	if len(frames) < 15 {
		t.Fatalf("only %d frames in 3s: the chain stuck behind one slow render", len(frames))
	}
	if held > 4 {
		timing(t, "%d frames held in 3s for one 25 ms render, want a frame or two", held)
	}
}

// TestScheduledAddIsInItsFrame: a shader the frame hook adds for a change due
// at T+5 is in the frame stamped T+10, the first at or after its due time, as
// if it had been in for long, and in no frame before.
func TestScheduledAddIsInItsFrame(t *testing.T) {
	m, sk := stack(t, timeShader("red", 0, 0))
	p, err := m.PrepareShader(TypeJS, timeShader("cold", 0, 0), "test", Initial{})
	if err != nil {
		t.Fatal(err)
	}
	due := time.Now().Add(500 * time.Millisecond).Truncate(10 * time.Millisecond).Add(5 * time.Millisecond)
	want := FrameFor(due).UnixMilli()
	m.SetFrameHook(func(tx *Tx, frame time.Time) func() {
		if !due.After(frame) {
			tx.AddPrepared(p, tx.Len())
		}
		return nil
	})
	time.Sleep(time.Until(due) + 300*time.Millisecond)

	// A frame not made in time is held, never sent: on a busy machine frame
	// want may not go out at all, but no frame before it shows the shader,
	// and if it went out, it does.
	var first int64
	for _, f := range sk.since(time.Time{}) {
		if f.ch["cold"] != 0 && first == 0 {
			first = f.stamp
		}
		if f.stamp == want && f.ch["cold"] != float32(want%1000) {
			t.Fatalf("frame %d: the added shader's channel is %v, want %d (rendered for that frame)", want, f.ch["cold"], want%1000)
		}
	}
	if first < want {
		t.Fatalf("the shader added for %v (frame %d) showed early, in frame %d", due.Format("15:04:05.000"), want, first)
	}
	t.Logf("due %v: first in frame %d, its frame %d", due.Format("15:04:05.000"), first, want)
}

// TestScheduledEvalsAreInTheirFrames: an eval queued for a frame
// (Tx.EvalForFrame) runs before the shader renders that frame, so the frame
// shows what it set: neither the frame before (early) nor only the one
// after (late). Five evals, one a frame, each setting what the shader
// shows: every frame sent shows exactly the evals due by it. The sandbox's
// select picks at random between an eval and a render waiting together, so
// a frame that went the wrong way would show the value before.
func TestScheduledEvalsAreInTheirFrames(t *testing.T) {
	m := managerWithBin(t, sandboxBin)
	sk := &stampSink{}
	m.RegisterSink(sk)
	runManager(t, m)
	poll(t, 5*time.Second, "the room sent nothing", func() bool { return len(sk.since(time.Time{})) > 0 })
	p, err := m.PrepareShader(TypeJS, `
let k = 0;
function update(prev, current_time, initial_time) {
  return { lights: [{ id: 1, channels: { cold: k } }] };
}
`, "test", Initial{})
	if err != nil {
		t.Fatal(err)
	}
	var id int64
	m.Transact(func(tx *Tx) { id, _ = tx.AddPrepared(p, tx.Len()) })
	time.Sleep(time.Second)

	const evals = 5
	step := frameInterval.Milliseconds()
	start := FrameFor(time.Now().Add(500 * time.Millisecond)).UnixMilli()
	// Each eval for the first frame at or after its target, so a frame the
	// pump skipped still gets its eval, with the next one.
	next := 0
	m.SetFrameHook(func(tx *Tx, frame time.Time) func() {
		f := frame.UnixMilli()
		for next < evals && start+int64(next)*step <= f {
			next++
			if _, err := tx.EvalForFrame(id, fmt.Sprintf("k = %d", next), f); err != nil {
				t.Errorf("frame %d: %v", f, err)
			}
		}
		return nil
	})
	time.Sleep(time.Until(time.UnixMilli(start)) + 500*time.Millisecond)

	// A frame not made in time is held, never sent; every one that was
	// shows the evals due by it.
	sent := 0
	for _, f := range sk.since(time.UnixMilli(start - 10*step)) {
		want := float32(0)
		if f.stamp >= start {
			want = float32(min(evals, (f.stamp-start)/step+1))
		}
		if f.stamp < start+evals*step && f.stamp >= start {
			sent++
		}
		if got := f.ch["cold"]; got != want {
			t.Errorf("frame %d (%+d ms from the first eval's): shows k = %v, want %v", f.stamp, f.stamp-start, got, want)
		}
	}
	if sent < 3 {
		t.Fatalf("only %d of the %d frames with an eval went out: too busy to tell", sent, evals)
	}
}
