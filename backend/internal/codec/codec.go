// Package codec implements the §7.1 length-prefixed binary frame envelope
// shared by the orchestrator, every sandbox, and the websocket sink.
package codec

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
)

// Frame type codes (§7.2).
const (
	TypeHello     = 0x01 // sandbox ->        version/protocol rev
	TypeSetLayout = 0x02 // -> sandbox        channel layout
	TypeSetScript = 0x03 // -> sandbox        shader script + initial state
	TypeState     = 0x04 // -> sandbox        packed light state
	TypeStateResp = 0x05 // sandbox ->        packed light state
	TypeError     = 0x06 // sandbox ->        u8 code + string message
	TypeLog       = 0x07 // sandbox ->        console string
	TypeStatus    = 0x08 // sandbox ->        STATUS heartbeat
	TypeSockets   = 0x09 // sandbox ->        sockets the shader holds (additive)
)

// Frame is a decoded envelope.
type Frame struct {
	Type    byte
	Payload []byte
}

// WriteFrame writes one length-prefixed frame. Length is inclusive of the
// type byte, so total written = 5 + len(payload).
func WriteFrame(w io.Writer, typ byte, payload []byte) error {
	var head [5]byte
	binary.LittleEndian.PutUint32(head[0:], uint32(1+len(payload)))
	head[4] = typ
	if _, err := w.Write(head[:]); err != nil {
		return err
	}
	if len(payload) > 0 {
		_, err := w.Write(payload)
		return err
	}
	return nil
}

// ReadFrame reads one frame from r.
func ReadFrame(r io.Reader) (Frame, error) {
	var head [5]byte
	if _, err := io.ReadFull(r, head[:]); err != nil {
		return Frame{}, err
	}
	n := binary.LittleEndian.Uint32(head[0:])
	if n < 1 {
		return Frame{}, errors.New("frame length < 1")
	}
	if uint64(n)-1 > maxPayload {
		return Frame{}, fmt.Errorf("frame too large: %d", n)
	}
	f := Frame{Type: head[4]}
	if n > 1 {
		f.Payload = make([]byte, n-1)
		if _, err := io.ReadFull(r, f.Payload); err != nil {
			return Frame{}, err
		}
	}
	return f, nil
}

// maxPayload caps a frame at ~16 MiB to bound allocations on a hostile peer.
const maxPayload = 16 << 20

// --- helpers to build frames ---

// HELLO payload: version (u32), protocol rev (u32).
func HelloPayload() []byte {
	b := make([]byte, 8)
	binary.LittleEndian.PutUint32(b[0:], 1)
	binary.LittleEndian.PutUint32(b[4:], 1)
	return b
}

// STATUS payload: uptime_s (u32) · last_tick_ms (u16) · cpu_pct (u8).
func StatusPayload(uptimeS uint32, lastTickMs uint16, cpuPct uint8) []byte {
	b := make([]byte, 7)
	binary.LittleEndian.PutUint32(b[0:], uptimeS)
	binary.LittleEndian.PutUint16(b[4:], lastTickMs)
	b[6] = cpuPct
	return b
}

// ParseStatus extracts the heartbeat fields.
func ParseStatus(p []byte) (uptimeS uint32, lastTickMs uint16, cpuPct uint8, err error) {
	if len(p) < 7 {
		return 0, 0, 0, fmt.Errorf("status payload short")
	}
	uptimeS = binary.LittleEndian.Uint32(p[0:])
	lastTickMs = binary.LittleEndian.Uint16(p[4:])
	cpuPct = p[6]
	return
}
