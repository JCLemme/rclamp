package sandbox

import (
	"bufio"
	"io"
	"testing"

	"arclamp/internal/codec"
)

// TestLoadedAfterEverySetScript: every SET_SCRIPT gets one LOADED saying how
// it went, a reload included, and a failed one sends its ERROR first. With no
// initial_state and no STATE, a loaded script doesn't render: it waits.
func TestLoadedAfterEverySetScript(t *testing.T) {
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	r, err := New(inR, outW)
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = r.Run() }()
	defer inW.Close()
	br := bufio.NewReader(outR)
	if fr := readFrameT(t, br); fr.Type != codec.TypeHello {
		t.Fatalf("first frame type %02x want HELLO", fr.Type)
	}
	if err := codec.WriteFrame(inW, codec.TypeSetLayout, []byte(testConfigJSON)); err != nil {
		t.Fatal(err)
	}

	for _, c := range []struct {
		name    string
		script  string
		outcome uint8
		msg     string
	}{
		// First: a reload runs in the same context, so a later script would
		// still find the update() an earlier one left behind.
		{"no update", `var x = 1;`, codec.LoadedSetup, "update is not a function"},
		{"loads", `console.log("setup ran"); function update(p, c, i) { return { lights: [] }; }`, codec.LoadedOK, ""},
		{"doesn't compile", `function update(p, c, i) { return {`, codec.LoadedCompile, "SyntaxError: Unexpected end of input"},
		{"setup throws", `throw new Error("no"); function update(p, c, i) { return { lights: [] }; }`, codec.LoadedSetup, "Error: no"},
		{"loads again", `function update(p, c, i) { return { lights: [] }; }`, codec.LoadedOK, ""},
	} {
		setScriptFrame(t, inW, 1, testPrelude+c.script)
		var sawError, sawState bool
		for {
			f := readFrameT(t, br)
			if f.Type == codec.TypeError {
				sawError = true
			}
			if f.Type == codec.TypeStateResp {
				sawState = true
			}
			if f.Type != codec.TypeLoaded {
				continue
			}
			outcome, msg, err := codec.ParseLoaded(f.Payload)
			if err != nil {
				t.Fatalf("%s: %v", c.name, err)
			}
			if outcome != c.outcome || msg != c.msg {
				t.Fatalf("%s: LOADED %d %q, want %d %q", c.name, outcome, msg, c.outcome, c.msg)
			}
			break
		}
		if sawError != (c.outcome != codec.LoadedOK) {
			t.Fatalf("%s: ERROR before LOADED = %v, want %v", c.name, sawError, c.outcome != codec.LoadedOK)
		}
		if sawState {
			t.Fatalf("%s: rendered with no input", c.name)
		}
	}
}
