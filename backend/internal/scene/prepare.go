package scene

import (
	"fmt"
	"time"

	"arclamp/internal/codec"
)

// A shader started before it goes in. PrepareShader starts the shader's
// sandbox and waits for its script to load while the shader is still outside
// the scene: it has no input and the chain doesn't reach it, so once its
// setup has run (and a few warm-up renders, warmUp) the sandbox waits.
// Tx.AddPrepared then puts it in, which is only bookkeeping, and the shader
// renders in the first chain after, instead of after a cold start (hundreds
// of ms on the Pi, with the room's output held meanwhile). Its setup runs
// when it's prepared, however long before it goes in: a scheduled create
// prepares on arrival.

// loadResult is how a worker's first script load went.
type loadResult struct {
	outcome   uint8 // codec.Loaded*
	msg       string
	noProcess bool // no sandbox process could be started to load it
}

// CompileError is a script PrepareShader's sandbox couldn't compile.
type CompileError struct{ Msg string }

func (e *CompileError) Error() string { return "script failed to compile: " + e.Msg }

// PreparedShader is a shader whose sandbox is started but which isn't in the
// scene: put it in with Tx.AddPrepared, or stop it with Discard.
type PreparedShader struct {
	m *Manager
	n *node
	// settled is set once the shader is added or discarded; Manager lock.
	settled bool
}

// PrepareShader starts a shader's sandbox and returns once the script has
// loaded, or failed to set up (the shader then goes in errored, as a cold
// start would leave it), or there's no process to load it, or PrepareWait
// has passed (it goes on starting). Only a script that doesn't compile is an
// error, a *CompileError, and its sandbox is stopped. It's masked and muted
// as initial says from the start, so it goes in that way: from its first
// frame in the scene it changes only what it may.
func (m *Manager) PrepareShader(typ, script, user string, initial Initial) (*PreparedShader, error) {
	if typ != TypeJS {
		return nil, fmt.Errorf("unsupported shader type %q (only %q can be created)", typ, TypeJS)
	}
	m.mu.Lock()
	n := newNode(m.nextID, typ, user)
	m.nextID++
	n.setScript(script)
	m.setMask(n, initial.Mask)
	n.muted.Store(initial.Muted)
	startWorker(m, n)
	m.prepared[n] = struct{}{}
	m.mu.Unlock()
	p := &PreparedShader{m: m, n: n}

	wait := time.NewTimer(m.PrepareWait)
	defer wait.Stop()
	select {
	case res := <-n.w.loaded:
		switch {
		case res.noProcess:
			m.Logger.Warn("prepared shader has no sandbox", "shader", n.id, "err", res.msg)
		case res.outcome == codec.LoadedCompile:
			p.Discard()
			return nil, &CompileError{Msg: res.msg}
		case res.outcome == codec.LoadedOK:
			m.warmUp(n)
		}
	case <-wait.C:
		m.Logger.Warn("prepared shader still loading; adding it anyway", "shader", n.id, "waited", m.PrepareWait)
	case <-n.w.done:
	}
	return p, nil
}

// warmRenderWait is how long a warm-up render may take before warming up
// stops.
const warmRenderWait = 250 * time.Millisecond

// warmUp renders a prepared shader WarmRenders times, from the top of the
// scene, output dropped: V8 compiles its update() properly, and the chain
// knows what its renders cost before it goes in (chain.go), as it would had
// the shader been in for long. Its cost starts as the last, warmest render's.
func (m *Manager) warmUp(n *node) {
	if m.WarmRenders <= 0 {
		return
	}
	var last time.Duration
	for range m.WarmRenders {
		m.mu.Lock()
		in, seq, _ := m.boxes[len(m.boxes)-1].GetFor()
		m.mu.Unlock()
		if in == nil {
			return
		}
		start := time.Now()
		if !m.startRender(n, in, seq, start.UnixMilli()) {
			return
		}
		select {
		case <-n.w.rendered:
			if n.getState() == StateError {
				return // update() threw: no more renders are coming
			}
			last = time.Since(start)
		case <-time.After(warmRenderWait):
			n.renderFrame.Store(0)
			return
		case <-n.w.done:
			return
		}
	}
	n.renderCost.Store(int64(last))
}

// ID is the shader's id, in the scene once it's added.
func (p *PreparedShader) ID() int64 { return p.n.id }

// Discard stops a prepared shader that won't go in. A no-op once it has been
// added or discarded.
func (p *PreparedShader) Discard() {
	m := p.m
	m.mu.Lock()
	defer m.mu.Unlock()
	if p.settled {
		return
	}
	p.settled = true
	delete(m.prepared, p.n)
	p.n.w.sendCmd(cmdStop)
	p.n.logs.close()
}

// addPreparedLocked is Tx.AddPrepared.
func (m *Manager) addPreparedLocked(p *PreparedShader, position int) (int64, bool) {
	if p.m != m || p.settled {
		return 0, false
	}
	p.settled = true
	delete(m.prepared, p.n)
	// To anyone looking at the scene, it was created when it went in.
	now := time.Now().UTC().Format(time.RFC3339)
	p.n.createdAt, p.n.modifiedAt = now, now
	m.insertLocked(p.n, position)
	return p.n.id, true
}
