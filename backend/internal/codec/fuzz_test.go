package codec

import (
	"bytes"
	"testing"
)

// FuzzReadFrame drives the length-prefixed frame decoder with arbitrary
// bytes. The decoder must never panic or hang, and any frame that decodes
// must re-encode to bytes that decode back to an identical frame — the
// envelope-desync class that wedges a whole state stream.
func FuzzReadFrame(f *testing.F) {
	f.Add([]byte{5, 0, 0, 0, TypeHello})
	f.Add(append([]byte{4, 0, 0, 0, TypeState}, 1, 2, 3))
	f.Add([]byte{0, 0, 0, 0, TypeHello}) // length < 1
	f.Add([]byte{255, 255, 255, 127, 0}) // length > maxPayload
	f.Add(make([]byte, 0))
	f.Add([]byte{1, 0, 0, 0, 0})

	f.Fuzz(func(t *testing.T, data []byte) {
		fr, err := ReadFrame(bytes.NewReader(data))
		if err != nil {
			return
		}
		// Re-encode the decoded frame and decode again: must round-trip.
		var buf bytes.Buffer
		if err := WriteFrame(&buf, fr.Type, fr.Payload); err != nil {
			t.Fatalf("WriteFrame of decoded frame failed: %v", err)
		}
		fr2, err := ReadFrame(bytes.NewReader(buf.Bytes()))
		if err != nil {
			t.Fatalf("re-ReadFrame failed after successful decode: %v", err)
		}
		if fr2.Type != fr.Type || !bytes.Equal(fr2.Payload, fr.Payload) {
			t.Fatalf("frame not identical after round-trip: %+v vs %+v", fr, fr2)
		}
	})
}
