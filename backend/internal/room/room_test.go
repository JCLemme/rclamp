package room

import (
	"encoding/json"
	"testing"

	"arclamp/internal/state"
)

const roomTestConfig = `{"id_width":1,"lights":[
  {"id":1,"type":"br30","channels":{"red":8,"green":8,"blue":8,"cold":8,"warm":8}},
  {"id":33,"type":"par30","channels":{"brightness":8}}
]}`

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

// TestStateAppliesAllToEveryLight ensures the "all" map is applied to every
// light that has the channel, and unnamed channels default to 0 (§4.3).
func TestStateAppliesAllToEveryLight(t *testing.T) {
	rt, _ := roomTestRT(t)
	rt.Set(&Template{All: map[string]uint8{"red": 200, "warm": 128}})
	bl := rt.State(1)
	byID := map[int]state.LightState{}
	for _, ls := range bl.Lights {
		byID[ls.ID] = ls
	}
	// BR30 has red+warm.
	if got := byID[1].Channels["red"]; got != 200 {
		t.Fatalf("br30 red = %d, want 200", got)
	}
	if got := byID[1].Channels["warm"]; got != 128 {
		t.Fatalf("br30 warm = %d, want 128", got)
	}
	if got := byID[1].Channels["green"]; got != 0 {
		t.Fatalf("br30 unnamed green = %d, want 0", got)
	}
	// PAR30 has no red/warm -> all channels off.
	if got := byID[33].Channels["brightness"]; got != 0 {
		t.Fatalf("par30 brightness = %d, want 0 (no named channel)", got)
	}
}

// TestPerLightOverrides ensures per-light overrides supersede "all".
func TestPerLightOverrides(t *testing.T) {
	rt, _ := roomTestRT(t)
	rt.Set(&Template{
		All:    map[string]uint8{"red": 10},
		Lights: map[int]map[string]uint8{33: {"brightness": 255}},
	})
	bl := rt.State(1)
	byID := map[int]state.LightState{}
	for _, ls := range bl.Lights {
		byID[ls.ID] = ls
	}
	if got := byID[1].Channels["red"]; got != 10 {
		t.Fatalf("br30 red = %d, want 10", got)
	}
	if got := byID[33].Channels["brightness"]; got != 255 {
		t.Fatalf("par30 brightness = %d, want 255", got)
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

// TestSetIsolation ensures mutating the caller's template after Set does not
// affect the stored template (deep copy on Set and Get, §room pointer swap).
func TestSetIsolation(t *testing.T) {
	rt, _ := roomTestRT(t)
	tpl := &Template{All: map[string]uint8{"red": 1}, Lights: map[int]map[string]uint8{}}
	rt.Set(tpl)
	tpl.All["red"] = 99 // callers cannot mutate through the stored map
	snap := rt.Get()
	if got := snap.All["red"]; got != 1 {
		t.Fatalf("stored red = %d after caller mutation, want 1", got)
	}
	// And the caller cannot mutate the returned snapshot.
	snap.All["red"] = 55
	if got := rt.Get().All["red"]; got != 1 {
		t.Fatalf("template mutated via snapshot: red = %d", got)
	}
}

// TestTemplateCompleteNotDelta ensures unknown light channels the template does
// not name are 0 in the per-tick state — the template is complete, not a delta.
func TestTemplateCompleteNotDelta(t *testing.T) {
	rt, _ := roomTestRT(t)
	rt.Set(&Template{All: map[string]uint8{"red": 7}})
	first := rt.State(1)
	// A second template that drops red: the next state must NOT carry red over.
	rt.Set(&Template{All: map[string]uint8{"cold": 9}})
	second := rt.State(2)
	byID := map[int]state.LightState{}
	for _, ls := range second.Lights {
		byID[ls.ID] = ls
	}
	if got := byID[1].Channels["red"]; got != 0 {
		t.Fatalf("red carried over between templates = %d, want 0 (no implicit carry-over)", got)
	}
	if got := byID[1].Channels["cold"]; got != 9 {
		t.Fatalf("cold = %d, want 9", got)
	}
	_ = first
}
