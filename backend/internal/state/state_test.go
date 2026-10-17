package state

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"math"
	"reflect"
	"strings"
	"testing"
)

func testConfig(t *testing.T) *Config {
	t.Helper()
	raw := `{
  "id_width": 1,
  "light_types": [
    { "name": "br30", "channels": ["red","green","blue","cold","warm"] },
    { "name": "par30", "channels": ["brightness"] }
  ],
  "lights": [
    { "id": 1, "type": "br30" },
    { "id": 2, "type": "br30" },
    { "id": 33, "type": "par30" }
  ]}`
	var c Config
	if err := json.Unmarshal([]byte(raw), &c); err != nil {
		t.Fatal(err)
	}
	return &c
}

func TestConfigChannelOrderPreserved(t *testing.T) {
	var c Config
	b := []byte(`{"id_width":1,"light_types":[{"name":"x","channels":["cold","warm","red"]}],"lights":[{"id":5,"type":"x"}]}`)
	c.UnmarshalJSON(b)
	lc := c.Lights[0]
	want := []string{"cold", "warm", "red"}
	for i, n := range want {
		if lc.Channels.Names[i] != n {
			t.Fatalf("order[%d] = %v, want %v", i, lc.Channels.Names[i], n)
		}
	}
}

func TestConfigRejectsBadChannelLists(t *testing.T) {
	for name, channels := range map[string]string{
		"old depth map": `{"red":8}`,
		"duplicate":     `["a","a"]`,
		"empty name":    `["a",""]`,
		"not strings":   `[1,2]`,
	} {
		var c Config
		b := []byte(`{"id_width":1,"light_types":[{"name":"x","channels":` + channels + `}],"lights":[{"id":5,"type":"x"}]}`)
		if err := json.Unmarshal(b, &c); err == nil {
			t.Errorf("%s: channels %s accepted, want an error", name, channels)
		}
	}
}

func TestPackUnpackGolden(t *testing.T) {
	layout := LayoutFromConfig(testConfig(t))
	s := &State{
		InitialTime: 1710000000000,
		Lights: []LightState{
			{ID: 1, Channels: map[string]float32{"red": 1, "blue": -0.25, "warm": 3.5}},
			{ID: 33, Channels: map[string]float32{"brightness": 0.4}},
		},
	}
	got, err := Pack(s, layout)
	if err != nil {
		t.Fatal(err)
	}

	// Compile golden bytes by hand from §7.3 (LE).
	var want []byte
	h := make([]byte, 12)
	binary.LittleEndian.PutUint64(h[0:], 1710000000000)
	binary.LittleEndian.PutUint16(h[8:], 2) // light_count
	binary.LittleEndian.PutUint16(h[10:], FormatRev)
	want = append(want, h...)
	f32 := func(v float32) []byte { return binary.LittleEndian.AppendUint32(nil, math.Float32bits(v)) }
	// light 1: id=1, chan_mask = red(0)|blue(2)|warm(4) = 1+4+16 = 0b00010101,
	// then each value as a little-endian float32, in channel order
	want = append(want, 1, 0b00010101)
	want = append(append(append(want, f32(1)...), f32(-0.25)...), f32(3.5)...)
	// light 33: id=33, chan_mask bit0 = 1, brightness=0.4
	want = append(append(want, 33, 0b00000001), f32(0.4)...)

	if !bytes.Equal(got, want) {
		t.Fatalf("pack mismatch\n got %v\nwant %v", got, want)
	}

	back, err := Unpack(want, layout)
	if err != nil {
		t.Fatal(err)
	}
	if back.InitialTime != s.InitialTime {
		t.Fatalf("initial_time %d", back.InitialTime)
	}
	if len(back.Lights) != 2 {
		t.Fatalf("lights %d", len(back.Lights))
	}
	if back.Lights[0].Channels["red"] != 1 || back.Lights[0].Channels["blue"] != -0.25 || back.Lights[0].Channels["warm"] != 3.5 {
		t.Fatalf("light1 channels %v", back.Lights[0].Channels)
	}
	if back.Lights[1].Channels["brightness"] != 0.4 {
		t.Fatalf("light2 brightness %v", back.Lights[1].Channels)
	}
}

