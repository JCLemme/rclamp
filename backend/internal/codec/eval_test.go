package codec

import (
	"bytes"
	"testing"
)

// TestEvalPayloadRoundtrip pins the EVAL payload shape: id (u32 LE) + source.
func TestEvalPayloadRoundtrip(t *testing.T) {
	p := EvalPayload(0xCAFEBABE, "1+1")
	if len(p) != 7 {
		t.Fatalf("payload len = %d, want 7", len(p))
	}
	id, code, err := ParseEval(p)
	if err != nil || id != 0xCAFEBABE || code != "1+1" {
		t.Fatalf("roundtrip: id=%08x code=%q err=%v", id, code, err)
	}
	if _, _, err := ParseEval(p[:3]); err == nil {
		t.Fatal("short payload parsed")
	}
}

// TestEvalRespPayloadRoundtrip pins the EVAL_RESP payload shape: id (u32 LE) +
// flags (u8) + message, including an empty message and every flag bit.
func TestEvalRespPayloadRoundtrip(t *testing.T) {
	for _, c := range []struct {
		id    uint32
		flags uint8
		msg   string
	}{
		{1, EvalOK, `{"x":1}`},
		{2, 0, "SyntaxError: boom"},
		{3, EvalOK | EvalTruncated, "zzzz"},
		{4, EvalBusy, ""},
	} {
		p := EvalRespPayload(c.id, c.flags, c.msg)
		id, flags, msg, err := ParseEvalResp(p)
		if err != nil || id != c.id || flags != c.flags || msg != c.msg {
			t.Fatalf("roundtrip: id=%d flags=%d msg=%q err=%v (want %d %d %q)", id, flags, msg, err, c.id, c.flags, c.msg)
		}
	}
	if _, _, _, err := ParseEvalResp([]byte{1, 2, 3, 4}); err == nil {
		t.Fatal("short payload parsed")
	}
}

// TestEvalFrameOnWire proves the pair survives the length-prefixed envelope.
func TestEvalFrameOnWire(t *testing.T) {
	var buf bytes.Buffer
	if err := WriteFrame(&buf, TypeEval, EvalPayload(7, "t+1")); err != nil {
		t.Fatal(err)
	}
	if err := WriteFrame(&buf, TypeEvalResp, EvalRespPayload(7, EvalOK, "3")); err != nil {
		t.Fatal(err)
	}
	f, err := ReadFrame(&buf)
	if err != nil || f.Type != TypeEval {
		t.Fatalf("read eval: %v type=%02x", err, f.Type)
	}
	if id, code, _ := ParseEval(f.Payload); id != 7 || code != "t+1" {
		t.Fatalf("eval payload: id=%d code=%q", id, code)
	}
	f, err = ReadFrame(&buf)
	if err != nil || f.Type != TypeEvalResp {
		t.Fatalf("read resp: %v type=%02x", err, f.Type)
	}
	if id, flags, msg, _ := ParseEvalResp(f.Payload); id != 7 || flags != EvalOK || msg != "3" {
		t.Fatalf("resp payload: id=%d flags=%d msg=%q", id, flags, msg)
	}
}
