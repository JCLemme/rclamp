package state

import (
	"encoding/binary"
	"errors"
	"fmt"
	"math"
)

// FormatRev is the packed-state payload revision magic (§7.3). Bumping it is
// a coordinated format change across every sandbox and the websocket sink.
const FormatRev uint16 = 1

// LumensPerBrightness is what brightness 1.0 means: 1000 lm, a fixed unit
// (§4.2), not any one light's maximum.
const LumensPerBrightness = 1000

// OnThreshold is the relay cut: a relay light is on when its `on` channel is
// >= OnThreshold (§4.2). 1 is on and 0 is off; anything in between switches at
// the halfway point.
const OnThreshold = 0.5

// Layout is the name<->ordinal channel mapping plus id width, fixed per
// process by the config. Names never ride the wire; the layout resolves them.
type Layout struct {
	IDWidth int
	Lights  map[int]ChannelSet
	// IDOrder is the config's light id order (used for blank-state building).
	IDOrder []int
	// Tags and Coords are per-light static metadata from lights.json,
	// exposed read-only to shaders via ToJSObject; they never ride the wire.
	Tags   map[int][]string
	Coords map[int]*Coords
	Rails  map[int]*RailSpot
}

// ChannelSet is the ordered channels of one light.
type ChannelSet struct {
	Names []string
	Order map[string]int
}

func (cs ChannelSet) mask(channels map[string]float32) uint8 {
	var m uint8
	for _, name := range cs.Names {
		if _, ok := channels[name]; ok {
			m |= 1 << cs.Order[name]
		}
	}
	return m
}

// LayoutFromConfig builds a Layout from the physical config.
func LayoutFromConfig(c *Config) *Layout {
	l := &Layout{
		IDWidth: c.IDWidth,
		Lights:  make(map[int]ChannelSet, len(c.Lights)),
		Tags:    make(map[int][]string, len(c.Lights)),
		Coords:  make(map[int]*Coords, len(c.Lights)),
		Rails:   make(map[int]*RailSpot, len(c.Lights)),
	}
	for _, lc := range c.Lights {
		cs := ChannelSet{Names: lc.Channels.Names, Order: make(map[string]int, len(lc.Channels.Names))}
		for i, name := range lc.Channels.Names {
			cs.Order[name] = i
		}
		l.Lights[lc.ID] = cs
		l.IDOrder = append(l.IDOrder, lc.ID)
		l.Tags[lc.ID] = lc.Tags
		l.Coords[lc.ID] = lc.Coords
		l.Rails[lc.ID] = lc.Rail
	}
	return l
}

// LightState is one light's channel-name -> value map. Values are whatever the
// shaders made them: nothing in the pipeline clamps or rescales them (§7.4);
// only a sink maps them onto what its device can do.
type LightState struct {
	ID       int
	Channels map[string]float32
}

// State is the full light state flowing through the pipeline. A State that
// reaches a sink or shader is *complete*: every light, every channel present.
// Completeness is produced by Complete (defaults fill with 0) for a blank
// seed, or by Merge (untouched channels inherit the previous live state) for
// every live shader return.
type State struct {
	InitialTime int64
	Lights      []LightState
}

// NewBlankState builds a complete state where every layout light/channel is
// present. Channel names in global are applied to every light that defines
// them; unnamed channels default to 0. Per-light overrides supersede.
func NewBlankState(cfg *Config, initialTime int64, global map[string]float32, perLight map[int]map[string]float32) *State {
	s := &State{InitialTime: initialTime}
	for _, lc := range cfg.Lights {
		ls := LightState{ID: lc.ID, Channels: make(map[string]float32, len(lc.Channels.Names))}
		for _, name := range lc.Channels.Names {
			ls.Channels[name] = 0
		}
		for _, name := range lc.Channels.Names {
			if v, ok := global[name]; ok {
				ls.Channels[name] = v
			}
		}
		if over, ok := perLight[lc.ID]; ok {
			for _, name := range lc.Channels.Names {
				if v, ok := over[name]; ok {
					ls.Channels[name] = v
				}
			}
		}
		s.Lights = append(s.Lights, ls)
	}
	return s
}