func TestCompleteFillsDefaults(t *testing.T) {
	layout := LayoutFromConfig(testConfig(t))
	st := &State{InitialTime: 9}
	st.Lights = append(st.Lights, LightState{ID: 1, Channels: map[string]float32{"red": 7}})
	st.Lights = append(st.Lights, LightState{ID: 99, Channels: map[string]float32{"red": 1}}) // unknown, dropped
	Complete(st, layout)
	if len(st.Lights) != 3 {
		t.Fatalf("want 3 lights, got %d", len(st.Lights))
	}
	if st.Lights[0].Channels["red"] != 7 || st.Lights[0].Channels["green"] != 0 {
		t.Fatalf("light1 red/green = %v/%v", st.Lights[0].Channels["red"], st.Lights[0].Channels["green"])
	}
	if st.Lights[2].Channels["brightness"] != 0 {
		t.Fatalf("par brightness=%v want 0", st.Lights[2].Channels["brightness"])
	}
}
func TestMergePersistsUntouched(t *testing.T) {
	layout := LayoutFromConfig(testConfig(t))
	base := &State{
		Lights: []LightState{
			{ID: 1, Channels: map[string]float32{"red": 200, "green": 100, "blue": 50, "cold": 25, "warm": 12}},
			{ID: 2, Channels: map[string]float32{"red": 201, "green": 101, "blue": 51, "cold": 26, "warm": 13}},
			{ID: 33, Channels: map[string]float32{"brightness": 88}},
		},
	}
	// Delta touches only light 1's red channel.
	st2 := &State{InitialTime: 9, Lights: []LightState{
		{ID: 1, Channels: map[string]float32{"red": 7}},
	}}
	Merge(st2, base, layout)
	if st2.InitialTime != 9 {
		t.Fatalf("initial_time lost: want 9, got %d", st2.InitialTime)
	}
	if len(st2.Lights) != 3 {
		t.Fatalf("want 3 lights, got %d", len(st2.Lights))
	}
	l1 := st2.Lights[0]
	if l1.ID != 1 {
		t.Fatalf("light order broke: want id 1, got %d", l1.ID)
	}
	if l1.Channels["red"] != 7 {
		t.Fatalf("light1 red = %v (delta must win)", l1.Channels["red"])
	}
	if l1.Channels["green"] != 100 || l1.Channels["blue"] != 50 || l1.Channels["cold"] != 25 || l1.Channels["warm"] != 12 {
		t.Fatalf("light1 untouched channels lost: %v", l1.Channels)
	}
	// Untouched lights inherit wholesale.
	if st2.Lights[1].Channels["red"] != 201 || st2.Lights[1].Channels["warm"] != 13 {
		t.Fatalf("light2 not inherited: %v", st2.Lights[1].Channels)
	}
	if st2.Lights[2].Channels["brightness"] != 88 {
		t.Fatalf("par not inherited: %v", st2.Lights[2].Channels)
	}
}

func TestMergeDeltaOverridesBase(t *testing.T) {
	layout := LayoutFromConfig(testConfig(t))
	base := &State{Lights: []LightState{
		{ID: 1, Channels: map[string]float32{"red": 200, "green": 100}},
		{ID: 2, Channels: map[string]float32{"red": 201}},
		{ID: 33, Channels: map[string]float32{"brightness": 88}},
	}}
	st := &State{Lights: []LightState{{ID: 1, Channels: map[string]float32{"red": 0}}}}
	Merge(st, base, layout)
	if st.Lights[0].Channels["red"] != 0 {
		t.Fatalf("explicit off did not override: %v", st.Lights[0].Channels)
	}
	if st.Lights[0].Channels["green"] != 100 {
		t.Fatalf("untouched green should persist: %v", st.Lights[0].Channels)
	}
}

