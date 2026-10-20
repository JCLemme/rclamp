package scene

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	"arclamp/internal/measure"
	"arclamp/internal/room"
	"arclamp/internal/sink"
	"arclamp/internal/state"
)

// Pump interval and heartbeat TTL (§5.2).
const (
	pumpInterval = 10 * time.Millisecond
	HeartbeatTTL = 3 * time.Second
)

// Manager is the orchestrator core: the scene graph, per-node sandbox workers,
// intermediate mailboxes, the roomtone tick, and the sink fanout (§8, §9).
type Manager struct {
	sd         *state.Config
	layout     *state.Layout
	layoutRaw  []byte
	sandboxBin string
	prelude    func() string
	Logger     *slog.Logger
	HKTTL      time.Duration

	rt *room.RoomTone

	// lightIndex is each light's index in config order, for masks as
	// bitfields (node.maskBits); fieldBytes is how long those bitfields are.
	lightIndex map[int]int
	fieldBytes int

	// Respawn pacing (clean-todo #35): BackoffBase/BackoffMax shape the
	// exponential delay between failed sandbox starts, and MaxStartFails caps
	// the retry budget before a node goes terminal (StateError) instead of
	// fork-bombing. Zero values in New default to 100ms / 5s / 8.
	BackoffBase  time.Duration
	BackoffMax   time.Duration
	MaxStartFails int

	// LKGClean is how long a changed script must run without error before it
	// is promoted to last-known-good (item b): a script that has proven itself
	// for LKGClean is never discarded by a later crash rollback. Zero or
	// negative disables promotion (the old behavior: LKG updates only on the
	// next script change). Default 15m; tests shrink it.
	LKGClean time.Duration

	// PrepareWait is how long PrepareShader waits for a sandbox to load its
	// script before handing the shader back anyway, still starting (prepare.go).
	// Default 5s; tests shrink it.
	PrepareWait time.Duration
	// WarmRenders is how many warm-up renders a prepared shader makes before
	// it goes in (prepare.go). Default 3; tests whose stand-in sandbox never
	// renders set 0.
	WarmRenders int

	nextID int64

	mu        sync.Mutex
	nodes     []*node
	boxes     []*Mailbox
	sinkChans []chan *state.State
	sinkDefs  []sink.Sink
	// prepared holds the shaders PrepareShader started that are not in the
	// scene yet: shutdown and RestartAll reach their workers through it.
	prepared map[*node]struct{}
	// curFrame is the frame the chain is making (ms; chain.go), and
	// frameHook what the pump runs at each frame's start (SetFrameHook).
	curFrame  int64
	frameHook func(tx *Tx, frame time.Time) func()
	// held counts frames the top didn't make in time, lastHeld the last
	// (ms); heldLogAt and heldLogged pace the log line about them (Manager
	// lock).
	held       atomic.Uint64
	lastHeld   atomic.Int64
	heldLogAt  time.Time
	heldLogged uint64

	ctx        context.Context
	cancel     context.CancelFunc
	sinkCtx    context.Context
	sinkCancel context.CancelFunc
	wg         sync.WaitGroup
	StopGrace time.Duration

	// probe, when non-nil, receives per-stage jitter timing from the
	// worker hot path. Jitter tests install one before Run; production leaves
	// it nil, so the hot path costs nothing.
	probe *measure.Probe
}