// Complete ensures every state represents every light and every channel that
// exists in the layout; missing channels (and unknown lights) default to 0.
// It is the blank-seed normalizer and fallback for a state with no base
// (cold start). Live shader returns use Merge, which inherits instead.
func Complete(s *State, layout *Layout) {
	byID := make(map[int]int, len(s.Lights))
	for i, ls := range s.Lights {
		byID[ls.ID] = i
	}
	// Rebuild in layout order to keep ordering stable.
	ordered := make([]LightState, 0, len(layout.IDOrder))
	for _, id := range layout.IDOrder {
		cs, ok := layout.Lights[id]
		if !ok {
			continue
		}
		var ch map[string]float32
		if i, ok := byID[id]; ok {
			ch = s.Lights[i].Channels
		}
		ls := LightState{ID: id, Channels: make(map[string]float32, len(cs.Names))}
		for _, name := range cs.Names {
			if ch != nil {
				if v, ok := ch[name]; ok {
					ls.Channels[name] = v
					continue
				}
			}
			ls.Channels[name] = 0
		}
		ordered = append(ordered, ls)
	}
	s.Lights = ordered
}

// Merge threads a shader's delta over the base state, producing the complete
// live state the pipeline passes downstream. Every light and channel in the
// layout is present in the result: a channel explicitly returned by the
// shader wins; a channel the shader did not touch inherits base's value (so a
// shader that only touches one light leaves the rest of the room exactly as
// it found it - "omitted" means "unchanged", never "off"); missing base
// channels default to 0.
//
// The result aliases base's channel maps for the lights the shader leaves
// untouched, so base must be immutable once published (the pipeline's
// invariant). Lights the shader touched get a fresh map. s.Lights is replaced
// in layout order. InitialTime is left untouched: the caller keeps the
// shader's (the returned delta's) timestamp.
func Merge(s *State, base *State, layout *Layout) {
	byID := make(map[int]int, len(s.Lights))
	for i, ls := range s.Lights {
		byID[ls.ID] = i
	}
	baseMap := make(map[int]map[string]float32, len(layout.IDOrder))
	if base != nil {
		for _, ls := range base.Lights {
			baseMap[ls.ID] = ls.Channels
		}
	}
	ordered := make([]LightState, 0, len(layout.IDOrder))
	for _, id := range layout.IDOrder {
		cs, ok := layout.Lights[id]
		if !ok {
			continue
		}
		prev := baseMap[id]
		if i, ok := byID[id]; ok {
			// Touched: fresh map, delta over base over zero.
			over := s.Lights[i].Channels
			ch := make(map[string]float32, len(cs.Names))
			for _, name := range cs.Names {
				if v, ok := over[name]; ok {
					ch[name] = v
				} else if prev != nil {
					if v, ok := prev[name]; ok {
						ch[name] = v
					} else {
						ch[name] = 0
					}
				} else {
					ch[name] = 0
				}
			}
			ordered = append(ordered, LightState{ID: id, Channels: ch})
		} else if prev != nil {
			// Untouched: share the frozen base map.
			ordered = append(ordered, LightState{ID: id, Channels: prev})
		} else {
			// Nowhere in base: default to zero.
			ch := make(map[string]float32, len(cs.Names))
			for _, name := range cs.Names {
				ch[name] = 0
			}
			ordered = append(ordered, LightState{ID: id, Channels: ch})
		}
	}
	s.Lights = ordered
}

