package scene

import (
	"encoding/json"
	"time"

	"arclamp/internal/sink"
)

// ChangeWindow is how recently a shader must have changed a light for it to
// be listed in its descriptor's Changing.
const ChangeWindow = time.Second

// PortInfo is one transport socket the shader currently holds, as reported
// by the sandbox's SOCKETS frame (§7.2, 0x09). It is diagnostics for
// investigating a failed shader ("what is it still bound to?"), not live QoS
// data — packet counters are pulled inside the shader via udp.stats().
type PortInfo struct {
	Proto     string   `json:"proto"`
	Host      string   `json:"host"`
	Port      int      `json:"port"`
	Multicast []string `json:"multicast,omitempty"`
}

// ShaderDescriptor is the JSON shape of one scene node (§10.1). `type`
// discriminates node kind and is always present; the payload keys off it —
// the roomtone (id 0, TypeRoomtone) carries a Template instead of a Script,
// every other node is TypeJS and carries a Script. Mask is the lights a
// shader may not change (there its output is its input), and Changing the
// lights it's trying to change: where its output differed from its input
// within the last ChangeWindow, before its mask or mute. Clients subtract
// the mask (or, for a muted shader, everything) for what it actually
// changes. Both are by id and omitted when empty.
type ShaderDescriptor struct {
	ID         int64           `json:"id"`
	Type       string          `json:"type"`
	Position   int             `json:"position"`
	Script     string          `json:"script,omitempty"`
	ScriptHash string          `json:"script_hash,omitempty"`
	Template   json.RawMessage `json:"template,omitempty"`
	State      string          `json:"state"`
	Muted      bool            `json:"muted"`
	Mask       []int           `json:"mask,omitempty"`
	Changing   []int           `json:"changing,omitempty"`
	Error      *string         `json:"error,omitempty"`
	Ports      []PortInfo      `json:"ports,omitempty"`
	Respawns   int64           `json:"respawns,omitempty"`
	CreatedBy  string          `json:"created_by"`
	CreatedAt  string          `json:"created_at,omitempty"`
	ModifiedBy string          `json:"modified_by"`
	ModifiedAt string          `json:"modified_at,omitempty"`
}

// Snapshot returns every node in scene order (§10.1).
func (m *Manager) Snapshot() []ShaderDescriptor {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]ShaderDescriptor, 0, len(m.nodes))
	now := time.Now()
	for i, n := range m.nodes {
		d := ShaderDescriptor{
			ID:        n.id,
			Type:      n.typ,
			Position:  i,
			Script:    n.script,
			State:     n.getState(),
			Muted:     n.muted.Load(),
			Respawns:  n.respawns(),
			CreatedBy: n.createdBy,
			CreatedAt: n.createdAt,
		}
		if !n.isRoom {
			d.ScriptHash = n.scriptHash
			d.Mask = n.maskIDs()
			d.Changing = n.changing(now, ChangeWindow)
		}
		d.ModifiedBy, d.ModifiedAt = n.getModified()
		if p := n.ports.Load(); p != nil {
			d.Ports = *p
		}
		if er := n.getErr(); er != "" {
			d.Error = &er
		}
		if n.isRoom {
			d.Script = ""
			if t := m.rt.Get(); t != nil {
				b, err := json.Marshal(map[string]any{"lights": t.Lights})
				if err == nil {
					d.Template = b
				}
			}
		}
		out = append(out, d)
	}
	return out
}

// GetShader returns a single descriptor by id, ok=false when absent.
func (m *Manager) GetShader(id int64) (ShaderDescriptor, bool) {
	for _, d := range m.Snapshot() {
		if d.ID == id {
			return d, true
		}
	}
	return ShaderDescriptor{}, false
}

// ShaderBits returns every shader in scene order (the roomtone isn't one),
// with what its latest render touched, its mask and its mute: the scene
// websocket's touched section (?include=touched).
func (m *Manager) ShaderBits() []sink.ShaderBits {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]sink.ShaderBits, 0, len(m.nodes))
	for _, n := range m.nodes {
		if n.isRoom {
			continue
		}
		b := sink.ShaderBits{ID: n.id, Muted: n.muted.Load()}
		if t := n.touched.Load(); t != nil {
			b.Touched = *t
		}
		if k := n.maskBits.Load(); k != nil {
			b.Mask = *k
		}
		out = append(out, b)
	}
	return out
}

// Logs returns a shader's kept log lines past seq `after` (0 for all of
// them), oldest first; ok is false for no such shader, or the roomtone.
func (m *Manager) Logs(id int64, after uint64) ([]LogLine, bool) {
	n := m.shaderNode(id)
	if n == nil {
		return nil, false
	}
	return n.logs.since(after), true
}

// FollowLogs is Logs, and a channel of each line logged after them. The
// channel closes when the shader's removed, or if the follower falls too
// far behind (it can follow again from its last seq); stop ends it early.
func (m *Manager) FollowLogs(id int64, after uint64) (lines []LogLine, next <-chan LogLine, stop func(), ok bool) {
	n := m.shaderNode(id)
	if n == nil {
		return nil, nil, nil, false
	}
	lines, next, stop = n.logs.follow(after)
	return lines, next, stop, true
}

func (m *Manager) shaderNode(id int64) *node {
	m.mu.Lock()
	defer m.mu.Unlock()
	if n := m.nodeAt(id); n != nil && !n.isRoom {
		return n
	}
	return nil
}

// Health is per-node runtime status for GET /v1/scene/health (§10.1).
type Health struct {
	ID      int64  `json:"id"`
	State    string `json:"state"`
	Muted    bool   `json:"muted"`
	Error    string `json:"error,omitempty"`
	UptimeS  uint64 `json:"uptime_s,omitempty"`
	Respawns int64  `json:"respawns,omitempty"`
	// Async: the shader renders from the frame below's previous output, as
	// its renders wouldn't fit in a frame's chain (chain.go).
	Async bool `json:"async,omitempty"`
}

// HealthReport returns current runtime status for every node.
func (m *Manager) HealthReport() []Health {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]Health, 0, len(m.nodes))
	for _, n := range m.nodes {
		h := Health{ID: n.id, State: n.getState(), Muted: n.muted.Load(), Error: n.getErr(), UptimeS: n.uptime.Load(), Respawns: n.respawns(), Async: n.async}
		out = append(out, h)
	}
	return out
}