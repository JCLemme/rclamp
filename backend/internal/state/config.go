// Package state holds the logical light model, the physical config
// (lights.json), and the packed binary wire codec shared by the
// orchestrator, every sandbox, and the websocket sink.
package state

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math"
	"os"
)

// Config is the physical setup read from lights.json. It is loaded once at
// boot and is never rewritten by the server.
type Config struct {
	// IDWidth is the on-the-wire light id width in bytes (1 or 2).
	IDWidth int
	// LightTypes is the ordered list of named channel layouts. Lights
	// reference them by name; each light's Channels are copied from its type
	// at load.
	LightTypes []LightTypeConfig
	// Rails are the straight runs of track that lights hang on. Optional:
	// shaders can use them (which lights share a rail, in what order) or
	// ignore them, since every light also carries its own coords.
	Rails []Rail
	// Lights is the ordered list of physical lights, each with its Channels
	// resolved from its Type.
	Lights []LightConfig
}

// How far a light's mm_along may run past a rail's ends, and how far its
// stored coords may sit from its spot on the rail, in millimeters.
const (
	railEndSlack   = 1.0
	railCoordSlack = 5.0
)

func (c *Config) UnmarshalJSON(b []byte) error {
	type dec struct {
		IDWidth    int               `json:"id_width"`
		LightTypes []json.RawMessage `json:"light_types"`
		Rails      []json.RawMessage `json:"rails"`
		Lights     []json.RawMessage `json:"lights"`
	}
	var r dec
	if err := json.Unmarshal(b, &r); err != nil {
		return err
	}
	c.IDWidth = r.IDWidth
	if c.IDWidth == 0 {
		c.IDWidth = 1
	}
	if c.IDWidth != 1 && c.IDWidth != 2 {
		return fmt.Errorf("id_width must be 1 or 2, got %d", c.IDWidth)
	}
	types := make(map[string]ChannelList, len(r.LightTypes))
	for _, raw := range r.LightTypes {
		var lt LightTypeConfig
		if err := json.Unmarshal(raw, &lt); err != nil {
			return err
		}
		if lt.Name == "" {
			return fmt.Errorf("light type missing name")
		}
		if _, dup := types[lt.Name]; dup {
			return fmt.Errorf("duplicate light type %q", lt.Name)
		}
		if len(lt.Channels.Names) == 0 {
			return fmt.Errorf("light type %q has no channels", lt.Name)
		}
		types[lt.Name] = lt.Channels
		c.LightTypes = append(c.LightTypes, lt)
	}
	rails := make(map[string]Rail, len(r.Rails))
	for _, raw := range r.Rails {
		rail, err := parseRail(raw)
		if err != nil {
			return err
		}
		if _, dup := rails[rail.ID]; dup {
			return fmt.Errorf("duplicate rail id %q", rail.ID)
		}
		rails[rail.ID] = rail
		c.Rails = append(c.Rails, rail)
	}
	seen := map[int]bool{}
	for _, raw := range r.Lights {
		var lc LightConfig
		if err := json.Unmarshal(raw, &lc); err != nil {
			return err
		}
		if seen[lc.ID] {
			return fmt.Errorf("duplicate light id %d", lc.ID)
		}
		seen[lc.ID] = true
		ch, ok := types[lc.Type]
		if !ok {
			return fmt.Errorf("light %d: unknown type %q", lc.ID, lc.Type)
		}
		if lc.Tags == nil {
			lc.Tags = []string{}
		}
		if lc.Rail != nil {
			if err := placeOnRail(&lc, rails); err != nil {
				return err
			}
		}
		// Copy the type's channel layout into the light so each light owns an
		// independent copy (one definition, many lights).
		lc.Channels = ChannelList{Names: append([]string(nil), ch.Names...)}
		c.Lights = append(c.Lights, lc)
	}
	return nil
}

// LightTypeConfig defines one named channel layout, referenced by the Type of
// the lights that use it.
type LightTypeConfig struct {
	Name     string      `json:"name"`
	Channels ChannelList `json:"channels"`
}

// LightConfig describes one physical light. Channels are not stored in the
// file; they are resolved from the light's Type in LightTypes at load.
type LightConfig struct {
	ID   int      `json:"id"`
	Type string   `json:"type"`
	Tags []string `json:"tags"`
	// Coords is where the light physically is; nil until it's been placed.
	Coords *Coords `json:"coords"`
	// Rail is the rail the light hangs on and where along it; nil for a light
	// that isn't on one.
	Rail *RailSpot `json:"rail"`
	// Channels holds the type's channel layout, resolved at load.
	Channels ChannelList `json:"-"`
}

