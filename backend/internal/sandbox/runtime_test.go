package sandbox

import (
	"bufio"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"regexp"
	"strings"
	"testing"
	"time"

	"arclamp/internal/codec"
	"arclamp/internal/state"
)

const testConfigJSON = `{"id_width":1,"light_types":[
  {"name":"br30","channels":["red","green","blue","cold","warm"]},
  {"name":"par30","channels":["brightness"]}],
 "lights":[
  {"id":1,"type":"br30"},
  {"id":33,"type":"par30"}]}`

const testPrelude = `
var console = {
  log: function(m){ __allnalog(String(m)); },
  error: function(m){ __allnalog("[error] "+String(m)); }
};
var __allnalog = function(){};
`

// setScriptFrame writes a SET_SCRIPT frame encoding shader_id (u32 LE) + a
// length-prefixed script (§7.2) with no optional initial_state.
func setScriptFrame(t *testing.T, w io.Writer, sid uint32, script string) {
	t.Helper()
	b := make([]byte, 8)
	binary.LittleEndian.PutUint32(b[0:], sid)
	binary.LittleEndian.PutUint32(b[4:], uint32(len(script)))
	b = append(b, []byte(script)...)
	b = append(b, 0) // initial_state flag: absent
	if err := codec.WriteFrame(w, codec.TypeSetScript, b); err != nil {
		t.Fatal(err)
	}
}

func readFrameT(t *testing.T, br *bufio.Reader) codec.Frame {
	t.Helper()
	f, err := readFrameWithin(br, 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	return f
}

// readFrameWithin reads one frame, giving up after d. After a timeout its read
// is still pending on br, so the caller must fail the test, not read again.
func readFrameWithin(br *bufio.Reader, d time.Duration) (codec.Frame, error) {
	ch := make(chan codec.Frame, 1)
	ech := make(chan error, 1)
	go func() {
		f, err := codec.ReadFrame(br)
		if err != nil {
			ech <- err
			return
		}
		ch <- f
	}()
	select {
	case f := <-ch:
		return f, nil
	case err := <-ech:
		return codec.Frame{}, fmt.Errorf("read frame: %w", err)
	case <-time.After(d):
		return codec.Frame{}, errors.New("timeout waiting for frame")
	}
}

func TestSandboxEndToEnd(t *testing.T) {
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	r, err := New(inR, outW)
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = r.Run() }()
	br := bufio.NewReader(outR)

	// 1. Expect HELLO.
	fr := readFrameT(t, br)
	if fr.Type != codec.TypeHello {
		t.Fatalf("first frame type %02x want HELLO", fr.Type)
	}

	// 2. SET_LAYOUT.
	var cfg state.Config
	if err := json.Unmarshal([]byte(testConfigJSON), &cfg); err != nil {
		t.Fatal(err)
	}
	layout := state.LayoutFromConfig(&cfg)
	if err := codec.WriteFrame(inW, codec.TypeSetLayout, []byte(testConfigJSON)); err != nil {
		t.Fatal(err)
	}

	// 3. SET_SCRIPT with a dummy update.
	script := testPrelude + `
let t = 0;
function update(prev, current_time, initial_time) {
  t = t + 1;
  return { lights: [{ id: 1, channels: { red: t % 256 } }] };
}
`
	setScriptFrame(t, inW, 0, script)

	// 4. One STATE to start the loop.
	bl := state.NewBlankState(&cfg, 1710000000000, nil, nil)
	packed, _ := state.Pack(bl, layout)
	if err := codec.WriteFrame(inW, codec.TypeState, packed); err != nil {
		t.Fatal(err)
	}

	// 5. Read frames until we have a valid STATE_RESP and a STATUS.
	gotRed := -1
	gotStatus := false
	for i := 0; i < 500 && (gotRed < 0 || !gotStatus); i++ {
		f := readFrameT(t, br)
		switch f.Type {
		case codec.TypeStateResp:
			st, err := state.Unpack(f.Payload, layout)
			if err != nil {
				continue
			}
			for _, l := range st.Lights {
				if l.ID == 1 {
					gotRed = int(l.Channels["red"])
				}
			}
		case codec.TypeStatus:
			gotStatus = true
		}
	}
	if gotRed < 0 || gotRed > 255 {
		t.Fatalf("did not receive shader red value (got=%d)", gotRed)
	}
	if !gotStatus {
		t.Fatal("no STATUS heartbeat received")
	}
}

