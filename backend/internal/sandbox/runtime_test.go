package sandbox

import (
	"bufio"
	"encoding/binary"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"arclamp/internal/codec"
	"arclamp/internal/state"
)

const testConfigJSON = `{"id_width":1,"lights":[
  {"id":1,"type":"br30","channels":{"red":8,"green":8,"blue":8,"cold":8,"warm":8}},
  {"id":33,"type":"par30","channels":{"brightness":8}}
]}`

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
		return f
	case err := <-ech:
		t.Fatalf("read frame: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("timeout waiting for frame")
	}
	return codec.Frame{}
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
  return { initial_time: initial_time, lights: [{ id: 1, channels: { red: t % 256 } }] };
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

// TestSandboxClampsOutOfRange ensures an update() channel value outside the
// 8-bit range is clamped rather than failing the tick.
func TestSandboxClampsOutOfRange(t *testing.T) {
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
  return { initial_time: initial_time, lights: [{ id: 1, channels: { red: 500 } }] };
}
`
	setScriptFrame(t, inW, 0, script)
	bl := state.NewBlankState(&cfg, 1710000000000, nil, nil)
	packed, _ := state.Pack(bl, layout)
	if err := codec.WriteFrame(inW, codec.TypeState, packed); err != nil {
		t.Fatal(err)
	}

	gotRed := -1
	for i := 0; i < 500 && gotRed < 0; i++ {
		f := readFrameT(t, br)
		if f.Type != codec.TypeStateResp {
			continue
		}
		st, err := state.Unpack(f.Payload, layout)
		if err != nil {
			continue
		}
		for _, l := range st.Lights {
			if l.ID == 1 {
				gotRed = int(l.Channels["red"])
			}
		}
	}
	if gotRed != 255 {
		t.Fatalf("red = %d, want 255 (clamped)", gotRed)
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

	// Shader fetches once and tags a console.log on completion so the test can
	// wait for the request to have fired before asserting the header.
	script := testPrelude + `
var fetch = function (url, opts) {
  opts = opts || {};
  var headers = typeof opts.headers === 'string' ? opts.headers : JSON.stringify(opts.headers || {});
  return __arclamp_fetch(url, { method: opts.method || 'GET', headers: headers, body: opts.body || '' }).then(function (r) {
    return { ok: r.ok, status: r.status };
  });
};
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
