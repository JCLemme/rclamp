package dmx

import (
	"math"

	"arclamp/internal/state"
)

// renderProfile resolves one light's logical channels into the bytes its
// profile occupies, in profile channel order. Out-of-range values, NaN and
// Inf are handled here: this is the DMX analogue of the radio sink's encoder.
func renderProfile(p Profile, ch map[string]float32, maxLumens float64) []byte {
	switch p.Color {
	case ColorSwitch:
		on := finite(ch, "on", 0)
		if on >= state.OnThreshold {
			return []byte{255}
		}
		return []byte{0}
	case ColorDim:
		return []byte{unitByte(brightnessScale(ch, maxLumens))}
	case ColorRGB, ColorRGBW:
		r, g, b := oklabRGB(finite(ch, "a", 0), finite(ch, "b", 0))
		if p.Color == ColorRGBW {
			// fidelity picks how much of the neutral component comes from
			// the white channel. It is a mix weight, not a metameric solve.
			f := clamp01(finite(ch, "fidelity", 1))
			w := f * math.Min(r, math.Min(g, b))
			r -= w
			g -= w
			b -= w
			s := brightnessScale(ch, maxLumens)
			return []byte{unitByte(r * s), unitByte(g * s), unitByte(b * s), unitByte(w * s)}
		}
		s := brightnessScale(ch, maxLumens)
		return []byte{unitByte(r * s), unitByte(g * s), unitByte(b * s)}
	default:
		return nil // config validation makes this unreachable
	}
}

// brightnessScale is the requested flux as a fraction of the fixture's
// maximum, clamped to what an 8-bit channel can carry.
func brightnessScale(ch map[string]float32, maxLumens float64) float64 {
	lm := finite(ch, "brightness", 0) * state.LumensPerBrightness
	if lm <= 0 {
		return 0
	}
	return clamp01(lm / maxLumens)
}

// oklabRGB converts an OKLab colour at L = 1 into a normalised linear-sRGB
// chromaticity: the brightest channel is 1. Out-of-gamut components are
// clipped, then the colour is normalised so brightness stays a separate
// scalar. a = b = 0 is white.
func oklabRGB(a, b float64) (float64, float64, float64) {
	l := 1.0
	l_ := l + 0.3963377774*a + 0.2158037573*b
	m_ := l - 0.1055613458*a - 0.0638541728*b
	s_ := l - 0.0894841775*a - 1.2914855480*b

	L := l_ * l_ * l_
	M := m_ * m_ * m_
	S := s_ * s_ * s_

	r := 4.0767416621*L - 3.3077115913*M + 0.2309699292*S
	g := -1.2684380046*L + 2.6097574011*M - 0.3413193965*S
	bl := -0.0041960863*L - 0.7034186147*M + 1.7076147010*S

	r = math.Max(0, r)
	g = math.Max(0, g)
	bl = math.Max(0, bl)
	m := math.Max(r, math.Max(g, bl))
	if m <= 0 {
		return 0, 0, 0
	}
	return r / m, g / m, bl / m
}

// unitByte maps 0..1 to 0..255, clamping everything outside it.
func unitByte(v float64) uint8 {
	return uint8(math.Round(clamp01(v) * 255))
}

func clamp01(v float64) float64 {
	switch {
	case math.IsNaN(v):
		return 0
	case v < 0:
		return 0
	case v > 1:
		return 1
	default:
		return v
	}
}
