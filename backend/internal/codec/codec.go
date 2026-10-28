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
	TypeEval      = 0x0A // -> sandbox        u32 req id + JS source to run (additive)
	TypeEvalResp  = 0x0B // sandbox ->        u32 req id + u8 flags + result string
	TypeLoaded    = 0x0C // sandbox ->        u8 outcome + message: how a SET_SCRIPT went (additive)
	TypeRender    = 0x0D // -> sandbox        u64 frame time + packed light state: render that frame (additive)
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

// EVAL_RESP flag bits.
const (
	EvalOK        = 0x01 // the code completed; the message is its result (else the error)
	EvalTruncated = 0x02 // the message was cut to the sandbox's result cap
	EvalBusy      = 0x04 // the sandbox's eval queue was full; the code never ran
)

// EvalPayload builds an EVAL payload: request id (u32 LE) then the source.
func EvalPayload(id uint32, code string) []byte {
	b := make([]byte, 4+len(code))
	binary.LittleEndian.PutUint32(b, id)
	copy(b[4:], code)
	return b
}

// ParseEval splits an EVAL payload into its request id and source.
func ParseEval(p []byte) (id uint32, code string, err error) {
	if len(p) < 4 {
		return 0, "", fmt.Errorf("eval payload short")
	}
	return binary.LittleEndian.Uint32(p), string(p[4:]), nil
}

// EvalRespPayload builds an EVAL_RESP payload: request id (u32 LE), flags
// (u8), then the result or error message.
func EvalRespPayload(id uint32, flags uint8, msg string) []byte {
	b := make([]byte, 5+len(msg))
	binary.LittleEndian.PutUint32(b, id)
	b[4] = flags
	copy(b[5:], msg)
	return b
}

// ParseEvalResp splits an EVAL_RESP payload.
func ParseEvalResp(p []byte) (id uint32, flags uint8, msg string, err error) {
	if len(p) < 5 {
		return 0, 0, "", fmt.Errorf("eval response payload short")
	}
	return binary.LittleEndian.Uint32(p), p[4], string(p[5:]), nil
}

// LOADED outcomes: how the sandbox's last SET_SCRIPT went. The sandbox sends
// one LOADED for every SET_SCRIPT, after any ERROR it sent for it.
const (
	LoadedOK      = 0 // compiled, ran its setup, and has an update()
	LoadedCompile = 1 // didn't compile; the message is the error
	LoadedSetup   = 2 // compiled, but setup threw or left no update(); the message is the error
)

// LoadedPayload builds a LOADED payload: the outcome (u8), then the message.
func LoadedPayload(outcome uint8, msg string) []byte {
	b := make([]byte, 1+len(msg))
	b[0] = outcome
	copy(b[1:], msg)
	return b
}

// RenderPayload builds a RENDER payload: the frame time it's for (ms since
// the Unix epoch, u64 LE), then the packed input state (§7.3).
func RenderPayload(frameMS int64, packed []byte) []byte {
	b := make([]byte, 8+len(packed))
	binary.LittleEndian.PutUint64(b, uint64(frameMS))
	copy(b[8:], packed)
	return b
}

// ParseRender splits a RENDER payload into its frame time and packed state.
func ParseRender(p []byte) (frameMS int64, packed []byte, err error) {
	if len(p) < 8 {
		return 0, nil, fmt.Errorf("render payload short")
	}
	return int64(binary.LittleEndian.Uint64(p)), p[8:], nil
}

// ParseLoaded splits a LOADED payload.
func ParseLoaded(p []byte) (outcome uint8, msg string, err error) {
	if len(p) < 1 {
		return 0, "", fmt.Errorf("loaded payload short")
	}
	return p[0], string(p[1:]), nil
}
