package artnet

import (
	"bytes"
	"net"
	"testing"
	"time"

	"arclamp/internal/dmx"
)

func TestBuildDMX(t *testing.T) {
	u := dmx.ArtNetUniverse{Net: 1, Subnet: 2, Universe: 3}
	got := BuildDMX(7, u, []byte{1, 2, 3})
	want := []byte{
		'A', 'r', 't', '-', 'N', 'e', 't', 0,
		0x00, 0x50, // OpDmx, little endian
		0x00, 0x0E, // ProtVer 14, big endian
		0x07,       // sequence
		0x00,       // physical
		0x23,       // subnet<<4 | universe
		0x01,       // net
		0x00, 0x04, // length, big endian, padded even
		0x01, 0x02, 0x03, 0x00,
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("packet:\n got % x\nwant % x", got, want)
	}
}

func TestBuildDMXBounds(t *testing.T) {
	if got := BuildDMX(0, dmx.ArtNetUniverse{}, nil); len(got) != headerBytes+2 {
		t.Fatalf("empty slots: len = %d, want %d", len(got), headerBytes+2)
	}
	long := make([]byte, dmx.MaxSlots+10)
	got := BuildDMX(0, dmx.ArtNetUniverse{}, long)
	if len(got) != headerBytes+dmx.MaxSlots {
		t.Fatalf("oversized slots: len = %d, want %d", len(got), headerBytes+dmx.MaxSlots)
	}
}

func TestSenderSequencePerUniverse(t *testing.T) {
	pc, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer pc.Close()

	s, err := NewSender(pc.LocalAddr().String(), map[string]dmx.ArtNetUniverse{"u": {Universe: 1}})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	slots := make([]byte, dmx.MaxSlots)
	for range 2 {
		if err := s.Send(dmx.Frame{Universe: "u", Slots: slots}); err != nil {
			t.Fatal(err)
		}
	}
	// Wrap 255 -> 1: 0 would disable sequencing.
	s.mu.Lock()
	s.seq["u"] = 255
	s.mu.Unlock()
	if err := s.Send(dmx.Frame{Universe: "u", Slots: slots}); err != nil {
		t.Fatal(err)
	}

	buf := make([]byte, 1024)
	deadline := time.Now().Add(2 * time.Second)
	for i, wantSeq := range []byte{1, 2, 1} {
		pc.SetReadDeadline(deadline)
		n, _, err := pc.ReadFrom(buf)
		if err != nil {
			t.Fatalf("packet %d: %v", i, err)
		}
		pkt := buf[:n]
		if len(pkt) < headerBytes || !bytes.Equal(pkt[:8], []byte(header)) {
			t.Fatalf("packet %d has bad header: % x", i, pkt[:min(len(pkt), 8)])
		}
		if pkt[12] != wantSeq {
			t.Fatalf("packet %d seq = %d, want %d", i, pkt[12], wantSeq)
		}
		if pkt[14] != 1 || pkt[15] != 0 {
			t.Fatalf("packet %d universe = subuni %d net %d, want 1/0", i, pkt[14], pkt[15])
		}
	}
}

func TestSenderUnknownUniverse(t *testing.T) {
	pc, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer pc.Close()
	s, err := NewSender(pc.LocalAddr().String(), map[string]dmx.ArtNetUniverse{"u": {}})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if err := s.Send(dmx.Frame{Universe: "nope"}); err == nil {
		t.Fatal("unknown universe: want error")
	}
}
