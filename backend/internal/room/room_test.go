package room

import (
	"encoding/json"
	"testing"

	"arclamp/internal/state"
)

const roomTestConfig = `{"id_width":1,"light_types":[
  {"name":"br30","channels":["a","b","brightness","fidelity"]},
  {"name":"par30","channels":["brightness"]}],
 "lights":[
  {"id":1,"type":"br30"},
  {"id":33,"type":"par30"}]}`

func roomTestRT(t *testing.T) (*RoomTone, *state.Config) {
	t.Helper()
	var cfg state.Config
	if err := json.Unmarshal([]byte(roomTestConfig), &cfg); err != nil {
		t.Fatal(err)
	}
	return New(&cfg), &cfg
}

// TestDefaultWarmTemplate ensures a fresh RoomTone produces 2800 K white at
// brightness 0.8 (the wanted default before any template is set), and the
// relay PAR30s brightness 0.8 (on), so a fresh boot is lit, not dark.
func TestDefaultWarmTemplate(t *testing.T) {
	rt, _ := roomTestRT(t)
	bl := rt.State(1710000000000)
	if len(bl.Lights) != 2 {
		t.Fatalf("lights = %d, want 2", len(bl.Lights))
	}
	byID := map[int]state.LightState{}
	for _, ls := range bl.Lights {
		byID[ls.ID] = ls
	}
	br := byID[1].Channels
	want := map[string]float32{"a": 0.069097, "b": 0.146986, "brightness": 0.8, "fidelity": 1}
	for c, v := range want {
		if br[c] != v {
			t.Fatalf("br30 %s = %v, want %v", c, br[c], v)
		}
	}
	if got := byID[33].Channels; len(got) != 1 || got["brightness"] != 0.8 {
		t.Fatalf("par30 channels = %v, want just brightness 0.8", got)
	}
}

// TestMergeAppliesDelta ensures a merge touches only the named lights and
// channels; everything else keeps its current value (the default template
// keeps lighting the rest of the room).
func TestMergeAppliesDelta(t *testing.T) {
	rt, _ := roomTestRT(t)
	rt.Merge(&Template{Lights: map[int]map[string]float32{1: {"brightness": 0.25}}})
	bl := rt.State(1)
	byID := map[int]state.LightState{}
	for _, ls := range bl.Lights {
		byID[ls.ID] = ls
	}
	// BR30: brightness overridden...
	if got := byID[1].Channels["brightness"]; got != 0.25 {
		t.Fatalf("br30 brightness = %v, want 0.25", got)
	}
	// ...every other channel untouched by the delta.
	if got := byID[1].Channels["a"]; got != 0.069097 {
		t.Fatalf("br30 a = %v, want 0.069097 (untouched by delta)", got)
	}
	if got := byID[1].Channels["fidelity"]; got != 1 {
		t.Fatalf("br30 fidelity = %v, want 1", got)
	}
	// Light 33 not named in the delta at all: default stands.
	if got := byID[33].Channels["brightness"]; got != 0.8 {
		t.Fatalf("par30 brightness = %v, want 0.8 (light not mentioned)", got)
	}
}

// TestMergeAddsChannelToExistingLight ensures a merge can add a channel the
// light's template doesn't name yet, leaving the rest intact.
func TestMergeAddsChannelToExistingLight(t *testing.T) {
	rt, _ := roomTestRT(t)
	delete(rt.template.Lights[1], "fidelity")
	rt.Merge(&Template{Lights: map[int]map[string]float32{1: {"fidelity": 0.5}}})
	bl := rt.State(1)
	byID := map[int]state.LightState{}
	for _, ls := range bl.Lights {
		byID[ls.ID] = ls
	}
	if got := byID[1].Channels["fidelity"]; got != 0.5 {
		t.Fatalf("br30 fidelity = %v, want 0.5", got)
	}
	if got := byID[1].Channels["brightness"]; got != 0.8 {
		t.Fatalf("br30 brightness = %v, want 0.8", got)
	}
}