// New constructs the manager; call Run(ctx) afterwards.
func New(cfg *state.Config, configRaw []byte, sandboxBin string, prel func() string, logger *slog.Logger) *Manager {
	sinkCtx, sinkCancel := context.WithCancel(context.Background())
	m := &Manager{
		sd:         cfg,
		layout:     state.LayoutFromConfig(cfg),
		layoutRaw:  configRaw,
		sandboxBin: sandboxBin,
		prelude:    prel,
		Logger:     logger,
		HKTTL:      HeartbeatTTL,
		rt:         room.New(cfg),
		nextID:     1,
		ctx:        context.Background(),
		sinkCtx:    sinkCtx,
		sinkCancel: sinkCancel,
		StopGrace:  time.Second,
		LKGClean:   15 * time.Minute,

		// The time a create's write-time compile check was given (api).
		PrepareWait: 5 * time.Second,
		WarmRenders: 3,
		prepared:    map[*node]struct{}{},

		// Respn defaults (clean-todo #35): 100ms base, 5s cap, 8 failed
		// starts before the node stops retrying. Tests override.
		BackoffBase:  100 * time.Millisecond,
		BackoffMax:   5 * time.Second,
		MaxStartFails: 8,
	}
	m.lightIndex = make(map[int]int, len(m.layout.IDOrder))
	for i, id := range m.layout.IDOrder {
		m.lightIndex[id] = i
	}
	m.fieldBytes = (len(m.layout.IDOrder) + 7) / 8
	roomNode := newRoom()
	m.nodes = []*node{roomNode}
	m.boxes = []*Mailbox{{}}
	return m
}

// Accessors.
// Probe helpers. They guard on m.probe, which is nil in production, so the
// hot path they sit on costs a single nil-check.
func (m *Manager) probeUpdate(id int64, dur time.Duration) {
	if p := m.probe; p != nil {
		p.Update(id, dur)
	}
}
func (m *Manager) probeOut(id int64, at time.Time, init int64) {
	if p := m.probe; p != nil {
		p.Out(id, at, init)
	}
}
func (m *Manager) probePush(id int64, skipped uint64, at time.Time, init int64) {
	if p := m.probe; p != nil {
		p.Push(id, skipped, at, init)
	}
}
func (m *Manager) probeSandboxAvg(id int64, lastTickMs uint16) {
	if p := m.probe; p != nil {
		p.Sandbox(id, lastTickMs)
	}
}

func (m *Manager) Layout() *state.Layout    { return m.layout }
func (m *Manager) Config() *state.Config    { return m.sd }
func (m *Manager) RoomTone() *room.RoomTone { return m.rt }

func (m *Manager) layoutRawBytes() []byte { return m.layoutRaw }

// packState packs a state into the shared layout wire bytes.
func (m *Manager) packState(st *state.State) ([]byte, error) {
	return state.Pack(st, m.layout)
}

// scriptPayload composes SET_SCRIPT (§7.2): shader_id (u32 LE), then the
// script string (u32 LE inner length-prefix) + prelude, then an optional
// initial_state. The initial_state is the current upstream mailbox, packed
// §7.3, so a freshly spawned shader starts from the live scene instead of
// waiting for its first STATE frame.
func (m *Manager) scriptPayload(n *node) []byte {
	combined := m.prelude() + "\n" + n.script
	hdr := make([]byte, 8)
	binary.LittleEndian.PutUint32(hdr[0:], uint32(n.id))
	binary.LittleEndian.PutUint32(hdr[4:], uint32(len(combined)))
	buf := append(hdr, []byte(combined)...)

	var init []byte
	if in := n.in.Load(); in != nil {
		if st, _ := in.Get(); st != nil {
			if p, err := m.packState(st); err == nil {
				init = p
			}
		}
	}
	if len(init) == 0 {
		return append(buf, 0) // no initial_state
	}
	buf = append(buf, 1)
	var l [4]byte
	binary.LittleEndian.PutUint32(l[:], uint32(len(init)))
	return append(append(buf, l[:]...), init...)
}