// TestSandboxChannelValues ensures update() channel values pass through as
// given, in or out of the usual range and fractional, while anything that
// isn't a finite number is dropped (the channel keeps what's below it) with a
// warning, rather than failing the tick or reading as 0.
func TestSandboxChannelValues(t *testing.T) {
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	r, err := New(inR, outW)
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = r.Run() }()
	br := bufio.NewReader(outR)

	if fr := readFrameT(t, br); fr.Type != codec.TypeHello {
		t.Fatalf("first frame type %02x want HELLO", fr.Type)
	}
	var cfg state.Config
	if err := json.Unmarshal([]byte(testConfigJSON), &cfg); err != nil {
		t.Fatal(err)
	}
	layout := state.LayoutFromConfig(&cfg)
	if err := codec.WriteFrame(inW, codec.TypeSetLayout, []byte(testConfigJSON)); err != nil {
		t.Fatal(err)
	}

	script := testPrelude + `
function update(prev, current_time, initial_time) {
  return { lights: [{ id: 1, channels: { red: 500, green: 0.25, blue: NaN, cold: Infinity, warm: "x" } }] };
}
`
	setScriptFrame(t, inW, 0, script)
	bl := state.NewBlankState(&cfg, 1710000000000, nil, nil)
	packed, _ := state.Pack(bl, layout)
	if err := codec.WriteFrame(inW, codec.TypeState, packed); err != nil {
		t.Fatal(err)
	}

	var got map[string]float32
	var warning string
	for i := 0; i < 500 && (got == nil || warning == ""); i++ {
		f := readFrameT(t, br)
		if f.Type == codec.TypeLog && strings.Contains(string(f.Payload), "not a number") {
			warning = string(f.Payload)
		}
		if f.Type != codec.TypeStateResp || got != nil {
			continue
		}
		st, err := state.Unpack(f.Payload, layout)
		if err != nil {
			continue
		}
		for _, l := range st.Lights {
			if l.ID == 1 {
				got = l.Channels
			}
		}
	}
	if want := map[string]float32{"red": 500, "green": 0.25}; !reflect.DeepEqual(got, want) {
		t.Fatalf("channels = %v, want %v (blue, cold and warm dropped)", got, want)
	}
	if warning == "" {
		t.Fatal("no warning about the dropped values")
	}
}

// TestFetchHeadersForwardsObject ensures a fetch() call with a headers object
// delivers those headers on the wire (item 9 fix).
func TestFetchHeaders(t *testing.T) {
	got := make(chan string, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got <- r.Header.Get("X-Shader-Test")
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	r, err := New(inR, outW)
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = r.Run() }()
	br := bufio.NewReader(outR)

	if fr := readFrameT(t, br); fr.Type != codec.TypeHello {
		t.Fatalf("first frame type %02x want HELLO", fr.Type)
	}
	var cfg state.Config
	if err := json.Unmarshal([]byte(testConfigJSON), &cfg); err != nil {
		t.Fatal(err)
	}
	layout := state.LayoutFromConfig(&cfg)
	if err := codec.WriteFrame(inW, codec.TypeSetLayout, []byte(testConfigJSON)); err != nil {
		t.Fatal(err)
	}

	// Shader fetches once (the sandbox's own fetch: testPrelude has none) and
	// tags a console.log on completion so the test can wait for the request
	// to have fired before asserting the header.
	script := testPrelude + `
var done = false;
function update(prev, current_time, initial_time) {
  if (!done) {
    done = true;
    fetch(` + "`" + srv.URL + "`" + `, { headers: { 'X-Shader-Test': 'hello' } }).then(function (res) {
      console.log('FETCH_DONE:' + res.status);
    });
  }
  return { lights: [] };
}
`
	setScriptFrame(t, inW, 0, script)
	bl := state.NewBlankState(&cfg, 1710000000000, nil, nil)
	packed, _ := state.Pack(bl, layout)
	if err := codec.WriteFrame(inW, codec.TypeState, packed); err != nil {
		t.Fatal(err)
	}

	sawDone := false
	for i := 0; i < 1000; i++ {
		select {
		case h := <-got:
			if h != "hello" {
				t.Fatalf("server saw header %q, want hello", h)
			}
			sawDone = true
		default:
		}
		f := readFrameT(t, br)
		if f.Type == codec.TypeLog && strings.Contains(string(f.Payload), "FETCH_DONE") {
			// Response fully received, so the handler already ran.
			select {
			case h := <-got:
				if h != "hello" {
					t.Fatalf("server saw header %q, want hello", h)
				}
			default:
			}
			sawDone = true
		}
		if sawDone {
			break
		}
	}
	if !sawDone {
		t.Fatal("shader never completed a tagged fetch")
	}
}

