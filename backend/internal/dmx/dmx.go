// Package dmx defines the DMX output model shared by every transport: named
// logical universes, fixture profiles, light -> slot bindings, and the
// latest-frame hub that refreshes each output on its own cadence. Transports
// implement Sender. The boot config carries Art-Net addressing because Art-Net
// is the only transport today; adding another does not change bindings or
// routing.
package dmx

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net"
	"os"
	"sort"
	"strconv"
	"time"

	"arclamp/internal/state"
)

// Defaults and limits shared by every DMX transport.
const (
	// MaxSlots is one DMX universe.
	MaxSlots = 512
	// DefaultRefreshHz is a sane default for any DMX transport; outputs may
	// override it. Art-Net nodes commonly expect ~40 Hz.
	DefaultRefreshHz = 40.0
	// DefaultMaxLumens is what brightness 1.0 means when a binding omits
	// max_lumens: 1000 lm, the state model's fixed reference.
	DefaultMaxLumens = 1000.0
)

// Protocol names accepted in an output config.
const (
	ProtocolArtNet = "artnet"
)

// Profile colour models.
const (
	ColorDim    = "dim"    // one dimmer channel from brightness
	ColorSwitch = "switch" // one on/off channel from `on`
	ColorRGB    = "rgb"
	ColorRGBW   = "rgbw"
)

// Config is a dmx.json deployment document. It is boot-load-once, like
// lights.json and radios.json.
type Config struct {
	Universes map[string]UniverseConfig `json:"universes"`
	Outputs   []OutputConfig            `json:"outputs"`
	Profiles  map[string]Profile        `json:"profiles"`
	Bindings  []Binding                 `json:"bindings"`
}

// UniverseConfig gives one logical universe its Art-Net address. The logical
// name is what bindings refer to; protocol numbers never leak into bindings.
type UniverseConfig struct {
	ArtNet *ArtNetUniverse `json:"artnet,omitempty"`
}

// ArtNetUniverse is the Art-Net 15-bit universe address.
type ArtNetUniverse struct {
	Net      uint8 `json:"net"`
	Subnet   uint8 `json:"subnet"`
	Universe uint8 `json:"universe"`
}

// Address packs net/subnet/universe into the wire's 15-bit address.
func (u ArtNetUniverse) Address() uint16 {
	return uint16(u.Net)<<8 | uint16(u.Subnet)<<4 | uint16(u.Universe)
}

// OutputConfig is one sender: a protocol and destination carrying a set of
// logical universes. Multiple outputs may carry the same universe (mirroring).
type OutputConfig struct {
	Name      string   `json:"name"`
	Protocol  string   `json:"protocol"`
	Target    string   `json:"target"`
	RefreshHz float64  `json:"refresh_hz,omitempty"`
	Universes []string `json:"universes"`
}

// Refresh is the output's frame cadence. Zero means DefaultRefreshHz.
func (o OutputConfig) Refresh() time.Duration {
	hz := o.RefreshHz
	if hz <= 0 {
		hz = DefaultRefreshHz
	}
	d := time.Duration(float64(time.Second) / hz)
	if d <= 0 {
		d = time.Millisecond // absurdly high refresh: keep the ticker valid
	}
	return d
}

// Profile selects the DMX channel run a binding occupies.
type Profile struct {
	Color string `json:"color"`
}

// Binding maps one logical light onto a slot range in a logical universe.
type Binding struct {
	Light     int     `json:"light"`
	Universe  string  `json:"universe"`
	Address   int     `json:"address"` // 1..512
	Profile   string  `json:"profile"`
	MaxLumens float32 `json:"max_lumens,omitempty"` // 0 = DefaultMaxLumens
}

func (b Binding) maxLumens() float64 {
	if b.MaxLumens > 0 {
		return float64(b.MaxLumens)
	}
	return DefaultMaxLumens
}

// width is the profile's channel count.
func (p Profile) width() (int, error) {
	switch p.Color {
	case ColorDim, ColorSwitch:
		return 1, nil
	case ColorRGB:
		return 3, nil
	case ColorRGBW:
		return 4, nil
	default:
		return 0, fmt.Errorf("unknown colour model %q", p.Color)
	}
}

// Load reads and validates a dmx.json against the loaded light layout.
func Load(path string, layout *state.Layout) (*Config, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var c Config
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&c); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	if err := dec.Decode(&struct{}{}); err != io.EOF {
		return nil, fmt.Errorf("%s: unexpected trailing data", path)
	}
	if err := c.validate(layout); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return &c, nil
}

