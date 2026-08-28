package scene

import (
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
}

// Set publishes a state (pointer becomes immutable once stored).
func (m *Mailbox) Set(st *state.State) {
	m.mu.Lock()
	m.st = st
	m.seq++
	m.mu.Unlock()
}

// Get returns the latest state and its sequence (seq 0 = never set).
func (m *Mailbox) Get() (*state.State, uint64) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.st, m.seq
}

// node is one scene position: the roomtone (position 0, id 0) or user shader.
type node struct {
	id     int64
	typ    string // TypeRoomtone | TypeJS; immutable after construction
	isRoom bool
	script string
	lkg    string // last-known-good script (one-level rollback budget)
	// changedAt is when the current script last replaced lkg (SetScript) or
	// was demoted by a rollback. A script that has run cleanly for
	// Manager.LKGClean since then is promoted to lkg (lkgCleanLoop); zero
	// means the running script is already lkg (or nothing is in flight).
	changedAt time.Time
	muted     atomic.Bool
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