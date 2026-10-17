package radio

import (
	"bytes"
	"math"
	"testing"
)

// Byte-exact checks against the on-air protocol spec (little-endian multibyte).

func TestBuildLightUpdateV2(t *testing.T) {
	got := BuildLightUpdateV2([]Entry{
		{ID: 7, Color: Color{R: 1, G: 2, B: 3, WW: 4, CW: 5}},
		{ID: 9, Color: Color{R: 255}},
	})
	want := []byte{
		0x03, 2, // tag, entry_count
		7, 1, 2, 3, 4, 5,
		9, 255, 0, 0, 0, 0,
	}
	if !bytes.Equal(got, want) {
		t.Errorf("got % x, want % x", got, want)
	}
}

func TestBuildPreciseLightUpdate(t *testing.T) {
	got := BuildPreciseLightUpdate(7, PreciseColor{R: 1.0, G: 0.5})
	want := []byte{
		0x02, 7, // tag, bulb_id
		0x00, 0x00, 0x80, 0x3F, // 1.0f LE
		0x00, 0x00, 0x00, 0x3F, // 0.5f LE
		0x00, 0x00, 0x00, 0x00,
		0x00, 0x00, 0x00, 0x00,
		0x00, 0x00, 0x00, 0x00,
	}
	if !bytes.Equal(got, want) {
		t.Errorf("got % x, want % x", got, want)
	}
}

func TestBuildEnterDFU(t *testing.T) {
	got := BuildEnterDFU(0x01020304, 7, 0)
	want := []byte{
		0x04,                   // tag
		0x04, 0x03, 0x02, 0x01, // seq LE
		7, 0, // id start, bounds
		0x00, // cmd: enter DFU
	}
	if !bytes.Equal(got, want) {
		t.Errorf("got % x, want % x", got, want)
	}
}

func TestBuildSetConfig(t *testing.T) {
	got, err := BuildSetConfig(1, 8, 3, 0x0110, []byte{0xAA, 0xBB})
	if err != nil {
		t.Fatal(err)
	}
	want := []byte{
		0x04,
		1, 0, 0, 0, // seq LE
		8, 3, // ids 8..11
		0x01,       // cmd: set config
		0x10, 0x01, // key LE
		2,          // length
		0xAA, 0xBB, // value
	}
	if !bytes.Equal(got, want) {
		t.Errorf("got % x, want % x", got, want)
	}

	if _, err := BuildSetConfig(1, 0, 0, 0, make([]byte, 256)); err == nil {
		t.Error("expected error for a value longer than 255 bytes")
	}
}

func TestBuildReboot(t *testing.T) {
	got := BuildReboot(2, 1, 0)
	want := []byte{0x04, 2, 0, 0, 0, 1, 0, 0x02}
	if !bytes.Equal(got, want) {
		t.Errorf("got % x, want % x", got, want)
	}
}

func TestBuildRelaysUpdate(t *testing.T) {
	got := BuildRelaysUpdate([]uint8{0, 9, 64, 255})
	want := make([]byte, 33)
	want[0] = 0x40  // tag
	want[1] = 0x01  // id 0  -> byte 0, bit 0
	want[2] = 0x02  // id 9  -> byte 1, bit 1
	want[9] = 0x01  // id 64 -> byte 8, bit 0
	want[32] = 0x80 // id 255 -> byte 31, bit 7
	if !bytes.Equal(got, want) {
		t.Errorf("got % x, want % x", got, want)
	}
	if empty := BuildRelaysUpdate(nil); len(empty) != 33 || empty[0] != 0x40 || !bytes.Equal(empty[1:], make([]byte, 32)) {
		t.Errorf("all-off packet = % x", empty)
	}
}

func TestBuildLightUpdateLegacy(t *testing.T) {
	got := BuildLightUpdate(nil, 1, 7) // legacy DFU trigger for bulb 7
	want := []byte{0x01, 1, 7, 0}
	if !bytes.Equal(got, want) {
		t.Errorf("got % x, want % x", got, want)
	}
}

// ltCodes splits a 0x07 value word into its a, b, lumens and fidelity codes.
func ltCodes(w uint64) [4]int {
	return [4]int{int(w & 0x7ff), int(w >> 11 & 0x7ff), int(w >> 22 & 0xfff), int(w >> 34 & 0x3f)}
}

// TestLemtoneWordGolden pins the encoder to rc-bulb-firmware's golden entries
// (test/test_protocol.c): the tool page's 2700 K, ~300 lm, F 1 entry for bulb
// 7, and the all-ones-edges entry for bulb 55.
func TestLemtoneWordGolden(t *testing.T) {
	cases := []struct {
		id   uint8
		v    Lemtone
		want []byte
	}{
		// a 1139, b 1616, lum 3365, F 63, given as the firmware decodes them.
		{7, Lemtone{A: 0.0744, B: 0.1536, Lm: 300.506, F: 1}, []byte{0x07, 0x73, 0x84, 0x72, 0x49, 0xff}},
		// The 2700 K point itself (Planckian locus, OKLab at L = 1) lands on the same codes.
		{7, Lemtone{A: 0.074312, B: 0.153260, Lm: 300.506, F: 1}, []byte{0x07, 0x73, 0x84, 0x72, 0x49, 0xff}},
		// a 2047, b 0, lum 4095, F 63.
		{55, Lemtone{A: 0.8008, B: -1.1392, Lm: 7100.4, F: 1}, []byte{0x37, 0xff, 0x07, 0xc0, 0xff, 0xff}},
	}
	for _, c := range cases {
		got := BuildLemtoneUpdate([]LemtoneEntry{{ID: c.id, Value: c.v}})
		want := append([]byte{0x07, 0x01}, c.want...)
		if !bytes.Equal(got, want) {
			t.Errorf("%+v: got % x, want % x", c.v, got, want)
		}
	}
}

