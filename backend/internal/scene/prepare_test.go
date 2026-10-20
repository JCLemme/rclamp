package scene

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"arclamp/internal/state"
)

// prepare_test.go covers shaders started before they go in (prepare.go),
// with real sandboxes.

// sandboxDelay is how long delayedSandbox holds a sandbox back by default:
// more than a cold start on the Pi (over 300 ms), so a start is slow on any
// machine.
const sandboxDelay = 400 * time.Millisecond

// delayedSandbox writes a wrapper that starts the real sandbox after d.
// Write it before the manager spawns anything: a fork that inherited the file
// open for writing would make exec'ing it fail with ETXTBSY.
func delayedSandbox(t *testing.T, d time.Duration) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "delayed-sandbox")
	sh := fmt.Sprintf("#!/bin/sh\nsleep %g\nexec '%s' \"$@\"\n", d.Seconds(), sandboxBin)
	if err := os.WriteFile(path, []byte(sh), 0o755); err != nil {
		t.Fatal(err)
	}
	return path
}

// markShader marks light 33, so the room's frames say whether it's in.
const markShader = `
function update(prev, current_time, initial_time) {
  return { lights: [{ id: 33, channels: { brightness: 77 } }] };
}
`

// markFrame is one frame the room sent: when, and whether light 33 was marked.
type markFrame struct {
	at     time.Time
	marked bool
}

// markSink keeps every frame the room sends it.
type markSink struct {
	mu     sync.Mutex
	frames []markFrame
}

func (s *markSink) Name() string { return "marks" }

func (s *markSink) Run(ctx context.Context, in <-chan *state.State) error {
	for {
		select {
		case <-ctx.Done():
			return nil
		case st := <-in:
			f := markFrame{at: time.Now()}
			for _, l := range st.Lights {
				if l.ID == 33 && l.Channels["brightness"] == 77 {
					f.marked = true
				}
			}
			s.mu.Lock()
			s.frames = append(s.frames, f)
			s.mu.Unlock()
		}
	}
}

func (s *markSink) snapshot() []markFrame {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]markFrame(nil), s.frames...)
}

// waitMarked waits up to d for a marked frame sent after `after`, and
// returns when it was sent.
func (s *markSink) waitMarked(t *testing.T, after time.Time, d time.Duration) time.Time {
	t.Helper()
	deadline := time.Now().Add(d)
	for time.Now().Before(deadline) {
		for _, f := range s.snapshot() {
			if f.marked && f.at.After(after) {
				return f.at
			}
		}
		time.Sleep(2 * time.Millisecond)
	}
	t.Fatalf("no marked frame within %v", d)
	return time.Time{}
}

// longestGap is the longest the room went without sending a frame between
// from and to.
func (s *markSink) longestGap(from, to time.Time) time.Duration {
	var gap time.Duration
	last := from
	for _, f := range s.snapshot() {
		if f.at.Before(from) {
			continue
		}
		if f.at.After(to) {
			break
		}
		gap = max(gap, f.at.Sub(last))
		last = f.at
	}
	return gap
}

// startManager runs a manager on the given sandbox binary with a markSink,
// and returns once the room has sent its first frame (so Run is under way).
func startManager(t *testing.T, bin string) (*Manager, *markSink) {
	t.Helper()
	m := managerWithBin(t, bin)
	sk := &markSink{}
	m.RegisterSink(sk)
	runManager(t, m)
	poll(t, 5*time.Second, "the room sent nothing", func() bool { return len(sk.snapshot()) > 0 })
	return m, sk
}

func managerWithBin(t *testing.T, bin string) *Manager {
	t.Helper()
	var cfg state.Config
	if err := json.Unmarshal([]byte(sceneTestConfig), &cfg); err != nil {
		t.Fatal(err)
	}
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	m := New(&cfg, []byte(sceneTestConfig), bin, func() string { return "" }, logger)
	// A starved CI runner can take seconds to start a sandbox; a test that
	// waits on one shouldn't give up first. The test of PrepareWait sets its own.
	m.PrepareWait = 30 * time.Second
	return m
}

// preparedPID is the pid of a prepared shader's sandbox, or -1.
func preparedPID(p *PreparedShader) int {
	w := p.n.w
	w.cmdMu.Lock()
	defer w.cmdMu.Unlock()
	if w.proc == nil || w.proc.Process == nil {
		return -1
	}
	return w.proc.Process.Pid
}

