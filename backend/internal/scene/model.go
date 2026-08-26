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
	id       int64
	isRoom   bool
	script   string
	lkg      string // last-known-good script (one-level rollback budget)
	muted    atomic.Bool
	state    atomic.Value // StateRunning|StateError|StateRestarting
	errStr   string
	uptime   atomic.Uint64 // last STATUS uptime_s (§5.2)

	// Authoring provenance (§10.1): set at creation, updated on SetScript.
	// Both fields are guarded by the Manager lock (Snapshot/SetScript hold it).
	createdBy, createdAt string
	modifiedBy, modifiedAt string

	in, out atomic.Pointer[Mailbox]
	w       *worker // nil for the roomtone node
}

func newNode(id int64, by string) *node {
	n := &node{
		id:         id,
		createdBy:  by,
		createdAt:  time.Now().UTC().Format(time.RFC3339),
		modifiedBy: by,
		modifiedAt: time.Now().UTC().Format(time.RFC3339),
	}
	n.state.Store(StateRunning)
	return n
}

func newRoom() *node {
	n := newNode(0, "system")
	n.isRoom = true
	return n
}

func (n *node) setState(s string)    { n.state.Store(s) }
func (n *node) getState() string     { return n.state.Load().(string) }
func (n *node) setErr(s string)      { n.errStr = s }
func (n *node) getErr() string       { return n.errStr }
// setModified records the acting identity and timestamp for a script update.
func (n *node) setModified(user string) {
	n.modifiedBy = user
	n.modifiedAt = time.Now().UTC().Format(time.RFC3339)
}

// getModified returns the last modifying identity and timestamp.
func (n *node) getModified() (string, string) { return n.modifiedBy, n.modifiedAt }
