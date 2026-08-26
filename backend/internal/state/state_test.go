package state

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"testing"
)

func testConfig(t *testing.T) *Config {
	t.Helper()
	raw := `{
  "id_width": 1,
  "lights": [
    { "id": 1, "type": "br30", "channels": { "red":8, "green":8, "blue":8, "cold":8, "warm":8 } },
    { "id": 2, "type": "br30", "channels": { "red":8, "green":8, "blue":8, "cold":8, "warm":8 } },
    { "id": 33, "type": "par30", "channels": { "brightness":8 } }
  ]}`
	var c Config
	if err := json.Unmarshal([]byte(raw), &c); err != nil {
		t.Fatal(err)
	}
	return &c
}

func TestConfigChannelOrderPreserved(t *testing.T) {
	var c Config
	b := []byte(`{"id_width":1,"lights":[{"id":5,"type":"x","channels":{"cold":8,"warm":8,"red":8}}]}`)
	c.UnmarshalJSON(b)
	lc := c.Lights[0]
	want := []string{"cold", "warm", "red"}
	for i, n := range want {
		if lc.Channels.Names[i] != n {
			t.Fatalf("order[%d] = %v, want %v", i, lc.Channels.Names[i], n)
		}
	}
	if lc.Channels.Depth["warm"] != 8 {
		t.Fatalf("depth warm=%d", lc.Channels.Depth["warm"])
	}
}

func TestPackUnpackGolden(t *testing.T) {
	layout := LayoutFromConfig(testConfig(t))
	s := &State{
		InitialTime: 1710000000000,
		Lights: []LightState{
			{ID: 1, Channels: map[string]uint8{"red": 1, "blue": 255, "warm": 128}},
			{ID: 33, Channels: map[string]uint8{"brightness": 200}},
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
	// light 1: id=1, chan_mask = red(0)|blue(2)|warm(4) = 1+4+16 = 0b00010101
	want = append(want, 1, 0b00010101, 1, 255, 128)
	// light 33: id=33, chan_mask bit0 = 1, brightness=200
	want = append(want, 33, 0b00000001, 200)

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
	if back.Lights[0].Channels["red"] != 1 || back.Lights[0].Channels["blue"] != 255 || back.Lights[0].Channels["warm"] != 128 {
		t.Fatalf("light1 channels %v", back.Lights[0].Channels)
	}
	if back.Lights[1].Channels["brightness"] != 200 {
		t.Fatalf("light2 brightness %v", back.Lights[1].Channels)
	}
}

func TestCompleteFillsDefaults(t *testing.T) {
	layout := LayoutFromConfig(testConfig(t))
	st := &State{InitialTime: 9}
	st.Lights = append(st.Lights, LightState{ID: 1, Channels: map[string]uint8{"red": 7}})
	st.Lights = append(st.Lights, LightState{ID: 99, Channels: map[string]uint8{"red": 1}}) // unknown, dropped
	Complete(st, layout)
	if len(st.Lights) != 3 {
		t.Fatalf("want 3 lights, got %d", len(st.Lights))
	}
	if st.Lights[0].Channels["red"] != 7 || st.Lights[0].Channels["green"] != 0 {
		t.Fatalf("light1 red/green = %d/%d", st.Lights[0].Channels["red"], st.Lights[0].Channels["green"])
	}
	if st.Lights[2].Channels["brightness"] != 0 {
		t.Fatalf("par brightness=%d want 0", st.Lights[2].Channels["brightness"])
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
	// the light's 5 channels). The stray value byte must be skipped, not used
	// as an index.
	buf = append(buf, 1, 0b00100001, 7, 9)

	st, err := Unpack(buf, layout)
	if err != nil {
		t.Fatalf("unpack: %v", err)
	}
	if len(st.Lights) != 1 {
		t.Fatalf("lights = %d", len(st.Lights))
	}
	if st.Lights[0].Channels["red"] != 7 {
		t.Fatalf("red = %d, want 7", st.Lights[0].Channels["red"])
	}
	if _, ok := st.Lights[0].Channels["cold"]; ok {
		t.Fatal("cold should not be set (bit 5 masked off)")
	}
}

// TestRejectTooManyChannels ensures a light with more than 8 channels is
// rejected at config decode: chan_mask is 8 bits (format_rev 1), so a wider
// channel set would overflow Pack (M2).
func TestRejectTooManyChannels(t *testing.T) {
	raw := `{"id_width":1,"lights":[{"id":1,"type":"x","channels":{"a":8,"b":8,"c":8,"d":8,"e":8,"f":8,"g":8,"h":8,"i":8}}]}`
	var c Config
	if err := json.Unmarshal([]byte(raw), &c); err == nil {
		t.Fatal("expected error for 9-channel light")
	}
}

// TestPackUnpackIDWidth2 exercises the 2-byte id-width path of the codec.
func TestPackUnpackIDWidth2(t *testing.T) {
	raw := `{"id_width":2,"lights":[{"id":300,"type":"x","channels":{"red":8,"blue":8}}]}`
	var c Config
	if err := json.Unmarshal([]byte(raw), &c); err != nil {
		t.Fatal(err)
	}
	layout := LayoutFromConfig(&c)
	s := &State{InitialTime: 5, Lights: []LightState{{ID: 300, Channels: map[string]uint8{"blue": 99}}}}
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
	s := &State{Lights: []LightState{{ID: 999, Channels: map[string]uint8{"red": 1}}}}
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
		map[string]uint8{"red": 10},
		map[int]map[string]uint8{1: {"red": 200}})
	if s.InitialTime != 7 {
		t.Fatalf("initial_time = %d", s.InitialTime)
	}
	if got := s.Lights[0].Channels["red"]; got != 200 {
		t.Fatalf("light1 red = %d, want override 200", got)
	}
	if got := s.Lights[1].Channels["red"]; got != 10 {
		t.Fatalf("light2 red = %d, want global 10", got)
	}
}

// TestPackCountsSerializedLights ensures the header's light_count reflects
// what Pack actually wrote: a shader returning a phantom light id is dropped,
// so the header must not advertise it (which would desync Unpack's strict
// read) (item 31).
func TestPackCountsSerializedLights(t *testing.T) {
	layout := LayoutFromConfig(testConfig(t))
	s := &State{Lights: []LightState{
		{ID: 1, Channels: map[string]uint8{"red": 5}},
		{ID: 999, Channels: map[string]uint8{"red": 9}}, // unknown, dropped
		{ID: 33, Channels: map[string]uint8{"brightness": 7}},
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
