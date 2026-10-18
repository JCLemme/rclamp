package scene

import (
	"encoding/json"
	"time"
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

// Health is per-node runtime status for GET /v1/scene/health (§10.1).
type Health struct {
	ID      int64  `json:"id"`
	State    string `json:"state"`
	Muted    bool   `json:"muted"`
	Error    string `json:"error,omitempty"`
	UptimeS  uint64 `json:"uptime_s,omitempty"`
	Respawns int64  `json:"respawns,omitempty"`
}

// HealthReport returns current runtime status for every node.
func (m *Manager) HealthReport() []Health {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]Health, 0, len(m.nodes))
	for _, n := range m.nodes {
		h := Health{ID: n.id, State: n.getState(), Muted: n.muted.Load(), Error: n.getErr(), UptimeS: n.uptime.Load(), Respawns: n.respawns()}
		out = append(out, h)
	}
	return out
}