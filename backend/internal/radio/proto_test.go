package radio

import (
	"bytes"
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
