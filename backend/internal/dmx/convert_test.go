package dmx

import (
	"math"
	"testing"
)

func TestRenderRGBWhite(t *testing.T) {
	p := Profile{Color: ColorRGB}
	got := renderProfile(p, map[string]float32{"brightness": 1, "a": 0, "b": 0}, 1000)
	want := []byte{255, 255, 255}
	assertBytes(t, got, want)
}

func TestRenderRGBReference(t *testing.T) {
	// Pins the OKLab -> linear-sRGB matrix: 3000 K-ish warm white.
	got := renderProfile(Profile{Color: ColorRGB}, map[string]float32{
		"brightness": 1, "a": 0.06, "b": 0.134,
	}, 1000)
	assertBytes(t, got, []byte{255, 122, 40})
}

func TestRenderRGBBrightnessScale(t *testing.T) {
	p := Profile{Color: ColorRGB}
	got := renderProfile(p, map[string]float32{"brightness": 0.5, "a": 0, "b": 0}, 1000)
	assertBytes(t, got, []byte{128, 128, 128})

	got = renderProfile(p, map[string]float32{"brightness": 1, "a": 0, "b": 0}, 2000)
	assertBytes(t, got, []byte{128, 128, 128})

	got = renderProfile(p, map[string]float32{"brightness": 10, "a": 0, "b": 0}, 1000)
	assertBytes(t, got, []byte{255, 255, 255})
}

func TestRenderRGBWWhiteMix(t *testing.T) {
	p := Profile{Color: ColorRGBW}
	got := renderProfile(p, map[string]float32{"brightness": 1, "a": 0, "b": 0, "fidelity": 1}, 1000)
	assertBytes(t, got, []byte{0, 0, 0, 255})

	got = renderProfile(p, map[string]float32{"brightness": 1, "a": 0, "b": 0, "fidelity": 0}, 1000)
	assertBytes(t, got, []byte{255, 255, 255, 0})

	got = renderProfile(p, map[string]float32{"brightness": 1, "a": 0, "b": 0, "fidelity": 0.5}, 1000)
	assertBytes(t, got, []byte{128, 128, 128, 128})
}

func TestRenderDimAndSwitch(t *testing.T) {
	dim := Profile{Color: ColorDim}
	assertBytes(t, renderProfile(dim, map[string]float32{"brightness": 0.5}, 1000), []byte{128})
	assertBytes(t, renderProfile(dim, map[string]float32{"brightness": 1}, 2000), []byte{128})
	assertBytes(t, renderProfile(dim, map[string]float32{}, 1000), []byte{0})
	assertBytes(t, renderProfile(dim, map[string]float32{"brightness": float32(math.NaN())}, 1000), []byte{0})

	sw := Profile{Color: ColorSwitch}
	assertBytes(t, renderProfile(sw, map[string]float32{"on": 0.5}, 1000), []byte{255})
	assertBytes(t, renderProfile(sw, map[string]float32{"on": 0.49}, 1000), []byte{0})
	assertBytes(t, renderProfile(sw, map[string]float32{"on": float32(math.NaN())}, 1000), []byte{0})
}

func TestRenderRGBIsNotFlat(t *testing.T) {
	p := Profile{Color: ColorRGB}
	got := renderProfile(p, map[string]float32{"brightness": 1, "a": 0.2, "b": 0}, 1000)
	if got[0] != 255 {
		t.Fatalf("red channel = %d, want 255 (got %v)", got[0], got)
	}
	if got[0] == got[1] && got[1] == got[2] {
		t.Fatalf("colour collapsed to grey: %v", got)
	}
}

func TestRenderExtremeColourDoesNotPanic(t *testing.T) {
	p := Profile{Color: ColorRGB}
	for _, v := range []float32{-5, -1, 0, 1, 5, float32(math.Inf(1)), float32(math.NaN())} {
		got := renderProfile(p, map[string]float32{"brightness": 1, "a": v, "b": -v}, 1000)
		if len(got) != 3 {
			t.Fatalf("len = %d, want 3", len(got))
		}
	}
}

func assertBytes(t *testing.T, got, want []byte) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("got %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("got %v, want %v", got, want)
		}
	}
}
