package scene

import (
	"crypto/sha256"
	"encoding/hex"
	"sort"
	"sync"
	"sync/atomic"
	"time"

	"arclamp/internal/state"
)

// Node state values (§8.1), read-only on shader descriptors.
const (
	StateRunning    = "running"
	StateError      = "error"
	StateRestarting = "restarting"
)

// Shader types (§3.2): the descriptor discriminator. `type` tells a viewer
// what kind of node it is; contents live at top level (`script` for TypeJS,
// `template` for TypeRoomtone). Only TypeJS is creatable through the API;
// the roomtone (id 0) exists from boot and cannot be deleted.
const (
	TypeRoomtone = "roomtone"
	TypeJS       = "js"
)

// Mailbox holds the latest value between two adjacent nodes (§8.2). A node
// reads its input mailbox and writes its output mailbox; slow readers drop.
type Mailbox struct {
	mu  sync.Mutex
	st  *state.State
	seq uint64
	// frame is the frame st was made for (ms; manager.go's chain), 0 if
	// unknown.
	frame int64
}

// Set publishes a state for no particular frame (pointer becomes immutable
// once stored).
func (m *Mailbox) Set(st *state.State) { m.SetFor(st, 0) }

// SetFor publishes a state made for a frame.
func (m *Mailbox) SetFor(st *state.State, frame int64) {
	m.mu.Lock()
	m.st = st
	m.seq++
	m.frame = frame
	m.mu.Unlock()
}

// Get returns the latest state and its sequence (seq 0 = never set).
func (m *Mailbox) Get() (*state.State, uint64) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.st, m.seq
}

// GetFor is Get with the frame the state was made for.
func (m *Mailbox) GetFor() (*state.State, uint64, int64) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.st, m.seq, m.frame
}

// node is one scene position: the roomtone (position 0, id 0) or user shader.
type node struct {
	id     int64
	typ    string // TypeRoomtone | TypeJS; immutable after construction
	isRoom bool
	script string
	// scriptHash is the sha256 of script, in hex (ShaderDescriptor.ScriptHash);
	// set with it, by setScript, under the Manager lock.
	scriptHash string
	lkg        string // last-known-good script (one-level rollback budget)
	// changedAt is when the current script last replaced lkg (SetScript) or
	// was demoted by a rollback. A script that has run cleanly for
	// Manager.LKGClean since then is promoted to lkg (lkgCleanLoop); zero
	// means the running script is already lkg (or nothing is in flight).
	changedAt time.Time
	muted     atomic.Bool
	// mask is the lights this shader may not change: on them its output is
	// replaced by its input, as if it were muted for just those lights. A
	// set of light ids, swapped whole (never mutated after publication), so
	// the worker path reads it without the Manager lock; nil means none.
	mask atomic.Pointer[map[int]struct{}]
	// lastChanged is when this shader's output last differed from its input
	// before its mask or mute, by light id (ShaderDescriptor.Changing):
	// what it's trying to change. Written on the worker path and read by
	// Snapshot, so it has its own lock.
	lastChangedMu sync.Mutex
	lastChanged   map[int]time.Time
	// touched is which lights the shader's latest render changed, before its
	// mask or mute, as a bitfield over the lights in config order (bit i of
	// byte i/8 is the i-th light): the scene websocket's touched section.
	// Swapped whole on each render (never mutated after publication); nil
	// before the first, and again once the shader stops rendering (an error,
	// or its process gone).
	touched atomic.Pointer[[]byte]
	// maskBits is mask as the same kind of bitfield, stored alongside it.
	maskBits atomic.Pointer[[]byte]
	// logs keeps what the shader logged lately (GET /v1/shader/{id}/logs).
	logs   logRing
	state  atomic.Value // StateRunning|StateError|StateRestarting
	errStr string
	uptime atomic.Uint64 // last STATUS uptime_s (§5.2)
	// ports is the shader's last-reported socket set (SOCKETS frame); nil
	// until the first report, cleared on process exit. Written by the worker
	// goroutine without the Manager lock (atomic, like uptime); read under
	// the Manager lock by Snapshot. A fresh slice is stored — never mutated
	// after publication.
	ports atomic.Pointer[[]PortInfo]

	// Authoring provenance (§10.1): set at creation, updated on SetScript.
	// Both fields are guarded by the Manager lock (Snapshot/SetScript hold it).
	createdBy, createdAt   string
	modifiedBy, modifiedAt string

	in, out atomic.Pointer[Mailbox]
	w       *worker // nil for the roomtone node

	// The chain (manager.go): the frame this shader is rendering for, 0 when
	// it isn't rendering; the input it was given, which its output is laid
	// over; when the render started (unix ns); and how long its renders take,
	// smoothed (ns).
	renderFrame atomic.Int64
	renderIn    atomic.Pointer[state.State]
	renderAt    atomic.Int64
	renderCost  atomic.Int64
	// wanted is the newest frame the chain asked this shader for while it
	// was busy: once it's done, it renders again at once (chain.go).
	wanted atomic.Int64
	// rendered is whether its own output has reached its mailbox: until then
	// the mailbox holds the input it went in with (insertLocked).
	rendered atomic.Bool
	// async is whether the shader renders at each frame's start from what the
	// shader below made last, rather than waiting for its new output, because
	// waiting wouldn't fit in a frame. Manager lock.
	async bool
}