func TestMergeNilBaseDefaultsZero(t *testing.T) {
	layout := LayoutFromConfig(testConfig(t))
	st := &State{Lights: []LightState{
		{ID: 1, Channels: map[string]float32{"red": 7}},
		{ID: 99, Channels: map[string]float32{"red": 1}}, // unknown, dropped
	}}
	Merge(st, nil, layout)
	if len(st.Lights) != 3 {
		t.Fatalf("want 3 lights, got %d", len(st.Lights))
	}
	if st.Lights[0].Channels["red"] != 7 {
		t.Fatalf("explicit red lost: %v", st.Lights[0].Channels)
	}
	if st.Lights[0].Channels["green"] != 0 || st.Lights[0].Channels["blue"] != 0 {
		t.Fatalf("untouched channels with nil base should zero: %v", st.Lights[0].Channels)
	}
	if st.Lights[1].Channels["red"] != 0 {
		t.Fatalf("light2 (untouched, nil base) should zero: %v", st.Lights[1].Channels)
	}
	if st.Lights[2].Channels["brightness"] != 0 {
		t.Fatalf("par should zero: %v", st.Lights[2].Channels)
	}
}

func TestMergeSharesUntouchedBaseMaps(t *testing.T) {
	layout := LayoutFromConfig(testConfig(t))
	base := &State{Lights: []LightState{
		{ID: 1, Channels: map[string]float32{"red": 200, "green": 100, "blue": 51}},
		{ID: 2, Channels: map[string]float32{"red": 201, "green": 101, "blue": 52}},
		{ID: 33, Channels: map[string]float32{"brightness": 88}},
	}}
	st := &State{Lights: []LightState{{ID: 1, Channels: map[string]float32{"red": 7}}}}
	// Snapshot map headers to compare identity after merge.
	baseL2 := base.Lights[1].Channels
	baseL33 := base.Lights[2].Channels
	baseL1 := base.Lights[0].Channels
	Merge(st, base, layout)
	if !reflect.DeepEqual(st.Lights[0].Channels, map[string]float32{"red": 7, "green": 100, "blue": 51, "cold": 0, "warm": 0}) {
		t.Fatalf("touched light1 merged: %v", st.Lights[0].Channels)
	}
	// Untouched lights must alias the base maps (share, not copy).
	if reflect.ValueOf(st.Lights[1].Channels).Pointer() != reflect.ValueOf(baseL2).Pointer() {
		t.Fatal("light 2 map not shared with base")
	}
	if reflect.ValueOf(st.Lights[2].Channels).Pointer() != reflect.ValueOf(baseL33).Pointer() {
		t.Fatal("par map not shared with base")
	}
	if reflect.ValueOf(st.Lights[0].Channels).Pointer() == reflect.ValueOf(baseL1).Pointer() {
		t.Fatal("touched light 1 must not share base map")
	}
}

// TestUnpackOversizeMask ensures a chan_mask bit beyond a light's real channel
// count does not index out of range (panic on hostile/foreign input).
func TestUnpackOversizeMask(t *testing.T) {
	layout := LayoutFromConfig(testConfig(t))
	var buf []byte
	h := make([]byte, 12)
	binary.LittleEndian.PutUint16(h[10:], FormatRev)
	h[8] = 1 // light_count = 1
	buf = append(buf, h...)
	// light 1: 5 channels (red..warm). mask sets bit 0 (red) and bit 5 (beyond
	// the light's 5 channels). The stray value must be skipped, not used as an
	// index.
	buf = append(buf, 1, 0b00100001)
	buf = binary.LittleEndian.AppendUint32(buf, math.Float32bits(7))
	buf = binary.LittleEndian.AppendUint32(buf, math.Float32bits(9))

	st, err := Unpack(buf, layout)
	if err != nil {
		t.Fatalf("unpack: %v", err)
	}
	if len(st.Lights) != 1 {
		t.Fatalf("lights = %d", len(st.Lights))
	}
	if st.Lights[0].Channels["red"] != 7 {
		t.Fatalf("red = %v, want 7", st.Lights[0].Channels["red"])
	}
	if _, ok := st.Lights[0].Channels["cold"]; ok {
		t.Fatal("cold should not be set (bit 5 masked off)")
	}
}