// TestParseScriptPayloadPinsFormat ensures applyScript's decoder handles the
// §7.2 SET_SCRIPT layout: shader_id + length-prefixed script, with and
// without the optional initial_state (item 13).
func TestParseScriptPayload(t *testing.T) {
	// Without initial_state: shader_id + len-prefixed script + flag 0.
	script := []byte("function update(p,c,i){return {lights:[]}}")
	b := make([]byte, 8)
	binary.LittleEndian.PutUint32(b[0:], 7)
	binary.LittleEndian.PutUint32(b[4:], uint32(len(script)))
	b = append(b, script...)
	b = append(b, 0)
	got, initial, ok := parseScriptPayload(b)
	if !ok || string(got) != string(script) || initial != nil {
		t.Fatalf("no-init: ok=%v script=%q init=%v", ok, got, initial)
	}

	// With initial_state: flag 1 + u32 len + packed payload.
	init := []byte("STATEBYTES")
	b = append(b[:len(b)-1], 1)
	var l [4]byte
	binary.LittleEndian.PutUint32(l[:], uint32(len(init)))
	b = append(append(b, l[:]...), init...)
	got, initial, ok = parseScriptPayload(b)
	if !ok || string(got) != string(script) || string(initial) != string(init) {
		t.Fatalf("init: ok=%v script=%q init=%q", ok, got, initial)
	}

	// Truncated script length must fail closed.
	if _, _, ok := parseScriptPayload(b[:8+len(script)-1]); ok {
		t.Fatal("truncated script accepted")
	}
}

// TestSandboxExitsOnStdinEOF pins item 28: closing stdin (graceful stop) must
// make Run() return instead of ticking the last state forever, so the
// orchestrator's stopGracefully winds the process down rather than SIGKILL.
func TestSandboxExitsOnStdinEOF(t *testing.T) {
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
	// Closing stdin signals EOF to the sandbox.
	inW.Close()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Run returned error on stdin EOF: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("Run did not return after stdin closed")
	}
}

// newSandbox spins up a Runner with a blank state and returns the buffered
// readers/writers, the running error channel, and the blob state. Callers use
// commit() to send a STATE and read frames until a valid STATE_RESP arrives;
// the response is unpacked and re-sent as the next beat, so async work
// (timers, fetch) keeps getting "real" beats to observe state changes.
func newSandbox(t *testing.T, script string) (br *bufio.Reader, inW io.WriteCloser, outR io.ReadCloser, done chan error, blob *state.State, logs *[]string, commit func() *state.State) {
	t.Helper()
	return newSandboxWith(t, script, nil)
}