func newNode(id int64, typ, by string) *node {
	n := &node{
		id:         id,
		typ:        typ,
		createdBy:  by,
		createdAt:  time.Now().UTC().Format(time.RFC3339),
		modifiedBy: by,
		modifiedAt: time.Now().UTC().Format(time.RFC3339),
	}
	n.state.Store(StateRunning)
	return n
}

func newRoom() *node {
	n := newNode(0, TypeRoomtone, "system")
	n.isRoom = true
	return n
}

// byLight indexes a state's channels by light id; nil for a nil state.
func byLight(s *state.State) map[int]map[string]float32 {
	if s == nil {
		return nil
	}
	out := make(map[int]map[string]float32, len(s.Lights))
	for _, ls := range s.Lights {
		out[ls.ID] = ls.Channels
	}
	return out
}

// applyMask puts the input back on every light the shader is masked from,
// so its output there is exactly what it was given. A masked light that's
// nowhere in the input goes to zero, as Merge would leave it.
func (n *node) applyMask(st *state.State, in map[int]map[string]float32) {
	mask := n.mask.Load()
	if mask == nil {
		return
	}
	for i, ls := range st.Lights {
		if _, masked := (*mask)[ls.ID]; !masked {
			continue
		}
		if ch, ok := in[ls.ID]; ok {
			// Frozen after publication, so sharing it is safe (as Merge does).
			st.Lights[i].Channels = ch
			continue
		}
		zero := make(map[string]float32, len(ls.Channels))
		for name := range ls.Channels {
			zero[name] = 0
		}
		st.Lights[i].Channels = zero
	}
}

// noteChanges records, for each light whose output differs from its input,
// that the shader changed it at `now`, and keeps which ones this render
// changed as its touched bitfield. st is Merge's output, every light in
// config order, so a light's index in it is its index in the config.
func (n *node) noteChanges(st *state.State, in map[int]map[string]float32, now time.Time) {
	touched := make([]byte, (len(st.Lights)+7)/8)
	n.lastChangedMu.Lock()
	for i, ls := range st.Lights {
		if sameChannels(ls.Channels, in[ls.ID]) {
			continue
		}
		touched[i/8] |= 1 << (i % 8)
		if n.lastChanged == nil {
			n.lastChanged = make(map[int]time.Time)
		}
		n.lastChanged[ls.ID] = now
	}
	n.lastChangedMu.Unlock()
	n.touched.Store(&touched)
}

// setScript sets the script and its hash; callers hold the Manager lock.
func (n *node) setScript(script string) {
	n.script = script
	sum := sha256.Sum256([]byte(script))
	n.scriptHash = hex.EncodeToString(sum[:])
}

// sameChannels reports whether out has the values of in, a channel missing
// from in counting as zero (as Merge fills it).
func sameChannels(out, in map[string]float32) bool {
	for name, v := range out {
		if in[name] != v {
			return false
		}
	}
	return true
}

// changing returns the lights the shader changed within `window` of `now`,
// sorted, forgetting older ones.
func (n *node) changing(now time.Time, window time.Duration) []int {
	n.lastChangedMu.Lock()
	defer n.lastChangedMu.Unlock()
	var out []int
	for id, at := range n.lastChanged {
		if now.Sub(at) <= window {
			out = append(out, id)
		} else {
			delete(n.lastChanged, id)
		}
	}
	sort.Ints(out)
	return out
}

// maskIDs returns the masked lights, sorted; nil when none.
func (n *node) maskIDs() []int {
	mask := n.mask.Load()
	if mask == nil {
		return nil
	}
	out := make([]int, 0, len(*mask))
	for id := range *mask {
		out = append(out, id)
	}
	sort.Ints(out)
	return out
}

func (n *node) setState(s string) { n.state.Store(s) }
func (n *node) getState() string  { return n.state.Load().(string) }
func (n *node) setErr(s string)   { n.errStr = s }
func (n *node) getErr() string    { return n.errStr }

// respawns reports the worker's process generation (live restart count).
// -1 when no worker exists; otherwise read under the Manager lock by callers.
func (n *node) respawns() int64 {
	if n.w == nil {
		return -1
	}
	return n.w.gen.Load()
}

// setModified records the acting identity and timestamp for a script update.
func (n *node) setModified(user string) {
	n.modifiedBy = user
	n.modifiedAt = time.Now().UTC().Format(time.RFC3339)
}

// getModified returns the last modifying identity and timestamp.
func (n *node) getModified() (string, string) { return n.modifiedBy, n.modifiedAt }