// promoteLKGs promotes any changed script whose clean-running window has
// elapsed (item b / clean-todo #20): the LKG becomes "the last script that
// proved itself", not merely "the script before my last edit", so a crash
// days after an edit rolls back to the good script instead of throwing away
// weeks of proven behavior. A no-op per node when LKGClean <= 0 (disabled),
// the script has not changed, or its window has not elapsed.
func (m *Manager) promoteLKGs(now time.Time) {
	if m.LKGClean <= 0 {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, n := range m.nodes {
		if n.isRoom || n.script == "" || n.script == n.lkg || n.changedAt.IsZero() {
			continue
		}
		if !n.changedAt.After(now.Add(-m.LKGClean)) {
			n.lkg = n.script
			n.changedAt = time.Time{}
			m.Logger.Info("promote lkg", "shader", n.id)
		}
	}
}

// lkgCleanLoop runs the promotion pass on a ticker scaled to LKGClean (never
// coarser than 1s), retiring when the manager context dies.
func (m *Manager) lkgCleanLoop() {
	if m.LKGClean <= 0 {
		return
	}
	t := time.NewTicker(min(m.LKGClean, time.Second))
	defer t.Stop()
	for {
		select {
		case <-m.ctx.Done():
			return
		case <-t.C:
		}
		m.promoteLKGs(time.Now())
	}
}

// Run starts the pump and worker goroutines, then blocks until ctx done.
func (m *Manager) Run(ctx context.Context) {
	m.ctx, m.cancel = context.WithCancel(ctx)
	m.rebuildMailboxes()
	go m.pump()
	go m.lkgCleanLoop()
	m.mu.Lock()
	for _, n := range m.nodes {
		if !n.isRoom {
			startWorker(m, n)
		}
	}
	m.mu.Unlock()
	<-ctx.Done()
	m.shutdown()
	// Wait for every worker to stop WITHOUT holding m.mu. A worker mid-respawn
	// (onSandboxExit, or drainCmds->spawnSendScript) needs m.mu to finish
	// before it can reach its select and process the cmdStop; holding the lock
	// here deadlocks shutdown whenever a sandbox exits concurrently with a
	// stop (the chaos-soak teardown deadlock).
	m.wg.Wait()
	m.sinkCancel()
	m.cancel()
}

// RestartAll sends a restart to every sandbox so a reloaded prelude reaches
// each shader (§5.6).
func (m *Manager) RestartAll() {
	m.mu.Lock()
	for _, n := range m.nodes {
		if !n.isRoom && n.w != nil {
			n.w.sendCmd(cmdRestart)
		}
	}
	for n := range m.prepared {
		n.w.sendCmd(cmdRestart)
	}
	m.mu.Unlock()
}

// RegisterSink subscribes a sink to the final scene state stream.
func (m *Manager) RegisterSink(s sink.Sink) {
	ch := make(chan *state.State, 4)
	m.mu.Lock()
	m.sinkDefs = append(m.sinkDefs, s)
	m.sinkChans = append(m.sinkChans, ch)
	m.mu.Unlock()
	// Sinks use their own context so shutdown can cancel them (draining the
	// websocket hub) independently of worker teardown.
	go s.Run(m.sinkCtx, ch)
}

// shutdown asks every worker to stop its process, prepared shaders' too.
func (m *Manager) shutdown() {
	m.mu.Lock()
	for _, n := range m.nodes {
		if !n.isRoom && n.w != nil {
			n.w.sendCmd(cmdStop)
		}
	}
	for n := range m.prepared {
		n.w.sendCmd(cmdStop)
	}
	m.mu.Unlock()
}

// rebuildMailboxes rewires in/out pointers after a topology change.
func (m *Manager) rebuildMailboxes() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.rebuildMailboxesLocked()
}

func (m *Manager) rebuildMailboxesLocked() {
	for i := range m.nodes {
		var in *Mailbox
		if i > 0 {
			in = m.boxes[i-1]
		}
		m.nodes[i].in.Store(in)
		m.nodes[i].out.Store(m.boxes[i])
	}
}

// --- worker callbacks ---

