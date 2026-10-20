package scene

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"arclamp/internal/state"
)

// worker_real_test.go drives the actual sandbox subprocess protocol end to
// end: spawn -> SET_LAYOUT/SET_SCRIPT -> STATE_RESP / STATUS heartbeats ->
// kill-respawn -> graceful EOF stop. The unit tests never execute this loop
// (their fake workers never call Run()), and the api e2e shim sandbox never
// emits a heartbeat or a STATE_RESP, so the whole machinery where the
// stability bugs lived was previously exercised by nobody. The binary is
// built once per package run (~2s) via TestMain.

var sandboxBin string

func TestMain(m *testing.M) {
	dir, err := os.MkdirTemp("", "arclamp-sandbox-*")
	if err != nil {
		panic("mkdtemp: " + err.Error())
	}
	defer os.RemoveAll(dir)
	bin := filepath.Join(dir, "sandbox")
	cmd := exec.Command("go", "build", "-o", bin, "arclamp/cmd/sandbox")
	cmd.Stderr = os.Stderr
	if err := cmd.Run(); err != nil {
		panic("build sandbox: " + err.Error())
	}
	sandboxBin = bin
	os.Exit(m.Run())
}

// realManager builds a Manager wired to the real sandbox binary, using the
// shared scene test config. Prelude is empty: the sandbox's global bindings
// exist without one, and the scripts under test don't need console sugar.
func realManager(t *testing.T) *Manager {
	t.Helper()
	var cfg state.Config
	if err := json.Unmarshal([]byte(sceneTestConfig), &cfg); err != nil {
		t.Fatal(err)
	}
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	return New(&cfg, []byte(sceneTestConfig), sandboxBin, func() string { return "" }, logger)
}

// runManager starts the manager (pump + workers) and returns a cancel func;
// the context is also cancelled on test teardown. Run is a one-shot: tests
// must cancel exactly the Run started here.
func runManager(t *testing.T, m *Manager) context.CancelFunc {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go m.Run(ctx)
	return cancel
}

// poll waits up to d for cond to hold, failing the test with msg otherwise.
func poll(t *testing.T, d time.Duration, msg string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(d)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Fatal(msg)
}

// liveShader returns a light id 1 red value on every tick.
const liveShader = `
let t = 0;
function update(prev, current_time, initial_time) {
  t = t + 1;
  return { lights: [{ id: 1, channels: { red: t % 256 } }] };
}
`

// nodeState reads a shader node's current state string.
func nodeState(m *Manager, id int64) string {
	m.mu.Lock()
	defer m.mu.Unlock()
	n := m.nodeAt(id)
	if n == nil {
		return "gone"
	}
	return n.getState()
}

// outBoxRead reports whether the node's output mailbox holds a state.
func outBoxRead(m *Manager, id int64) (has bool, seq uint64) {
	m.mu.Lock()
	defer m.mu.Unlock()
	n := m.nodeAt(id)
	if n == nil {
		return false, 0
	}
	out := n.out.Load()
	if out == nil {
		return false, 0
	}
	// Only the shader's own output counts: until it renders, its mailbox
	// holds the input it went in with.
	st, s := out.Get()
	return st != nil && n.rendered.Load(), s
}

// uptimeOf returns the node's STATUS uptime (atomic; set by every heartbeat).
// The worker's lastBeat field is written lock-free on the worker goroutine,
// so reading it from the test would be a data race.
func uptimeOf(m *Manager, id int64) uint64 {
	m.mu.Lock()
	defer m.mu.Unlock()
	n := m.nodeAt(id)
	if n == nil {
		return 0
	}
	return n.uptime.Load()
}

func sandboxPID(m *Manager, id int64) int {
	m.mu.Lock()
	defer m.mu.Unlock()
	n := m.nodeAt(id)
	if n == nil || n.w == nil {
		return -1
	}
	n.w.cmdMu.Lock()
	defer n.w.cmdMu.Unlock()
	if n.w.proc == nil || n.w.proc.Process == nil {
		return -1
	}
	return n.w.proc.Process.Pid
}

func sandboxGen(m *Manager, id int64) int64 {
	m.mu.Lock()
	defer m.mu.Unlock()
	n := m.nodeAt(id)
	if n == nil || n.w == nil {
		return -1
	}
	return n.w.gen.Load()
}

// goroutinesSettled polls until the goroutine count no longer exceeds base by
// more than slack, then returns (count, ok).
func goroutinesSettled(t *testing.T, base, slack int) (int, bool) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		n := runtime.NumGoroutine()
		if n <= base+slack {
			return n, true
		}
		time.Sleep(100 * time.Millisecond)
	}
	return runtime.NumGoroutine(), false
}

