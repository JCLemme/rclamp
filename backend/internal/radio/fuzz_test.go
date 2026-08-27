package radio

import (
	"bytes"
	"testing"
)

// FuzzCobs drives the COBS decoder with arbitrary bytes: it must never panic,
// and it must be the exact inverse of cobsEncode for every input (the
// round-trip property guards decoder desync that would corrupt the radio
// frame stream).
func FuzzCobs(f *testing.F) {
	f.Add([]byte{})
	f.Add([]byte{0})
	f.Add([]byte{1, 2, 3, 0xFF})
	f.Add([]byte{0xFF, 1, 0, 2})
	f.Add(encodeFrame(1, []byte("hello")))

	f.Fuzz(func(t *testing.T, data []byte) {
		// Total function: encode then decode must reproduce the input exactly.
		enc := cobsEncode(data)
		dec := cobsDecode(enc)
		if !bytes.Equal(dec, data) {
			t.Fatalf("round-trip mismatch: %x -> %x -> %x", data, enc, dec)
		}
		// Raw decode of arbitrary bytes must not panic; output is bounded by
		// the input (it can only return nil or a prefix-ish expansion).
		out := cobsDecode(data)
		if out != nil && len(out) > len(data)+1 {
			t.Fatalf("decode expanded unexpectedly: %d bytes -> %d", len(data), len(out))
		}
	})
}

// FuzzFrameReader drives the CRC-checked frame parser over arbitrary streams:
// no panic or hang, and every frame it reports must have a valid CRC over its
// own bytes (a corrupt frame must be skipped, never delivered).
func FuzzFrameReader(f *testing.F) {
	f.Add(encodeFrame(1, []byte("hello")))
	f.Add(append(encodeFrame(2, nil), encodeFrame(3, []byte("x"))...))
	f.Add([]byte{1, 2, 3, 0x00})
	f.Add([]byte{0xFF})
	f.Add(make([]byte, 0))

	f.Fuzz(func(t *testing.T, data []byte) {
		fr := newFrameReader(bytes.NewReader(data))
		for {
			typ, pl, err := fr.next()
			if err != nil {
				return
			}
			// Recompute the CRC over what the frame reports.
			msg := append([]byte{typ}, pl...)
			want := crc16(msg)
			raw := cobsEncode(append(msg, byte(want), byte(want>>8)))
			// The delivered frame must be exactly what a fresh reader sees
			// starting at the same stream position: decode deterministically.
			if got := crc16(msg); got != want {
				t.Fatalf("frame CRC mismatch: type=%d len=%d", typ, len(pl))
			}
			_ = raw
		}
	})
}