// newSandboxWith is newSandbox with a prep hook that sees the Runner before
// Run starts (to set passHook, say).
func newSandboxWith(t *testing.T, script string, prep func(*Runner)) (br *bufio.Reader, inW io.WriteCloser, outR io.ReadCloser, done chan error, blob *state.State, logs *[]string, commit func() *state.State) {
	t.Helper()
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	r, err := New(inR, outW)
	if err != nil {
		t.Fatal(err)
	}
	if prep != nil {
		prep(r)
	}
	done = make(chan error, 1)
	go func() { done <- r.Run() }()
	br = bufio.NewReader(outR)

	if fr := readFrameT(t, br); fr.Type != codec.TypeHello {
		t.Fatalf("first frame type %02x want HELLO", fr.Type)
	}
	var cfg state.Config
	if err := json.Unmarshal([]byte(testConfigJSON), &cfg); err != nil {
		t.Fatal(err)
	}
	layout := state.LayoutFromConfig(&cfg)
	if err := codec.WriteFrame(inW, codec.TypeSetLayout, []byte(testConfigJSON)); err != nil {
		t.Fatal(err)
	}
	setScriptFrame(t, inW, 0, script)
	blob = state.NewBlankState(&cfg, 1710000000000, nil, nil)

	// commit sends a STATE and, in lockstep with the sandbox, returns the
	// unpacked STATE_RESP. To avoid silently consuming LOG frames (the async
	// tests need them), LOGs are collected into a shared buffer instead of
	// discarded. This loop is the only drain, so a missed beat re-arms. A
	// failed read shows the logs so far, as waitLog does.
	logs = &[]string{}
	collectLogs := logs
	commit = func() *state.State {
		packed, _ := state.Pack(blob, layout)
		if err := codec.WriteFrame(inW, codec.TypeState, packed); err != nil {
			t.Fatal(err)
		}
		for {
			f, err := readFrameWithin(br, 5*time.Second)
			if err != nil {
				t.Fatalf("waiting for STATE_RESP: %v (have %v)", err, *collectLogs)
			}
			switch f.Type {
			case codec.TypeLog:
				*collectLogs = append(*collectLogs, string(f.Payload))
			case codec.TypeStateResp:
				st, err := state.Unpack(f.Payload, layout)
				if err != nil {
					continue
				}
				blob = st
				return st
			}
		}
	}
	// One beat to install the script and start the loop.
	commit()
	return
}

// waitLog reads frames until a TYPE_LOG frame containing want appears, or
// timeout. Non-LOG frames are drained. Each read waits only for what's left of
// timeout, and any failure shows the logs so far: a runner that died (say, the
// watchdog's "terminated") falls silent, and its last words are the clue.
func waitLog(t *testing.T, br *bufio.Reader, logs *[]string, want string, timeout time.Duration) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for {
		for _, m := range *logs {
			if strings.Contains(m, want) {
				return
			}
		}
		left := time.Until(deadline)
		if left <= 0 {
			t.Fatalf("timed out waiting for log containing %q (have %v)", want, *logs)
		}
		f, err := readFrameWithin(br, left)
		if err != nil {
			t.Fatalf("waiting for log containing %q: %v (have %v)", want, err, *logs)
		}
		if f.Type == codec.TypeLog {
			*logs = append(*logs, string(f.Payload))
		}
	}
}

// TestTimerFIFOAndMicrotaskOrdering pins browser timer semantics: timers with
// the same due time fire in scheduling (FIFO) order, and a promise resolved
// by one timer's callback is observed by the next timer's callback (one
// microtask checkpoint per fired timer, not one per pass).
func TestTimerFIFOAndMicrotaskOrdering(t *testing.T) {
	// Real prelude: console.log must emit a LOG frame for waitLog to see.
	preludeB, err := os.ReadFile("../../config/dev/prelude.js")
	if err != nil {
		t.Fatal(err)
	}
	script := string(preludeB) + `
var done = false;
var val = null;
function update(prev, current_time, initial_time) { return { lights: [] }; }
function setup() {
  setTimeout(function () {
    done = true;
    Promise.resolve('t1').then(function (v) { val = v; });
  }, 1);
  setTimeout(function () {
    console.log('T2:' + (val === 't1' ? 'saw' : (done ? 'empty' : 'stale')));
  }, 1);
}
setup();
`
	br, inW, _, _, _, logs, commit := newSandbox(t, script)
	defer inW.Close()
	for i := 0; i < 4; i++ {
		commit()
	}
	waitLog(t, br, logs, "T2:saw", 3*time.Second)
}