func (m *Manager) handleStateResp(n *node, payload []byte) {
	// Muted shaders are a pipeline bypass (§8.1/§8.2), as if masked from
	// every light: their output is discarded at the mailbox. The pump already
	// bridges upstream into this node's output mailbox, so a late-arriving
	// own-state must never overwrite it. The node still executes, so report
	// it running, and still note what it's trying to change (Changing).
	muted := n.muted.Load()
	if muted {
		n.setState(StateRunning)
	}
	st, err := state.Unpack(payload, m.layout)
	if err != nil {
		m.Logger.Warn("unpack state", "shader", n.id, "err", err)
		return
	}
	now := time.Now()
	// A render the chain asked for (chain.go) comes back stamped with its
	// frame. Anything else (the render a load makes at once) is laid over
	// the live input, and carries no chain on.
	frame := n.renderFrame.Load()
	asked := frame != 0 && st.InitialTime == frame && n.renderFrame.CompareAndSwap(frame, 0)
	// Thread the shader's delta over its input, so channels it did not touch
	// persist (a poorly written shader cannot black out lights it does not
	// know about, and room-bound shaders leave other rooms alone): the input
	// it was given, if the chain asked, else the live one. Base defaults to
	// nil on a cold-start miss, and Merge falls back to 0s.
	var prev *state.State
	if asked {
		prev = n.renderIn.Load()
		n.noteCost(now)
		select {
		case n.w.rendered <- struct{}{}:
		default:
		}
	} else if in := n.in.Load(); in != nil {
		prev, _, frame = in.GetFor()
	}
	state.Merge(st, prev, m.layout)
	// What the shader is trying to change, before its mask or mute
	// (ShaderDescriptor.Changing); then masked lights get their input back.
	in := byLight(prev)
	n.noteChanges(st, in, now)
	if muted {
		return
	}
	n.applyMask(st, in)

	m.mu.Lock()
	defer m.mu.Unlock()
	i := m.indexOf(n.id)
	if i < 0 || m.nodes[i] != n {
		return // gone, or prepared and not in yet (a warm-up render)
	}
	n.out.Load().SetFor(st, frame)
	n.rendered.Store(true)
	if p := m.probe; p != nil {
		p.Out(n.id, now, st.InitialTime)
	}
	n.setState(StateRunning)
	// On up the chain, for the frame it's making now: a late render's output
	// goes into the next frame. An async shader above starts at frame starts.
	if asked && i+1 < len(m.nodes) && !m.nodes[i+1].async {
		m.runLocked(i+1, m.curFrame)
	}
	// Asked again while it was busy: again, now, from its latest input.
	if w := n.wanted.Swap(0); w > frame {
		m.runLocked(i, m.curFrame)
	}
}

func (m *Manager) handleError(n *node, msg string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.Logger.Warn("shader error", "shader", n.id, "msg", msg)
	n.logs.add("error", msg, time.Now())
	n.setErr(msg)
	n.setState(StateError)
	// Passed through from here on (chain.go): it's changing nothing, and a
	// render that errored isn't coming back (a warm-up waiting on it stops).
	n.touched.Store(nil)
	n.renderFrame.Store(0)
	if n.w != nil {
		select {
		case n.w.rendered <- struct{}{}:
		default:
		}
	}
	if n.lkg != "" && n.script != n.lkg {
		m.Logger.Warn("rollback shader", "shader", n.id)
		n.setScript(n.lkg)
		n.changedAt = time.Time{} // LKG is running again; nothing is in flight
		if n.w != nil {
			n.w.sendCmd(cmdSetScript)
		}
	}
}

func (m *Manager) onSandboxExit(n *node) {
	m.mu.Lock()
	defer m.mu.Unlock()
	n.setState(StateRestarting)
	// The process is gone; its sockets died with it. Clear the cached report
	// so the descriptor doesn't advertise ports nothing is listening on.
	n.ports.Store(nil)
	// Passed through until it's back, changing nothing.
	n.touched.Store(nil)
	n.renderFrame.Store(0)
	if n.w != nil {
		n.w.sendCmd(cmdRestart)
	}
}

// handleSockets caches a shader's reported socket set from a SOCKETS frame
// (§7.2, 0x09). The frame type is additive: older orchestrators never see it
// and are unaffected; the payload is the complete set, so cache-and-replace
// beats merge bookkeeping. An empty set means the shader holds nothing.
func (m *Manager) handleSockets(n *node, payload []byte) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var ports []PortInfo
	if err := json.Unmarshal(payload, &ports); err != nil {
		m.Logger.Warn("bad sockets frame", "shader", n.id, "err", err)
		return
	}
	n.ports.Store(&ports)
}

