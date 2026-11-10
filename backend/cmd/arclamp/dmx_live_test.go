//go:build dmxlive

package main

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"arclamp/internal/dmx"
	"arclamp/internal/sink"
	"arclamp/internal/state"
)

// TestLiveDMX drives the real DMX path (sink -> router -> hub -> Art-Net) into
// an idle universe and checks that the node reports output. It is build-tagged
// and env-gated so it can never run in the normal suite.
//
//	ARCLAMP_DMX_LIVE=1 go test -tags dmxlive ./cmd/arclamp -run TestLiveDMX -v
func TestLiveDMX(t *testing.T) {
	if os.Getenv("ARCLAMP_DMX_LIVE") == "" {
		t.Skip("set ARCLAMP_DMX_LIVE=1 to drive a real node")
	}
	target := envOr("ARCLAMP_DMX_TARGET", "10.100.12.65:6454")
	universe := envInt(t, "ARCLAMP_DMX_UNIVERSE", 1)
	if universe == 0 {
		t.Fatal("refusing universe 0: it is Port 1's live source in this deployment")
	}

	// One dim light bound to every slot, so whichever fixture address Port 2
	// uses is exercised without needing an RDM enumeration.
	layout := &state.Layout{Lights: map[int]state.ChannelSet{
		1: {Names: []string{"brightness"}},
	}}
	cfg := &dmx.Config{
		Universes: map[string]dmx.UniverseConfig{
			"test": {ArtNet: &dmx.ArtNetUniverse{Universe: uint8(universe)}},
		},
		Outputs: []dmx.OutputConfig{{
			Name:      "live",
			Protocol:  dmx.ProtocolArtNet,
			Target:    target,
			RefreshHz: 40,
			Universes: []string{"test"},
		}},
		Profiles: map[string]dmx.Profile{
			"dim": {Color: dmx.ColorDim},
		},
	}
	for address := 1; address <= dmx.MaxSlots; address++ {
		cfg.Bindings = append(cfg.Bindings, dmx.Binding{
			Light: 1, Universe: "test", Address: address, Profile: "dim",
		})
	}

	path := filepath.Join(t.TempDir(), "dmx.json")
	raw, err := json.Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	loaded, err := dmx.Load(path, layout)
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	outs, err := buildDMXOutputs(loaded)
	if err != nil {
		t.Fatalf("outputs: %v", err)
	}
	hub := dmx.NewHub(outs, slog.New(slog.NewTextHandler(os.Stderr, nil)))

	ctx, cancel := context.WithCancel(context.Background())
	hub.Start(ctx)
	in := make(chan *state.State, 1)
	done := make(chan error, 1)
	go func() { done <- sink.NewDMXSink(dmx.NewRouter(loaded), hub).Run(ctx, in) }()
	defer func() {
		cancel()
		hub.Stop()
		<-done
	}()

	// Ramp up and back to black. 600 ms per step at 40 Hz is plenty to see
	// the fixture settle and to leave the node at zero afterwards.
	for _, level := range []float32{0.05, 0.15, 0.3, 0.5, 0.25, 0} {
		in <- &state.State{Lights: []state.LightState{{
			ID:       1,
			Channels: map[string]float32{"brightness": level},
		}}}
		time.Sleep(600 * time.Millisecond)
		if level == 0.3 {
			if seen, checked := pollGoodOutput(target, uint8(universe)); checked && !seen {
				t.Fatalf("node does not report output on universe %d", universe)
			}
		}
	}
	t.Logf("live DMX test sent to %s universe %d; check Port 2 fixture", target, universe)
}

func envOr(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

func envInt(t *testing.T, key string, def int) int {
	t.Helper()
	v := os.Getenv(key)
	if v == "" {
		return def
	}
	n, err := strconv.Atoi(v)
	if err != nil || n < 0 || n > 15 {
		t.Fatalf("%s=%q: want 0..15", key, v)
	}
	return n
}

// pollGoodOutput asks the node for its ArtPollReplies and reports whether the
// reply for `universe` has the GoodOutput "data transmitted" bit.
func pollGoodOutput(target string, universe uint8) (seen, checked bool) {
	addr, err := net.ResolveUDPAddr("udp4", target)
	if err != nil {
		return false, false
	}
	conn, err := net.ListenUDP("udp4", &net.UDPAddr{Port: 6454})
	if err != nil {
		return false, false // another Art-Net listener is using the port
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(250 * time.Millisecond))

	poll := make([]byte, 14)
	copy(poll, "Art-Net\x00")
	binary.LittleEndian.PutUint16(poll[8:], 0x2000)
	binary.BigEndian.PutUint16(poll[10:], 14)
	if _, err := conn.WriteToUDP(poll, addr); err != nil {
		return false, false
	}
	buf := make([]byte, 2048)
	for {
		n, _, err := conn.ReadFromUDP(buf)
		if err != nil {
			return false, true
		}
		d := buf[:n]
		if len(d) < 194 || string(d[:8]) != "Art-Net\x00" ||
			binary.LittleEndian.Uint16(d[8:]) != 0x2100 {
			continue
		}
		if d[190] != universe { // SwOut of the reply's first port
			continue
		}
		return d[182]&0x80 != 0, true // GoodOutputA
	}
}
