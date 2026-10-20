package scene

import (
	"context"
	"fmt"
	"math/rand/v2"
	"os"
	"runtime"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

// chaos_test.go is the env-gated soak that drives a real Manager with real
// sandbox processes through continuous misbehavior: add/delete/move/mute/
// rewrite shaders, crash sandboxes, poison an update() into the watchdog
// path, and churn timers. It is skipped unless ARCLAMP_SOAK is set; `make
// soak` runs it (and `make soak-race` under -race).
//
// Poison shaders (case 7) are excluded from the health checks: a shader
// minted by AddShader has lkg="", so an execution-terminated script has
// nothing to roll back to and cycles restarting until re-scripted. A
// recovery phase re-scripts them to a good one and asserts full strict
// convergence, proving the worker machinery heals the node. Leaks — wedged
// workers that never heartbeated or respawned, unbounded respawn storms,
// and sandbox RSS creep past rssBudget —
// fail the run.

const chaosEnv = "ARCLAMP_SOAK"

// rssBudget bounds how much a single long-lived sandbox process may grow from
// its low RSS watermark over the soak. Legitimate V8 heap-ratchet and GC noise
// absorb it; a runtime leak (state retained across the update loop inside the
// sandbox's Go/V8 heap) raises the floor continuously and blows past it. The
// shaders under churn are exec'd payloads, not this test's subject — the
// memory measured is the sandbox runtime's own.
const rssBudget = 256 << 20

func chaosDuration(t *testing.T) time.Duration {
	t.Helper()
	v := os.Getenv(chaosEnv)
	if v == "" || v == "0" {
		return 0
	}
	switch v {
	case "1":
		return 20 * time.Second
	}
	d, err := time.ParseDuration(v)
	if err != nil {
		t.Fatalf("bad %s value %q: %v", chaosEnv, v, err)
	}
	return d
}

const poisonShader = `
let i = 0;
function update(prev, current_time, initial_time) {
  i++;
  while (true) { i++; }
}
`

const timerShader = `
let n = 0;
setInterval(function () { n++; }, 5);
function update(prev, current_time, initial_time) {
  return { lights: [{ id: 1, channels: { red: n % 256 } }] };
}
`

const throwerShader = `
function update(prev, current_time, initial_time) {
  throw new Error("kaboom");
}
`

const flickerShader = `
function update(prev, current_time, initial_time) {
  return { lights: [{ id: 1, channels: { red: Math.floor(Math.random() * 256) } }] };
}
`

type chaos struct {
	t   *testing.T
	m   *Manager
	rng *rand.Rand
	ids []int64
	// poison marks shaders that legitimately watchdog-cycle (lkg=""), so they
	// are excluded from the stuck/storm health rules until re-scripted.
	poison map[int64]bool
	// progressed marks a node that has heartbeated (uptime>0) or been
	// respawned (gen>0) at least once — the only "alive and advancing" signal
	// race-free to read (the worker writes lastBeat lock-free, so it is never
	// read here).
	marked       map[int64]bool
	lastGen      map[int64]int64
	restartSince map[int64]time.Time
	// RSS watermarks, tracked per sandbox generation: every heartbeat tick
	// samples each live node's sandbox RSS into low/high marks. rssGen pins
	// the generation the current marks belong to; a respawn (gen bump) is a
	// fresh process, so the marks restart there. Deletion churn kills most of
	// the seeding cohort by the end, so every node ever seen is tracked, not
	// just the original ones.
	rssLow  map[int64]uint64
	rssHigh map[int64]uint64
	rssGen  map[int64]int64
	ops     atomic.Int64
	roomSeq uint64
}

func (c *chaos) liveIDs() []int64 {
	ids := make([]int64, 0, len(c.ids))
	for _, id := range c.ids {
		if nodeState(c.m, id) != "gone" {
			ids = append(ids, id)
		}
	}
	return ids
}

func (c *chaos) randomLive() (int64, bool) {
	ids := c.liveIDs()
	if len(ids) == 0 {
		return 0, false
	}
	return ids[c.rng.IntN(len(ids))], true
}

func (c *chaos) newShader(script string, poisonous bool) {
	c.t.Helper()
	id, err := c.m.AddShader("js", script, 1+c.rng.IntN(c.m.Len()), "chaos", Initial{})
	if err != nil {
		c.t.Fatalf("AddShader: %v", err)
	}
	c.ids = append(c.ids, id)
	if poisonous {
		c.poison[id] = true
	}
	c.ops.Add(1)
}

// sampleRSS records each live node's sandbox RSS low/high watermarks, keyed
// by generation. A generation change means the process was replaced (crash
// respawn, heartbeat-timeout restart, stop): a fresh memory baseline, so the
// marks restart there. Zero RSS reads (process mid-spawn, or /proc
// unavailable) are skipped.
func (c *chaos) sampleRSS() {
	for _, id := range c.liveIDs() {
		gen := sandboxGen(c.m, id)
		rss := sandboxRSS(c.m, id)
		if gen <= 0 || rss == 0 {
			continue
		}
		if c.rssGen[id] != gen {
			c.rssGen[id] = gen
			c.rssLow[id] = rss
			c.rssHigh[id] = rss
			continue
		}
		if rss < c.rssLow[id] {
			c.rssLow[id] = rss
		}
		if rss > c.rssHigh[id] {
			c.rssHigh[id] = rss
		}
	}
}

// health checks the whole scene under the given ruleset.
//
//   - Always: a non-room node that is neither heartbeating (uptime>0) nor
//     respawning (gen>0) — i.e. a worker that never made it — is a wedge.
//   - strict: additionally, a node stuck in StateRestarting for a sustained
//     window is a stuck-respawn wedge, and a node whose generation advances
//     more than STORM_GENS within a check window without any heartbeat is a
//     respawn storm.
//
// Poison nodes are exempt from the stuck/storm rules (they cycle legitimately),
// but recovery re-scripts them and demands full strict convergence.
func (c *chaos) health(strict bool) error {
	c.m.mu.Lock()
	defer c.m.mu.Unlock()
	now := time.Now()
	for _, n := range c.m.nodes {
		if n.isRoom {
			continue
		}
		poison := c.poison[n.id]
		uptime := n.uptime.Load()
		var gen int64
		if n.w != nil {
			gen = n.w.gen.Load()
		}
		st := n.getState()
		// A node is alive once it heartbeats (uptime>0) or respawns (gen>0);
		// those are the only progress signals race-free to read (lastBeat is
		// written lock-free by the worker, so it is never read here).
		if uptime > 0 || gen > 0 {
			c.marked[n.id] = true
		}
		if strict && !poison && !c.marked[n.id] {
			return fmt.Errorf("node %d never made progress (gen=%d uptime=%d)", n.id, gen, uptime)
		}
		// Respawn storm: a healthy worker only bumps gen on a real crash/
		// heartbeat-timeout. A worker that cannot start spins it, advancing
		// gen without ever heartbeating. Only enforced under strict checks.
		if strict && !poison && uptime == 0 && gen > 0 {
			if prev, seen := c.lastGen[n.id]; seen && gen-prev > 8 {
				return fmt.Errorf("node %d respawn storm: gen %d -> %d (no heartbeat)", n.id, prev, gen)
			}
		}
		c.lastGen[n.id] = gen

		if st == StateRestarting {
			recent, seen := c.restartSince[n.id]
			if !seen {
				c.restartSince[n.id] = now
				continue
			}
			if now.Sub(recent) > 10*time.Second && (strict || !poison) {
				return fmt.Errorf("node %d stuck in StateRestarting for %v", n.id, now.Sub(recent))
			}
		} else {
			delete(c.restartSince, n.id)
		}
	}
	// Pipeline liveness: mailbox 0 (roomtone) has a stable identity and is
	// Set every pump tick; it must advance regardless of topology churn.
	if len(c.m.boxes) > 0 {
		if _, seq := c.m.boxes[0].Get(); seq <= c.roomSeq {
			return fmt.Errorf("roomtone mailbox stalled at seq %d", c.roomSeq)
		}
		_, c.roomSeq = c.m.boxes[0].Get()
	}
	return nil
}

// reconverge waits for the scene to be healthy up to d, failing on timeout
// after probing any stuck worker's process state.
func (c *chaos) reconverge(d time.Duration, strict bool, phase string) {
	c.t.Helper()
	deadline := time.Now().Add(d)
	var lastErr error
	for time.Now().Before(deadline) {
		if lastErr = c.health(strict); lastErr == nil {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	for _, n := range c.m.nodes {
		if n.isRoom || n.w == nil {
			continue
		}
		if n.uptime.Load() == 0 {
			pid := sandboxPID(c.m, n.id)
			st := "?"
			if pid > 0 {
				if b, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid)); err == nil {
					f := strings.Fields(string(b))
					if len(f) > 2 {
						st = f[2]
					}
				}
			}
			c.t.Logf("never-heartbeat node %d: procstate=%s pid=%d uptime=%d", n.id, st, pid, n.uptime.Load())
		}
	}
	c.t.Fatalf("soak did not converge after %v (%s): %v", d, phase, lastErr)
}

func runChaos(t *testing.T, d time.Duration) {
	t.Helper()
	base := runtime.NumGoroutine()
	m := realManager(t)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	done := make(chan struct{})
	go func() {
		m.Run(ctx)
		close(done)
	}()
	time.Sleep(50 * time.Millisecond) // let Run set m.ctx before AddShader

	c := &chaos{
		poison:       map[int64]bool{},
		marked:       map[int64]bool{},
		lastGen:      map[int64]int64{},
		restartSince: map[int64]time.Time{},
		rssLow:       map[int64]uint64{},
		rssHigh:      map[int64]uint64{},
		rssGen:       map[int64]int64{},
	}
	c.t = t
	c.m = m
	c.rng = rand.New(rand.NewPCG(rand.Uint64(), rand.Uint64()))

	// Seed a variety of shaders.
	for range 8 {
		c.newShader(flickerShader, false)
	}
	c.newShader(timerShader, false)
	c.reconverge(8*time.Second, true, "seeding")
	c.sampleRSS()

	heartbeat := time.NewTicker(2 * time.Second)
	defer heartbeat.Stop()
	deadline := time.Now().Add(d)

	for time.Now().Before(deadline) {
		select {
		case <-heartbeat.C:
			if err := c.health(false); err != nil {
				t.Fatalf("mid-soak divergence: %v", err)
			}
			c.sampleRSS()
		default:
		}

		id, ok := c.randomLive()
		switch c.rng.IntN(8) {
		case 0: // add (capped to hold footprint bounded)
			if len(c.liveIDs()) < 14 {
				c.newShader(flickerShader, false)
			}
		case 1: // delete
			if ok {
				c.m.DeleteShader(id)
				c.ops.Add(1)
			}
		case 2: // rewrite -> LKG budget
			if ok {
				c.m.SetScript(id, timerShader, "chaos")
				c.ops.Add(1)
			}
		case 3: // rewrite -> error + rollback
			if ok {
				c.m.SetScript(id, throwerShader, "chaos")
				c.ops.Add(1)
			}
		case 4: // move
			if ok {
				c.m.MoveShader(id, 1+c.rng.IntN(m.Len()))
				c.ops.Add(1)
			}
		case 5: // mute / unmute
			if ok {
				c.m.SetMuted(id, c.rng.IntN(2) == 0)
				c.ops.Add(1)
			}
		case 6: // crash the sandbox
			if pid := sandboxPID(m, id); pid > 0 {
				_ = syscall.Kill(pid, syscall.SIGKILL)
				c.ops.Add(1)
			}
		case 7: // poison : watchdog-cycle, capped
			poisons := 0
			for p := range c.poison {
				if nodeState(m, p) != "gone" {
					poisons++
				}
			}
			if poisons < 2 {
				c.newShader(poisonShader, true)
			}
		}
		time.Sleep(time.Duration(c.rng.IntN(25)+5) * time.Millisecond)
	}

	// Recovery: re-script poisons to a good one, then require strict health.
	for id := range c.poison {
		if nodeState(m, id) != "gone" {
			if !m.SetScript(id, flickerShader, "recovery") {
				t.Fatalf("recovery SetScript(%d) failed", id)
			}
		}
	}
	c.reconverge(45*time.Second, true, "recovery")

	// Memory: a tracked sandbox process must not creep from its low RSS
	// watermark past the budget. Compare the high watermark plus one fresh
	// read so the 45s recovery window is included; entries whose process was
	// replaced after the last sample exit via the gen filter.
	var worst uint64
	for id, lo := range c.rssLow {
		if sandboxGen(c.m, id) != c.rssGen[id] {
			continue
		}
		hi := c.rssHigh[id]
		if cur := sandboxRSS(c.m, id); cur > hi {
			hi = cur
		}
		if hi-lo > rssBudget {
			t.Fatalf("sandbox %d RSS creep: %d -> %d bytes over budget %d", id, lo, hi, rssBudget)
		}
		if hi-lo > worst {
			worst = hi - lo
		}
	}
	if len(c.rssLow) > 0 {
		t.Logf("worst sandbox RSS growth over soak: %d bytes", worst)
	}

	// Goroutine drift before teardown: ~3 per live worker.
	live := len(c.liveIDs())
	if g := runtime.NumGoroutine(); g > live*4+30 {
		t.Fatalf("goroutine drift: %d now vs %d live (budget %d)", g, live, live*4+30)
	}

	cancel()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		buf := make([]byte, 1<<20)
		nr := runtime.Stack(buf, true)
		t.Logf("teardown stall stacks:\n%s", buf[:nr])
		t.Fatal("manager did not shut down after soak")
	}
	if _, ok := goroutinesSettled(t, base, 20); !ok {
		t.Fatalf("goroutine leak after soak: %d > base %d + 20", runtime.NumGoroutine(), base)
	}
}

func TestChaosSoak(t *testing.T) {
	d := chaosDuration(t)
	if d == 0 {
		t.Skipf("%s not set; soak skipped (run `make soak`)", chaosEnv)
	}
	runChaos(t, d)
}
