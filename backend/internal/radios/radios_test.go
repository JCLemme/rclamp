package radios

import (
	"os"
	"path/filepath"
	"testing"

	"arclamp/internal/radio"
)

func writeConfig(t *testing.T, s string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "radios.json")
	if err := os.WriteFile(p, []byte(s), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestLoadResolvesDefaultsAndOverrides(t *testing.T) {
	p := writeConfig(t, `{
	  "globs": ["/dev/ttyACM*"],
	  "default": {"channel": 3, "rate": "6m", "bandwidth": 1, "tx_power": 64},
	  "stations": [
	    {"name": "living-room",
	     "bulbs": [{"light": 1, "id": 1}, {"light": 2, "id": 2}]},
	    {"name": "hall",
	     "channel": 9, "rate": "11m",
	     "bulbs": [{"light": 57, "id": 1}]}
	  ]
	}`)
	c, err := Load(p)
	if err != nil {
		t.Fatal(err)
	}

	st := c.BuildStations()
	if len(st) != 2 {
		t.Fatalf("stations = %d, want 2", len(st))
	}
	lr := st[0]
	if lr.Name != "living-room" || lr.Channel != 3 || lr.Rate != radio.Rate6M ||
		lr.Bandwidth != 1 || lr.TxPower != 64 {
		t.Fatalf("defaults not applied to live-room: %+v", lr)
	}
	if len(lr.Bulbs) != 2 || lr.Bulbs[0].Light != "1" || lr.Bulbs[0].ID != 1 {
		t.Fatalf("bulb bindings wrong: %+v", lr.Bulbs)
	}
	hall := st[1]
	if hall.Channel != 9 || hall.Rate != radio.Rate11M {
		t.Fatalf("overrides not applied: %+v", hall)
	}
	// default globs present
	g := c.DiscoveryGlobs()
	if len(g) != 1 || g[0] != "/dev/ttyACM*" {
		t.Fatalf("globs = %v", g)
	}
}

func TestLoadDefaultsGlobsToLinux(t *testing.T) {
	p := writeConfig(t, `{"stations": [{"name": "a"}]}`)
	c, err := Load(p)
	if err != nil {
		t.Fatal(err)
	}
	g := c.DiscoveryGlobs()
	if len(g) != 1 || g[0] != DefaultGlobs {
		t.Fatalf("globs = %v, want [%s]", g, DefaultGlobs)
	}
}

func TestLoadRejectsDuplicateStation(t *testing.T) {
	p := writeConfig(t, `{"stations": [
	  {"name": "a"}, {"name": "a"}
	]}`)
	if _, err := Load(p); err == nil {
		t.Fatal("want duplicate-station error")
	}
}

func TestLoadRejectsBadRate(t *testing.T) {
	p := writeConfig(t, `{"default": {"rate": "0m"}, "stations": [{"name": "a"}]}`)
	if _, err := Load(p); err == nil {
		t.Fatal("want unknown-rate error")
	}
}

func TestLoadRejectsLightOnTwoStations(t *testing.T) {
	p := writeConfig(t, `{"stations": [
	  {"name": "a", "bulbs": [{"light": 1, "id": 1}]},
	  {"name": "b", "bulbs": [{"light": 1, "id": 2}]}
	]}`)
	if _, err := Load(p); err == nil {
		t.Fatal("want duplicate-light error")
	}
}

func TestLoadBuildsRelayBindings(t *testing.T) {
	p := writeConfig(t, `{"stations": [
	  {"name": "a", "bulbs": [{"light": 1, "id": 1}], "relays": [{"light": 64, "id": 64}]}
	]}`)
	c, err := Load(p)
	if err != nil {
		t.Fatal(err)
	}
	st := c.BuildStations()
	if len(st[0].Relays) != 1 || st[0].Relays[0].Light != "64" || st[0].Relays[0].ID != 64 {
		t.Fatalf("relay bindings wrong: %+v", st[0].Relays)
	}
}

func TestLoadRejectsBulbAndRelaySharingAnID(t *testing.T) {
	p := writeConfig(t, `{"stations": [
	  {"name": "a", "bulbs": [{"light": 1, "id": 5}], "relays": [{"light": 64, "id": 5}]}
	]}`)
	if _, err := Load(p); err == nil {
		t.Fatal("want shared-id error")
	}
}

func TestLoadRejectsLightBoundAsBulbAndRelay(t *testing.T) {
	p := writeConfig(t, `{"stations": [
	  {"name": "a", "bulbs": [{"light": 1, "id": 1}]},
	  {"name": "b", "relays": [{"light": 1, "id": 64}]}
	]}`)
	if _, err := Load(p); err == nil {
		t.Fatal("want duplicate-light error")
	}
}
