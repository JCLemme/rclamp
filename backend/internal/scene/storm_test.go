package scene

// Respawn-storm fix tests (clean-todo #35). Unit tests drive the worker's
// backoff machinery directly with a fake binary; the real-process test
// (TestPoisonShaderCappedThenRecovers) runs the actual sandbox binary through
// a Manager and proves a watchdog-poison shader stops forking, reports a
// terminal error, and recovers on a script change. Tunables are shrunk so the
// tests stay fast; the pure curve is pinned at production defaults.

import (
	"strings"
	"testing"
	"time"
)

// TestRespawnDelayPure pins the exponential backoff curve at production
// defaults (Base 100ms, Max 5s, MaxStartFails 8): fail 0 is immediate (a
// first crash is a normal respawn, not a storm), then base, 2x, 4x, ... up to
// the clamp, and fails >= maxFails is terminal (-1).
func TestRespawnDelayPure(t *testing.T) {
	const (
		base = 100 * time.Millisecond
		max  = 5 * time.Second
		maxF = 8
	)
	cases := []struct {
		fails int
		want  time.Duration
	}{
		{0, 0},
		{1, base},
		{2, 2 * base},
		{3, 4 * base},
		{4, 8 * base},
		{5, 16 * base},
		{6, 32 * base},
		{7, max}, // 64x would exceed the cap
		{8, -1},
		{9, -1},
	}
	for _, c := range cases {
		if got := respawnDelay(base, max, maxF, c.fails); got != c.want {
			t.Errorf("respawnDelay(fails=%d) = %v, want %v", c.fails, got, c.want)
		}
	}
}

// testStormManager returns a manager with tiny backoff tunables so the tests
// exercise the full curve and cap quickly.
func testStormManager(t *testing.T) *Manager {
	t.Helper()
	m := sceneTestManager(t)
	m.BackoffBase = 20 * time.Millisecond
	m.BackoffMax = 80 * time.Millisecond
	m.MaxStartFails = 3
	return m
}

func newStormWorker(m *Manager) *worker {
	n := newNode(7, TypeJS, "u")
	w := &worker{mgr: m, n: n, bin: "arclamp-no-such-sandbox-bin"}
	n.w = w
	return w
}


func workerHasProc(w *worker) bool {
	w.cmdMu.Lock()
	defer w.cmdMu.Unlock()
	return w.proc != nil
}

// TestStartFailureBackoffCapsAtMaxFails is the core storm test: a sandbox
// that never heartbeats (uptime == 0) is respawned immediately once, then
// with growing delay, then terminal after MaxStartFails — and the generation
// stops advancing so no further forks happen.
func TestStartFailureBackoffCapsAtMaxFails(t *testing.T) {
	m := testStormManager(t)
	w := newStormWorker(m)

	// Attempt 1: first failure respawns immediately (no delay), gen bumps.
	w.armRespawn()
	if w.consecFail != 1 {
		t.Fatalf("consecFail = %d, want 1", w.consecFail)
	}
	if w.pendingStart {
		t.Fatal("immediate respawn should not be pending")
	}
	// gen advances 2 per spawned attempt: stopProcess ends the dead
	// generation, spawn starts the next (both bump; the stop bump is what
	// stands stale waitDone reports down).
	if gen := w.n.respawns(); gen != 2 {
		t.Fatalf("gen = %d, want 2", gen)
	}

	// Attempt 2: armed behind the 20ms backoff; must NOT spawn before due.
	w.armRespawn()
	if !w.pendingStart {
		t.Fatal("attempt 2 should be pending behind backoff")
	}
	if workerHasProc(w) {
		t.Fatal("spawned before backoff due")
	}
	time.Sleep(25 * time.Millisecond)
	w.maybeSpawn()
	if w.pendingStart {
		t.Fatal("due respawn did not fire")
	}
	if gen := w.n.respawns(); gen != 4 {
		t.Fatalf("gen = %d, want 4", gen)
	}

	// Attempt 3: same, 40ms backoff.
	w.armRespawn()
	time.Sleep(45 * time.Millisecond)
	w.maybeSpawn()
	if gen := w.n.respawns(); gen != 6 {
		t.Fatalf("gen = %d, want 6", gen)
	}

	// Attempt 4: consecFail == MaxStartFails -> terminal, no spawn.
	w.armRespawn()
	if w.n.getState() != StateError {
		t.Fatalf("state = %s, want %s", w.n.getState(), StateError)
	}
	if !strings.Contains(w.n.getErr(), "failed to start") {
		t.Fatalf("error = %q, want start-failure message", w.n.getErr())
	}
	if w.pendingStart || workerHasProc(w) {
		t.Fatal("terminal state still armed or holding a process")
	}
	// No further forks, ever (7 = 6 + the terminal stop's generation end).
	time.Sleep(30 * time.Millisecond)
	w.maybeSpawn()
	if gen := w.n.respawns(); gen != 7 {
		t.Fatalf("gen advanced past cap: %d, want 7", gen)
	}
}