// TestTimerErrorSurfacedWithoutKillingShader ensures a throwing timer
// callback is logged (TypeError frame path) and does NOT fail the shader:
// the next timer still runs and update() still produces state.
func TestTimerErrorSurfacedWithoutKillingShader(t *testing.T) {
	script := testPrelude + `
let red = 1;
function update(prev, current_time, initial_time) {
  return { lights: [{ id: 1, channels: { red: red } }] };
}
function setup() {
  setTimeout(function () { throw new Error('boom'); }, 1);
  setTimeout(function () { red = 7; }, 5);
}
setup();
`
	_, inW, _, _, _, _, commit := newSandbox(t, script)
	defer inW.Close()
	// Commits for a while, not a count of them: a commit is rendered on
	// arrival, so a few take less than the 5 ms timer.
	for deadline := time.Now().Add(2 * time.Second); time.Now().Before(deadline); time.Sleep(2 * time.Millisecond) {
		st := commit()
		for _, l := range st.Lights {
			if l.ID == 1 && int(l.Channels["red"]) == 7 {
				// The second timer ran after the first threw: shader alive.
				return
			}
		}
	}
	t.Fatal("shader did not survive a timer-callback exception")
}

// TestFetchAbortAndJsonChain drives the real prelude from config/dev/prelude.js:
// fetch + AbortController wired to the Go bridge, with the full browser chain
// (async .json(), headers.get), and an abort after the response has settled,
// which must not turn it into a rejection. (In-flight aborts are
// TestFetchBodyErrorsReject and TestAbortSignalTimeout.) The abort used to sit
// in a 1 ms timer racing the response, so the test failed whenever the
// timer won.
func TestFetchAbortAndJsonChain(t *testing.T) {
	srvCh := make(chan string, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		srvCh <- "got"
		w.Header().Set("X-Arclamp-Test", "present")
		io.WriteString(w, `{"v":42}`)
	}))
	defer srv.Close()

	preludeB, err := os.ReadFile("../../config/dev/prelude.js")
	if err != nil {
		t.Fatal(err)
	}
	p := string(preludeB)

	script := p + `
var controller = new AbortController();
function update(prev, current_time, initial_time) { return { lights: [] }; }
function setup() {
  fetch('` + srv.URL + `', { signal: controller.signal }).then(function (res) {
    return res.json().then(function (data) {
      console.log('DATA:' + data.v);
      console.log('HDR:' + res.headers.get('X-Arclamp-Test'));
      controller.abort();
      setTimeout(function () { console.log('LATE_ABORT:done'); }, 50);
    });
  }).catch(function (e) { console.log('ERR:' + e); });
}
setup();
`
	br, inW, _, _, _, logs, commit := newSandbox(t, script)
	defer inW.Close()
	for i := 0; i < 6; i++ {
		commit()
	}
	waitLog(t, br, logs, "DATA:42", 3*time.Second)
	waitLog(t, br, logs, "HDR:present", 3*time.Second)
	waitLog(t, br, logs, "LATE_ABORT:done", 3*time.Second)
	for _, m := range *logs {
		if strings.Contains(m, "ERR:") {
			t.Fatalf("a late abort rejected a settled fetch: %q", m)
		}
	}
	select {
	case <-srvCh:
	default:
		t.Fatal("server never saw the request")
	}
}

// TestFetchBodyErrorsReject pins a body that fails partway (an abort or an
// AbortSignal.timeout() while it downloads, or a server that hangs up early)
// as a rejected read, with the error the standards give: the signal's reason
// (an AbortError or TimeoutError DOMException) or a network error's TypeError.
func TestFetchBodyErrorsReject(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/stall": // headers and part of the body, then nothing more
			io.WriteString(w, "partial")
			w.(http.Flusher).Flush()
			<-r.Context().Done()
		case "/cut": // promises 100 bytes, sends 7, hangs up
			w.Header().Set("Content-Length", "100")
			io.WriteString(w, "partial")
		}
	}))
	defer srv.Close()

	script := readRealPrelude(t) + `
function probe(tag, path, opts) {
  fetch('` + srv.URL + `' + path, opts)
    .then(function (res) { return res.text(); })
    .then(function (s) { console.log(tag + ':resolved ' + s); })
    .catch(function (e) { console.log(tag + ':rejected ' + e); });
}
var c = new AbortController();
probe('ABORT', '/stall', { signal: c.signal });
setTimeout(function () { c.abort(); }, 200);
probe('TIMEOUT', '/stall', { signal: AbortSignal.timeout(200) });
probe('CUT', '/cut');
function update(prev, current_time, initial_time) { return { lights: [] }; }
`
	br, inW, _, _, _, logs, commit := newSandbox(t, script)
	defer inW.Close()
	commit()
	waitLog(t, br, logs, "ABORT:rejected AbortError: signal is aborted without reason", 3*time.Second)
	waitLog(t, br, logs, "TIMEOUT:rejected TimeoutError: signal timed out", 3*time.Second)
	waitLog(t, br, logs, "CUT:rejected TypeError: fetch failed: unexpected EOF", 3*time.Second)
	for _, m := range *logs {
		if strings.Contains(m, ":resolved") {
			t.Fatalf("a failed body resolved: %q", m)
		}
	}
}

