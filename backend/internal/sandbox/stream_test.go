package sandbox

// Streaming fetch bodies (body.go) through the real prelude: fetch() resolves
// on the headers, res.body is a ReadableStream of Uint8Arrays that reads
// bytes as they arrive, an unread body holds the server back instead of
// filling memory, and abort/cancel/reload close the connection.

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// TestFetchStreamsBodyAsItArrives reads a body's first chunk while the server
// is still holding the rest back.
func TestFetchStreamsBodyAsItArrives(t *testing.T) {
	next := make(chan struct{})
	var once sync.Once
	release := func() { once.Do(func() { close(next) }) }
	defer release()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, "first")
		w.(http.Flusher).Flush()
		select {
		case <-next:
		case <-r.Context().Done():
			return
		}
		io.WriteString(w, "second")
	}))
	defer srv.Close()

	script := readRealPrelude(t) + `
(async function () {
  var res = await fetch('` + srv.URL + `');
  console.log('HEADERS:' + res.status);
  var reader = res.body.getReader(), dec = new TextDecoder();
  for (;;) {
    var r = await reader.read();
    if (r.done) break;
    console.log('CHUNK:' + dec.decode(r.value, { stream: true }));
  }
  console.log('DONE');
})().catch(function (e) { console.log('ERR:' + e); });
function update(prev, current_time, initial_time) { return { lights: [] }; }
`
	br, inW, _, _, _, logs, commit := newSandbox(t, script)
	defer inW.Close()
	commit()
	waitLog(t, br, logs, "HEADERS:200", 3*time.Second)
	waitLog(t, br, logs, "CHUNK:first", 3*time.Second)
	release()
	waitLog(t, br, logs, "CHUNK:second", 3*time.Second)
	waitLog(t, br, logs, "DONE", 3*time.Second)
}

// TestFetchStreamBackpressure holds a 32 MiB response without reading it: the
// server must stall once the sandbox's buffers (and the sockets') are full,
// then deliver every byte once the shader reads.
func TestFetchStreamBackpressure(t *testing.T) {
	const total = 32 << 20
	var written atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		chunk := make([]byte, 16<<10)
		for n := 0; n < total; n += len(chunk) {
			if _, err := w.Write(chunk); err != nil {
				return
			}
			written.Add(int64(len(chunk)))
		}
	}))
	defer srv.Close()

	script := readRealPrelude(t) + `
var held = null;
fetch('` + srv.URL + `').then(function (res) { held = res; console.log('HELD'); });
async function readHeld() {
  var n = 0;
  for await (var chunk of held.body) n += chunk.length;
  console.log('READ:' + n);
}
function update(prev, current_time, initial_time) { return { lights: [] }; }
`
	br, inW, _, _, _, logs, commit := newSandbox(t, script)
	defer inW.Close()
	commit()
	waitLog(t, br, logs, "HELD", 3*time.Second)

	last := int64(-1)
	deadline := time.Now().Add(5 * time.Second)
	for {
		time.Sleep(300 * time.Millisecond)
		n := written.Load()
		if n == last {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the server never stalled: %d bytes written", n)
		}
		last = n
	}
	t.Logf("unread, the server stalled after %.1f MiB of %d MiB", float64(last)/(1<<20), total>>20)
	if last >= 16<<20 {
		t.Fatalf("server wrote %d bytes to a body nothing reads", last)
	}

	sendEval(t, inW, 1, "readHeld()")
	waitEvalResp(t, br, logs, 1)
	waitLog(t, br, logs, fmt.Sprintf("READ:%d", total), 15*time.Second)
}