// --- topology operations ---

func (m *Manager) nodeAt(id int64) *node {
	for _, n := range m.nodes {
		if n.id == id {
			return n
		}
	}
	return nil
}

// Initial is how a new shader starts, besides its script: its mask (the
// lights it may not change, as SetMask takes them) and its mute. The zero
// value is unmasked and unmuted.
type Initial struct {
	Mask  []int
	Muted bool
}

// AddShader inserts a shader at the given position and starts its worker.
// Only TypeJS shaders can be created through this path; the roomtone is
// constructed by New and has no API to mint another. The shader is masked
// and muted as `initial` says before its worker starts, so its very first
// frame honors them; to everyone else it looks as if it had been created,
// then masked and muted, with no moment in between.
func (m *Manager) AddShader(typ, script string, position int, user string, initial Initial) (int64, error) {
	if typ != TypeJS {
		return 0, fmt.Errorf("unsupported shader type %q (only %q can be created)", typ, TypeJS)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.addShaderLocked(typ, script, position, user, initial)
}

// addShaderLocked is AddShader with the scene lock already held (Tx).
func (m *Manager) addShaderLocked(typ, script string, position int, user string, initial Initial) (int64, error) {
	sid := m.nextID
	m.nextID++
	n := newNode(sid, typ, user)
	n.setScript(script)
	m.setMask(n, initial.Mask)
	n.muted.Store(initial.Muted)
	m.insertLocked(n, position)
	startWorker(m, n)
	return sid, nil
}

// insertLocked puts a node in the scene at position, clamped to [1, len].
// Its output mailbox starts out holding its input, so the shader above has
// something to render from before its first output. Callers hold the scene
// lock.
func (m *Manager) insertLocked(n *node, position int) {
	if position < 1 {
		position = 1
	}
	if position > len(m.nodes) {
		position = len(m.nodes)
	}
	out := &Mailbox{}
	if st, _, f := m.boxes[position-1].GetFor(); st != nil {
		out.SetFor(st, f)
	}
	newBoxes := make([]*Mailbox, len(m.nodes)+1)
	copy(newBoxes, m.boxes[:position])
	newBoxes[position] = out
	copy(newBoxes[position+1:], m.boxes[position:])
	m.boxes = newBoxes

	its := make([]*node, 0, len(m.nodes)+1)
	its = append(its, m.nodes[:position]...)
	its = append(its, n)
	its = append(its, m.nodes[position:]...)
	m.nodes = its
	m.rebuildMailboxesLocked()
}

// DeleteShader removes a shader (roomtone cannot be removed).
func (m *Manager) DeleteShader(id int64) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.deleteShaderLocked(id)
}

// deleteShaderLocked is DeleteShader with the scene lock already held (Tx).
func (m *Manager) deleteShaderLocked(id int64) bool {
	idx := m.indexOf(id)
	if idx < 0 || m.nodes[idx].isRoom {
		return false
	}
	n := m.nodes[idx]
	if n.w != nil {
		n.w.sendCmd(cmdStop)
	}
	n.logs.close()
	m.nodes = removeNodeAt(m.nodes, idx)
	m.boxes = append(m.boxes[:idx], m.boxes[idx+1:]...)
	m.rebuildMailboxesLocked()
	return true
}

// DeleteAll removes every non-room shader.
func (m *Manager) DeleteAll() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.deleteAllLocked()
}

// deleteAllLocked is DeleteAll with the scene lock already held (Tx).
func (m *Manager) deleteAllLocked() {
	var keep []*node
	for _, n := range m.nodes {
		if n.isRoom {
			keep = append(keep, n)
			continue
		}
		if n.w != nil {
			n.w.sendCmd(cmdStop)
		}
		n.logs.close()
	}
	m.nodes = keep
	m.boxes = []*Mailbox{{}}
	m.rebuildMailboxesLocked()
}