// TestRejectTooManyChannels ensures a light with more than 8 channels is
// rejected at config decode: chan_mask is 8 bits (format_rev 1), so a wider
// channel set would overflow Pack (M2).
func TestRejectTooManyChannels(t *testing.T) {
	raw := `{"id_width":1,"light_types":[{"name":"x","channels":["a","b","c","d","e","f","g","h","i"]}],"lights":[{"id":1,"type":"x"}]}`
	var c Config
	if err := json.Unmarshal([]byte(raw), &c); err == nil {
		t.Fatal("expected error for 9-channel light")
	}
}

// TestPackUnpackIDWidth2 exercises the 2-byte id-width path of the codec.
func TestPackUnpackIDWidth2(t *testing.T) {
	raw := `{"id_width":2,"light_types":[{"name":"x","channels":["red","blue"]}],"lights":[{"id":300,"type":"x"}]}`
	var c Config
	if err := json.Unmarshal([]byte(raw), &c); err != nil {
		t.Fatal(err)
	}
	layout := LayoutFromConfig(&c)
	s := &State{InitialTime: 5, Lights: []LightState{{ID: 300, Channels: map[string]float32{"blue": 99}}}}
	packed, err := Pack(s, layout)
	if err != nil {
		t.Fatal(err)
	}
	back, err := Unpack(packed, layout)
	if err != nil {
		t.Fatal(err)
	}
	if back.InitialTime != 5 || len(back.Lights) != 1 || back.Lights[0].ID != 300 || back.Lights[0].Channels["blue"] != 99 {
		t.Fatalf("roundtrip = %+v", back)
	}
}

// TestUnpackFailure paths: format_rev mismatch and truncated payloads error.
func TestUnpackFormatRevMismatch(t *testing.T) {
	layout := LayoutFromConfig(testConfig(t))
	buf := make([]byte, 12)
	binary.LittleEndian.PutUint16(buf[10:], FormatRev+1)
	if _, err := Unpack(buf, layout); err == nil {
		t.Fatal("expected format_rev mismatch error")
	}
}

func TestUnpackTruncated(t *testing.T) {
	layout := LayoutFromConfig(testConfig(t))
	// light_count=1 but no light bytes follow.
	buf := make([]byte, 12)
	binary.LittleEndian.PutUint16(buf[8:], 1)
	binary.LittleEndian.PutUint16(buf[10:], FormatRev)
	if _, err := Unpack(buf, layout); err == nil {
		t.Fatal("expected truncated-light error")
	}
	// Very short payload.
	if _, err := Unpack([]byte{1, 2}, layout); err == nil {
		t.Fatal("expected too-short error")
	}
}

// TestPackSkipsUnknownLight ensures Pack silently drops a light id absent from
// the layout instead of corrupting the stream.
func TestPackSkipsUnknownLight(t *testing.T) {
	layout := LayoutFromConfig(testConfig(t))
	s := &State{Lights: []LightState{{ID: 999, Channels: map[string]float32{"red": 1}}}}
	packed, err := Pack(s, layout)
	if err != nil {
		t.Fatal(err)
	}
	// The unknown light contributes no per-light bytes: payload is header only.
	// (Complete() guarantees only known lights reach Pack in production.)
	if len(packed) != 12 {
		t.Fatalf("packed len = %d, want 12 (header only; unknown light dropped)", len(packed))
	}
}

// TestNewBlankStateOverride ensures per-light values override global values.
func TestNewBlankStateOverride(t *testing.T) {
	cfg := testConfig(t)
	s := NewBlankState(cfg, 7,
		map[string]float32{"red": 10},
		map[int]map[string]float32{1: {"red": 200}})
	if s.InitialTime != 7 {
		t.Fatalf("initial_time = %d", s.InitialTime)
	}
	if got := s.Lights[0].Channels["red"]; got != 200 {
		t.Fatalf("light1 red = %v, want override 200", got)
	}
	if got := s.Lights[1].Channels["red"]; got != 10 {
		t.Fatalf("light2 red = %v, want global 10", got)
	}
}