// sandboxRSS returns the resident set size in bytes of a node's live sandbox
// process, or 0 when none exists. This tracks memory that lives *inside* the
// sandbox subprocess (Go + V8 heaps), which no goroutine or PID assertion can
// see. /proc is Linux-specific; any read failure reads as 0 and callers skip
// the sample.
func sandboxRSS(m *Manager, id int64) uint64 {
	pid := sandboxPID(m, id)
	if pid <= 0 {
		return 0
	}
	b, err := os.ReadFile(fmt.Sprintf("/proc/%d/status", pid))
	if err != nil {
		return 0
	}
	for _, line := range strings.Split(string(b), "\n") {
		if !strings.HasPrefix(line, "VmRSS:") {
			continue
		}
		f := strings.Fields(line)
		if len(f) < 2 {
			return 0
		}
		kb, err := strconv.ParseInt(f[1], 10, 64)
		if err != nil || kb <= 0 {
			return 0
		}
		return uint64(kb) << 10
	}
	return 0
}

// TestWorkerRealLiveness boots one real shader through the whole pipeline:
// roomtone pump -> mailbox -> sandbox process -> STATE_RESP -> output mailbox,
// plus a STATUS heartbeat crossing the wire.
func TestWorkerRealLiveness(t *testing.T) {
	base := runtime.NumGoroutine()
	m := realManager(t)
	cancel := runManager(t, m)
	time.Sleep(50 * time.Millisecond) // let Run initialize m.ctx before AddShader

	id, err := m.AddShader("js", liveShader, 1, "t", Initial{})
	if err != nil {
		t.Fatal(err)
	}

	// The node state starts as "running" by construction, so the mailbox is
	// the proof the pipeline actually ran.
	poll(t, 5*time.Second, "sandbox process never spawned", func() bool {
		return sandboxPID(m, id) > 0
	})
	poll(t, 5*time.Second, "shader output mailbox never filled", func() bool {
		ok, _ := outBoxRead(m, id)
		return ok
	})
	var seq1 uint64
	poll(t, 5*time.Second, "shader output stopped advancing", func() bool {
		_, s := outBoxRead(m, id)
		return s > seq1
	})

	// Heartbeat crosses the wire (STATUS sets the atomic uptime).
	poll(t, 5*time.Second, "no STATUS heartbeat received", func() bool {
		return uptimeOf(m, id) > 0
	})

	cancel()
	if _, ok := goroutinesSettled(t, base, 20); !ok {
		t.Fatalf("goroutine leak: %d > base %d + 20", runtime.NumGoroutine(), base)
	}
}

// TestWorkerRealCrashRespawn SIGKILLs a live sandbox process and expects the
// worker to notice the exit, restart the process, and converge back to
// running with fresh state.
func TestWorkerRealCrashRespawn(t *testing.T) {
	base := runtime.NumGoroutine()
	m := realManager(t)
	cancel := runManager(t, m)
	time.Sleep(50 * time.Millisecond) // let Run initialize m.ctx before AddShader

	id, err := m.AddShader("js", liveShader, 1, "t", Initial{})
	if err != nil {
		t.Fatal(err)
	}
	poll(t, 5*time.Second, "sandbox process never spawned", func() bool {
		return sandboxPID(m, id) > 0
	})
	poll(t, 5*time.Second, "shader never produced state", func() bool {
		ok, _ := outBoxRead(m, id)
		return ok
	})
	pid := sandboxPID(m, id)
	gen := sandboxGen(m, id)
	if pid <= 0 {
		t.Fatalf("no sandbox process (pid=%d)", pid)
	}

	if err := syscall.Kill(pid, syscall.SIGKILL); err != nil {
		t.Fatal(err)
	}

	// Respawn: generation bumps, the process is replaced, and the node comes
	// back to running with fresh state flowing.
	poll(t, 8*time.Second, "worker never respawned after crash", func() bool {
		g := sandboxGen(m, id)
		p := sandboxPID(m, id)
		return g > gen && p > 0 && p != pid
	})
	poll(t, 5*time.Second, "no fresh state after respawn", func() bool {
		ok, _ := outBoxRead(m, id)
		return ok
	})
	var seq1 uint64
	poll(t, 5*time.Second, "output stalled after respawn", func() bool {
		_, s := outBoxRead(m, id)
		return s > seq1
	})

	cancel()
	if _, ok := goroutinesSettled(t, base, 20); !ok {
		t.Fatalf("goroutine leak after crash cycle: %d > base %d + 20", runtime.NumGoroutine(), base)
	}
}