// MoveShader moves a shader to an absolute position, returning the old and
// new positions (for audit) and whether the node exists.
func (m *Manager) MoveShader(id int64, position int) (int, int, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.moveShaderLocked(id, position)
}

// moveShaderLocked is MoveShader with the scene lock already held (Tx).
func (m *Manager) moveShaderLocked(id int64, position int) (int, int, bool) {
	idx := m.indexOf(id)
	if idx < 0 || m.nodes[idx].isRoom {
		return 0, 0, false
	}
	if position < 1 {
		position = 1
	}
	if position >= len(m.nodes) {
		position = len(m.nodes) - 1
	}
	if idx == position {
		return idx, position, true
	}
	n := m.nodes[idx]
	m.nodes = removeNodeAt(m.nodes, idx)
	m.nodes = insertNode(m.nodes, position, n)
	m.rebuildMailboxesLocked()
	return idx, position, true
}

// Len returns the number of scene nodes (roomtone included).
func (m *Manager) Len() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.nodes)
}

// SetScript updates a shader's script (the previous one becomes its LKG).
// The new script starts a clean-time probation: after it runs without error
// for LKGClean it is promoted to LKG (see lkgCleanLoop), so a crash later
// rolls back to the last *proven* script, not the last edited one.
func (m *Manager) SetScript(id int64, script string, user string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.setScriptLocked(id, script, user)
}

// setScriptLocked is SetScript with the scene lock already held (Tx).
func (m *Manager) setScriptLocked(id int64, script string, user string) bool {
	n := m.nodeAt(id)
	if n == nil || n.isRoom {
		return false
	}
	if n.script != "" {
		n.lkg = n.script
	}
	n.setScript(script)
	n.changedAt = time.Now()
	n.setModified(user)
	if n.w != nil {
		n.w.sendCmd(cmdSetScript)
	} else {
		startWorker(m, n)
	}
	return true
}

// SetMuted toggles a shader's mute (roomtone rejected).
func (m *Manager) SetMuted(id int64, muted bool) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.setMutedLocked(id, muted)
}

// setMutedLocked is SetMuted with the scene lock already held (Tx).
func (m *Manager) setMutedLocked(id int64, muted bool) bool {
	n := m.nodeAt(id)
	if n == nil || n.isRoom {
		return false
	}
	n.muted.Store(muted)
	return true
}

// SetMask sets the lights a shader may not change, replacing its mask; an
// empty list clears it (roomtone rejected). Callers check the ids are lights.
func (m *Manager) SetMask(id int64, lights []int) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.setMaskLocked(id, lights)
}

// setMaskLocked is SetMask with the scene lock already held (Tx).
func (m *Manager) setMaskLocked(id int64, lights []int) bool {
	n := m.nodeAt(id)
	if n == nil || n.isRoom {
		return false
	}
	m.setMask(n, lights)
	return true
}

// setMask is SetMask for a node in hand (AddShader's or PrepareShader's,
// before it's started).
func (m *Manager) setMask(n *node, lights []int) {
	if len(lights) == 0 {
		n.mask.Store(nil)
		n.maskBits.Store(nil)
		return
	}
	set := make(map[int]struct{}, len(lights))
	bits := make([]byte, m.fieldBytes)
	for _, l := range lights {
		set[l] = struct{}{}
		if i, ok := m.lightIndex[l]; ok {
			bits[i/8] |= 1 << (i % 8)
		}
	}
	n.mask.Store(&set)
	n.maskBits.Store(&bits)
}

func (m *Manager) indexOf(id int64) int {
	for i, n := range m.nodes {
		if n.id == id {
			return i
		}
	}
	return -1
}

func removeNodeAt(nodes []*node, i int) []*node {
	out := append([]*node{}, nodes[:i]...)
	return append(out, nodes[i+1:]...)
}

func insertNode(nodes []*node, i int, n *node) []*node {
	out := make([]*node, 0, len(nodes)+1)
	out = append(out, nodes[:i]...)
	out = append(out, n)
	return append(out, nodes[i:]...)
}