// TestPackCountsSerializedLights ensures the header's light_count reflects
// what Pack actually wrote: a shader returning a phantom light id is dropped,
// so the header must not advertise it (which would desync Unpack's strict
// read) (item 31).
func TestPackCountsSerializedLights(t *testing.T) {
	layout := LayoutFromConfig(testConfig(t))
	s := &State{Lights: []LightState{
		{ID: 1, Channels: map[string]float32{"red": 5}},
		{ID: 999, Channels: map[string]float32{"red": 9}}, // unknown, dropped
		{ID: 33, Channels: map[string]float32{"brightness": 7}},
	}}
	packed, err := Pack(s, layout)
	if err != nil {
		t.Fatal(err)
	}
	n := binary.LittleEndian.Uint16(packed[8:])
	if n != 2 {
		t.Fatalf("light_count = %d, want 2", n)
	}
	back, err := Unpack(packed, layout)
	if err != nil {
		t.Fatalf("unpack own output: %v", err)
	}
	if len(back.Lights) != 2 || back.Lights[0].ID != 1 || back.Lights[1].ID != 33 {
		t.Fatalf("roundtrip lights = %+v", back.Lights)
	}
}

// TestLightTypesResolveChannels ensures each light's Channels are duplicated
// from its type's layout at load, that tags/coords decode, and that the
// per-light copy is independent (mutating one light cannot affect another of
// the same type).
func TestLightTypesResolveChannels(t *testing.T) {
	raw := `{"id_width":1,"light_types":[
	  {"name":"br30","channels":["red","green","blue","cold","warm"]},
	  {"name":"par30","channels":["brightness"]}],
	 "lights":[
	  {"id":1,"type":"br30","tags":["kitchen","pendant"],"coords":{"mm_x":2500,"mm_y":1000.5,"floor":5}},
	  {"id":2,"type":"br30"},
	  {"id":33,"type":"par30","tags":[],"coords":""}]}`
	var c Config
	if err := json.Unmarshal([]byte(raw), &c); err != nil {
		t.Fatal(err)
	}
	if len(c.LightTypes) != 2 || c.LightTypes[0].Name != "br30" {
		t.Fatalf("light_types = %+v", c.LightTypes)
	}
	l1 := c.Lights[0]
	wantNames := []string{"red", "green", "blue", "cold", "warm"}
	if !reflect.DeepEqual(l1.Channels.Names, wantNames) {
		t.Fatalf("br30 names = %v, want %v", l1.Channels.Names, wantNames)
	}
	if want := []string{"kitchen", "pendant"}; !reflect.DeepEqual(l1.Tags, want) {
		t.Fatalf("tags = %v, want %v", l1.Tags, want)
	}
	if want := (&Coords{MmX: 2500, MmY: 1000.5, Floor: 5}); !reflect.DeepEqual(l1.Coords, want) {
		t.Fatalf("coords = %+v, want %+v", l1.Coords, want)
	}
	if len(c.Lights[1].Tags) != 0 || c.Lights[1].Coords != nil {
		t.Fatalf("omitted tags/coords = %v, %+v", c.Lights[1].Tags, c.Lights[1].Coords)
	}
	// The empty string older files used for "unplaced" still loads as unplaced.
	if c.Lights[2].Coords != nil {
		t.Fatalf(`"coords":"" = %+v, want nil`, c.Lights[2].Coords)
	}
	par := c.Lights[2]
	if !reflect.DeepEqual(par.Channels.Names, []string{"brightness"}) {
		t.Fatalf("par names = %v", par.Channels.Names)
	}
	if par.Tags == nil || len(par.Tags) != 0 {
		t.Fatalf("empty tags should decode non-nil, got %#v", par.Tags)
	}
	// The per-light copy must be independent of the type's and of other lights'.
	l1.Channels.Names[0] = "RED"
	if c.LightTypes[0].Channels.Names[0] != "red" {
		t.Fatal("mutating a light mutated the type layout")
	}
	if c.Lights[1].Channels.Names[0] != "red" {
		t.Fatal("mutating a light mutated a sibling light")
	}
}

// TestRejectUnknownLightType ensures a light whose type names no entry in
// light_types is rejected at config decode.
func TestRejectUnknownLightType(t *testing.T) {
	raw := `{"id_width":1,"light_types":[{"name":"br30","channels":["red"]}],"lights":[
	  {"id":1,"type":"br30"},
	  {"id":2,"type":"par30"}]}`
	var c Config
	if err := json.Unmarshal([]byte(raw), &c); err == nil {
		t.Fatal("expected unknown-type error")
	}
}