// ToJSObject builds the name-keyed object graph a shader sees (§7.4):
// { initial_time, lights: [ { id, channels: { name: value }, tags, coords, rail } ] }.
// tags/coords/rail are the light's static metadata from the layout, read-only;
// coords is { mm_x, mm_y, floor }, or null for a light not yet placed; rail is
// { id, mm_along }, or null for a light not on a rail.
func (s *State) ToJSObject(layout *Layout) map[string]any {
	lights := make([]map[string]any, 0, len(s.Lights))
	for _, ls := range s.Lights {
		// float32 values marshal as their shortest decimal, so a shader that
		// wrote 0.8 reads back 0.8, not 0.800000011920929.
		ch := make(map[string]any, len(ls.Channels))
		for name, v := range ls.Channels {
			ch[name] = v
		}
		lights = append(lights, map[string]any{
			"id":       ls.ID,
			"channels": ch,
			"tags":     layout.Tags[ls.ID],
			"coords":   layout.Coords[ls.ID],
			"rail":     layout.Rails[ls.ID],
		})
	}
	return map[string]any{
		"initial_time": s.InitialTime,
		"lights":       lights,
	}
}

// Pack encodes a State into the §7.3 wire payload given a layout. Unknown
// light ids (absent from the layout) are dropped, and the header's
// light_count is built from what is actually serialized — so a shader
// returning a phantom id can never advertise N lights while writing fewer and
// desync Unpack's strict read.
func Pack(s *State, layout *Layout) ([]byte, error) {
	buf := make([]byte, 0, 192)
	var n int
	var idbuf [2]byte
	for _, ls := range s.Lights {
		cs, ok := layout.Lights[ls.ID]
		if !ok {
			continue
		}
		switch layout.IDWidth {
		case 1:
			buf = append(buf, byte(ls.ID&0xff))
		case 2:
			binary.LittleEndian.PutUint16(idbuf[:], uint16(ls.ID))
			buf = append(buf, idbuf[0], idbuf[1])
		default:
			return nil, fmt.Errorf("bad id width %d", layout.IDWidth)
		}
		buf = append(buf, cs.mask(ls.Channels))
		for _, name := range cs.Names {
			if v, ok := ls.Channels[name]; ok {
				buf = binary.LittleEndian.AppendUint32(buf, math.Float32bits(v))
			}
		}
		n++
	}
	head := make([]byte, 12)
	binary.LittleEndian.PutUint64(head[0:], uint64(s.InitialTime))
	binary.LittleEndian.PutUint16(head[8:], uint16(n))
	binary.LittleEndian.PutUint16(head[10:], FormatRev)
	return append(head, buf...), nil
}

// Unpack decodes a §7.3 payload into a State using the layout to name channels.
func Unpack(buf []byte, layout *Layout) (*State, error) {
	if len(buf) < 12 {
		return nil, errors.New("state payload too short")
	}
	s := &State{
		InitialTime: int64(binary.LittleEndian.Uint64(buf[0:])),
	}
	n := int(binary.LittleEndian.Uint16(buf[8:]))
	if rev := binary.LittleEndian.Uint16(buf[10:]); rev != FormatRev {
		return nil, fmt.Errorf("format_rev %d != magic %d", rev, FormatRev)
	}
	off := 12
	for range n {
		var id int
		switch layout.IDWidth {
		case 1:
			if off >= len(buf) {
				return nil, errors.New("truncated light id")
			}
			id = int(buf[off])
			off++
		case 2:
			if off+2 > len(buf) {
				return nil, errors.New("truncated light id")
			}
			id = int(binary.LittleEndian.Uint16(buf[off:]))
			off += 2
		default:
			return nil, fmt.Errorf("bad id width %d", layout.IDWidth)
		}
		if off >= len(buf) {
			return nil, errors.New("truncated chan mask")
		}
		mask := buf[off]
		off++
		cs, ok := layout.Lights[id]
		if !ok {
			for b := range 8 {
				if mask&(1<<b) != 0 {
					off += 4
				}
			}
			continue
		}
		ls := LightState{ID: id, Channels: make(map[string]float32, len(cs.Names))}
		for b := range 8 {
			if mask&(1<<b) == 0 {
				continue
			}
			if off+4 > len(buf) {
				return nil, fmt.Errorf("truncated channel value for light %d", id)
			}
			if b < len(cs.Names) {
				ls.Channels[cs.Names[b]] = math.Float32frombits(binary.LittleEndian.Uint32(buf[off:]))
			}
			off += 4
		}
		s.Lights = append(s.Lights, ls)
	}
	return s, nil
}
