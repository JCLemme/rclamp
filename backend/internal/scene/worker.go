// Package scene orchestrates the sandbox subprocesses: feed each node's
// input mailbox to its sandbox stdin, ingest stdout back into the output
// mailbox, monitor heartbeats, and heal on failure (§8).
package scene

import (
	"context"
	"fmt"
	"io"
	"os/exec"
	"sync"
	"sync/atomic"
	"time"

	"arclamp/internal/codec"
	"arclamp/internal/state"
)

type workerCmd int

const (
	cmdSetScript workerCmd = iota // re-send the current script
	cmdRestart                    // respawn the sandbox process
	cmdStop                       // stop the worker (node removed / shutdown)
	cmdTick                       // a frame passed: check the heartbeat, fire a due respawn
	cmdRender                     // render renderReq (the chain, manager.go)
)

// renderReq is a render the chain asked for: an input (and its mailbox
// sequence, for the jitter probe), and the frame (ms) to render it for.
type renderReq struct {
	in    *state.State
	seq   uint64
	frame int64
}

// sandboxWriteTimeout bounds a single write to the sandbox's stdin pipe. If
// the sandbox wedges and stops draining stdin, a blocking write would hold
// the worker forever and freeze the whole scene upstream; instead we kill
// the sandbox so the blocked write unblocks (EPIPE) and the process exit
// triggers a respawn via onSandboxExit. A single bad sandbox must never
// take down the entire light pipeline.
const sandboxWriteTimeout = 2 * time.Second

// worker drives one sandbox subprocess for a shader node: it feeds the node's
// input mailbox to the sandbox stdin and ingests stdout back into the output
// mailbox, monitoring heartbeats and healing on failure.
type worker struct {
	mgr *Manager
	n   *node

	bin    string
	frames chan codec.Frame
	ctrl   chan struct{} // cap-1 wake signal; commands live in pending
	done   chan struct{}

	// pending is a lossless, deadlock-free command queue: sendCmd appends
	// under qmu and wakes the run loop (never blocking on a full channel or a
	// held Manager lock), and the run loop drains it. Fixes item 27's
	// drop-on-full, which could swallow a cmdRestart and strand a dead node.
	qmu     sync.Mutex
	pending []workerCmd
	// render is the render cmdRender writes; the chain asks for one at a
	// time (node.renderFrame), so there's never a second waiting. Under qmu.
	render *renderReq

	// evalQ holds evals (eval.go) waiting for the run loop; dispatchEvals
	// drains it, same ownership as pending, and evalPending tracks the ones
	// written to the current process, keyed by wire id (evalSeq, never reused
	// within a worker so a replaced process's late answer matches nothing).
	evalQ       []*evalReq
	evalPending map[uint32]*evalReq
	evalSeq     uint32
	// frameEvalQ holds scheduled evals (Tx.EvalForFrame), each for a frame:
	// written just ahead of that frame's RENDER, so the sandbox runs it
	// before rendering the frame (§10.1). Under qmu. pushedFrame is the
	// frame of the last RENDER written (run loop only).
	frameEvalQ  []*evalReq
	pushedFrame int64

	cmdMu    sync.Mutex
	proc     *exec.Cmd
	stdin    io.WriteCloser
	procExit chan struct{} // closed when the current process's wait goroutine exits
	gen      atomic.Int64  // bumped on every stop/spawn so stale waiters stand down

	lastBeat   time.Time
	lastPushed uint64
	lastPushAt time.Time

	// lastHeartbeatSpawn is the last time we respawned due to a heartbeat
	// timeout. It cooldowns that recovery path: a freshly spawned sandbox needs
	// ~1 s to send its first STATUS, so without a cooldown the run loop's 10 ms
	// tick would keep re-triggering the timeout -- killing the new (healthy)
	// process before it can heartbeat, forever. After a respawn we wait a full
	// heartbeat window before considering the node dead again.
	lastHeartbeatSpawn time.Time

	// Respawn pacing (clean-todo #35): stops the unbounded fork storm when a
	// sandbox cannot start (watchdog-terminated poison script with no LKG, or
	// startup stalled past sandboxWriteTimeout). All mutation happens on the
	// run-loop goroutine — drainCmds, the heartbeat check, and handleFrame.
	// consecFail counts consecutive failed starts (a start "succeeds" once the
	// process sends its first STATUS); nextRespawn is when the pending spawn
	// becomes due; pendingStart is true while a respawn is armed but not yet
	// fired (proc == nil).
	consecFail   int
	nextRespawn  time.Time
	pendingStart bool

	// loaded says how the first script load went (a LOADED frame, or no
	// process to load it), for PrepareShader, which waits on it. Cap 1 and
	// written without blocking, so later loads (reloads, respawns) are dropped.
	loaded chan loadResult
	// rendered is signalled, without blocking, each time a render the chain
	// asked for comes back: PrepareShader's warm-up renders wait on it.
	rendered chan struct{}
}

