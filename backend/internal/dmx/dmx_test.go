package dmx

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"arclamp/internal/state"
)

func testLayout() *state.Layout {
	return &state.Layout{Lights: map[int]state.ChannelSet{
		1: {Names: []string{"a", "b", "brightness", "fidelity"}},
		2: {Names: []string{"on"}},
		3: {Names: []string{"brightness"}},
	}}
}

const validConfig = `{
  "universes": {
    "front": {"artnet": {"net": 0, "subnet": 0, "universe": 1}}
  },
  "outputs": [
    {"name": "lan", "protocol": "artnet", "target": "127.0.0.1:6454", "universes": ["front"]}
  ],
  "profiles": {
    "rgbw": {"color": "rgbw"},
    "dim": {"color": "dim"},
    "switch": {"color": "switch"}
  },
  "bindings": [
    {"light": 1, "universe": "front", "address": 1, "profile": "rgbw", "max_lumens": 2000},
    {"light": 2, "universe": "front", "address": 20, "profile": "switch"}
  ]
}`

func loadConfig(t *testing.T, body string) (*Config, error) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "dmx.json")
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return Load(path, testLayout())
}

func TestLoadValid(t *testing.T) {
	c, err := loadConfig(t, validConfig)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if got, want := c.Outputs[0].Refresh(), 25*time.Millisecond; got != want {
		t.Fatalf("default refresh = %v, want %v", got, want)
	}
	if got := c.Bindings[0].maxLumens(); got != 2000 {
		t.Fatalf("max lumens = %v, want 2000", got)
	}
	if got := c.Bindings[1].maxLumens(); got != DefaultMaxLumens {
		t.Fatalf("default max lumens = %v, want %v", got, DefaultMaxLumens)
	}
}

func TestLoadRejectsInvalid(t *testing.T) {
	tests := []struct {
		name string
		body string
		want string
	}{
		{
			name: "unknown field",
			body: strings.Replace(validConfig, `"universes": {`, `"extra": 1, "universes": {`, 1),
			want: "unknown field",
		},
		{
			name: "overlapping slots",
			body: strings.Replace(validConfig, `"address": 20`, `"address": 3`, 1),
			want: "overlaps slot",
		},
		{
			name: "address overflow",
			body: strings.Replace(validConfig, `"address": 1,`, `"address": 510,`, 1),
			want: "exceeds slots",
		},
		{
			name: "unknown light",
			body: strings.Replace(validConfig, `"light": 1,`, `"light": 99,`, 1),
			want: "unknown light 99",
		},
		{
			name: "universe not carried",
			body: strings.NewReplacer(
				`"front": {"artnet": {"net": 0, "subnet": 0, "universe": 1}}`,
				`"front": {"artnet": {"net": 0, "subnet": 0, "universe": 1}}, "back": {"artnet": {"net": 0, "subnet": 0, "universe": 2}}`,
				`"universe": "front", "address": 20`,
				`"universe": "back", "address": 20`,
			).Replace(validConfig),
			want: "carried by no output",
		},
		{
			name: "duplicate artnet address",
			body: strings.NewReplacer(
				`"front": {"artnet": {"net": 0, "subnet": 0, "universe": 1}}`,
				`"front": {"artnet": {"net": 0, "subnet": 0, "universe": 1}}, "back": {"artnet": {"net": 0, "subnet": 0, "universe": 1}}`,
			).Replace(validConfig),
			want: "both map to artnet address",
		},
		{
			name: "negative max lumens",
			body: strings.Replace(validConfig, `"max_lumens": 2000`, `"max_lumens": -1`, 1),
			want: "max_lumens must not be negative",
		},
		{
			name: "removed profile channels",
			body: strings.Replace(validConfig, `"rgbw": {"color": "rgbw"}`,
				`"rgbw": {"channels": ["r", "g", "b", "w"], "color": "rgbw"}`, 1),
			want: "unknown field",
		},
		{
			name: "bad target",
			body: strings.Replace(validConfig, `127.0.0.1:6454`, `127.0.0.1`, 1),
			want: "must be host:port",
		},
		{
			name: "bad artnet net",
			body: strings.Replace(validConfig, `"net": 0`, `"net": 128`, 1),
			want: "exceeds 127",
		},
		{
			name: "unknown protocol",
			body: strings.Replace(validConfig, `"protocol": "artnet"`, `"protocol": "dmxusb"`, 1),
			want: "unsupported protocol",
		},
		{
			name: "missing brightness channel",
			body: strings.Replace(validConfig, `"light": 2, "universe": "front", "address": 20, "profile": "switch"`, `"light": 2, "universe": "front", "address": 20, "profile": "dim"`, 1),
			want: `no "brightness" channel`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := loadConfig(t, tt.body)
			if err == nil {
				t.Fatal("Load succeeded, want error")
			}
			if !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("error %q does not contain %q", err, tt.want)
			}
		})
	}
}

func TestArtNetAddress(t *testing.T) {
	u := ArtNetUniverse{Net: 3, Subnet: 2, Universe: 5}
	if got, want := u.Address(), uint16(3<<8|2<<4|5); got != want {
		t.Fatalf("Address() = %d, want %d", got, want)
	}
}