// TestFetchStreamAbortCancelBreak: an abort mid-stream errors the body with
// the signal's reason (the default AbortError, or the reason abort() was
// given, the very object), reader.cancel() ends the stream, and breaking out
// of a for await cancels it; each closes the connection.
func TestFetchStreamAbortCancelBreak(t *testing.T) {
	gone := map[string]chan struct{}{
		"/abort":  make(chan struct{}),
		"/reason": make(chan struct{}),
		"/cancel": make(chan struct{}),
		"/break":  make(chan struct{}),
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, "chunk")
		w.(http.Flusher).Flush()
		<-r.Context().Done()
		close(gone[r.URL.Path])
	}))
	defer srv.Close()

	script := readRealPrelude(t) + `
var c = new AbortController();
fetch('` + srv.URL + `/abort', { signal: c.signal }).then(async function (res) {
  var reader = res.body.getReader();
  await reader.read();
  c.abort();
  try { await reader.read(); console.log('ABORT:read'); } catch (e) {
    console.log('ABORT:' + (e instanceof DOMException) + ' ' + e.name + ' ' + (e === c.signal.reason));
  }
});
var c2 = new AbortController(), why = { why: 'custom' };
fetch('` + srv.URL + `/reason', { signal: c2.signal }).then(async function (res) {
  var reader = res.body.getReader();
  await reader.read();
  c2.abort(why);
  try { await reader.read(); } catch (e) { console.log('REASON:' + (e === why)); }
  try { await reader.closed; } catch (e) { console.log('REASON:closed ' + (e === why)); }
});
fetch('` + srv.URL + `/cancel').then(async function (res) {
  var reader = res.body.getReader();
  await reader.read();
  await reader.cancel();
  var r = await reader.read();
  console.log('CANCEL:done=' + r.done);
});
fetch('` + srv.URL + `/break').then(async function (res) {
  for await (var chunk of res.body) { break; }
  console.log('BREAK:locked=' + res.body.locked);
});
function update(prev, current_time, initial_time) { return { lights: [] }; }
`
	br, inW, _, _, _, logs, commit := newSandbox(t, script)
	defer inW.Close()
	commit()
	waitLog(t, br, logs, "ABORT:true AbortError true", 3*time.Second)
	waitLog(t, br, logs, "REASON:true", 3*time.Second)
	waitLog(t, br, logs, "REASON:closed true", 3*time.Second)
	waitLog(t, br, logs, "CANCEL:done=true", 3*time.Second)
	waitLog(t, br, logs, "BREAK:locked=false", 3*time.Second)
	for path, ch := range gone {
		select {
		case <-ch:
		case <-time.After(3 * time.Second):
			t.Fatalf("%s: the connection stayed open", path)
		}
	}
}

// TestFetchStreamBytesAndText checks bytes 0-255 arrive exact across chunks,
// and UTF-8 split one byte per chunk decodes whole through TextDecoder's
// stream mode and through text().
func TestFetchStreamBytesAndText(t *testing.T) {
	const nbytes = 200 << 10
	const text = "h\u20ACllo w\u00F6rld \U0001F600"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f := w.(http.Flusher)
		switch r.URL.Path {
		case "/bytes":
			b := make([]byte, nbytes)
			for i := range b {
				b[i] = byte(i)
			}
			for off := 0; off < len(b); off += 1000 {
				w.Write(b[off:min(off+1000, len(b))])
				f.Flush()
			}
		case "/text":
			for i := 0; i < len(text); i++ {
				w.Write([]byte{text[i]})
				f.Flush()
			}
		}
	}))
	defer srv.Close()

	script := readRealPrelude(t) + `
var base = '` + srv.URL + `';
fetch(base + '/bytes').then(async function (res) {
  var total = 0, bad = -1;
  for await (var chunk of res.body) {
    if (!(chunk instanceof Uint8Array)) { console.log('BYTES:chunk is not a Uint8Array'); return; }
    for (var i = 0; i < chunk.length; i++) {
      if (chunk[i] !== (total + i) % 256 && bad < 0) bad = total + i;
    }
    total += chunk.length;
  }
  console.log('BYTES:' + total + ' bad=' + bad);
});
fetch(base + '/bytes').then(function (res) { return res.arrayBuffer(); }).then(function (b) {
  console.log('BUF:' + b.byteLength + ' ' + (b instanceof ArrayBuffer) + ' ' + new Uint8Array(b)[257]);
});
fetch(base + '/text').then(async function (res) {
  var dec = new TextDecoder(), s = '';
  for await (var chunk of res.body) s += dec.decode(chunk, { stream: true });
  console.log('STREAMED:' + s + dec.decode());
});
fetch(base + '/text').then(function (res) { return res.text(); }).then(function (s) {
  console.log('TEXT:' + s);
});
var d = new TextDecoder();
console.log('DECODE:' + JSON.stringify([
  d.decode(new Uint8Array([0xEF, 0xBB, 0xBF, 0x68, 0x69])),
  d.decode(new Uint8Array([0x68, 0xFF, 0x69]).buffer)
]));
function update(prev, current_time, initial_time) { return { lights: [] }; }
`
	br, inW, _, _, _, logs, commit := newSandbox(t, script)
	defer inW.Close()
	commit()
	waitLog(t, br, logs, `DECODE:["hi","h`+"\uFFFD"+`i"]`, 3*time.Second)
	waitLog(t, br, logs, fmt.Sprintf("BYTES:%d bad=-1", nbytes), 5*time.Second)
	waitLog(t, br, logs, fmt.Sprintf("BUF:%d true 1", nbytes), 5*time.Second)
	waitLog(t, br, logs, "STREAMED:"+text, 5*time.Second)
	waitLog(t, br, logs, "TEXT:"+text, 5*time.Second)
}