func newWorker(mgr *Manager, n *node) *worker {
	return &worker{
		mgr:      mgr,
		n:        n,
		bin:      mgr.sandboxBin,
		frames:   make(chan codec.Frame, 64),
		ctrl:     make(chan struct{}, 1),
		done:     make(chan struct{}),
		loaded:   make(chan loadResult, 1),
		rendered: make(chan struct{}, 1),
	}
}

// sendRender asks for a render of in for frame; the chain has already marked
// the shader rendering (node.renderFrame).
func (w *worker) sendRender(in *state.State, seq uint64, frame int64) {
	w.qmu.Lock()
	w.render = &renderReq{in: in, seq: seq, frame: frame}
	w.qmu.Unlock()
	w.sendCmd(cmdRender)
}

// reportLoaded hands a load result to PrepareShader, if nothing has yet.
func (w *worker) reportLoaded(res loadResult) {
	select {
	case w.loaded <- res:
	default:
	}
}

func startWorker(mgr *Manager, n *node) {
	w := newWorker(mgr, n)
	n.w = w
	mgr.wg.Add(1)
	go w.run(mgr.ctx)
}

func (w *worker) sendCmd(c workerCmd) {
	w.qmu.Lock()
	w.pending = append(w.pending, c)
	w.qmu.Unlock()
	// Non-blocking wake: if the signal slot is already full the run loop is
	// already awake and will drain the queue.
	select {
	case w.ctrl <- struct{}{}:
	default:
	}
}

// drainCmds processes every queued command and reports whether the worker was
// told to stop (which requires the run loop to exit). The Manager lock is
// never held here, so a queue can always make progress.
func (w *worker) drainCmds() (stopped bool) {
	for {
		w.qmu.Lock()
		if len(w.pending) == 0 {
			w.qmu.Unlock()
			break
		}
		c := w.pending[0]
		w.pending = w.pending[1:]
		w.qmu.Unlock()
		switch c {
		case cmdSetScript:
			// A script change is explicit user intent: cancel any start-failure
			// backoff and give the new script a fresh attempt immediately. When
			// the process is gone (capped/error), spawn a new one; otherwise
			// re-send to the live process (in-place reload).
			w.consecFail = 0
			w.nextRespawn = time.Time{}
			w.pendingStart = false
			if w.proc == nil {
				w.n.setState(StateRestarting)
				w.spawn()
				w.spawnSendScript()
			} else {
				w.spawnSendScript()
			}
		case cmdRestart:
			w.armRespawn()
		case cmdTick:
			// Nothing to do but wake: the heartbeat check after this drain
			// and maybeSpawn below run on every wake.
		case cmdRender:
			w.qmu.Lock()
			req := w.render
			w.render = nil
			w.qmu.Unlock()
			if req != nil {
				// Scheduled evals for this frame (or one before) go first.
				w.dispatchFrameEvals(req.frame)
				w.pushRender(req)
			}
		case cmdStop:
			w.stopGracefully()
			return true
		}
	}
	// A scheduled eval whose frame has had its render, or that no render
	// came for (a shader that isn't rendering: erroring, restarting), goes
	// now rather than waiting on one.
	w.dispatchFrameEvals(max(w.pushedFrame, time.Now().UnixMilli()-2*frameInterval.Milliseconds()))
	// Evals ride the same wake as commands; ordered after them, so a script
	// change is written (and replays) before any new statement runs.
	w.dispatchEvals()
	// Fire any respawn whose backoff came due while the queue drained (or
	// earlier — no processes exist to wake us otherwise). Called every frame
	// (cmdTick), so a pending spawn lands on the first frame past its due time.
	w.maybeSpawn()
	return stopped
}