// Rail is a straight run of track on one floor, between two points in plan
// millimeters.
type Rail struct {
	ID    string `json:"id"`
	Floor int    `json:"floor"`
	From  Point  `json:"from"`
	To    Point  `json:"to"`
}

// Point is a spot on a floor plan, in millimeters from its origin.
type Point struct {
	MmX float64 `json:"mm_x"`
	MmY float64 `json:"mm_y"`
}

// RailSpot hangs a light on a rail, mm_along millimeters from its From end.
type RailSpot struct {
	ID      string  `json:"id"`
	MmAlong float64 `json:"mm_along"`
}

// Length is the rail's length in millimeters.
func (r Rail) Length() float64 {
	return math.Hypot(r.To.MmX-r.From.MmX, r.To.MmY-r.From.MmY)
}

// At is the point mm millimeters along the rail from its From end.
func (r Rail) At(mm float64) Point {
	l := r.Length()
	if l == 0 {
		return r.From
	}
	t := mm / l
	return Point{MmX: r.From.MmX + (r.To.MmX-r.From.MmX)*t, MmY: r.From.MmY + (r.To.MmY-r.From.MmY)*t}
}

// placeOnRail checks a light's rail spot and fills in its coords from it, or
// checks the coords it has agree with it.
func placeOnRail(lc *LightConfig, rails map[string]Rail) error {
	rail, ok := rails[lc.Rail.ID]
	if !ok {
		return fmt.Errorf("light %d: unknown rail %q", lc.ID, lc.Rail.ID)
	}
	if lc.Rail.MmAlong < -railEndSlack || lc.Rail.MmAlong > rail.Length()+railEndSlack {
		return fmt.Errorf("light %d: mm_along %.0f is off rail %q (%.0f mm long)", lc.ID, lc.Rail.MmAlong, rail.ID, rail.Length())
	}
	at := rail.At(lc.Rail.MmAlong)
	if lc.Coords == nil {
		lc.Coords = &Coords{MmX: at.MmX, MmY: at.MmY, Floor: rail.Floor}
		return nil
	}
	if lc.Coords.Floor != rail.Floor || math.Hypot(lc.Coords.MmX-at.MmX, lc.Coords.MmY-at.MmY) > railCoordSlack {
		return fmt.Errorf("light %d: coords (%.0f, %.0f, floor %d) don't match its spot on rail %q (%.0f, %.0f, floor %d)",
			lc.ID, lc.Coords.MmX, lc.Coords.MmY, lc.Coords.Floor, rail.ID, at.MmX, at.MmY, rail.Floor)
	}
	return nil
}

// Coords places a light on a floor plan: millimeters from the plan's origin
// (the building's top-left wall corner, x right and y down) on the given
// floor.
type Coords struct {
	MmX   float64 `json:"mm_x"`
	MmY   float64 `json:"mm_y"`
	Floor int     `json:"floor"`
}

func (lc *LightConfig) UnmarshalJSON(b []byte) error {
	var r struct {
		ID     int             `json:"id"`
		Type   string          `json:"type"`
		Tags   []string        `json:"tags"`
		Coords json.RawMessage `json:"coords"`
		Rail   json.RawMessage `json:"rail"`
	}
	if err := json.Unmarshal(b, &r); err != nil {
		return err
	}
	coords, err := parseCoords(r.Coords)
	if err != nil {
		return fmt.Errorf("light %d: %w", r.ID, err)
	}
	spot, err := parseRailSpot(r.Rail)
	if err != nil {
		return fmt.Errorf("light %d: %w", r.ID, err)
	}
	*lc = LightConfig{ID: r.ID, Type: r.Type, Tags: r.Tags, Coords: coords, Rail: spot}
	return nil
}

// decodeStrict decodes one JSON value, refusing keys v doesn't have.
func decodeStrict(raw []byte, v any) error {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	return dec.Decode(v)
}

type pointIn struct {
	MmX *float64 `json:"mm_x"`
	MmY *float64 `json:"mm_y"`
}

