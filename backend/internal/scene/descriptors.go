package scene

import (
	"encoding/json"
)

// ShaderDescriptor is the JSON shape of one scene node (§10.1). The roomtone
// (id 0) carries a Template instead of a Script.
type ShaderDescriptor struct {
	ID         int64           `json:"id"`
	Position   int             `json:"position"`
	Script     string          `json:"script,omitempty"`
	Template   json.RawMessage `json:"template,omitempty"`
	State      string          `json:"state"`
	Muted      bool            `json:"muted"`
	Error      *string         `json:"error,omitempty"`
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
	for i, n := range m.nodes {
		d := ShaderDescriptor{
			ID:        n.id,
			Position:  i,
			Script:    n.script,
			State:     n.getState(),
			Muted:     n.muted.Load(),
			CreatedBy: n.createdBy,
			CreatedAt: n.createdAt,
		}
		d.ModifiedBy, d.ModifiedAt = n.getModified()
		if er := n.getErr(); er != "" {
			d.Error = &er
		}
		if n.isRoom {
			d.Script = ""
			if t := m.rt.Get(); t != nil {
				b, err := json.Marshal(map[string]any{
					"all":    t.All,
					"lights": t.Lights,
				})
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
	State   string `json:"state"`
	Muted   bool   `json:"muted"`
	Error   string `json:"error,omitempty"`
	UptimeS uint64 `json:"uptime_s,omitempty"`
}

// HealthReport returns current runtime status for every node.
func (m *Manager) HealthReport() []Health {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]Health, 0, len(m.nodes))
	for _, n := range m.nodes {
		h := Health{ID: n.id, State: n.getState(), Muted: n.muted.Load(), Error: n.getErr(), UptimeS: n.uptime.Load()}
		out = append(out, h)
	}
	return out
}
