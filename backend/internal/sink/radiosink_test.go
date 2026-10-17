package sink

import (
	"math"
	"testing"

	"arclamp/internal/broadcast"
	"arclamp/internal/state"
)

func TestMapStateLemtone(t *testing.T) {
	st := &state.State{Lights: []state.LightState{
		{ID: 1, Channels: map[string]float32{"a": 0.069, "b": 0.147, "brightness": 0.8, "fidelity": 0.5}},
	}}
	got, ok := mapState(st)[broadcast.LightID("1")]
	if !ok {
		t.Fatal("light 1 not mapped")
	}
	if want := (broadcast.Lemtone{A: 0.069, B: 0.147, Lm: 800, F: 0.5}); got != want {
		t.Fatalf("value = %+v, want %+v", got, want)
	}
}

// TestMapStatePassesOutOfRange: the sink hands values on as the shaders left
// them, scaled to lumens; fitting them to the wire is the encoder's job.
func TestMapStatePassesOutOfRange(t *testing.T) {
	st := &state.State{Lights: []state.LightState{
		{ID: 1, Channels: map[string]float32{"a": -2, "b": 3, "brightness": 7.5, "fidelity": 4}},
	}}
	if got, want := mapState(st)["1"], (broadcast.Lemtone{A: -2, B: 3, Lm: 7500, F: 4}); got != want {
		t.Fatalf("value = %+v, want %+v", got, want)
	}
}

func TestMapStateDefaults(t *testing.T) {
	// No a/b: white. No fidelity: 1, all from the white LEDs.
	st := &state.State{Lights: []state.LightState{
		{ID: 2, Channels: map[string]float32{"brightness": 0.3}},
	}}
	if got, want := mapState(st)["2"], (broadcast.Lemtone{Lm: 300, F: 1}); got != want {
		t.Fatalf("value = %+v, want %+v", got, want)
	}
}

func TestMapStateSkipsLightsWithoutBrightness(t *testing.T) {
	st := &state.State{Lights: []state.LightState{
		{ID: 1, Channels: map[string]float32{"a": 0.1, "b": 0.1}},
		{ID: 2, Channels: map[string]float32{"red": 1}},
	}}
	if updates := mapState(st); len(updates) != 0 {
		t.Fatalf("lights without brightness must be skipped: %v", updates)
	}
}

func TestMapStateSkipsOversizeID(t *testing.T) {
	// id 300 exceeds the uint8 bulb-id range; must be dropped.
	st := &state.State{Lights: []state.LightState{
		{ID: 300, Channels: map[string]float32{"brightness": 1}},
	}}
	if updates := mapState(st); len(updates) != 0 {
		t.Fatalf("id > 255 must be skipped: %v", updates)
	}
}

func TestMapRelaysThreshold(t *testing.T) {
	st := &state.State{Lights: []state.LightState{
		{ID: 64, Channels: map[string]float32{"brightness": 0.4}},
		{ID: 65, Channels: map[string]float32{"brightness": 0.39}},
		{ID: 66, Channels: map[string]float32{"brightness": 3}},
		{ID: 67, Channels: map[string]float32{"brightness": float32(math.NaN())}},
		{ID: 1, Channels: map[string]float32{"a": 1}}, // no brightness: not a relay
		{ID: 300, Channels: map[string]float32{"brightness": 1}},
	}}
	got := mapRelays(st)
	want := map[broadcast.LightID]bool{"64": true, "65": false, "66": true, "67": false}
	if len(got) != len(want) {
		t.Fatalf("relays = %v, want %v", got, want)
	}
	for id, on := range want {
		if got[id] != on {
			t.Fatalf("relays = %v, want %v", got, want)
		}
	}
}
