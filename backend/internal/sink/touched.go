package sink

import (
	"encoding/binary"
	"fmt"
	"strings"
)

// Include is what a scene websocket client asked for with ?include=: the
// frames (each light's final state, as ever), the touched section (what
// each shader did to the lights in that frame), or both. A client that
// doesn't say gets the frames alone, exactly as before ?include= existed.
type Include struct {
	Frames  bool
	Touched bool
}

// FramesOnly is the stream for a client that doesn't send ?include=.
var FramesOnly = Include{Frames: true}

// ParseInclude reads the ?include= values (each a comma-separated list of
// "frames" and "touched"). None at all is FramesOnly; an empty list, or a
// name it doesn't know, is an error.
func ParseInclude(values []string) (Include, error) {
	if values == nil {
		return FramesOnly, nil
	}
	var inc Include
	for _, v := range values {
		for _, name := range strings.Split(v, ",") {
			switch strings.TrimSpace(name) {
			case "frames":
				inc.Frames = true
			case "touched":
				inc.Touched = true
			case "":
			default:
				return Include{}, fmt.Errorf("include: unknown %q (it takes frames and touched)", name)
			}
		}
	}
	if !inc.Frames && !inc.Touched {
		return Include{}, fmt.Errorf("include: name frames, touched, or both")
	}
	return inc, nil
}

// ShaderBits is one shader's part of a frame's touched section: which
// lights its latest render changed (before its mask and mute), its mask, and
// whether it's muted. Bitfields are over the lights in config order (bit i
// of byte i/8 is the i-th light of GET /v1/lights); a short or nil one reads
// as zeros.
type ShaderBits struct {
	ID      int64
	Muted   bool
	Touched []byte
	Mask    []byte
}

// Flag bits on each shader in the touched section; the rest are reserved, 0.
const touchedMuted = 1 << 0

// appendTouched appends the touched section to a frame's message:
//
//	u16 LE  shader_count
//	u16 LE  field_bytes (ceil(lights / 8))
//	per shader, in scene order (the roomtone isn't one):
//	  u32 LE  shader id
//	  u8      flags: bit 0 muted
//	  u8 × field_bytes  touched
//	  u8 × field_bytes  mask
func appendTouched(buf []byte, shaders []ShaderBits, fieldBytes int) []byte {
	buf = binary.LittleEndian.AppendUint16(buf, uint16(len(shaders)))
	buf = binary.LittleEndian.AppendUint16(buf, uint16(fieldBytes))
	for _, s := range shaders {
		buf = binary.LittleEndian.AppendUint32(buf, uint32(s.ID))
		var flags byte
		if s.Muted {
			flags |= touchedMuted
		}
		buf = append(buf, flags)
		buf = appendField(buf, s.Touched, fieldBytes)
		buf = appendField(buf, s.Mask, fieldBytes)
	}
	return buf
}

// appendField appends a bitfield at exactly n bytes, zero-padded.
func appendField(buf, field []byte, n int) []byte {
	if len(field) > n {
		field = field[:n]
	}
	buf = append(buf, field...)
	for i := len(field); i < n; i++ {
		buf = append(buf, 0)
	}
	return buf
}

// touchedJSON is the touched section of a ?full=json frame: each shader with
// its lights by id rather than as bitfields.
type touchedJSON struct {
	ID      int64 `json:"id"`
	Muted   bool  `json:"muted"`
	Touched []int `json:"touched"`
	Mask    []int `json:"mask"`
}

func touchedObjects(shaders []ShaderBits, order []int) []touchedJSON {
	out := make([]touchedJSON, 0, len(shaders))
	for _, s := range shaders {
		out = append(out, touchedJSON{ID: s.ID, Muted: s.Muted, Touched: lightsIn(s.Touched, order), Mask: lightsIn(s.Mask, order)})
	}
	return out
}

// lightsIn lists the light ids a bitfield sets, in config order.
func lightsIn(field []byte, order []int) []int {
	out := []int{}
	for i, id := range order {
		if i/8 < len(field) && field[i/8]&(1<<(i%8)) != 0 {
			out = append(out, id)
		}
	}
	return out
}