// TestPreparedShaderRendersOnItsFirstBeat: a shader put in cold reaches the
// room only once its sandbox has started; a prepared one, on its first beats
// in the scene.
func TestPreparedShaderRendersOnItsFirstBeat(t *testing.T) {
	t.Run("cold", func(t *testing.T) {
		m, sk := startManager(t, delayedSandbox(t, sandboxDelay))
		in := time.Now()
		m.Transact(func(tx *Tx) {
			if _, err := tx.AddShader(TypeJS, markShader, tx.Len(), "test"); err != nil {
				t.Fatal(err)
			}
		})
		lag := sk.waitMarked(t, in, 5*time.Second).Sub(in)
		if lag < sandboxDelay {
			t.Fatalf("cold shader reached the room %v after going in, sooner than its sandbox could start (%v)", lag, sandboxDelay)
		}
		t.Logf("cold: in the room %v after going in; room's longest gap %v", lag, sk.longestGap(in, in.Add(lag)))
	})
	t.Run("prepared", func(t *testing.T) {
		m, sk := startManager(t, delayedSandbox(t, sandboxDelay))
		start := time.Now()
		p, err := m.PrepareShader(TypeJS, markShader, "test", Initial{})
		if err != nil {
			t.Fatal(err)
		}
		if took := time.Since(start); took < sandboxDelay {
			t.Fatalf("PrepareShader returned after %v, before its sandbox could start (%v)", took, sandboxDelay)
		}
		for _, f := range sk.snapshot() {
			if f.marked {
				t.Fatal("the room showed the prepared shader before it went in")
			}
		}
		in := time.Now()
		m.Transact(func(tx *Tx) {
			if _, ok := tx.AddPrepared(p, tx.Len()); !ok {
				t.Fatal("AddPrepared refused a fresh prepared shader")
			}
		})
		shown := sk.waitMarked(t, in, 5*time.Second)
		lag := shown.Sub(in)
		if lag >= sandboxDelay/2 {
			t.Fatalf("prepared shader reached the room %v after going in, want well under its sandbox's start (%v)", lag, sandboxDelay)
		}
		t.Logf("prepared: started in %v; in the room %v after going in; room's longest gap %v",
			in.Sub(start), lag, sk.longestGap(in.Add(-50*time.Millisecond), shown.Add(50*time.Millisecond)))
	})
}

// TestPreparedShaderGoesInMaskedOrMuted: a shader prepared masked off a light,
// or muted, never changes it, from its first frame in the scene: no frame
// the room sends shows it there.
func TestPreparedShaderGoesInMaskedOrMuted(t *testing.T) {
	for _, c := range []struct {
		name    string
		initial Initial
		shows   bool
	}{
		{"unmasked", Initial{}, true},
		{"masked", Initial{Mask: []int{33}}, false},
		{"muted", Initial{Muted: true}, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			m, sk := startManager(t, sandboxBin)
			p, err := m.PrepareShader(TypeJS, markShader, "test", c.initial)
			if err != nil {
				t.Fatal(err)
			}
			in := time.Now()
			m.Transact(func(tx *Tx) { tx.AddPrepared(p, tx.Len()) })
			time.Sleep(500 * time.Millisecond)
			var marked int
			for _, f := range sk.snapshot() {
				if f.marked && f.at.After(in) {
					marked++
				}
			}
			if c.shows && marked == 0 {
				t.Fatal("the unmasked shader never showed")
			}
			if !c.shows && marked > 0 {
				t.Fatalf("%d frames showed the shader on a light it went in kept off", marked)
			}
		})
	}
}

// TestPrepareShaderCompileError: a script that doesn't compile is an error,
// and leaves neither the scene nor a prepared shader behind.
func TestPrepareShaderCompileError(t *testing.T) {
	m, _ := startManager(t, sandboxBin)
	_, err := m.PrepareShader(TypeJS, `function update(p, c, i) { return {`, "test", Initial{})
	var ce *CompileError
	if !errors.As(err, &ce) || !strings.Contains(ce.Msg, "SyntaxError") {
		t.Fatalf("PrepareShader = %v, want a *CompileError with the SyntaxError", err)
	}
	m.mu.Lock()
	left := len(m.prepared)
	m.mu.Unlock()
	if left != 0 || m.Len() != 1 {
		t.Fatalf("after a compile error: %d prepared, %d in the scene; want 0 and the roomtone", left, m.Len())
	}
}

// TestPreparedShaderSetupErrorGoesInErrored: a script whose setup throws
// isn't an error to PrepareShader. It goes in errored, as a cold start leaves
// it, and is errored from the moment it's in.
func TestPreparedShaderSetupErrorGoesInErrored(t *testing.T) {
	m, _ := startManager(t, sandboxBin)
	p, err := m.PrepareShader(TypeJS, `throw new Error("setup failed"); function update(p, c, i) { return { lights: [] }; }`, "test", Initial{})
	if err != nil {
		t.Fatal(err)
	}
	var id int64
	m.Transact(func(tx *Tx) { id, _ = tx.AddPrepared(p, tx.Len()) })
	if s := nodeState(m, id); s != StateError {
		t.Fatalf("state after going in = %q, want %q", s, StateError)
	}
}

