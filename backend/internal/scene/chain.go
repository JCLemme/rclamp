package scene

import (
	"time"

	"arclamp/internal/state"
)

// The chain: how a frame is made (§8.2). Frames are on a fixed grid, one every
// frameInterval of the wall clock, and each is made during the frame before
// it. At a frame's start (frame) the pump sends the top of the scene to the
// sinks: the frame made during the last one. Then it applies what's scheduled
// for the next frame (the frame hook), sets the roomtone for it, and starts
// the chain that makes it. The bottom shader renders for the next frame's
// time, and each shader, once it's done, starts the one above it on its
// output (handleStateResp), so a change anywhere in the scene reaches the top
// within that one frame.
//
// A shader that's already rendering isn't started again: the chain stops
// there. At the next frame's start the shader above one still rendering an
// older frame starts anyway, from what that shader made last, so a slow render
// holds up the shaders above it by one frame at most. A shader whose renders,
// with those below it in its chain, wouldn't fit in a frame is async: it
// starts at every frame's start from what the shader below made last, as
// PipeWire's async nodes do, so it can't hold up the chain at all, at the cost
// of a frame of latency for what's below it. Muted, errored and restarting
// shaders pass their input straight through.
//
// A frame the top didn't make in time isn't sent again: the sinks keep the
// last one, and the frame counts as held (FrameStats).

const (
	frameInterval = pumpInterval
	// chainBudget is how long the renders in one chain may take, by their
	// smoothed cost, before the next shader goes async; the rest of the frame
	// is slack for the pipes and the schedulers.
	chainBudget = 7 * time.Millisecond
	// syncBudget is the chain an async shader has to fit back into before it
	// rejoins, so a shader near the line doesn't flip every frame.
	syncBudget = chainBudget * 8 / 10
	// stuckRender is when the chain stops waiting on a render. The sandbox's
	// watchdog ends any update() at 100 ms, so a render this old was lost
	// (eaten by a reload, say).
	stuckRender = 250 * time.Millisecond
	// costWeight is how far one render's time moves a shader's smoothed cost.
	costWeight = 0.1
	// heldLogEvery spaces out the log line about held frames.
	heldLogEvery = 5 * time.Second
)

// FrameFor is the first frame at or after t: the frame a change due at t is
// first seen in.
func FrameFor(t time.Time) time.Time {
	step := int64(frameInterval)
	ns := t.UnixNano()
	return time.Unix(0, (ns+step-1)/step*step)
}

// LandsIn is the frame a change due at due, handed to the frame hook at now,
// is first seen in: FrameFor(due), unless the chain that makes that frame has
// already started, and then the frame the next chain makes.
func LandsIn(due, now time.Time) time.Time {
	step := int64(frameInterval)
	earliest := time.Unix(0, (now.UnixNano()/step+2)*step)
	if f := FrameFor(due); f.After(earliest) {
		return f
	}
	return earliest
}

// SetFrameHook installs fn, which the pump calls at every frame's start, under
// the scene lock and before the chain starts, with the frame that chain makes:
// what fn changes through tx is in that frame. fn returns a function to run
// once the lock is released (audit lines, say), or nil.
func (m *Manager) SetFrameHook(fn func(tx *Tx, frame time.Time) func()) {
	m.mu.Lock()
	m.frameHook = fn
	m.mu.Unlock()
}

// FrameStats is how the chain is keeping up: frames the top of the scene
// didn't make in time, since boot, and the last of them (RFC 3339, "" for
// none).
type FrameStats struct {
	Held     uint64 `json:"held"`
	LastHeld string `json:"last_held,omitempty"`
}

// FrameStats reports how the chain is keeping up.
func (m *Manager) FrameStats() FrameStats {
	fs := FrameStats{Held: m.held.Load()}
	if ms := m.lastHeld.Load(); ms != 0 {
		fs.LastHeld = time.UnixMilli(ms).UTC().Format(time.RFC3339Nano)
	}
	return fs
}

// sent is the mailbox state last sent to the sinks.
type sent struct {
	box *Mailbox
	seq uint64
}

// pump starts a frame on every frameInterval of the wall clock. A pump that
// wakes late runs the frame it's in and skips the ones it missed.
func (m *Manager) pump() {
	step := int64(frameInterval)
	var last sent
	var ran int64
	t := time.NewTimer(time.Until(FrameFor(time.Now())))
	defer t.Stop()
	for {
		select {
		case <-m.ctx.Done():
			return
		case <-t.C:
		}
		now := time.Now().UnixNano()
		f := now / step * step
		if f > ran {
			ran = f
			m.frame(f/int64(time.Millisecond), &last)
		}
		t.Reset(time.Duration(f + step - time.Now().UnixNano()))
	}
}

// frame is one frame's start (ms): send what the last frame made, apply
// what's scheduled for the next, and start the chain that makes it.
func (m *Manager) frame(f int64, last *sent) {
	next := f + frameInterval.Milliseconds()
	var after func()
	m.mu.Lock()
	m.sendLocked(f, last)
	if m.frameHook != nil {
		after = m.frameHook(&Tx{m: m}, time.UnixMilli(next))
	}
	m.curFrame = next
	m.boxes[0].SetFor(m.rt.State(next), next)
	m.planLocked()
	m.startChainLocked(next)
	// Every worker wakes each frame to check its heartbeat and fire a due
	// respawn, rendering or not. sendCmd never blocks.
	for _, n := range m.nodes {
		if !n.isRoom && n.w != nil {
			n.w.sendCmd(cmdTick)
		}
	}
	for n := range m.prepared {
		n.w.sendCmd(cmdTick)
	}
	m.mu.Unlock()
	if after != nil {
		after()
	}
}