// readRealPrelude loads the dev prelude.js from disk, as cmd/arclamp does.
func readRealPrelude(t *testing.T) string {
	t.Helper()
	pre, err := os.ReadFile("../../config/dev/prelude.js")
	if err != nil {
		t.Fatal(err)
	}
	return string(pre)
}

// TestFetchRequestBodies pins the standard request side on the wire: a body
// is extracted by its type (anything else converts to a string), Content-Type
// follows from it unless set, and only the standard methods are normalized.
func TestFetchRequestBodies(t *testing.T) {
	type gotReq struct{ method, ct, body string }
	got := make(chan gotReq, 4)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		got <- gotReq{r.Method, r.Header.Get("Content-Type"), string(b)}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()

	script := readRealPrelude(t) + `
function update(prev, current_time, initial_time) { return { lights: [] }; }
var u = '` + srv.URL + `';
fetch(u, { method: 'post', body: { v: 1 } })
  .then(function () { return fetch(u, { method: 'patch', body: new Uint8Array([104, 105]) }); })
  .then(function () { return fetch(u, { method: 'PUT', body: new URLSearchParams({ a: 'b c' }) }); })
  .then(function () { return fetch(u, { method: 'POST', body: 'x', headers: { 'Content-Type': 'text/csv' } }); })
  .then(function (res) { console.log('POSTDONE:' + res.status); });
`
	br, inW, _, _, _, logs, commit := newSandbox(t, script)
	defer inW.Close()
	for i := 0; i < 4; i++ {
		commit()
	}
	waitLog(t, br, logs, "POSTDONE:204", 3*time.Second)
	want := []gotReq{
		{"POST", "text/plain;charset=UTF-8", "[object Object]"},
		{"patch", "", "hi"},
		{"PUT", "application/x-www-form-urlencoded;charset=UTF-8", "a=b+c"},
		{"POST", "text/csv", "x"},
	}
	for _, w := range want {
		select {
		case g := <-got:
			if g != w {
				t.Errorf("server saw %+v, want %+v", g, w)
			}
		default:
			t.Fatalf("server never saw %+v", w)
		}
	}
}

