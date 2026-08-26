// Package state holds the logical light model, the physical config
// (lights.json), and the packed binary wire codec shared by the
// orchestrator, every sandbox, and the websocket sink.
package state

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
)

// Config is the physical setup read from lights.json. It is loaded once at
// boot and is never rewritten by the server.
type Config struct {
	// IDWidth is the on-the-wire light id width in bytes (1 or 2).
	IDWidth int
	// Lights is the ordered list of physical lights.
	Lights []LightConfig
	// CorsAllowedOrigins, when non-empty, restricts CORS and the websocket
	// origin check to exactly these origins (M10.2). Empty = dev permissive.
	CorsAllowedOrigins []string
}

func (c *Config) UnmarshalJSON(b []byte) error {
	type dec struct {
		IDWidth            int               `json:"id_width"`
		Lights             []json.RawMessage `json:"lights"`
		CorsAllowedOrigins []string          `json:"cors_allowed_origins"`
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
		if len(lc.Channels.Names) == 0 {
			return fmt.Errorf("light %d has no channels", lc.ID)
		}
		c.Lights = append(c.Lights, lc)
	}
	c.CorsAllowedOrigins = r.CorsAllowedOrigins
	return nil
}

// LightConfig describes one physical light.
type LightConfig struct {
	ID       int        `json:"id"`
	Type     string     `json:"type"`
	Channels ChannelMap `json:"channels"`
}

// ChannelMap is an ordered name -> bit-depth map. The JSON key order *is* the
// channel order used by the wire codec, so it is decoded by a single token
// pass rather than into a Go map.
type ChannelMap struct {
	Names []string
	Depth map[string]int
}

func (cm *ChannelMap) UnmarshalJSON(b []byte) error {
	dec := json.NewDecoder(bytes.NewReader(b))
	if err := expectDelim(dec, '{'); err != nil {
		return err
	}
	cm.Names = nil
	cm.Depth = map[string]int{}
	for dec.More() {
		keyTok, err := dec.Token()
		if err != nil {
			return err
		}
		name, ok := keyTok.(string)
		if !ok {
			return fmt.Errorf("channel name must be a string")
		}
		var depth int
		if err := dec.Decode(&depth); err != nil {
			return err
		}
		if depth < 1 || depth > 8 {
			return fmt.Errorf("channel %q: only bit depths 1..8 supported by format_rev 1, got %d", name, depth)
		}
		if len(cm.Names) >= 8 {
			return fmt.Errorf("channel %q: more than 8 channels not supported by format_rev 1 (chan_mask is 8 bits)", name)
		}
		cm.Names = append(cm.Names, name)
		cm.Depth[name] = depth
	}
	return nil
}

func expectDelim(dec *json.Decoder, want byte) error {
	tok, err := dec.Token()
	if err != nil {
		return err
	}
	d, ok := tok.(json.Delim)
	if !ok || d != json.Delim(want) {
		return fmt.Errorf("expected %q", string(want))
	}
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
