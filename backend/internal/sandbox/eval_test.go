package sandbox

import (
	"bufio"
	"io"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"arclamp/internal/codec"
)

// waitEvalResp reads frames until the EVAL_RESP for id arrives, capturing
// LOGs into the shared buffer like commit() so no frame is silently eaten.
func waitEvalResp(t *testing.T, br *bufio.Reader, logs *[]string, id uint32) (flags uint8, msg string) {
	t.Helper()
	for {
		f := readFrameT(t, br)
		switch f.Type {
		case codec.TypeLog:
			*logs = append(*logs, string(f.Payload))
		case codec.TypeEvalResp:
			rid, rflags, rmsg, err := codec.ParseEvalResp(f.Payload)
			if err != nil {
				t.Fatalf("bad EVAL_RESP: %v", err)
			}
			if rid != id {
				t.Fatalf("EVAL_RESP id %d, want %d", rid, id)
			}
			return rflags, rmsg
		}
	}
}

func sendEval(t *testing.T, w io.Writer, id uint32, code string) {
	t.Helper()
	if err := codec.WriteFrame(w, codec.TypeEval, codec.EvalPayload(id, code)); err != nil {
		t.Fatal(err)
	}
}

// TestSandboxEval drives the EVAL frame: results render as JSON, live shader
// state is both visible and writable, thrown/compile errors come back as
// ok:false without killing the shader, and overlong results truncate.
func TestSandboxEval(t *testing.T) {
	script := `
let counter = 100;
function update(prev, current_time, initial_time) {
  counter = counter + 1;
  return { lights: [] };
}
`
	br, inW, outR, done, _, logs, commit := newSandbox(t, script)
	defer outR.Close()
	defer inW.Close()
	var rid uint32
	eval := func(code string, wantOK bool) (string, uint8) {
		t.Helper()
		rid++
		sendEval(t, inW, rid, code)
		flags, msg := waitEvalResp(t, br, logs, rid)
		if got := flags&codec.EvalOK != 0; got != wantOK {
			t.Fatalf("eval %q: ok=%v want %v (flags=%x msg=%q, logs=%v)", code, got, wantOK, flags, msg, *logs)
		}
		return msg, flags
	}

	// counter ran once during newSandbox's install beat, so it's 101 here.
	if msg, _ := eval("counter", true); msg != "101" {
		t.Fatalf("live state mismatch: %q", msg)
	}
	// One real tick, then eval sees the shader's own update.
	commit()
	if msg, _ := eval("counter", true); msg != "102" {
		t.Fatalf("state after tick: %q", msg)
	}
	if msg, _ := eval("counter = 7", true); msg != "7" {
		t.Fatalf("assignment mismatch: %q", msg)
	}
	if msg, _ := eval("counter", true); msg != "7" {
		t.Fatalf("assignment did not persist: %q", msg)
	}
	if msg, _ := eval("typeof update", true); msg != `"function"` {
		t.Fatalf("shader function not visible: %q", msg)
	}
	if msg, _ := eval("update", true); !strings.Contains(msg, "counter = counter + 1") {
		t.Fatalf("function source mismatch: %q", msg)
	}
	// A new binding persists across evals.
	if msg, _ := eval("let evalVar = 41; ++evalVar", true); msg != "42" {
		t.Fatalf("cross-eval binding: %q", msg)
	}
	if msg, _ := eval("evalVar", true); msg != "42" {
		t.Fatalf("cross-eval binding lost: %q", msg)
	}

	// JSON-shaped results: strings quoted, objects serialized, undefined not.
	if msg, _ := eval("[1, 'a', null]", true); msg != `[1,"a",null]` {
		t.Fatalf("array JSON: %q", msg)
	}
	if msg, _ := eval("undefined", true); msg != "undefined" {
		t.Fatalf("undefined render: %q", msg)
	}

	// A thrown error and a compile error are results, not shader failures:
	// the shader keeps answering and the next eval still runs.
	if msg, _ := eval("(() => { throw new RangeError('boom') })()", false); !strings.Contains(msg, "RangeError: boom") {
		t.Fatalf("throw render: %q", msg)
	}
	if msg, _ := eval("(}{", false); msg == "" {
		t.Fatal("syntax error came back empty")
	}
	if msg, _ := eval("counter", true); msg != "7" {
		t.Fatalf("shader broken by throwing eval: %q", msg)
	}
	commit() // update() still runs after the thrown eval.

	// A huge result truncates with the flag, on a UTF-8 boundary.
	big := `"` + strings.Repeat("é", MaxEvalResult) + `"`
	msg, flags := eval(big, true)
	if flags&codec.EvalTruncated == 0 {
		t.Fatalf("no truncation flag on %d-byte payload (len %d)", len(big), len(msg))
	}
	if len(msg) > MaxEvalResult {
		t.Fatalf("result %d bytes > cap %d", len(msg), MaxEvalResult)
	}
	if !strings.HasPrefix(msg, `"`) || !utf8.ValidString(msg) {
		t.Fatal("truncated result is not valid UTF-8")
	}

	inW.Close()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Run returned error: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("Run did not wind down on stdin EOF")
	}
}

// TestSandboxEvalSeesLatestScript is a regression for the run-loop pick
// order: with a coalesced SET_SCRIPT and an EVAL both queued before any
// STATE, the eval must run against the script, not an empty context — a
// -race run exposed the select grabbing EVAL first.
func TestSandboxEvalSeesLatestScript(t *testing.T) {
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	r, err := New(inR, outW)
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- r.Run() }()
	br := bufio.NewReader(outR)
	if fr := readFrameT(t, br); fr.Type != codec.TypeHello {
		t.Fatalf("first frame type %02x want HELLO", fr.Type)
	}
	// Layout, script, and eval all at once: whatever order the loop wakes in,
	// the answer must be the script's binding.
	if err := codec.WriteFrame(inW, codec.TypeSetLayout, []byte(testConfigJSON)); err != nil {
		t.Fatal(err)
	}
	setScriptFrame(t, inW, 0, "let fromLatest = 77; function update(p,c,i){ return {lights:[]} }")
	sendEval(t, inW, 1, "fromLatest")
	logs := &[]string{}
	flags, msg := waitEvalResp(t, br, logs, 1)
	if flags&codec.EvalOK == 0 || msg != "77" {
		t.Fatalf("eval ran against pre-script context: flags=%x msg=%q logs=%v", flags, msg, *logs)
	}
	inW.Close()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Run returned error: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("Run did not wind down")
	}
}

// TestSandboxEvalTerminates pins the watchdog contract: a runaway eval is
// terminated like a hung update(), answers with the termination message, and
// poisons the isolate so Run winds down for the orchestrator to respawn.
func TestSandboxEvalTerminates(t *testing.T) {
	script := `function update(p, c, i) { return { lights: [] }; }`
	br, inW, outR, done, _, logs, _ := newSandbox(t, script)
	defer outR.Close()

	sendEval(t, inW, 1, "while (true) {}")
	flags, msg := waitEvalResp(t, br, logs, 1)
	if flags&codec.EvalOK != 0 {
		t.Fatalf("runaway eval came back ok: flags=%x msg=%q", flags, msg)
	}
	if !strings.Contains(msg, "ExecutionTerminated") {
		t.Fatalf("termination message: %q", msg)
	}
	inW.Close()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Run returned error: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("Run did not wind down after watchdog termination")
	}
}