// TestRandomUUID pins crypto.randomUUID: RFC 4122 v4 shape (version 4,
// variant 10xx), 36 chars, hex groups 8-4-4-4-12.
func TestRandomUUID(t *testing.T) {
	script := readRealPrelude(t) + `
function update(prev, current_time, initial_time) { return { lights: [] }; }
function setup() {
  console.log('UUID:' + crypto.randomUUID());
}
setup();
`
	br, inW, _, _, _, logs, commit := newSandbox(t, script)
	defer inW.Close()
	for i := 0; i < 4; i++ {
		commit()
	}
	waitLog(t, br, logs, "UUID:", 3*time.Second)
	var uuid string
	for _, m := range *logs {
		if strings.Contains(m, "UUID:") {
			uuid = strings.TrimPrefix(m, "UUID:")
			break
		}
	}
	if len(uuid) != 36 {
		t.Fatalf("uuid length = %d, want 36: %q", len(uuid), uuid)
	}
	re := regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`)
	if !re.MatchString(uuid) {
		t.Fatalf("uuid %q is not RFC 4122 v4", uuid)
	}
}

// TestURLPolyfill pins the built-in URL/URLSearchParams (web/url.js):
// hostname, searchParams get/set, object-construction, and percent-encoding.
// The bundle loaded again by a script, as the retired prelude-url.js was,
// finds URL native and leaves fetch alone.
func TestURLPolyfill(t *testing.T) {
	bundle, err := webFS.ReadFile("web/url.js")
	if err != nil {
		t.Fatal(err)
	}
	script := readRealPrelude(t) + `
var builtinFetch = fetch;
` + string(bundle) + `
console.log('URL_FETCH:' + (fetch === builtinFetch));
var u = new URL('https://example.com/a?x=1');
u.searchParams.set('z', '3');
console.log('URL_HOST:' + u.hostname);
console.log('URL_X:' + u.searchParams.get('x'));
console.log('URL_Z:' + u.searchParams.get('z'));
var q = new URLSearchParams({ a: 1, b: 'two' });
console.log('URL_Q:' + q.toString());
console.log('URL_ENC:' + new URLSearchParams({ k: 'a b&c' }).toString());
function update(prev, current_time, initial_time) { return { lights: [] }; }
`
	br, inW, _, _, _, logs, commit := newSandbox(t, script)
	defer inW.Close()
	for i := 0; i < 4; i++ {
		commit()
	}
	waitLog(t, br, logs, "URL_FETCH:true", 3*time.Second)
	waitLog(t, br, logs, "URL_HOST:example.com", 3*time.Second)
	waitLog(t, br, logs, "URL_X:1", 3*time.Second)
	waitLog(t, br, logs, "URL_Z:3", 3*time.Second)
	waitLog(t, br, logs, "URL_Q:a=1&b=two", 3*time.Second)
	waitLog(t, br, logs, "URL_ENC:k=a+b%26c", 3*time.Second)
}

// TestBase64RoundTrip pins atob/btoa: encode a binary string, decode it back,
// and verify invalid base64 throws (browser semantics).
func TestBase64RoundTrip(t *testing.T) {
	script := readRealPrelude(t) + `
var s = 'hellö wörld';
var enc = btoa(s);
console.log('B64_ENC:' + enc);
console.log('B64_DEC:' + ((atob(enc) === s) ? 'ok' : 'bad'));
try { atob('%%%'); console.log('B64_INVALID:no-throw'); }
catch (e) { console.log('B64_INVALID:throw'); }
function update(prev, current_time, initial_time) { return { lights: [] }; }
`
	br, inW, _, _, _, logs, commit := newSandbox(t, script)
	defer inW.Close()
	for i := 0; i < 4; i++ {
		commit()
	}
	waitLog(t, br, logs, "B64_ENC:", 3*time.Second)
	waitLog(t, br, logs, "B64_DEC:ok", 3*time.Second)
	waitLog(t, br, logs, "B64_INVALID:throw", 3*time.Second)
}

// TestBridgeErrorsAreTypeErrors pins what a Go bridge throws as a TypeError of
// the shader's own context: e instanceof TypeError holds, as it does for one
// the shader throws itself. v8go makes its TypeErrors in another context.
func TestBridgeErrorsAreTypeErrors(t *testing.T) {
	script := readRealPrelude(t) + `
try { btoa('\u0100'); } catch (e) { console.log('BTOA:' + (e instanceof TypeError) + ' ' + e.name); }
var sock = udp.bind({ host: '127.0.0.1', port: 0 });
try { sock.send('not a host', 9, 'x'); } catch (e) { console.log('UDP:' + (e instanceof TypeError)); }
sock.close();
function update(prev, current_time, initial_time) { return { lights: [] }; }
`
	br, inW, _, _, _, logs, commit := newSandbox(t, script)
	defer inW.Close()
	commit()
	waitLog(t, br, logs, "BTOA:true TypeError", 3*time.Second)
	waitLog(t, br, logs, "UDP:true", 3*time.Second)
}

// TestTimerExtraArgs pins setTimeout forwarding extra args to the callback
// (browser semantics).
func TestTimerExtraArgs(t *testing.T) {
	script := readRealPrelude(t) + `
setTimeout(function (a, b) {
  console.log('ARGS:' + a + ',' + b);
}, 1, 'x', 7);
function update(prev, current_time, initial_time) { return { lights: [] }; }
`
	br, inW, _, _, _, logs, commit := newSandbox(t, script)
	defer inW.Close()
	for i := 0; i < 4; i++ {
		commit()
	}
	waitLog(t, br, logs, "ARGS:x,7", 3*time.Second)
}

// TestSetIntervalRepeats pins setInterval re-arming after every fire (with its
// extra args), and clearInterval working from inside the interval's own
// callback, the usual way to stop one after N runs.
func TestSetIntervalRepeats(t *testing.T) {
	script := readRealPrelude(t) + `
var n = 0;
var id = setInterval(function (tag) {
  n++;
  console.log(tag + n);
  if (n === 3) {
    clearInterval(id);
    setTimeout(function () { console.log('AFTER:' + n); }, 50);
  }
}, 5, 'TICK:');
function update(prev, current_time, initial_time) { return { lights: [] }; }
`
	br, inW, _, _, _, logs, commit := newSandbox(t, script)
	defer inW.Close()
	for i := 0; i < 4; i++ {
		commit()
	}
	waitLog(t, br, logs, "TICK:3", 3*time.Second)
	waitLog(t, br, logs, "AFTER:3", 3*time.Second)
	for _, m := range *logs {
		if strings.Contains(m, "TICK:4") {
			t.Fatal("interval kept firing after clearInterval in its own callback")
		}
	}
}

// TestClearTimeout pins timer ids as plain Numbers that clearTimeout accepts:
// a cleared timeout never fires.
func TestClearTimeout(t *testing.T) {
	script := readRealPrelude(t) + `
var t = setTimeout(function () { console.log('CLEAR:fired'); }, 20);
clearTimeout(t);
setTimeout(function () { console.log('CLEAR:' + typeof t); }, 60);
function update(prev, current_time, initial_time) { return { lights: [] }; }
`
	br, inW, _, _, _, logs, commit := newSandbox(t, script)
	defer inW.Close()
	for i := 0; i < 4; i++ {
		commit()
	}
	waitLog(t, br, logs, "CLEAR:number", 3*time.Second)
	for _, m := range *logs {
		if strings.Contains(m, "CLEAR:fired") {
			t.Fatal("cleared timeout fired")
		}
	}
}

// TestClearTimeoutAfterReorder pins clearTimeout removing the timer it names
// after the heap has reordered: two sooner timers move the first one, and
// clearing it must not clear (or crash on) another.
func TestClearTimeoutAfterReorder(t *testing.T) {
	script := readRealPrelude(t) + `
var a = setTimeout(function () { console.log('REORDER:a fired'); }, 300);
setTimeout(function () { console.log('REORDER:b'); }, 100);
setTimeout(function () { console.log('REORDER:c'); }, 50);
clearTimeout(a);
setTimeout(function () { console.log('REORDER:done'); }, 400);
function update(prev, current_time, initial_time) { return { lights: [] }; }
`
	br, inW, _, _, _, logs, commit := newSandbox(t, script)
	defer inW.Close()
	commit()
	waitLog(t, br, logs, "REORDER:done", 3*time.Second)
	got := strings.Join(*logs, " ")
	if strings.Contains(got, "a fired") || !strings.Contains(got, "REORDER:b") || !strings.Contains(got, "REORDER:c") {
		t.Fatalf("clearTimeout(a) cleared the wrong timer: %v", *logs)
	}
}

// TestAbortSignalTimeout pins AbortSignal.timeout: a fetch with a short
// timeout rejects with the signal's TimeoutError (not the 30s backstop).
func TestAbortSignalTimeout(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Delay past the timeout; the timeout must cancel first.
		time.Sleep(2 * time.Second)
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	script := readRealPrelude(t) + `
function update(prev, current_time, initial_time) { return { lights: [] }; }
function setup() {
  fetch('` + srv.URL + `', { signal: AbortSignal.timeout(200) }).then(function (res) {
    console.log('TIMEOUT:resolved');
  }).catch(function (e) {
    console.log('TIMEOUT:' + (e instanceof DOMException) + ' ' + e);
  });
}
setup();
`
	br, inW, _, _, _, logs, commit := newSandbox(t, script)
	defer inW.Close()
	for i := 0; i < 4; i++ {
		commit()
	}
	// The fetch starts; the 200ms timeout aborts it; the promise rejects with
	// the signal's reason.
	waitLog(t, br, logs, "TIMEOUT:true TimeoutError: signal timed out", 5*time.Second)
}

// TestBase64RoundTrip wires a no-op loop to keep the server handler alive.
