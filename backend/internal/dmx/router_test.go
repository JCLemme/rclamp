package dmx

import (
	"testing"

	"arclamp/internal/state"
)

func routerConfig() *Config {
	return &Config{
		Universes: map[string]UniverseConfig{
			"front": {ArtNet: &ArtNetUniverse{Universe: 1}},
			"back":  {ArtNet: &ArtNetUniverse{Universe: 2}},
		},
		Profiles: map[string]Profile{
			"rgb":    {Color: ColorRGB},
			"switch": {Color: ColorSwitch},
		},
		Bindings: []Binding{
			{Light: 1, Universe: "front", Address: 1, Profile: "rgb"},
			{Light: 2, Universe: "front", Address: 10, Profile: "switch"},
			{Light: 1, Universe: "back", Address: 100, Profile: "rgb"},
		},
	}
}

func TestRouterRendersBoundSlots(t *testing.T) {
	r := NewRouter(routerConfig())
	st := &state.State{Lights: []state.LightState{
		{ID: 1, Channels: map[string]float32{"a": 0, "b": 0, "brightness": 1, "fidelity": 0}},
		{ID: 2, Channels: map[string]float32{"on": 1}},
		{ID: 3, Channels: map[string]float32{"brightness": 1}},
	}}

	frames := r.Frames(st)
	if len(frames) != 2 {
		t.Fatalf("frames = %d, want 2", len(frames))
	}
	if frames[0].Universe != "back" || frames[1].Universe != "front" {
		t.Fatalf("universe order = %q,%q; want back,front", frames[0].Universe, frames[1].Universe)
	}

	back := frames[0].Slots
	front := frames[1].Slots
	if len(front) != MaxSlots {
		t.Fatalf("slots = %d, want %d", len(front), MaxSlots)
	}
	for i, want := range []byte{255, 255, 255} {
		if front[i] != want {
			t.Fatalf("front slot %d = %d, want %d", i+1, front[i], want)
		}
		if back[99+i] != want {
			t.Fatalf("back slot %d = %d, want %d (mirrored binding)", 100+i, back[99+i], want)
		}
	}
	if front[9] != 255 {
		t.Fatalf("relay slot 10 = %d, want 255", front[9])
	}
	if front[3] != 0 || front[11] != 0 {
		t.Fatalf("unbound slots not zero: %v", front[:12])
	}
}

func TestRouterSkipsUnboundLightsAndNilState(t *testing.T) {
	r := NewRouter(routerConfig())
	if r.Frames(nil) != nil {
		t.Fatal("nil state should yield no frames")
	}
	st := &state.State{Lights: []state.LightState{
		{ID: 3, Channels: map[string]float32{"brightness": 1}},
	}}
	frames := r.Frames(st)
	for _, f := range frames {
		for i, v := range f.Slots {
			if v != 0 {
				t.Fatalf("unbound light wrote slot %d = %d", i+1, v)
			}
		}
	}
}
