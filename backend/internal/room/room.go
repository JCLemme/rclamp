// Package room implements the roomtone shader (§4.3, spec §"the roomtone
// shader") run by the orchestrator directly: it generates a fresh blank light
// state every tick from a per-light template.
package room

import (
	"sync"

	"arclamp/internal/state"
)

// Template is the roomtone light-state template (§4.3): a per-light channel
// map (light id -> channel name -> value). It is a *delta* against the
// running template: PUT /v1/shader/0 merges the body into the current
// template, so only the light ids (and, within them, the channels) the body
// names change. Lights and channels not mentioned keep their current value;
// an empty body changes nothing. There is no "all" key: a channel value for
// every light is expressed by naming every light.
type Template struct {
	Lights map[int]map[string]uint8 `json:"lights"`
}

// RoomTone lazily rebuilds a blank state from the current template each time
// the orchestrator asks. initial_time is set to the caller's tick wall-clock.
type RoomTone struct {
	cfg *state.Config

	mu       sync.RWMutex
	template *Template
}

// New creates a RoomTone for the given physical config with a default per-light
// template: the room comes on as warm light at 80% (warm channel for color
// lights, brightness for relay spotlights), so a fresh boot lit rather than
// dark. 204 = round(0.8 * 255).
func New(cfg *state.Config) *RoomTone {
	t := &Template{Lights: map[int]map[string]uint8{}}
	for _, lc := range cfg.Lights {
		m := map[string]uint8{}
		for _, name := range lc.Channels.Names {
			if name == "warm" || name == "brightness" {
				m[name] = 204
			}
		}
		if len(m) > 0 {
			t.Lights[lc.ID] = m
		}
	}
	return &RoomTone{cfg: cfg, template: t}
}

// Merge applies a delta over the current template: each light id present in t
// keeps its current channel values except those t overrides; lights absent
// from t are untouched. An empty or nil delta is a no-op. The incoming
// template is never stored or mutated (deep clone on the way in).
func (rt *RoomTone) Merge(t *Template) {
	if t == nil || len(t.Lights) == 0 {
		return
	}
	rt.mu.Lock()
	defer rt.mu.Unlock()
	nt := &Template{Lights: make(map[int]map[string]uint8, len(rt.template.Lights)+len(t.Lights))}
	for id, ch := range rt.template.Lights {
		nt.Lights[id] = cloneU8(ch)
	}
	for id, ch := range t.Lights {
		m, ok := nt.Lights[id]
		if !ok {
			m = map[string]uint8{}
			nt.Lights[id] = m
		}
		for name, v := range ch {
			m[name] = v
		}
	}
	rt.template = nt
}

// Get returns a snapshot of the current template.
func (rt *RoomTone) Get() *Template {
	rt.mu.RLock()
	defer rt.mu.RUnlock()
	nt := &Template{Lights: make(map[int]map[string]uint8, len(rt.template.Lights))}
	for k, v := range rt.template.Lights {
		nt.Lights[k] = cloneU8(v)
	}
	return nt
}

// State generates a fresh blank light state for the given initial_time using
// the current template. Channels the template does not name are 0.
func (rt *RoomTone) State(initialTime int64) *state.State {
	rt.mu.RLock()
	defer rt.mu.RUnlock()
	return state.NewBlankState(rt.cfg, initialTime, nil, rt.template.Lights)
}

func cloneU8(m map[string]uint8) map[string]uint8 {
	if m == nil {
		return nil
	}
	out := make(map[string]uint8, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}