func (c *Config) validate(layout *state.Layout) error {
	if layout == nil {
		return fmt.Errorf("light layout is nil")
	}
	if len(c.Profiles) == 0 {
		return fmt.Errorf("profiles is empty")
	}
	for name, p := range c.Profiles {
		if name == "" {
			return fmt.Errorf("profile name is empty")
		}
		if _, err := p.width(); err != nil {
			return fmt.Errorf("profile %q: %w", name, err)
		}
	}
	if len(c.Universes) == 0 {
		return fmt.Errorf("universes is empty")
	}
	for name, u := range c.Universes {
		if name == "" {
			return fmt.Errorf("universe name is empty")
		}
		if u.ArtNet == nil {
			return fmt.Errorf("universe %q: no artnet address", name)
		}
		if u.ArtNet.Net > 127 {
			return fmt.Errorf("universe %q: artnet net %d exceeds 127", name, u.ArtNet.Net)
		}
		if u.ArtNet.Subnet > 15 {
			return fmt.Errorf("universe %q: artnet subnet %d exceeds 15", name, u.ArtNet.Subnet)
		}
		if u.ArtNet.Universe > 15 {
			return fmt.Errorf("universe %q: artnet universe %d exceeds 15", name, u.ArtNet.Universe)
		}
	}
	// Two logical universes on one wire address would fight over the same
	// physical output.
	seenAddr := map[uint16]string{}
	for name, u := range c.Universes {
		if u.ArtNet == nil {
			continue
		}
		a := u.ArtNet.Address()
		if prev, ok := seenAddr[a]; ok {
			return fmt.Errorf("universes %q and %q both map to artnet address %d", prev, name, a)
		}
		seenAddr[a] = name
	}

	if len(c.Outputs) == 0 {
		return fmt.Errorf("outputs is empty")
	}
	outNames := map[string]bool{}
	carried := map[string]bool{}
	for _, o := range c.Outputs {
		if o.Name == "" {
			return fmt.Errorf("output name is empty")
		}
		if outNames[o.Name] {
			return fmt.Errorf("duplicate output %q", o.Name)
		}
		outNames[o.Name] = true
		if o.RefreshHz < 0 {
			return fmt.Errorf("output %q: refresh_hz must not be negative", o.Name)
		}
		host, port, err := net.SplitHostPort(o.Target)
		if err != nil || host == "" || port == "" {
			return fmt.Errorf("output %q: target %q must be host:port", o.Name, o.Target)
		}
		if n, err := strconv.Atoi(port); err != nil || n < 1 || n > 65535 {
			return fmt.Errorf("output %q: target %q has an invalid port", o.Name, o.Target)
		}
		switch o.Protocol {
		case ProtocolArtNet:
		default:
			return fmt.Errorf("output %q: unsupported protocol %q", o.Name, o.Protocol)
		}
		if len(o.Universes) == 0 {
			return fmt.Errorf("output %q: carries no universes", o.Name)
		}
		seen := map[string]bool{}
		for _, name := range o.Universes {
			u, ok := c.Universes[name]
			if !ok {
				return fmt.Errorf("output %q: unknown universe %q", o.Name, name)
			}
			if seen[name] {
				return fmt.Errorf("output %q: universe %q listed twice", o.Name, name)
			}
			seen[name] = true
			if o.Protocol == ProtocolArtNet && u.ArtNet == nil {
				return fmt.Errorf("output %q: universe %q has no artnet address", o.Name, name)
			}
			carried[name] = true
		}
	}

	if len(c.Bindings) == 0 {
		return fmt.Errorf("bindings is empty")
	}
	occupied := map[string]map[int]string{}
	for i, b := range c.Bindings {
		cs, ok := layout.Lights[b.Light]
		if !ok {
			return fmt.Errorf("bindings[%d]: unknown light %d", i, b.Light)
		}
		if _, ok := c.Universes[b.Universe]; !ok {
			return fmt.Errorf("bindings[%d]: unknown universe %q", i, b.Universe)
		}
		if !carried[b.Universe] {
			return fmt.Errorf("bindings[%d]: universe %q is carried by no output", i, b.Universe)
		}
		p, ok := c.Profiles[b.Profile]
		if !ok {
			return fmt.Errorf("bindings[%d]: unknown profile %q", i, b.Profile)
		}
		width, err := p.width()
		if err != nil {
			return fmt.Errorf("bindings[%d]: %w", i, err)
		}
		if b.Address < 1 || b.Address+width-1 > MaxSlots {
			return fmt.Errorf("bindings[%d]: light %d address %d + %d channels exceeds slots 1..%d",
				i, b.Light, b.Address, width, MaxSlots)
		}
		if b.MaxLumens < 0 {
			return fmt.Errorf("bindings[%d]: light %d max_lumens must not be negative", i, b.Light)
		}
		switch p.Color {
		case ColorSwitch:
			if !hasChannel(cs, "on") {
				return fmt.Errorf("bindings[%d]: light %d has no \"on\" channel for a switch profile", i, b.Light)
			}
		default:
			if !hasChannel(cs, "brightness") {
				return fmt.Errorf("bindings[%d]: light %d has no \"brightness\" channel", i, b.Light)
			}
		}
		occ := occupied[b.Universe]
		if occ == nil {
			occ = map[int]string{}
			occupied[b.Universe] = occ
		}
		for slot := b.Address; slot < b.Address+width; slot++ {
			if prev, ok := occ[slot]; ok {
				return fmt.Errorf("bindings[%d]: %s overlaps slot %d in universe %q", i, prev, slot, b.Universe)
			}
			occ[slot] = fmt.Sprintf("light %d", b.Light)
		}
	}
	return nil
}

func hasChannel(cs state.ChannelSet, name string) bool {
	for _, n := range cs.Names {
		if n == name {
			return true
		}
	}
	return false
}

// universeNames returns the bound universes in stable order.
func (c *Config) universeNames() []string {
	set := map[string]bool{}
	for _, b := range c.Bindings {
		set[b.Universe] = true
	}
	names := make([]string, 0, len(set))
	for name := range set {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

// finite reads a float32 channel, treating NaN/Inf as def.
func finite(ch map[string]float32, name string, def float64) float64 {
	v, ok := ch[name]
	if !ok {
		return def
	}
	f := float64(v)
	if math.IsNaN(f) || math.IsInf(f, 0) {
		return def
	}
	return f
}
