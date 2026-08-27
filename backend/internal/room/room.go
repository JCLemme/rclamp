// Package room implements the roomtone shader (§4.3, spec §"the roomtone
// shader") run by the orchestrator directly: it generates a fresh blank light
// state every tick from a named, per-light template.
package room

import (
	"sync"

	"arclamp/internal/state"
)

// Template is the roomtone light-state template (§4.3): a channel-name map
// applied to every light that has each channel, plus per-light overrides.
// It is read/write under the pointer swap; never mutated in place.
type Template struct {
	All    map[string]uint8
	Lights map[int]map[string]uint8
}

// RoomTone lazily rebuilds a blank state from the current template each time
// the orchestrator asks. initial_time is set to the caller's tick wall-clock.
type RoomTone struct {
	cfg *state.Config

	mu       sync.RWMutex
	template *Template
}

// New creates a RoomTone for the given physical config with a default
// template: the room comes on as warm light at 80% (warm channel for color
// lights, brightness for relay spotlights), so a fresh boot lit rather than
// dark. 204 = round(0.8 * 255).
func New(cfg *state.Config) *RoomTone {
	return &RoomTone{
		cfg: cfg,
		template: &Template{
			All:    map[string]uint8{"warm": 204, "brightness": 204},
			Lights: map[int]map[string]uint8{},
		},
	}
}

// Set replaces the template.
func (rt *RoomTone) Set(t *Template) {
	// Deep-clone so callers cannot mutate through the stored map.
	nt := &Template{All: cloneU8(t.All), Lights: map[int]map[string]uint8{}}
	for k, v := range t.Lights {
		nt.Lights[k] = cloneU8(v)
	}
	rt.mu.Lock()
	rt.template = nt
	rt.mu.Unlock()
}

// Get returns a snapshot of the current template.
func (rt *RoomTone) Get() *Template {
	rt.mu.RLock()
	defer rt.mu.RUnlock()
	nt := &Template{All: cloneU8(rt.template.All), Lights: map[int]map[string]uint8{}}
	for k, v := range rt.template.Lights {
		nt.Lights[k] = cloneU8(v)
	}
	return nt
}

// State generates a fresh blank light state for the given initial_time using
// the current template.
func (rt *RoomTone) State(initialTime int64) *state.State {
	rt.mu.RLock()
	defer rt.mu.RUnlock()
	return state.NewBlankState(rt.cfg, initialTime, rt.template.All, rt.template.Lights)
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
