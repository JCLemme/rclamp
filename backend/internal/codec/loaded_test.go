package codec

import (
	"bytes"
	"testing"
)

// TestLoadedPayloadRoundtrip pins the LOADED payload shape: outcome (u8) +
// message, including an empty message.
func TestLoadedPayloadRoundtrip(t *testing.T) {
	for _, c := range []struct {
		outcome uint8
		msg     string
	}{
		{LoadedOK, ""},
		{LoadedCompile, "SyntaxError: Unexpected token '}'"},
		{LoadedSetup, "update is not a function"},
	} {
		outcome, msg, err := ParseLoaded(LoadedPayload(c.outcome, c.msg))
		if err != nil || outcome != c.outcome || msg != c.msg {
			t.Fatalf("roundtrip: outcome=%d msg=%q err=%v (want %d %q)", outcome, msg, err, c.outcome, c.msg)
		}
	}
	if _, _, err := ParseLoaded(nil); err == nil {
		t.Fatal("empty payload parsed")
	}
}

// TestRenderPayloadRoundtrip pins the RENDER payload shape: frame time (u64
// LE) + packed state.
func TestRenderPayloadRoundtrip(t *testing.T) {
	ms, packed, err := ParseRender(RenderPayload(1761600000010, []byte{1, 2, 3}))
	if err != nil || ms != 1761600000010 || !bytes.Equal(packed, []byte{1, 2, 3}) {
		t.Fatalf("roundtrip: ms=%d packed=% x err=%v", ms, packed, err)
	}
	if _, _, err := ParseRender([]byte{1, 2, 3}); err == nil {
		t.Fatal("short payload parsed")
	}
}

// TestLoadedOKOnWire pins a plain LOADED frame's bytes, which the api tests'
// shell-script sandbox writes with printf.
func TestLoadedOKOnWire(t *testing.T) {
	var buf bytes.Buffer
	if err := WriteFrame(&buf, TypeLoaded, LoadedPayload(LoadedOK, "")); err != nil {
		t.Fatal(err)
	}
	if want := []byte{2, 0, 0, 0, 0x0C, 0}; !bytes.Equal(buf.Bytes(), want) {
		t.Fatalf("LOADED ok = % x, want % x", buf.Bytes(), want)
	}
}
