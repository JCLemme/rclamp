// Package artnet implements the Art-Net transport for dmx.Frame: a packet
// builder and a UDP sender. It contains the protocol's normative behaviour
// only (address packing, sequence, even-length data); destinations and refresh
// cadence come from configuration.
package artnet

import (
	"encoding/binary"
	"fmt"
	"net"
	"sync"

	"arclamp/internal/dmx"
)

const (
	header      = "Art-Net\x00"
	opDMX       = 0x5000
	protVer     = 14
	headerBytes = 18
)

// BuildDMX builds one ArtDmx packet. Slots are truncated to 512, padded to an
// even length (the protocol requires it) and to the 2-byte minimum. seq 0 means
// sequencing disabled; senders normally pass 1..255.
func BuildDMX(seq uint8, u dmx.ArtNetUniverse, slots []byte) []byte {
	data := slots
	if len(data) > dmx.MaxSlots {
		data = data[:dmx.MaxSlots]
	}
	if len(data) == 0 {
		data = make([]byte, 2)
	} else if len(data)%2 != 0 {
		data = append(append([]byte(nil), data...), 0)
	}

	b := make([]byte, headerBytes+len(data))
	copy(b, header)
	binary.LittleEndian.PutUint16(b[8:], opDMX)
	binary.BigEndian.PutUint16(b[10:], protVer)
	b[12] = seq
	b[13] = 0 // Physical: informational
	b[14] = u.Subnet<<4 | u.Universe
	b[15] = u.Net & 0x7F
	binary.BigEndian.PutUint16(b[16:], uint16(len(data)))
	copy(b[headerBytes:], data)
	return b
}

// Sender is one Art-Net destination. Sequence numbers are per logical
// universe, as the protocol expects, and wrap 255 -> 1 (0 disables sequencing,
// so it is never emitted).
type Sender struct {
	conn      *net.UDPConn
	universes map[string]dmx.ArtNetUniverse

	mu  sync.Mutex
	seq map[string]uint8
}

// NewSender dials a unicast destination (host:port) and fixes the logical
// universe -> Art-Net address map.
func NewSender(target string, universes map[string]dmx.ArtNetUniverse) (*Sender, error) {
	addr, err := net.ResolveUDPAddr("udp", target)
	if err != nil {
		return nil, fmt.Errorf("resolve %q: %w", target, err)
	}
	conn, err := net.DialUDP("udp", nil, addr)
	if err != nil {
		return nil, fmt.Errorf("dial %q: %w", target, err)
	}
	return &Sender{conn: conn, universes: universes, seq: map[string]uint8{}}, nil
}

// Send transmits one frame. Unknown logical universes are an error, not a
// silent drop.
func (s *Sender) Send(f dmx.Frame) error {
	u, ok := s.universes[f.Universe]
	if !ok {
		return fmt.Errorf("artnet: unknown universe %q", f.Universe)
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	next := s.seq[f.Universe] + 1
	if next == 0 {
		next = 1
	}
	s.seq[f.Universe] = next
	_, err := s.conn.Write(BuildDMX(next, u, f.Slots))
	return err
}

// Close releases the socket.
func (s *Sender) Close() error {
	return s.conn.Close()
}