// TestRejectDuplicateLightType ensures two light_types entries sharing a name
// are rejected at config decode.
func TestRejectDuplicateLightType(t *testing.T) {
	raw := `{"id_width":1,"light_types":[
	  {"name":"br30","channels":["red"]},
	  {"name":"br30","channels":["blue"]}],
	 "lights":[]}`
	var c Config
	if err := json.Unmarshal([]byte(raw), &c); err == nil {
		t.Fatal("expected duplicate-type error")
	}
}

// TestToJSObjectEmitsMetadata ensures tags/coords from the layout reach the
// JS-visible object per light. The shader return path only decodes id +
// channels, so shaders cannot write these fields back (read-only by
// construction).
func TestToJSObjectEmitsMetadata(t *testing.T) {
	raw := `{"id_width":1,"light_types":[{"name":"br30","channels":["red"]}],
	 "lights":[{"id":1,"type":"br30","tags":["kitchen"],"coords":{"mm_x":2500,"mm_y":1000,"floor":4}},
	           {"id":2,"type":"br30"}]}`
	var c Config
	if err := json.Unmarshal([]byte(raw), &c); err != nil {
		t.Fatal(err)
	}
	layout := LayoutFromConfig(&c)
	if !reflect.DeepEqual(layout.Tags[1], []string{"kitchen"}) {
		t.Fatalf("layout tags[1] = %#v", layout.Tags[1])
	}
	if want := (&Coords{MmX: 2500, MmY: 1000, Floor: 4}); !reflect.DeepEqual(layout.Coords[1], want) {
		t.Fatalf("layout coords[1] = %+v", layout.Coords[1])
	}
	st := &State{InitialTime: 5, Lights: []LightState{
		{ID: 1, Channels: map[string]float32{"red": 1}},
		{ID: 2, Channels: map[string]float32{"red": 2}},
	}}
	obj := st.ToJSObject(layout)
	lights := obj["lights"].([]map[string]any)
	if !reflect.DeepEqual(lights[0]["tags"], []string{"kitchen"}) {
		t.Fatalf("light1 tags = %#v", lights[0]["tags"])
	}
	// Shaders see coords as JSON: an object, or null when unplaced.
	if b, _ := json.Marshal(lights[0]["coords"]); string(b) != `{"mm_x":2500,"mm_y":1000,"floor":4}` {
		t.Fatalf("light1 coords = %s", b)
	}
	// Omitted tags decode to an empty array, never null: l.tags.map works
	// unconditionally in shaders.
	if tags, ok := lights[1]["tags"].([]string); !ok || len(tags) != 0 {
		t.Fatalf("light2 tags = %#v, want empty array", lights[1]["tags"])
	}
	if b, _ := json.Marshal(lights[1]["coords"]); string(b) != "null" {
		t.Fatalf("light2 coords = %s, want null", b)
	}
	// Metadata is not state: it must never leak into the wire codec.
	packed, err := Pack(st, layout)
	if err != nil {
		t.Fatal(err)
	}
	back, err := Unpack(packed, layout)
	if err != nil {
		t.Fatal(err)
	}
	for _, ls := range back.Lights {
		if len(ls.Channels) != 1 {
			t.Fatalf("unpacked light %d channels = %v", ls.ID, ls.Channels)
		}
	}
}

// TestCoordsRejectsBadShapes ensures a malformed coords fails the load with
// the light named, rather than silently leaving the light unplaced.
func TestCoordsRejectsBadShapes(t *testing.T) {
	for _, coords := range []string{
		`"2.5,1.0"`,
		`{"mm_x":1,"mm_y":2}`,
		`{"mm_x":1,"mm_y":2,"floor":4,"z":0}`,
		`[1,2,4]`,
	} {
		raw := `{"id_width":1,"light_types":[{"name":"br30","channels":["red"]}],
		 "lights":[{"id":7,"type":"br30","coords":` + coords + `}]}`
		var c Config
		err := json.Unmarshal([]byte(raw), &c)
		if err == nil || !strings.Contains(err.Error(), "light 7") {
			t.Errorf("coords %s: err = %v, want a light 7 error", coords, err)
		}
	}
}