func TestLemtoneWordFields(t *testing.T) {
	cases := []struct {
		name string
		v    Lemtone
		want [4]int
	}{
		{"1 lm, F 0", Lemtone{Lm: 1}, [4]int{1046, 1424, 2048, 0}},
		{"2 lm", Lemtone{Lm: 2, F: 1}, [4]int{1046, 1424, 2208, 63}},
		{"off", Lemtone{Lm: 0, F: 1}, [4]int{1046, 1424, 0, 63}},
		{"negative is off", Lemtone{Lm: -5, F: 1}, [4]int{1046, 1424, 0, 63}},
		{"dimmer than the dimmest step stays on", Lemtone{Lm: 1e-9, F: 1}, [4]int{1046, 1424, 1, 63}},
		{"brighter than the top step", Lemtone{Lm: 1e6, F: 1}, [4]int{1046, 1424, 4095, 63}},
		{"fidelity clamps high", Lemtone{Lm: 1, F: 2}, [4]int{1046, 1424, 2048, 63}},
		{"fidelity clamps low", Lemtone{Lm: 1, F: -1}, [4]int{1046, 1424, 2048, 0}},
		{"NaN colour is white", Lemtone{A: float32(math.NaN()), B: float32(math.Inf(1)), Lm: 1, F: 1}, [4]int{1046, 1424, 2048, 63}},
		{"NaN lumens is off", Lemtone{Lm: float32(math.NaN()), F: 1}, [4]int{1046, 1424, 0, 63}},
		{"infinite lumens is the top step", Lemtone{Lm: float32(math.Inf(1)), F: 1}, [4]int{1046, 1424, 4095, 63}},
		{"NaN fidelity is 1", Lemtone{Lm: 1, F: float32(math.NaN())}, [4]int{1046, 1424, 2048, 63}},
	}
	for _, c := range cases {
		if got := ltCodes(LemtoneWord(c.v)); got != c.want {
			t.Errorf("%s: codes %v, want %v", c.name, got, c.want)
		}
	}
}

// TestLemtoneWordKeepsHue checks that a colour outside the a/b box moves toward
// white along its own hue instead of being clamped one axis at a time.
func TestLemtoneWordKeepsHue(t *testing.T) {
	decode := func(c [4]int) (a, b float64) {
		return float64(c[0]-ltAOffset) * ltABStep, float64(c[1]-ltBOffset) * ltABStep
	}
	for _, v := range []Lemtone{{A: 1, B: 1}, {A: 2, B: -0.3}, {A: -0.5, B: -3}, {A: -1.2, B: 0.9}} {
		v.Lm = 1
		a, b := decode(ltCodes(LemtoneWord(v)))
		if a < ltAMin-1e-9 || a > ltAMax+1e-9 || b < ltBMin-1e-9 || b > ltBMax+1e-9 {
			t.Errorf("%+v: (%.4f, %.4f) is outside the box", v, a, b)
		}
		want := math.Atan2(float64(v.B), float64(v.A))
		if got := math.Atan2(b, a); math.Abs(got-want) > 0.01 {
			t.Errorf("%+v: hue %.4f rad, want %.4f", v, got, want)
		}
	}
	// Inside the box nothing moves.
	if got := ltCodes(LemtoneWord(Lemtone{A: -0.8, B: 0.4, Lm: 1})); got[0] != 46 || got[1] != 1924 {
		t.Errorf("in-box colour moved: codes %v", got)
	}
}

func TestBuildLemtoneUpdate(t *testing.T) {
	entries := make([]LemtoneEntry, MaxEntriesPerPacket)
	for i := range entries {
		entries[i] = LemtoneEntry{ID: uint8(i + 1), Value: Lemtone{Lm: 1, F: 1}}
	}
	got := BuildLemtoneUpdate(entries)
	// tag, count, then 11 x (id + 5-byte word): 68 bytes, inside the bulbs' 70.
	if len(got) != 68 || got[0] != 0x07 || got[1] != 11 {
		t.Fatalf("header % x, length %d", got[:2], len(got))
	}
	w := LemtoneWord(Lemtone{Lm: 1, F: 1})
	for i := range entries {
		e := got[2+6*i : 8+6*i]
		want := []byte{byte(i + 1), byte(w), byte(w >> 8), byte(w >> 16), byte(w >> 24), byte(w >> 32)}
		if !bytes.Equal(e, want) {
			t.Fatalf("entry %d = % x, want % x", i, e, want)
		}
	}
}
