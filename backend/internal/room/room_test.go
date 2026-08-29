package room

import (
	"encoding/json"
	"testing"

	"arclamp/internal/state"
)

const roomTestConfig = `{"id_width":1,"light_types":[
  {"name":"br30","channels":{"red":8,"green":8,"blue":8,"cold":8,"warm":8}},
  {"name":"par30","channels":{"brightness":8}}],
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

// TestDefaultWarmTemplate ensures a fresh RoomTone produces warm-white light
// at 80% (the wanted default before any template is set): the color BR30s get
// warm=204 (red/green/blue/cold off), and the relay PAR30s get brightness=204
// (on at 80%) so a fresh boot is lit, not dark.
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
	if br["warm"] != 204 {
		t.Fatalf("br30 warm = %d, want 204 (80%%)", br["warm"])
	}
	for _, c := range []string{"red", "green", "blue", "cold"} {
		if br[c] != 0 {
			t.Fatalf("br30 %s = %d, want 0", c, br[c])
		}
	}
	if got := byID[33].Channels["brightness"]; got != 204 {
		t.Fatalf("par30 brightness = %d, want 204 (on at 80%%)", got)
	}
}

// TestMergeAppliesDelta ensures a merge touches only the named lights and
// channels; everything else keeps its current value (the default template
// keeps lighting the rest of the room).
func TestMergeAppliesDelta(t *testing.T) {
	rt, _ := roomTestRT(t)
	rt.Merge(&Template{Lights: map[int]map[string]uint8{1: {"red": 200}}})
	bl := rt.State(1)
	byID := map[int]state.LightState{}
	for _, ls := range bl.Lights {
		byID[ls.ID] = ls
	}
	// BR30: red overridden...
	if got := byID[1].Channels["red"]; got != 200 {
		t.Fatalf("br30 red = %d, want 200", got)
	}
	// ...every other channel untouched by the delta.
	if got := byID[1].Channels["warm"]; got != 204 {
		t.Fatalf("br30 warm = %d, want 204 (untouched by delta)", got)
	}
	if got := byID[1].Channels["green"]; got != 0 {
		t.Fatalf("br30 green = %d, want 0", got)
	}
	// Light 33 not named in the delta at all: default stands.
	if got := byID[33].Channels["brightness"]; got != 204 {
		t.Fatalf("par30 brightness = %d, want 204 (light not mentioned)", got)
	}
}

// TestMergeAddsChannelToExistingLight ensures a merge can add a channel a
// light does not currently have, leaving the rest intact.
func TestMergeAddsChannelToExistingLight(t *testing.T) {
	rt, _ := roomTestRT(t)
	rt.Merge(&Template{Lights: map[int]map[string]uint8{1: {"green": 3}}})
	bl := rt.State(1)
	byID := map[int]state.LightState{}
	for _, ls := range bl.Lights {
		byID[ls.ID] = ls
	}
	if got := byID[1].Channels["green"]; got != 3 {
		t.Fatalf("br30 green = %d, want 3", got)
	}
	if got := byID[1].Channels["warm"]; got != 204 {
		t.Fatalf("br30 warm = %d, want 204", got)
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
	rt.Merge(&Template{Lights: map[int]map[string]uint8{1: {"red": 7}}})
	rt.Merge(&Template{Lights: map[int]map[string]uint8{1: {"cold": 9}}})
	bl := rt.State(1)
	byID := map[int]state.LightState{}
	for _, ls := range bl.Lights {
		byID[ls.ID] = ls
	}
	if got := byID[1].Channels["red"]; got != 7 {
		t.Fatalf("br30 red = %d, want 7 (carried over between merges)", got)
	}
	if got := byID[1].Channels["cold"]; got != 9 {
		t.Fatalf("br30 cold = %d, want 9", got)
	}
}

// TestMergeIsolation ensures mutating the caller's template after Merge, or
// the snapshot returned by Get, never affects the stored template.
func TestMergeIsolation(t *testing.T) {
	rt, _ := roomTestRT(t)
	tpl := &Template{Lights: map[int]map[string]uint8{1: {"red": 1}}}
	rt.Merge(tpl)
	tpl.Lights[1]["red"] = 99 // callers cannot mutate through the stored map
	snap := rt.Get()
	if got := snap.Lights[1]["red"]; got != 1 {
		t.Fatalf("stored red = %d after caller mutation, want 1", got)
	}
	// And the caller cannot mutate the returned snapshot.
	snap.Lights[1]["red"] = 55
	if got := rt.Get().Lights[1]["red"]; got != 1 {
		t.Fatalf("template mutated via snapshot: red = %d", got)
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
	byID := map[int]map[string]uint8{}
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
				t.Fatalf("light %d channel %s = %d, want %d", ls.ID, k, other[k], v)
			}
		}
	}
}