// respawnDelay is the pure backoff curve for clean-todo #35: the delay before
// the next spawn attempt given `fails` consecutive failed starts so far.
// fails >= maxFails is terminal (-1): stop retrying and surface the failure.
// fail 0 -> immediate (the first crash is a normal respawn, not a storm yet);
// then base, 2×base, ... capped at max; maxFails bounds the retry budget.
func respawnDelay(base, max time.Duration, maxFails, fails int) time.Duration {
	if fails >= maxFails {
		return -1
	}
	if fails == 0 {
		return 0
	}
	d := base << min(fails-1, 6)
	if d > max {
		d = max
	}
	return d
}

// scheduleRespawn applies the backoff policy and returns the delay before the
// next attempt (-1 = terminal). A sandbox that has ever heartbeated is proven
// good; its crash respawns immediately and resets the counter — only a
// sandbox that never starts (uptime == 0) is a potential storm.
func (w *worker) scheduleRespawn() time.Duration {
	if w.n.uptime.Load() > 0 {
		w.consecFail = 0
		w.pendingStart = false
		w.nextRespawn = time.Time{}
		return 0
	}
	d := respawnDelay(w.mgr.BackoffBase, w.mgr.BackoffMax, w.mgr.MaxStartFails, w.consecFail)
	if d < 0 {
		return -1
	}
	w.consecFail++
	w.nextRespawn = time.Now().Add(d)
	return d
}

// armRespawn is the single gate for every respawn-after-failure path (crash
// exit via cmdRestart, heartbeat timeout): kill any current process, run the
// backoff policy, and spawn now if due (otherwise a later beat fires it).
func (w *worker) armRespawn() {
	w.stopProcess() // gen bump; clears proc and the ports cache
	w.n.setState(StateRestarting)
	if w.scheduleRespawn() < 0 {
		w.enterStartFailure()
		return
	}
	w.pendingStart = true
	w.maybeSpawn()
}

// maybeSpawn fires a pending respawn once its backoff is due. No-op when
// nothing is armed or the due time has not arrived; the run loop calls it on
// every beat, so response time after due is one pump interval.
func (w *worker) maybeSpawn() {
	if !w.pendingStart {
		return
	}
	if time.Now().Before(w.nextRespawn) {
		return
	}
	w.pendingStart = false
	w.nextRespawn = time.Time{}
	w.spawn()
	w.spawnSendScript()
}

// enterStartFailure is the terminal cap: after MaxStartFails consecutive
// no-heartbeat starts, stop retrying and report a persistent error. The node
// is bridged by the pump (StateError), so downstream keeps flowing and the
// failure is visible on GET /v1/scene and /v1/shader/{id} — and any script
// change resets it (cmdSetScript), which is the intended recovery.
func (w *worker) enterStartFailure() {
	w.pendingStart = false
	w.nextRespawn = time.Time{}
	m := w.mgr
	m.mu.Lock()
	w.n.setErr(fmt.Sprintf("sandbox failed to start %d times; not retrying until script change", w.mgr.MaxStartFails))
	w.n.setState(StateError)
	m.mu.Unlock()
	m.Logger.Warn("sandbox failed to start; not retrying", "shader", w.n.id, "max_fails", w.mgr.MaxStartFails)
}

// pushRender writes a render the chain asked for to the sandbox: RENDER, the
// input and the frame it's for. With no process to write to, the shader isn't
// rendering after all, and the chain moves on without it.
func (w *worker) pushRender(req *renderReq) {
	n := w.n
	if w.proc == nil {
		n.renderFrame.CompareAndSwap(req.frame, 0)
		return
	}
	// Skip frames only counts real mid-run coalescing: the first push after
	// spawn starts with lastPushed=0, so the mailbox may already have advanced
	// during startup — that cold-start gap is not a pipeline drop.
	var skip uint64
	if w.lastPushed != 0 && req.seq > w.lastPushed+1 {
		skip = req.seq - w.lastPushed - 1
	}
	w.lastPushed = req.seq
	w.lastPushAt = time.Now()
	w.mgr.probePush(n.id, skip, w.lastPushAt, req.in.InitialTime)
	packed, err := w.mgr.packState(req.in)
	if err != nil {
		n.renderFrame.CompareAndSwap(req.frame, 0)
		return
	}
	w.write(codec.TypeRender, codec.RenderPayload(req.frame, packed))
	w.pushedFrame = req.frame
}