// TestValuesPassThrough ensures room tone stores values as given, outside the
// usual ranges too: only a sink maps them onto a device.
func TestValuesPassThrough(t *testing.T) {
	rt, _ := roomTestRT(t)
	rt.Merge(&Template{Lights: map[int]map[string]float32{1: {"brightness": 2.5, "a": -1.3}}})
	ch := rt.State(1).Lights[0].Channels
	if ch["brightness"] != 2.5 || ch["a"] != -1.3 {
		t.Fatalf("channels = %v, want brightness 2.5 and a -1.3 as given", ch)
	}
}

// TestMergeEmptyIsNoop ensures an empty template (the PUT-body-no-op case)
// changes nothing — an empty roomtone PUT can never darken the room.
func TestMergeEmptyIsNoop(t *testing.T) {
	rt, _ := roomTestRT(t)
	before := rt.State(1)
	rt.Merge(&Template{})
	rt.Merge(nil)
	after := rt.State(2)
	equalStates(t, before, after)
}

// TestMergeCarryOver pins the delta semantics: a value set by one merge
// persists into the next unless explicitly overridden (the reverse of the old
// replace-template semantics, where an updated template dropped everything it
// did not name).
func TestMergeCarryOver(t *testing.T) {
	rt, _ := roomTestRT(t)
	rt.Merge(&Template{Lights: map[int]map[string]float32{1: {"a": 0.2}}})
	rt.Merge(&Template{Lights: map[int]map[string]float32{1: {"b": -0.1}}})
	bl := rt.State(1)
	byID := map[int]state.LightState{}
	for _, ls := range bl.Lights {
		byID[ls.ID] = ls
	}
	if got := byID[1].Channels["a"]; got != 0.2 {
		t.Fatalf("br30 a = %v, want 0.2 (carried over between merges)", got)
	}
	if got := byID[1].Channels["b"]; got != -0.1 {
		t.Fatalf("br30 b = %v, want -0.1", got)
	}
}

// TestMergeIsolation ensures mutating the caller's template after Merge, or
// the snapshot returned by Get, never affects the stored template.
func TestMergeIsolation(t *testing.T) {
	rt, _ := roomTestRT(t)
	tpl := &Template{Lights: map[int]map[string]float32{1: {"a": 0.1}}}
	rt.Merge(tpl)
	tpl.Lights[1]["a"] = 0.9 // callers cannot mutate through the stored map
	snap := rt.Get()
	if got := snap.Lights[1]["a"]; got != 0.1 {
		t.Fatalf("stored a = %v after caller mutation, want 0.1", got)
	}
	// And the caller cannot mutate the returned snapshot.
	snap.Lights[1]["a"] = 0.5
	if got := rt.Get().Lights[1]["a"]; got != 0.1 {
		t.Fatalf("template mutated via snapshot: a = %v", got)
	}
}

// TestSetStampsInitialTime ensures the generated state carries the caller's
// tick wall-clock as initial_time.
func TestSetStampsInitialTime(t *testing.T) {
	rt, _ := roomTestRT(t)
	bl := rt.State(999)
	if bl.InitialTime != 999 {
		t.Fatalf("initial_time = %d, want 999", bl.InitialTime)
	}
}

// equalStates compares two states value-for-value.
func equalStates(t *testing.T, a, b *state.State) {
	t.Helper()
	if len(a.Lights) != len(b.Lights) {
		t.Fatalf("light count %d != %d", len(a.Lights), len(b.Lights))
	}
	byID := map[int]map[string]float32{}
	for _, ls := range b.Lights {
		byID[ls.ID] = ls.Channels
	}
	for _, ls := range a.Lights {
		other, ok := byID[ls.ID]
		if !ok {
			t.Fatalf("light %d missing from second state", ls.ID)
		}
		for k, v := range ls.Channels {
			if other[k] != v {
				t.Fatalf("light %v channel %s = %v, want %v", ls.ID, k, other[k], v)
			}
		}
	}
}