// TestPreparedShaderUpdateThrowsInWarmUp: an update() that throws ends the
// warm-up at once, not after its renders time out, and the shader goes in
// errored, as its first render in the scene would leave it.
func TestPreparedShaderUpdateThrowsInWarmUp(t *testing.T) {
	m, _ := startManager(t, sandboxBin)
	start := time.Now()
	p, err := m.PrepareShader(TypeJS, `function update(p, c, i) { throw new Error("no"); }`, "test", Initial{})
	if err != nil {
		t.Fatal(err)
	}
	if took := time.Since(start); took >= warmRenderWait {
		timing(t, "PrepareShader took %v: the warm-up waited on a render that threw", took)
	}
	var id int64
	m.Transact(func(tx *Tx) { id, _ = tx.AddPrepared(p, tx.Len()) })
	if s := nodeState(m, id); s != StateError {
		t.Fatalf("state after going in = %q, want %q", s, StateError)
	}
}

// TestPreparedShaderDiscard: Discard stops the sandbox, and a discarded
// shader can't go in.
func TestPreparedShaderDiscard(t *testing.T) {
	m, _ := startManager(t, sandboxBin)
	p, err := m.PrepareShader(TypeJS, liveShader, "test", Initial{})
	if err != nil {
		t.Fatal(err)
	}
	pid := preparedPID(p)
	if pid <= 0 {
		t.Fatal("prepared shader has no sandbox")
	}
	p.Discard()
	poll(t, 5*time.Second, "discarded shader's sandbox still running", func() bool {
		return syscall.Kill(pid, 0) == syscall.ESRCH
	})
	var ok bool
	m.Transact(func(tx *Tx) { _, ok = tx.AddPrepared(p, tx.Len()) })
	if ok || m.Len() != 1 {
		t.Fatalf("AddPrepared after Discard = %v, scene length %d; want false and the roomtone", ok, m.Len())
	}
}

// TestPrepareShaderWithoutASandbox: when no sandbox can start, PrepareShader
// doesn't wait out PrepareWait, and the shader still goes in, as a create
// with no sandbox to check it did.
func TestPrepareShaderWithoutASandbox(t *testing.T) {
	m, _ := startManager(t, filepath.Join(t.TempDir(), "no-such-sandbox"))
	start := time.Now()
	p, err := m.PrepareShader(TypeJS, liveShader, "test", Initial{})
	if err != nil {
		t.Fatal(err)
	}
	if took := time.Since(start); took > time.Second {
		t.Fatalf("PrepareShader waited %v for a sandbox that can't start", took)
	}
	var ok bool
	m.Transact(func(tx *Tx) { _, ok = tx.AddPrepared(p, tx.Len()) })
	if !ok {
		t.Fatal("AddPrepared refused it")
	}
}

// TestPrepareShaderWaitsAtMostPrepareWait: a sandbox slower than PrepareWait
// gets the shader back anyway, still starting, and it renders once started.
func TestPrepareShaderWaitsAtMostPrepareWait(t *testing.T) {
	m, sk := startManager(t, delayedSandbox(t, 2*time.Second))
	m.PrepareWait = 200 * time.Millisecond
	start := time.Now()
	p, err := m.PrepareShader(TypeJS, markShader, "test", Initial{})
	if err != nil {
		t.Fatal(err)
	}
	if took := time.Since(start); took < m.PrepareWait || took > 1500*time.Millisecond {
		t.Fatalf("PrepareShader returned after %v, want about PrepareWait (%v)", took, m.PrepareWait)
	}
	m.Transact(func(tx *Tx) { tx.AddPrepared(p, tx.Len()) })
	sk.waitMarked(t, start, 10*time.Second)
}

// TestShutdownStopsPreparedShaders: a prepared shader that never went in
// doesn't hold up shutdown, and its sandbox is stopped by it.
func TestShutdownStopsPreparedShaders(t *testing.T) {
	m := managerWithBin(t, sandboxBin)
	sk := &markSink{}
	m.RegisterSink(sk)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan struct{})
	go func() {
		m.Run(ctx)
		close(done)
	}()
	poll(t, 5*time.Second, "the room sent nothing", func() bool { return len(sk.snapshot()) > 0 })
	p, err := m.PrepareShader(TypeJS, liveShader, "test", Initial{})
	if err != nil {
		t.Fatal(err)
	}
	pid := preparedPID(p)
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Run didn't return with a prepared shader outstanding")
	}
	if pid > 0 && syscall.Kill(pid, 0) != syscall.ESRCH {
		t.Fatal("prepared shader's sandbox outlived the manager")
	}
}
