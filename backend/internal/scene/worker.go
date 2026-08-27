// Package scene orchestrates the sandbox subprocesses: feed each node's
// input mailbox to its sandbox stdin, ingest stdout back into the output
// mailbox, monitor heartbeats, and heal on failure (§8).
package scene

import (
	"context"
	"io"
	"os/exec"
	"sync"
	"sync/atomic"
	"time"

	"arclamp/internal/codec"
)

type workerCmd int

const (
	cmdSetScript workerCmd = iota // re-send the current script
	cmdRestart                    // respawn the sandbox process
	cmdStop                       // stop the worker (node removed / shutdown)
	cmdBeat                       // master pump beat: push latest state now
)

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
}

func newWorker(mgr *Manager, n *node) *worker {
	return &worker{
		mgr:    mgr,
		n:      n,
		bin:    mgr.sandboxBin,
		frames: make(chan codec.Frame, 64),
		ctrl:   make(chan struct{}, 1),
		done:   make(chan struct{}),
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
	// beatPushed tracks whether a cmdBeat has been serviced this drain batch,
	// so a burst of beats queued while the run loop was busy (e.g. wedged in a
	// slow write) coalesce into one push: the mailbox is latest-value, so the
	// intermediate beats carry nothing new and a single latest push per batch
	// is sufficient. Structural commands (restart/set-script/stop) still reset
	// the batch, so they never get coalesced away.
	beatPushed := false
	for {
		w.qmu.Lock()
		if len(w.pending) == 0 {
			w.qmu.Unlock()
			return stopped
		}
		c := w.pending[0]
		w.pending = w.pending[1:]
		w.qmu.Unlock()
		switch c {
		case cmdSetScript:
			beatPushed = false
			w.spawnSendScript()
		case cmdRestart:
			beatPushed = false
			w.stopProcess()
			w.spawn()
			w.spawnSendScript()
		case cmdBeat:
			if beatPushed {
				continue
			}
			// Master beat: the pump drives rendering. Push the latest input
			// state to the sandbox even if unchanged — the STATE frame IS the
			// render trigger for the sandbox's master-aligned clock.
			beatPushed = true
			w.pushState()
		case cmdStop:
			w.stopGracefully()
			return true
		}
	}
}

// pushState writes the current input mailbox to the sandbox when it changed.
// A muted sandbox still receives fresh input so it keeps executing (§8.1, its
// output is discarded downstream); mute is a pipeline switch, not a pause.
func (w *worker) pushState() {
	n := w.n
	in := n.in.Load()
	if in == nil {
		return
	}
	st, seq := in.Get()
	if st == nil {
		return
	}
	// Skip frames only counts real mid-run coalescing: the first push after
	// spawn starts with lastPushed=0, so the mailbox may already have advanced
	// during startup — that cold-start gap is not a pipeline drop.
	var skip uint64
	if w.lastPushed != 0 && seq > w.lastPushed+1 {
		skip = seq - w.lastPushed - 1
	}
	w.lastPushed = seq
	w.lastPushAt = time.Now()
	w.mgr.probePush(w.n.id, skip, w.lastPushAt, st.InitialTime)
	packed, err := w.mgr.packState(st)
	if err != nil {
		return
	}
	w.write(codec.TypeState, packed)

}

func (w *worker) run(ctx context.Context) {
	defer close(w.done)
	defer w.mgr.wg.Done()
	w.spawn()
	w.spawnSendScript()
	// Master-beat model: there is no per-node render clock. The pump sends a
	// cmdBeat to this worker every pumpInterval; the select wakes at master
	// cadence and each beat pushes the latest state (the STATE frame is the
	// sandbox's render trigger). Heartbeat watchdog runs on every wake (≈ each
	// beat), ample for the 3s TTL.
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
			w.stopProcess()
			w.spawn()
			w.spawnSendScript()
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
		return
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		w.mgr.Logger.Error("sandbox stdout pipe", "shader", w.n.id, "err", err)
		stdin.Close()
		return
	}
	gen := w.gen.Add(1)
	if err := cmd.Start(); err != nil {
		w.mgr.Logger.Error("start sandbox", "shader", w.n.id, "err", err)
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
	case codec.TypeHello:
		// Sandbox ready; script already pushed at spawn.
	}
}
