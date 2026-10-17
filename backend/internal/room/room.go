// Package room implements the roomtone shader (§4.3, spec §"the roomtone
// shader") run by the orchestrator directly: it generates a fresh blank light
// state every tick from a per-light template.
package room

import (
	"encoding/json"
	"fmt"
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
	Lights map[int]map[string]float32 `json:"lights"`
}

// UnmarshalJSON reads a template, refusing null values: encoding/json would
// otherwise read them as 0 and switch the light off. Other non-numbers fail
// to decode on their own.
func (t *Template) UnmarshalJSON(b []byte) error {
	var raw struct {
		Lights map[int]map[string]*float32 `json:"lights"`
	}
	if err := json.Unmarshal(b, &raw); err != nil {
		return err
	}
	t.Lights = make(map[int]map[string]float32, len(raw.Lights))
	for id, ch := range raw.Lights {
		m := make(map[string]float32, len(ch))
		for name, v := range ch {
			if v == nil {
				return fmt.Errorf("light %d channel %q: null is not a number", id, name)
			}
			m[name] = *v
		}
		t.Lights[id] = m
	}
	return nil
}

// RoomTone lazily rebuilds a blank state from the current template each time
// the orchestrator asks. initial_time is set to the caller's tick wall-clock.
type RoomTone struct {
	cfg *state.Config

	mu       sync.RWMutex
	template *Template
}

// Default is the room tone a fresh boot comes on with, so the room is lit
// rather than dark: 3000 K at 700 lm, built from the white LEDs. a and b are
// the 3000 K point on the Planckian locus in OKLab at L = 1, computed as
// Walter's Lemtone tool page does (its 2700 K lands on the firmware's golden
// wire codes 1139 / 1616; 3000 K encodes as 1121 / 1592).
var Default = map[string]float32{
	"a":          0.0600728851,
	"b":          0.134711643,
	"brightness": 0.7,
	"fidelity":   1,
}

// New creates a RoomTone for the given physical config with the Default
// template: every light gets each Default channel it has. Lights with only a
// brightness channel (the relay-switched old bulbs) start off.
func New(cfg *state.Config) *RoomTone {
	t := &Template{Lights: map[int]map[string]float32{}}
	for _, lc := range cfg.Lights {
		m := map[string]float32{}
		for _, name := range lc.Channels.Names {
			if v, ok := Default[name]; ok {
				m[name] = v
			}
		}
		if len(lc.Channels.Names) == 1 && lc.Channels.Names[0] == "brightness" {
			m["brightness"] = 0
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
	nt := &Template{Lights: make(map[int]map[string]float32, len(rt.template.Lights)+len(t.Lights))}
	for id, ch := range rt.template.Lights {
		nt.Lights[id] = cloneChannels(ch)
	}
	for id, ch := range t.Lights {
		m, ok := nt.Lights[id]
		if !ok {
			m = map[string]float32{}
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
	nt := &Template{Lights: make(map[int]map[string]float32, len(rt.template.Lights))}
	for k, v := range rt.template.Lights {
		nt.Lights[k] = cloneChannels(v)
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

func cloneChannels(m map[string]float32) map[string]float32 {
	if m == nil {
		return nil
	}
	out := make(map[string]float32, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}