// TestWorkerRealGracefulStop cancels the manager and expects every worker to
// wind down via the EOF path (stdin close -> sandbox exits) rather than
// degrading to SIGKILL: Run must return quickly and all sandbox processes
// must be gone.
func TestWorkerRealGracefulStop(t *testing.T) {
	base := runtime.NumGoroutine()
	m := realManager(t)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	done := make(chan struct{})
	go func() {
		m.Run(ctx)
		close(done)
	}()
	time.Sleep(50 * time.Millisecond) // let Run initialize m.ctx before AddShader

	for range 3 {
		if _, err := m.AddShader("js", liveShader, 1, "t", Initial{}); err != nil {
			t.Fatal(err)
		}
	}
	for _, id := range []int64{1, 2, 3} {
		poll(t, 5*time.Second, "shader never became running", func() bool {
			return nodeState(m, id) == StateRunning && sandboxPID(m, id) > 0
		})
	}

	cancel()
	select {
	case <-done:
	case <-time.After(8 * time.Second):
		buf := make([]byte, 1<<20)
		nr := runtime.Stack(buf, true)
		m.mu.Lock()
		for _, n := range m.nodes {
			if n.isRoom || n.w == nil {
				continue
			}
			w := n.w
			w.qmu.Lock()
			pend := append([]workerCmd(nil), w.pending...)
			w.qmu.Unlock()
			var woke bool
			select {
			case <-w.ctrl:
				woke = true
			default:
			}
			if woke {
				select {
				case w.ctrl <- struct{}{}:
				default:
				}
			}
			t.Logf("node %d: pending=%v woke=%v gen=%d pid=%d", n.id, pend, woke, w.gen.Load(), sandboxPID(m, n.id))
		}
		m.mu.Unlock()
		t.Fatalf("Manager.Run did not return after cancel (graceful stop stalled)\n%s", buf[:nr])
	}

	// Every sandbox process is gone; no worker goroutines leaked.
	for _, id := range []int64{1, 2, 3} {
		if pid := sandboxPID(m, id); pid > 0 {
			t.Fatalf("sandbox %d still alive after graceful stop (pid %d)", id, pid)
		}
	}
	if _, ok := goroutinesSettled(t, base, 20); !ok {
		t.Fatalf("goroutine leak after graceful stop: %d > base %d + 20", runtime.NumGoroutine(), base)
	}
}

// twoLightShader changes light 1's red and light 33's brightness every tick.
const twoLightShader = `
let t = 0;
function update(prev, current_time, initial_time) {
  t = t + 1;
  return { lights: [{ id: 1, channels: { red: t % 256 } }, { id: 33, channels: { brightness: t % 256 } }] };
}
`

// frameSink keeps every final state it's sent: what would go to the lights.
type frameSink struct {
	mu     sync.Mutex
	frames []*state.State
}

func (s *frameSink) Name() string { return "frames" }

func (s *frameSink) Run(ctx context.Context, in <-chan *state.State) error {
	for {
		select {
		case <-ctx.Done():
			return nil
		case st := <-in:
			s.mu.Lock()
			s.frames = append(s.frames, st)
			s.mu.Unlock()
		}
	}
}

func (s *frameSink) count() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.frames)
}

// TestWorkerRealStartsMaskedOrMuted: a shader created masked from light 1
// never gets its change to light 1 to the lights, not even in its first
// frame, though its change to light 33 gets through; one created muted gets
// neither through. Both are trying to change light 1 all along.
func TestWorkerRealStartsMaskedOrMuted(t *testing.T) {
	for _, tc := range []struct {
		name    string
		initial Initial
	}{
		{"masked", Initial{Mask: []int{1}}},
		{"muted", Initial{Muted: true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := realManager(t)
			sink := &frameSink{}
			m.RegisterSink(sink)
			cancel := runManager(t, m)
			time.Sleep(50 * time.Millisecond) // let Run initialize m.ctx before AddShader

			id, err := m.AddShader("js", twoLightShader, 1, "t", tc.initial)
			if err != nil {
				t.Fatal(err)
			}
			poll(t, 5*time.Second, "shader never tried to change light 1", func() bool {
				d, _ := m.GetShader(id)
				return slices.Contains(d.Changing, 1)
			})
			after := sink.count() + 10
			poll(t, 5*time.Second, "frames stopped reaching the sink", func() bool {
				return sink.count() >= after
			})
			cancel()

			room := byLight(m.rt.State(0))
			sink.mu.Lock()
			defer sink.mu.Unlock()
			through := false
			for i, st := range sink.frames {
				got := byLight(st)
				if !sameChannels(got[1], room[1]) {
					t.Fatalf("frame %d of %d: light 1 = %v, want the roomtone's %v", i, len(sink.frames), got[1], room[1])
				}
				if !sameChannels(got[33], room[33]) {
					through = true
				}
			}
			if want := !tc.initial.Muted; through != want {
				t.Fatalf("its change to light 33 got through: %v, want %v", through, want)
			}
		})
	}
}