// sendLocked sends the top of the scene to the sinks, if it changed since the
// last send, and counts the frame held if the top didn't make it for f.
func (m *Manager) sendLocked(f int64, last *sent) {
	top := m.boxes[len(m.boxes)-1]
	st, seq, made := top.GetFor()
	if st == nil {
		return
	}
	if len(m.nodes) > 1 && made < f {
		m.noteHeldLocked(f)
	}
	if top == last.box && seq == last.seq {
		return
	}
	last.box, last.seq = top, seq
	for _, ch := range m.sinkChans {
		select {
		case ch <- st:
		default:
			<-ch
			ch <- st
		}
	}
}

func (m *Manager) noteHeldLocked(f int64) {
	held := m.held.Add(1)
	m.lastHeld.Store(f)
	now := time.Now()
	if now.Sub(m.heldLogAt) >= heldLogEvery {
		m.Logger.Warn("the scene can't keep up: frames held", "held", held-m.heldLogged, "since", m.heldLogAt)
		m.heldLogAt, m.heldLogged = now, held
	}
}

// planLocked decides which shaders are async: walking up the scene, a shader
// whose smoothed cost would take the chain it's in past chainBudget starts a
// new chain, async. Passing through costs nothing.
func (m *Manager) planLocked() {
	var sum time.Duration
	for _, n := range m.nodes[1:] {
		was := n.async
		if n.passThrough() {
			n.async = false
		} else {
			cost := time.Duration(n.renderCost.Load())
			limit := chainBudget
			if n.async {
				limit = syncBudget
			}
			n.async = sum > 0 && sum+cost > limit
			if n.async {
				sum = cost
			} else {
				sum += cost
			}
		}
		if n.async != was {
			m.Logger.Info("shader async", "shader", n.id, "async", n.async, "cost", time.Duration(n.renderCost.Load()))
		}
	}
}

// startChainLocked starts the chain for frame: from the bottom, from each
// async shader, and from above each shader still rendering an older frame.
func (m *Manager) startChainLocked(frame int64) {
	now := time.Now().UnixNano()
	for _, n := range m.nodes[1:] {
		if rf := n.renderFrame.Load(); rf != 0 && now-n.renderAt.Load() > int64(stuckRender) {
			if n.renderFrame.CompareAndSwap(rf, 0) {
				m.Logger.Warn("render lost; not waiting on it", "shader", n.id)
			}
		}
	}
	m.runLocked(1, frame)
	for i := 2; i < len(m.nodes); i++ {
		n, below := m.nodes[i], m.nodes[i-1]
		rf := below.renderFrame.Load()
		late := !below.passThrough() && rf != 0 && rf < frame
		if n.async || late {
			m.runLocked(i, frame)
		}
	}
}

// runLocked carries the chain for frame up from position i: it passes
// through the shaders that pass through, and starts the next that renders,
// whose output carries the chain on (handleStateResp).
func (m *Manager) runLocked(i int, frame int64) {
	for ; i < len(m.nodes); i++ {
		n := m.nodes[i]
		in, seq, _ := n.in.Load().GetFor()
		if in == nil {
			return
		}
		if n.passThrough() {
			n.out.Load().SetFor(stampedFor(in, frame), frame)
			if n.muted.Load() {
				// A muted shader still runs (§8.1); its output is dropped.
				m.startRender(n, in, seq, frame)
			}
			continue
		}
		m.startRender(n, in, seq, frame)
		return
	}
}

// startRender asks n's sandbox to render in for frame, unless it's already
// rendering, and reports whether it asked. A shader that's busy keeps the
// request (wanted), and renders again as soon as it's done (handleStateResp)
// rather than at the next frame's start: back to back, as fast as it can.
func (m *Manager) startRender(n *node, in *state.State, seq uint64, frame int64) bool {
	if n.w == nil {
		return false
	}
	if !n.renderFrame.CompareAndSwap(0, frame) {
		for {
			w := n.wanted.Load()
			if w >= frame || n.wanted.CompareAndSwap(w, frame) {
				return false
			}
		}
	}
	n.renderIn.Store(in)
	n.renderAt.Store(time.Now().UnixNano())
	n.w.sendRender(in, seq, frame)
	return true
}

// passThrough is whether the chain passes n's input straight on instead of
// waiting for it to render.
func (n *node) passThrough() bool {
	if n.muted.Load() {
		return true
	}
	s := n.getState()
	return s == StateError || s == StateRestarting
}

// noteCost folds a render that just came back into the shader's smoothed
// cost.
func (n *node) noteCost(now time.Time) {
	d := now.UnixNano() - n.renderAt.Load()
	if d < 0 {
		return
	}
	if old := n.renderCost.Load(); old != 0 {
		d = int64(float64(old)*(1-costWeight) + float64(d)*costWeight)
	}
	n.renderCost.Store(d)
}

// stampedFor is st as made for frame: passed through, it's that frame's.
func stampedFor(st *state.State, frame int64) *state.State {
	c := *st
	c.InitialTime = frame
	return &c
}