// TestFetchResponseBody pins the body mixin: bodyUsed tracks the stream being
// read (not merely locked), a body reads once (a second read, or one while a
// reader holds it, rejects with a TypeError), and a null-body response (204,
// or any reply to HEAD) has body null and reads as empty.
func TestFetchResponseBody(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/empty" {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		io.WriteString(w, `{"v":42}`)
	}))
	defer srv.Close()

	script := readRealPrelude(t) + `
var base = '` + srv.URL + `';
(async function () {
  var res = await fetch(base);
  var reader = res.body.getReader();
  console.log('USED:' + res.bodyUsed + ' locked=' + res.body.locked);
  await reader.read();
  console.log('USED:' + res.bodyUsed);
  reader.releaseLock();
  try { await res.text(); } catch (e) { console.log('REREAD:' + e.name); }

  var res2 = await fetch(base);
  console.log('JSON:' + (await res2.json()).v + ' used=' + res2.bodyUsed);
  try { await res2.json(); } catch (e) { console.log('TWICE:' + e.name); }

  var res3 = await fetch(base);
  console.log('BYTES:' + (await res3.bytes()).length);
  var res4 = await fetch(base);
  var buf = await res4.arrayBuffer();
  console.log('BUFFER:' + (buf instanceof ArrayBuffer) + ' ' + buf.byteLength);

  var none = await fetch(base + '/empty');
  console.log('NULL:' + none.status + ' ' + (none.body === null) + ' ' + none.bodyUsed + ' [' + (await none.text()) + ']');
  var head = await fetch(base, { method: 'HEAD' });
  console.log('HEAD:' + (head.body === null) + ' ' + (await head.arrayBuffer()).byteLength);
})().catch(function (e) { console.log('ERR:' + e); });
function update(prev, current_time, initial_time) { return { lights: [] }; }
`
	br, inW, _, _, _, logs, commit := newSandbox(t, script)
	defer inW.Close()
	commit()
	waitLog(t, br, logs, "USED:false locked=true", 3*time.Second)
	waitLog(t, br, logs, "USED:true", 3*time.Second)
	waitLog(t, br, logs, "REREAD:TypeError", 3*time.Second)
	waitLog(t, br, logs, "JSON:42 used=true", 3*time.Second)
	waitLog(t, br, logs, "TWICE:TypeError", 3*time.Second)
	waitLog(t, br, logs, "BYTES:8", 3*time.Second)
	waitLog(t, br, logs, "BUFFER:true 8", 3*time.Second)
	waitLog(t, br, logs, "NULL:204 true false []", 3*time.Second)
	waitLog(t, br, logs, "HEAD:true 0", 3*time.Second)
}

// TestFetchStreamReaders covers the rest of what a body stream is: a BYOB
// reader filling the caller's own buffer, tee() into two readable copies,
// and pipeThrough(new TextDecoderStream()) for text, as an SSE reader would.
func TestFetchStreamReaders(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		for _, part := range []string{"data: h\xe2\x82", "\xac\n\n", "data: two\n\n"} {
			io.WriteString(w, part)
			w.(http.Flusher).Flush()
			time.Sleep(10 * time.Millisecond)
		}
	}))
	defer srv.Close()

	script := readRealPrelude(t) + `
var url = '` + srv.URL + `';
(async function () {
  var res = await fetch(url);
  var reader = res.body.getReader({ mode: 'byob' });
  var r = await reader.read(new Uint8Array(4));
  console.log('BYOB:' + (reader instanceof ReadableStreamBYOBReader) + ' ' + r.value.byteLength + ' ' + new TextDecoder().decode(r.value));
  await reader.cancel();

  var res2 = await fetch(url);
  var branches = res2.body.tee();
  var texts = await Promise.all(branches.map(async function (b) {
    var s = '', dec = new TextDecoder();
    for await (var chunk of b) s += dec.decode(chunk, { stream: true });
    return s + dec.decode();
  }));
  console.log('TEE:' + (texts[0] === texts[1]) + ' ' + JSON.stringify(texts[0]));

  var res3 = await fetch(url);
  var events = [], buf = '';
  for await (var text of res3.body.pipeThrough(new TextDecoderStream())) {
    buf += text;
    for (var i; (i = buf.indexOf('\n\n')) >= 0; buf = buf.slice(i + 2)) events.push(buf.slice(6, i));
  }
  console.log('SSE:' + JSON.stringify(events));
})().catch(function (e) { console.log('ERR:' + e); });
function update(prev, current_time, initial_time) { return { lights: [] }; }
`
	br, inW, _, _, _, logs, commit := newSandbox(t, script)
	defer inW.Close()
	commit()
	waitLog(t, br, logs, "BYOB:true 4 data", 3*time.Second)
	waitLog(t, br, logs, "TEE:true \"data: h\u20AC\\n\\ndata: two\\n\\n\"", 3*time.Second) // JSON-escaped newlines
	waitLog(t, br, logs, "SSE:[\"h\u20AC\",\"two\"]", 3*time.Second)
}