func (w *worker) run(ctx context.Context) {
	defer close(w.done)
	defer w.mgr.wg.Done()
	w.spawn()
	w.spawnSendScript()
	// There is no per-node render clock: the chain (manager.go) asks for each
	// render (cmdRender, a RENDER frame to the sandbox), and the pump wakes
	// every worker each frame (cmdTick). The heartbeat watchdog runs on every
	// wake (≈ each frame), ample for the 3s TTL.
	for {
		select {
		case <-ctx.Done():
			w.stopGracefully()
			return
		case <-w.ctrl:
			if w.drainCmds() {
				return // cmdStop: worker torn down
			}
		case fr := <-w.frames:
			w.handleFrame(fr)
		}
		if !w.lastBeat.IsZero() && time.Since(w.lastBeat) > w.mgr.HKTTL &&
			time.Since(w.lastHeartbeatSpawn) > w.mgr.HKTTL {
			w.mgr.Logger.Warn("sandbox heartbeat timeout", "shader", w.n.id)
			w.lastHeartbeatSpawn = time.Now()
			w.armRespawn()
		}
	}
}

func (w *worker) write(t byte, p []byte) {
	w.cmdMu.Lock()
	stdin := w.stdin
	proc := w.proc
	w.cmdMu.Unlock()
	if stdin == nil {
		return
	}
	// Bound the write: if the sandbox isn't draining stdin the pipe would block
	// forever and stall the run loop (and thus the whole scene pump). Kill the
	// sandbox so the write unblocks on EPIPE and the exit respawns it. We do not
	// hold cmdMu across the write so this kill callback (and heartbeat recovery)
	// always make progress. All write() callers are on the run-loop goroutine,
	// so frames stay serialized on the pipe.
	kill := time.AfterFunc(sandboxWriteTimeout, func() {
		if proc != nil && proc.Process != nil {
			_ = proc.Process.Kill()
		}
	})
	defer kill.Stop()
	_ = codec.WriteFrame(stdin, t, p)
}

// spawnSendScript pushes SET_LAYOUT (never changes) + SET_SCRIPT.
func (w *worker) spawnSendScript() {
	w.write(codec.TypeSetLayout, w.mgr.layoutRawBytes())
	m := w.mgr
	m.mu.Lock()
	payload := m.scriptPayload(w.n)
	m.mu.Unlock()
	w.write(codec.TypeSetScript, payload)
}

func (w *worker) spawn() {
	w.mgr.Logger.Info("spawn sandbox", "shader", w.n.id)
	cmd := exec.Command(w.bin)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		w.mgr.Logger.Error("sandbox stdin pipe", "shader", w.n.id, "err", err)
		w.reportLoaded(loadResult{noProcess: true, msg: err.Error()})
		return
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		w.mgr.Logger.Error("sandbox stdout pipe", "shader", w.n.id, "err", err)
		stdin.Close()
		w.reportLoaded(loadResult{noProcess: true, msg: err.Error()})
		return
	}
	gen := w.gen.Add(1)
	// The uptime belongs to the process that reports it: a fresh process has
	// never heartbeated, so uptime resets here (a stale value from the dead
	// predecessor would otherwise mark a start-failing sandbox "proven" and
	// defeat the #35 backoff).
	w.n.uptime.Store(0)
	// Nor is a fresh process rendering anything the chain asked of the last.
	w.n.renderFrame.Store(0)
	if err := cmd.Start(); err != nil {
		w.mgr.Logger.Error("start sandbox", "shader", w.n.id, "err", err)
		w.reportLoaded(loadResult{noProcess: true, msg: err.Error()})
		return
	}
	procExit := make(chan struct{})
	w.cmdMu.Lock()
	w.proc = cmd
	w.stdin = stdin
	w.procExit = procExit
	w.cmdMu.Unlock()
	go w.readLoop(stdout)
	go w.waitDone(cmd, gen, procExit)
}