func (p *pointIn) point() (Point, bool) {
	if p == nil || p.MmX == nil || p.MmY == nil {
		return Point{}, false
	}
	return Point{MmX: *p.MmX, MmY: *p.MmY}, true
}

// parseRail reads one entry of "rails": all of id, floor, and from / to
// points with mm_x and mm_y.
func parseRail(raw json.RawMessage) (Rail, error) {
	var r struct {
		ID    *string  `json:"id"`
		Floor *int     `json:"floor"`
		From  *pointIn `json:"from"`
		To    *pointIn `json:"to"`
	}
	if err := decodeStrict(raw, &r); err != nil {
		return Rail{}, fmt.Errorf(`rail must be {"id", "floor", "from": {"mm_x", "mm_y"}, "to": {...}}: %w`, err)
	}
	from, okFrom := r.From.point()
	to, okTo := r.To.point()
	if r.ID == nil || *r.ID == "" || r.Floor == nil || !okFrom || !okTo {
		return Rail{}, fmt.Errorf(`rail needs all of "id", "floor", and "from" / "to" with "mm_x" and "mm_y"`)
	}
	return Rail{ID: *r.ID, Floor: *r.Floor, From: from, To: to}, nil
}

// parseRailSpot reads a light's "rail": {"id", "mm_along"}, or absent / null
// for a light that isn't on a rail.
func parseRailSpot(raw json.RawMessage) (*RailSpot, error) {
	t := bytes.TrimSpace(raw)
	if len(t) == 0 || bytes.Equal(t, []byte("null")) {
		return nil, nil
	}
	var r struct {
		ID      *string  `json:"id"`
		MmAlong *float64 `json:"mm_along"`
	}
	if err := decodeStrict(t, &r); err != nil {
		return nil, fmt.Errorf(`rail must be {"id", "mm_along"} or absent: %w`, err)
	}
	if r.ID == nil || *r.ID == "" || r.MmAlong == nil {
		return nil, fmt.Errorf(`rail needs both "id" and "mm_along"`)
	}
	return &RailSpot{ID: *r.ID, MmAlong: *r.MmAlong}, nil
}

// parseCoords reads a light's "coords": an object with all of mm_x, mm_y and
// floor, or absent / null for an unplaced light. The empty string older
// lights.json files used for "unplaced" is still accepted.
func parseCoords(raw json.RawMessage) (*Coords, error) {
	t := bytes.TrimSpace(raw)
	if len(t) == 0 || bytes.Equal(t, []byte("null")) || bytes.Equal(t, []byte(`""`)) {
		return nil, nil
	}
	var r struct {
		MmX   *float64 `json:"mm_x"`
		MmY   *float64 `json:"mm_y"`
		Floor *int     `json:"floor"`
	}
	dec := json.NewDecoder(bytes.NewReader(t))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&r); err != nil {
		return nil, fmt.Errorf(`coords must be {"mm_x", "mm_y", "floor"} or absent: %w`, err)
	}
	if r.MmX == nil || r.MmY == nil || r.Floor == nil {
		return nil, fmt.Errorf(`coords needs all of "mm_x", "mm_y" and "floor"`)
	}
	return &Coords{MmX: *r.MmX, MmY: *r.MmY, Floor: *r.Floor}, nil
}

// ChannelList is a light type's channel names, in order: the order is the
// channel order used by the wire codec (each channel's bit in chan_mask).
// Values are float32 (§7.3); the names carry the meaning (§4.2), e.g.
// ["a", "b", "brightness", "fidelity"] for a Lemtone light.
type ChannelList struct {
	Names []string
}

func (cl *ChannelList) UnmarshalJSON(b []byte) error {
	var names []string
	if err := json.Unmarshal(b, &names); err != nil {
		return fmt.Errorf("channels must be a list of names: %w", err)
	}
	if len(names) > 8 {
		return fmt.Errorf("%d channels: at most 8 are supported (chan_mask is 8 bits)", len(names))
	}
	seen := make(map[string]bool, len(names))
	for _, name := range names {
		if name == "" {
			return fmt.Errorf("channel names must not be empty")
		}
		if seen[name] {
			return fmt.Errorf("duplicate channel %q", name)
		}
		seen[name] = true
	}
	cl.Names = names
	return nil
}

// LoadConfig reads a lights.json config from disk.
func LoadConfig(path string) (*Config, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var c Config
	if err := json.Unmarshal(raw, &c); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return &c, nil
}
