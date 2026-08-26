package codec

import (
	"bytes"
	"encoding/binary"
	"io"
	"strings"
	"testing"
)

// TestWriteReadRoundtrip covers the §7.1 frame envelope for a non-empty payload.
func TestWriteReadRoundtrip(t *testing.T) {
	var buf bytes.Buffer
	payload := []byte{0xde, 0xad, 0xbe, 0xef}
	if err := WriteFrame(&buf, TypeStateResp, payload); err != nil {
		t.Fatal(err)
	}
	fr, err := ReadFrame(&buf)
	if err != nil {
		t.Fatal(err)
	}
	if fr.Type != TypeStateResp {
		t.Fatalf("type = %02x, want %02x", fr.Type, TypeStateResp)
	}
	if !bytes.Equal(fr.Payload, payload) {
		t.Fatalf("payload = %x, want %x", fr.Payload, payload)
	}
}

// TestEmptyPayload ensures a zero-length payload is a valid frame (§7.1) and
// produces a nil (not empty) payload in the decoded frame.
func TestEmptyPayload(t *testing.T) {
	var buf bytes.Buffer
	if err := WriteFrame(&buf, TypeStatus, nil); err != nil {
		t.Fatal(err)
	}
	// length field = 1 (type byte only)
	if buf.Len() != 5 {
		t.Fatalf("empty frame length = %d, want 5", buf.Len())
	}
	fr, err := ReadFrame(&buf)
	if err != nil {
		t.Fatal(err)
	}
	if fr.Type != TypeStatus {
		t.Fatalf("type = %02x, want %02x", fr.Type, TypeStatus)
	}
	if len(fr.Payload) != 0 {
		t.Fatalf("empty frame payload = %v, want empty", fr.Payload)
	}
}

// TestReadFrameRejectsShortLength ensures a declared length of 0 is rejected.
func TestReadFrameRejectsShortLength(t *testing.T) {
	var head [5]byte
	binary.LittleEndian.PutUint32(head[0:], 0) // length < 1
	_, err := ReadFrame(bytes.NewReader(head[:]))
	if err == nil {
		t.Fatal("expected error for zero length")
	}
}

// TestReadFrameRejectsHugeLength ensures a declared length over maxPayload is
// rejected before any allocation, so a hostile peer cannot force a large read.
func TestReadFrameRejectsHugeLength(t *testing.T) {
	var head [5]byte
	binary.LittleEndian.PutUint32(head[0:], maxPayload+10)
	_, err := ReadFrame(bytes.NewReader(head[:]))
	if err == nil {
		t.Fatal("expected error for oversized length")
	}
	if !strings.Contains(err.Error(), "too large") {
		t.Fatalf("error = %v, want 'too large'", err)
	}
	// Must fail even though only the header (no payload) was supplied.
	var head2 [5]byte
	binary.LittleEndian.PutUint32(head2[0:], 5) // small, but only 2 of 5 bytes present
	_, err = ReadFrame(bytes.NewReader(head2[:2]))
	if err == nil {
		t.Fatal("expected error for truncated header")
	}
}

// TestReadFrameTruncatedPayload ensures a declared payload longer than the
// stream produces io.ErrUnexpectedEOF rather than silently succeeding.
func TestReadFrameTruncatedPayload(t *testing.T) {
	var head [5]byte
	binary.LittleEndian.PutUint32(head[0:], 6) // type + 5 payload bytes
	head[4] = TypeLog
	r := io.MultiReader(bytes.NewReader(head[:]), bytes.NewReader([]byte{0x01, 0x02}))
	_, err := ReadFrame(r)
	if err != io.ErrUnexpectedEOF {
		t.Fatalf("err = %v, want io.ErrUnexpectedEOF", err)
	}
}

// TestHelloPayloadShape pins the HELLO framing: version=1, protocol rev=1.
func TestHelloPayloadShape(t *testing.T) {
	p := HelloPayload()
	if len(p) != 8 {
		t.Fatalf("hello payload len = %d, want 8", len(p))
	}
	if binary.LittleEndian.Uint32(p[0:]) != 1 {
		t.Fatal("version != 1")
	}
	if binary.LittleEndian.Uint32(p[4:]) != 1 {
		t.Fatal("protocol rev != 1")
	}
}

// TestStatusPayloadRoundtrip pins the STATUS layout: uptime u32, tick u16, cpu u8.
func TestStatusPayloadRoundtrip(t *testing.T) {
	p := StatusPayload(123456, 250, 7)
	if len(p) != 7 {
		t.Fatalf("status len = %d, want 7", len(p))
	}
	up, tick, cpu, err := ParseStatus(p)
	if err != nil {
		t.Fatal(err)
	}
	if up != 123456 || tick != 250 || cpu != 7 {
		t.Fatalf("parsed = (%d,%d,%d), want (123456,250,7)", up, tick, cpu)
	}
}

// TestParseStatusShort rejects a truncated STATUS payload.
func TestParseStatusShort(t *testing.T) {
	if _, _, _, err := ParseStatus([]byte{0x01}); err == nil {
		t.Fatal("expected error for short status")
	}
}