// TestFetchLargeBody: text() reads a body of any size (there is no cap past
// the heap's).
func TestFetchLargeBody(t *testing.T) {
	const size = 9 << 20
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		chunk := []byte(strings.Repeat("x", 64<<10))
		for n := 0; n < size; n += len(chunk) {
			if _, err := w.Write(chunk); err != nil {
				return
			}
		}
	}))
	defer srv.Close()

	script := readRealPrelude(t) + `
fetch('` + srv.URL + `').then(function (res) { return res.text(); })
  .then(function (s) { console.log('LARGE:' + s.length); })
  .catch(function (e) { console.log('LARGE:' + e); });
function update(prev, current_time, initial_time) { return { lights: [] }; }
`
	// It's a test of size, not speed: text()'s last continuation joins and
	// decodes all 9 MiB at once, which a busy CI runner can't always do in the
	// 100 ms a shader gets, and the whole read can take it seconds.
	br, inW, _, _, _, logs, commit := newSandboxWith(t, script, func(r *Runner) { r.jsDeadline = 30 * time.Second })
	defer inW.Close()
	commit()
	waitLog(t, br, logs, fmt.Sprintf("LARGE:%d", size), 30*time.Second)
}

// TestFetchQueuesPastOpenLimit: past maxOpenFetches open bodies, a fetch waits
// for one to finish, as a browser waits for a connection, rather than failing.
func TestFetchQueuesPastOpenLimit(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, "x")
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	}))
	defer srv.Close()

	script := readRealPrelude(t) + fmt.Sprintf(`
var held = [], waited = false;
for (var i = 0; i < %d; i++) {
  fetch('%s').then(function (res) { held.push(res); if (held.length === %d) more(); });
}
function more() {
  fetch('%s').then(function () { console.log('QUEUE:resolved after cancel=' + waited); },
                   function (e) { console.log('QUEUE:' + e); });
  setTimeout(function () {
    waited = true;
    console.log('QUEUE:waiting');
    held[0].body.cancel();
  }, 300);
}
function update(prev, current_time, initial_time) { return { lights: [] }; }
`, maxOpenFetches, srv.URL, maxOpenFetches, srv.URL)
	br, inW, _, _, _, logs, commit := newSandbox(t, script)
	defer inW.Close()
	commit()
	waitLog(t, br, logs, "QUEUE:waiting", 5*time.Second)
	waitLog(t, br, logs, "QUEUE:resolved after cancel=true", 5*time.Second)
}

// TestReloadClosesOpenBodies: a body still open when the script reloads is
// closed along with the rest of the old script's async work.
func TestReloadClosesOpenBodies(t *testing.T) {
	gone := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, "x")
		w.(http.Flusher).Flush()
		<-r.Context().Done()
		close(gone)
	}))
	defer srv.Close()

	scriptA := readRealPrelude(t) + `
var held = null;
fetch('` + srv.URL + `').then(function (res) { held = res; console.log('HELD'); });
function update(prev, current_time, initial_time) { return { lights: [] }; }
`
	scriptB := readRealPrelude(t) + `
function update(prev, current_time, initial_time) { return { lights: [] }; }
`
	br, inW, _, _, _, logs, commit := newSandbox(t, scriptA)
	defer inW.Close()
	commit()
	waitLog(t, br, logs, "HELD", 3*time.Second)
	setScriptFrame(t, inW, 0, scriptB)
	waitLogCount(t, br, logs, "shader loaded", 2, 5*time.Second)
	select {
	case <-gone:
	case <-time.After(3 * time.Second):
		t.Fatal("the old script's open body survived the reload")
	}
}