func (w *worker) readLoop(r io.Reader) {
	for {
		fr, err := codec.ReadFrame(r)
		if err != nil {
			return
		}
		select {
		case w.frames <- fr:
		case <-w.done:
			return
		}
	}
}

// waitDone reports an unexpected sandbox exit for the *current* generation.
// A closed stdin or explicit stop/restart bumps the generation and nulls this
// report, so a torn-down node never respawns.
func (w *worker) waitDone(c *exec.Cmd, gen int64, exit chan struct{}) {
	_ = c.Wait()
	close(exit)
	if w.gen.Load() != gen {
		return // superseded by a newer spawn / a stop
	}
	select {
	case <-w.done:
		return // worker is tearing down deliberately
	default:
	}
	w.mgr.onSandboxExit(w.n)
}

// stopGracefully ends the current process: close stdin (EOF quits the
// sandbox), wait up to StopGrace, then SIGKILL.
func (w *worker) stopGracefully() {
	w.gen.Add(1)
	w.cmdMu.Lock()
	proc := w.proc
	stdin := w.stdin
	exit := w.procExit
	w.proc = nil
	w.stdin = nil
	w.procExit = nil
	w.cmdMu.Unlock()
	w.failEvals()
	if proc == nil || proc.Process == nil {
		if stdin != nil {
			_ = stdin.Close()
		}
		return
	}
	if stdin != nil {
		_ = stdin.Close()
	}
	if exit != nil {
		select {
		case <-exit:
			return
		case <-time.After(w.mgr.StopGrace):
			_ = proc.Process.Kill()
			<-exit
		}
	}
}

// stopProcess kills the current process immediately and drops it. Used for
// restarts and heartbeat timeouts where a fresh process takes over at once.
func (w *worker) stopProcess() {
	w.gen.Add(1)
	w.cmdMu.Lock()
	if w.proc != nil && w.proc.Process != nil {
		_ = w.proc.Process.Kill()
	}
	w.proc = nil
	w.stdin = nil
	w.procExit = nil
	w.cmdMu.Unlock()
	w.failEvals()
	// The process is (or is about to be) gone; its sockets died with it, and
	// any render it was doing.
	w.n.ports.Store(nil)
	w.n.renderFrame.Store(0)
}

func (w *worker) handleFrame(f codec.Frame) {
	n := w.n
	switch f.Type {
	case codec.TypeStateResp:
		if !w.lastPushAt.IsZero() {
			w.mgr.probeUpdate(w.n.id, time.Since(w.lastPushAt))
		}
		w.mgr.handleStateResp(n, f.Payload)
	case codec.TypeStatus:
		w.lastBeat = time.Now()
		if up, tickMs, _, err := codec.ParseStatus(f.Payload); err == nil {
			n.uptime.Store(uint64(up))
			w.mgr.probeSandboxAvg(w.n.id, tickMs)
		}
		// A shader that errored still heartbeats (the STATUS path is
		// independent of `failed`), so don't let a ≤1 s-away heartbeat
		// un-bridge it back to "running" (§8.1/§8.2). A fresh STATE_RESP is
		// the recovery signal that lifts the error state.
		if n.getState() != StateError {
			n.setState(StateRunning)
		}
	case codec.TypeError:
		w.mgr.handleError(n, string(f.Payload))
	case codec.TypeLog:
		w.mgr.Logger.Info("shader", "shader", n.id, "log", string(f.Payload))
		level, text := consoleLine(string(f.Payload))
		n.logs.add(level, text, time.Now())
	case codec.TypeSockets:
		w.mgr.handleSockets(n, f.Payload)
	case codec.TypeHello:
		// Sandbox ready; script already pushed at spawn.
	case codec.TypeEvalResp:
		w.handleEvalResp(f.Payload)
	case codec.TypeLoaded:
		// After any ERROR for the same script (the sandbox sends that first),
		// so a setup failure has already marked the shader errored.
		if outcome, msg, err := codec.ParseLoaded(f.Payload); err == nil {
			w.reportLoaded(loadResult{outcome: outcome, msg: msg})
		}
	}
}