// TestScriptChangeResetsStartFailure pins the recovery path: a script change
// (explicit user intent) cancels the backoff and spawns a fresh process even
// from the terminal error state.
func TestScriptChangeResetsStartFailure(t *testing.T) {
	m := testStormManager(t)
	w := newStormWorker(m)
	m.mu.Lock()
	m.nodes = append(m.nodes, w.n)
	m.boxes = append(m.boxes, &Mailbox{})
	m.rebuildMailboxesLocked()
	m.mu.Unlock()

	// Drive to terminal (3 fails: immediate + 2x backoff + cap).
	for i := 0; i < m.MaxStartFails+2; i++ {
		w.armRespawn()
		time.Sleep(5 * time.Millisecond)
	}
	if w.n.getState() != StateError {
		t.Fatalf("state = %s, want error after cap", w.n.getState())
	}
	genBefore := w.n.respawns()

	w.sendCmd(cmdSetScript)
	if w.drainCmds() {
		t.Fatal("unexpected cmdStop")
	}
	if w.consecFail != 0 {
		t.Fatalf("script change did not reset backoff: consecFail=%d", w.consecFail)
	}
	if w.n.getState() != StateRestarting {
		t.Fatalf("state = %s, want restarting after script change reset", w.n.getState())
	}
	if gen := w.n.respawns(); gen != genBefore+1 {
		t.Fatalf("gen = %d, want %d (fresh spawn on script change)", gen, genBefore+1)
	}
}

// TestProvenCrashRespawnsImmediately pins the differentiation: a sandbox that
// heartbeated once is proven good — its crash respawns immediately with no
// backoff and the counter resets. Only never-started sandboxes are storms.
func TestProvenCrashRespawnsImmediately(t *testing.T) {
	m := testStormManager(t)
	w := newStormWorker(m)
	w.n.uptime.Store(42) // the current process heartbeated

	w.armRespawn()
	if w.consecFail != 0 {
		t.Fatalf("consecFail = %d, want 0 (proven process resets)", w.consecFail)
	}
	if w.pendingStart {
		t.Fatal("proven crash should not be pending")
	}
	if gen := w.n.respawns(); gen != 2 {
		t.Fatalf("gen = %d, want 2 (stop+spawn, immediate respawn)", gen)
	}
}
// TestPoisonShaderCappedThenRecovers is the real-process end-to-end: a shader
// whose update() loops forever is watchdog-terminated, has no LKG to roll back
// to, and previously fork-bombed (gen 431-737 observed in soaks). With the
// #35 fix it must: reach a terminal start-failure error with no live process,
// stop advancing its generation, and recover on a script change.
func TestPoisonShaderCappedThenRecovers(t *testing.T) {
	m := realManager(t)
	m.BackoffBase = 10 * time.Millisecond
	m.BackoffMax = 40 * time.Millisecond
	m.MaxStartFails = 4
	id, err := m.AddShader("js", poisonShader, 1, "test", Initial{})
	if err != nil {
		t.Fatal(err)
	}
	cancel := runManager(t, m)
	defer cancel()

	// The poison sandbox must be capped: terminal error, no live process.
	poll(t, 15*time.Second, "poison shader never reached start-failure error", func() bool {
		return nodeState(m, id) == StateError && strings.Contains(nodeError(m, id), "failed to start")
	})
	if pid := sandboxPID(m, id); pid != -1 {
		t.Fatalf("process still alive after cap: pid %d", pid)
	}
	// Generation must stop advancing (no more forks)...
	g1 := sandboxGen(m, id)
	time.Sleep(700 * time.Millisecond)
	if g2 := sandboxGen(m, id); g2 != g1 {
		t.Fatalf("gen still advancing after cap: %d -> %d", g1, g2)
	}
	// ...and never exceed the budget: initial spawn (1) + per failed attempt
	// a stop+spawn pair (2 each, MaxStartFails attempts) + the terminal stop (1).
	budget := 1 + 2*m.MaxStartFails + 1
	if g1 > int64(budget) {
		t.Fatalf("respawn budget exceeded: gen %d, budget %d", g1, budget)
	}

	// Recovery: a script change resets the backoff and spawns a fresh process;
	// it heartbeats and state flows again.
	if !m.SetScript(id, liveShader, "test") {
		t.Fatal("SetScript failed")
	}
	poll(t, 10*time.Second, "shader did not recover after script change", func() bool {
		return nodeState(m, id) == StateRunning && uptimeOf(m, id) > 0
	})
	if ok, _ := outBoxRead(m, id); !ok {
		t.Fatal("no state flowing after recovery")
	}
}

// nodeError returns the node's reported error string ("" when none).
func nodeError(m *Manager, id int64) string {
	d, ok := m.GetShader(id)
	if !ok || d.Error == nil {
		return ""
	}
	return *d.Error
}