// TestRails covers lights hung on rails: coords filled in from the rail, or
// checked against it, and every way a rail reference can be wrong.
func TestRails(t *testing.T) {
	load := func(rails, lights string) (*Config, error) {
		raw := `{"id_width":1,"light_types":[{"name":"br30","channels":["red"]}],
		 "rails":[` + rails + `],"lights":[` + lights + `]}`
		var c Config
		err := json.Unmarshal([]byte(raw), &c)
		return &c, err
	}
	const rail = `{"id":"r1","floor":5,"from":{"mm_x":1000,"mm_y":2000},"to":{"mm_x":1000,"mm_y":6000}}`

	c, err := load(rail, `{"id":1,"type":"br30","rail":{"id":"r1","mm_along":1500}},
	  {"id":2,"type":"br30","coords":{"mm_x":1002,"mm_y":4000,"floor":5},"rail":{"id":"r1","mm_along":2000}},
	  {"id":3,"type":"br30"}`)
	if err != nil {
		t.Fatal(err)
	}
	if want := (Rail{ID: "r1", Floor: 5, From: Point{1000, 2000}, To: Point{1000, 6000}}); !reflect.DeepEqual(c.Rails, []Rail{want}) {
		t.Fatalf("rails = %+v", c.Rails)
	}
	if want := (&Coords{MmX: 1000, MmY: 3500, Floor: 5}); !reflect.DeepEqual(c.Lights[0].Coords, want) {
		t.Fatalf("coords filled from rail = %+v, want %+v", c.Lights[0].Coords, want)
	}
	if c.Lights[1].Coords.MmX != 1002 {
		t.Fatalf("coords within slack of the rail should be kept as written, got %+v", c.Lights[1].Coords)
	}
	if c.Lights[2].Rail != nil || c.Lights[2].Coords != nil {
		t.Fatalf("light without rail or coords = %+v", c.Lights[2])
	}

	obj := (&State{Lights: []LightState{{ID: 1}, {ID: 3}}}).ToJSObject(LayoutFromConfig(c))
	lights := obj["lights"].([]map[string]any)
	if b, _ := json.Marshal(lights[0]["rail"]); string(b) != `{"id":"r1","mm_along":1500}` {
		t.Fatalf("shader rail = %s", b)
	}
	if b, _ := json.Marshal(lights[1]["rail"]); string(b) != "null" {
		t.Fatalf("shader rail for an unrailed light = %s, want null", b)
	}

	for name, tc := range map[string]struct{ rails, lights, want string }{
		"unknown rail":    {rail, `{"id":7,"type":"br30","rail":{"id":"r9","mm_along":0}}`, `light 7: unknown rail "r9"`},
		"off the end":     {rail, `{"id":7,"type":"br30","rail":{"id":"r1","mm_along":4100}}`, "light 7: mm_along 4100 is off rail"},
		"coords disagree": {rail, `{"id":7,"type":"br30","coords":{"mm_x":1500,"mm_y":3000,"floor":5},"rail":{"id":"r1","mm_along":1000}}`, "light 7: coords"},
		"wrong floor":     {rail, `{"id":7,"type":"br30","coords":{"mm_x":1000,"mm_y":3000,"floor":4},"rail":{"id":"r1","mm_along":1000}}`, "light 7: coords"},
		"duplicate rail":  {rail + "," + rail, `{"id":7,"type":"br30"}`, `duplicate rail id "r1"`},
		"rail missing to": {`{"id":"r2","floor":5,"from":{"mm_x":0,"mm_y":0}}`, `{"id":7,"type":"br30"}`, "rail needs all of"},
		"spot missing mm": {rail, `{"id":7,"type":"br30","rail":{"id":"r1"}}`, `light 7: rail needs both "id" and "mm_along"`},
		"unknown key":     {`{"id":"r2","floor":5,"from":{"mm_x":0,"mm_y":0},"to":{"mm_x":0,"mm_y":1},"z":1}`, `{"id":7,"type":"br30"}`, "rail must be"},
	} {
		if _, err := load(tc.rails, tc.lights); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: err = %v, want it to mention %q", name, err, tc.want)
		}
	}
}
