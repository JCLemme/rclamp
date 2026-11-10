package main

import (
	"net"
	"testing"
	"time"

	"arclamp/internal/dmx"
)

func TestBuildDMXOutputsSendsArtNet(t *testing.T) {
	pc, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer pc.Close()

	cfg := &dmx.Config{
		Universes: map[string]dmx.UniverseConfig{
			"front": {ArtNet: &dmx.ArtNetUniverse{Subnet: 1, Universe: 2}},
		},
		Outputs: []dmx.OutputConfig{{
			Name:      "lan",
			Protocol:  dmx.ProtocolArtNet,
			Target:    pc.LocalAddr().String(),
			Universes: []string{"front"},
		}},
	}

	outs, err := buildDMXOutputs(cfg)
	if err != nil {
		t.Fatalf("buildDMXOutputs: %v", err)
	}
	defer func() {
		for _, o := range outs {
			_ = o.Sender.Close()
		}
	}()
	if len(outs) != 1 || outs[0].Name != "lan" {
		t.Fatalf("outputs = %+v", outs)
	}
	if got, want := outs[0].Refresh, 25*time.Millisecond; got != want {
		t.Fatalf("refresh = %v, want %v", got, want)
	}

	slots := make([]byte, dmx.MaxSlots)
	slots[0] = 42
	if err := outs[0].Sender.Send(dmx.Frame{Universe: "front", Slots: slots}); err != nil {
		t.Fatalf("Send: %v", err)
	}

	buf := make([]byte, 1024)
	pc.SetReadDeadline(time.Now().Add(2 * time.Second))
	n, _, err := pc.ReadFrom(buf)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	pkt := buf[:n]
	if string(pkt[:8]) != "Art-Net\x00" {
		t.Fatalf("header = %q", pkt[:8])
	}
	if pkt[14] != 0x12 { // subnet 1 << 4 | universe 2
		t.Fatalf("SubUni = %#x, want 0x12", pkt[14])
	}
	if pkt[18] != 42 {
		t.Fatalf("first slot = %d, want 42", pkt[18])
	}
}
