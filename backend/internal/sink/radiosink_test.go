package sink

import (
	"testing"

	"arclamp/internal/broadcast"
	"arclamp/internal/state"
)

func TestMapStateRGBCW(t *testing.T) {
	st := &state.State{Lights: []state.LightState{
		{ID: 1, Channels: map[string]uint8{"red": 10, "green": 20, "blue": 30, "cold": 40, "warm": 50}},
	}}
	updates := mapState(st)
	c, ok := updates[broadcast.LightID("1")]
	if !ok {
		t.Fatalf("light 1 not mapped: %v", updates)
	}
	if c.R != 10 || c.G != 20 || c.B != 30 || c.CW != 40 || c.WW != 50 {
		t.Fatalf("color = %+v", c)
	}
}

func TestMapStateSkipsNonRGBCW(t *testing.T) {
	st := &state.State{Lights: []state.LightState{
		{ID: 57, Channels: map[string]uint8{"brightness": 200}},
		{ID: 1, Channels: map[string]uint8{"red": 5, "green": 6, "blue": 7}},
	}}
	updates := mapState(st)
	if _, ok := updates[broadcast.LightID("57")]; ok {
		t.Fatalf("brightness-only light must be skipped: %v", updates)
	}
	if _, ok := updates[broadcast.LightID("1")]; !ok {
		t.Fatalf("RGBCW-ish light must be mapped: %v", updates)
	}
}

func TestMapStateSkipsOversizeID(t *testing.T) {
	// id 300 exceeds the uint8 bulb-id range; must be dropped even with colours.
	st := &state.State{Lights: []state.LightState{
		{ID: 300, Channels: map[string]uint8{"red": 1, "green": 2, "blue": 3}},
	}}
	if updates := mapState(st); len(updates) != 0 {
		t.Fatalf("id > 255 must be skipped: %v", updates)
	}
}

func TestMapColdToCW(t *testing.T) {
	// Confirm the locked colour mapping: cold->CW, warm->WW.
	st := &state.State{Lights: []state.LightState{
		{ID: 9, Channels: map[string]uint8{"cold": 128}},
	}}
	c := mapState(st)[broadcast.LightID("9")]
	if c.CW != 128 || c.WW != 0 {
		t.Fatalf("cold should map to CW: %+v", c)
	}
}

func TestMapRelaysThreshold(t *testing.T) {
	st := &state.State{Lights: []state.LightState{
		{ID: 64, Channels: map[string]uint8{"brightness": 128}},
		{ID: 65, Channels: map[string]uint8{"brightness": 127}},
		{ID: 1, Channels: map[string]uint8{"warm": 255}}, // no brightness: not a relay
		{ID: 300, Channels: map[string]uint8{"brightness": 255}},
	}}
	got := mapRelays(st)
	if len(got) != 2 || !got["64"] || got["65"] {
		t.Fatalf("relays = %v, want 64 on, 65 off, nothing else", got)
	}
}
