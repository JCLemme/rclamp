// Package radios loads the deployment radio configuration (radios.json): the
// per-base RF defaults/overrides, discovery globs, and the light->bulb and
// light->relay binding tables. It is boot-load-once, like lights.json — radios are static
// infrastructure (§9 of the RFC).
package radios

import (
	"encoding/json"
	"fmt"
	"os"
	"strconv"

	"arclamp/internal/broadcast"
	"arclamp/internal/radio"
)

// DefaultGlobs is the Linux serial-port glob used when none is configured
// (the driver's own default is macOS /dev/cu.usbmodem*).
const DefaultGlobs = "/dev/ttyACM*"

// Defaults is the global RF baseline applied to every station unless a
// station overrides it. Pointers distinguish "unset" from a legitimate 0.
type Defaults struct {
	Channel   *uint8  `json:"channel"`
	Rate      *string `json:"rate"`
	Bandwidth *uint8  `json:"bandwidth"` // 0 = firmware default; 1 = HT20, 2 = HT40
	TxPower   *uint8  `json:"tx_power"`  // 0 = firmware default; else 0.25 dBm units
}

// Binding maps one logical light (its integer id from lights.json) to an
// on-air device id on the owning base. A device belongs to exactly one base.
// Bulbs and relays share one 0..255 on-air id space per base.
type Binding struct {
	Light int   `json:"light"`
	ID    uint8 `json:"id"`
}

// Station describes one base station (one radio).
type Station struct {
	Name string `json:"name"`

	// RF overrides; nil means "inherit the global default".
	Channel   *uint8  `json:"channel,omitempty"`
	Rate      *string `json:"rate,omitempty"`
	Bandwidth *uint8  `json:"bandwidth,omitempty"`
	TxPower   *uint8  `json:"tx_power,omitempty"`

	Globs  []string  `json:"globs,omitempty"` // extra serial globs to scan
	Bulbs  []Binding `json:"bulbs"`
	Relays []Binding `json:"relays,omitempty"` // relay devices (0x40 RelaysUpdate)
}

// Config is the top-level radios.json document.
type Config struct {
	Globs    []string  `json:"globs"` // discovery globs (default Linux /dev/ttyACM*)
	Default  Defaults  `json:"default"`
	Stations []Station `json:"stations"`
}

// Load reads and validates a radios.json config.
func Load(path string) (*Config, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var c Config
	if err := json.Unmarshal(raw, &c); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return &c, c.validate()
}

func (c *Config) validate() error {
	seen := map[string]bool{}
	lightSeen := map[int]bool{}
	for i := range c.Stations {
		s := &c.Stations[i]
		if s.Name == "" {
			return fmt.Errorf("stations[%d]: name is required", i)
		}
		if seen[s.Name] {
			return fmt.Errorf("duplicate station name %q", s.Name)
		}
		seen[s.Name] = true
		if s.Rate != nil {
			if _, ok := radio.ParseRate(*s.Rate); !ok {
				return fmt.Errorf("station %q: unknown rate %q", s.Name, *s.Rate)
			}
		}
		idSeen := map[uint8]string{}
		for _, list := range []struct {
			kind  string
			binds []Binding
		}{{"bulb", s.Bulbs}, {"relay", s.Relays}} {
			for _, b := range list.binds {
				if lightSeen[b.Light] {
					return fmt.Errorf("light %d bound more than once", b.Light)
				}
				lightSeen[b.Light] = true
				if other, dup := idSeen[b.ID]; dup {
					return fmt.Errorf("station %q: on-air id %d used by a %s and a %s",
						s.Name, b.ID, other, list.kind)
				}
				idSeen[b.ID] = list.kind
			}
		}
	}
	if c.Default.Rate != nil {
		if _, ok := radio.ParseRate(*c.Default.Rate); !ok {
			return fmt.Errorf("unknown default rate %q", *c.Default.Rate)
		}
	}
	return nil
}

// Globs returns the effective discovery globs: the configured set, falling
// back to the Linux default, plus any per-station globs.
func (c *Config) DiscoveryGlobs() []string {
	out := append([]string(nil), c.Globs...)
	if len(out) == 0 {
		out = append(out, DefaultGlobs)
	}
	for _, s := range c.Stations {
		out = append(out, s.Globs...)
	}
	return out
}

// Stations builds the runtime []*broadcast.Station, resolving each station's
// RF values against the global default.
func (c *Config) BuildStations() []*broadcast.Station {
	out := make([]*broadcast.Station, 0, len(c.Stations))
	for _, s := range c.Stations {
		b := &broadcast.Station{
			Name:      s.Name,
			Channel:   deref(c.Default.Channel, 0),
			Rate:      parseRateOrZero(c.Default.Rate),
			Bandwidth: deref(c.Default.Bandwidth, 0),
			TxPower:   deref(c.Default.TxPower, 0),
		}
		if s.Channel != nil {
			b.Channel = *s.Channel
		}
		if s.Rate != nil {
			b.Rate, _ = radio.ParseRate(*s.Rate)
		}
		if s.Bandwidth != nil {
			b.Bandwidth = *s.Bandwidth
		}
		if s.TxPower != nil {
			b.TxPower = *s.TxPower
		}
		for _, bind := range s.Bulbs {
			b.Bulbs = append(b.Bulbs, broadcast.BulbBinding{
				Light: broadcast.LightID(strconv.Itoa(bind.Light)),
				ID:    bind.ID,
			})
		}
		for _, bind := range s.Relays {
			b.Relays = append(b.Relays, broadcast.RelayBinding{
				Light: broadcast.LightID(strconv.Itoa(bind.Light)),
				ID:    bind.ID,
			})
		}
		out = append(out, b)
	}
	return out
}

func deref(p *uint8, def uint8) uint8 {
	if p != nil {
		return *p
	}
	return def
}

func parseRateOrZero(s *string) radio.Rate {
	if s == nil {
		return 0
	}
	r, _ := radio.ParseRate(*s)
	return r
}
