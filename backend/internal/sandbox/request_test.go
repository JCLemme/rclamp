package sandbox

// fetch()'s request side and the HTTP it makes, through the real prelude,
// where WPT (wpt_test.go) can't see: content codings undone with the headers
// kept, a ReadableStream body streaming with backpressure and aborting, and
// what goes out on the wire.

import (
	"bytes"
	"compress/flate"
	"compress/gzip"
	"compress/zlib"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// TestFetchContentCodings decodes gzip and deflate bodies (zlib-wrapped or
// raw, alone or stacked) and passes an unknown coding through, keeping
// Content-Encoding as the server sent it. Accept-Encoding offers what is
// decoded, and only identity for a Range request.
func TestFetchContentCodings(t *testing.T) {
	const text = "hello, content codings"
	gz := func(b []byte) []byte {
		var buf bytes.Buffer
		w := gzip.NewWriter(&buf)
		w.Write(b)
		w.Close()
		return buf.Bytes()
	}
	zl := func(b []byte) []byte {
		var buf bytes.Buffer
		w := zlib.NewWriter(&buf)
		w.Write(b)
		w.Close()
		return buf.Bytes()
	}
	raw := func(b []byte) []byte {
		var buf bytes.Buffer
		w, _ := flate.NewWriter(&buf, flate.DefaultCompression)
		w.Write(b)
		w.Close()
		return buf.Bytes()
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Accept-Encoding", r.Header.Get("Accept-Encoding"))
		b := []byte(text)
		switch r.URL.Query().Get("c") {
		case "gzip":
			b = gz(b)
		case "deflate":
			b = zl(b)
		case "rawdeflate":
			b = raw(b)
			w.Header().Set("Content-Encoding", "deflate")
		case "gzip, deflate":
			b = zl(gz(b))
		case "br":
			b = []byte("not really brotli")
		}
		if c := r.URL.Query().Get("c"); c != "" && c != "rawdeflate" {
			w.Header().Set("Content-Encoding", c)
		}
		if r.Method == "HEAD" {
			return
		}
		w.Write(b)
	}))
	defer srv.Close()

	script := readRealPrelude(t) + `
var u = '` + srv.URL + `';
(async function () {
  for (const c of ['gzip', 'deflate', 'rawdeflate', 'gzip, deflate', 'br']) {
    const res = await fetch(u + '/?c=' + encodeURIComponent(c));
    console.log('CODING:' + c + '|' + res.headers.get('content-encoding') + '|' + await res.text());
  }
  const head = await fetch(u + '/?c=gzip', { method: 'HEAD' });
  console.log('HEAD:' + head.status + '|' + head.body);
  const plain = await fetch(u);
  console.log('ACCEPT:' + plain.headers.get('x-accept-encoding'));
  const ranged = await fetch(u, { headers: { Range: 'bytes=0-3' } });
  console.log('RANGE:' + ranged.headers.get('x-accept-encoding'));
  console.log('DONE');
})().catch(function (e) { console.log('ERR:' + e); });
function update(prev, current_time, initial_time) { return { lights: [] }; }
`
	br, inW, _, _, _, logs, commit := newSandbox(t, script)
	defer inW.Close()
	commit()
	waitLog(t, br, logs, "DONE", 5*time.Second)
	for _, want := range []string{
		"CODING:gzip|gzip|" + text,
		"CODING:deflate|deflate|" + text,
		"CODING:rawdeflate|deflate|" + text,
		"CODING:gzip, deflate|gzip, deflate|" + text,
		"CODING:br|br|not really brotli",
		"HEAD:200|null",
		"ACCEPT:gzip, deflate",
		"RANGE:identity",
	} {
		waitLog(t, br, logs, want, time.Second)
	}
}

// TestFetchStreamedUpload sends a 16 MiB ReadableStream body that a slow
// server reads: the stream is pulled only as the request body goes out, and
// every byte arrives in order, chunked.
func TestFetchStreamedUpload(t *testing.T) {
	const total = 16 << 20
	release := make(chan struct{})
	got := make(chan string, 1)
	var head atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := sha256.New()
		if _, err := io.CopyN(h, r.Body, 1<<20); err != nil {
			got <- "short: " + err.Error()
			return
		}
		head.Store(true)
		<-release
		n, err := io.Copy(h, r.Body)
		if err != nil {
			got <- "read: " + err.Error()
			return
		}
		got <- fmt.Sprintf("%d %s %v", n+1<<20, hex.EncodeToString(h.Sum(nil)), r.TransferEncoding)
		io.WriteString(w, "ok")
	}))
	defer srv.Close()

	want := sha256.New()
	chunk := make([]byte, 64<<10)
	for i := 0; i < total/len(chunk); i++ {
		for j := range chunk {
			chunk[j] = byte(i + j)
		}
		want.Write(chunk)
	}

	script := readRealPrelude(t) + fmt.Sprintf(`
var pulls = 0;
var body = new ReadableStream({
  pull(c) {
    var chunk = new Uint8Array(64 * 1024);
    for (var j = 0; j < chunk.length; j++) chunk[j] = (pulls + j) & 255;
    c.enqueue(chunk);
    if (++pulls === %d) c.close();
  }
}, { highWaterMark: 0 });
fetch('%s', { method: 'POST', body: body, duplex: 'half' }).then(function (r) { return r.text(); })
  .then(function (s) { console.log('UPLOADED:' + s); }, function (e) { console.log('ERR:' + e); });
function update(prev, current_time, initial_time) { return { lights: [] }; }
`, total/len(chunk), srv.URL)
	br, inW, _, _, _, logs, commit := newSandboxWith(t, script, nil)
	defer inW.Close()
	commit()
	deadline := time.Now().Add(5 * time.Second)
	for !head.Load() {
		if time.Now().After(deadline) {
			t.Fatal("the server never got the body's first MiB")
		}
		time.Sleep(10 * time.Millisecond)
	}
	// Ask the sandbox how far it has pulled while the server holds back.
	time.Sleep(300 * time.Millisecond)
	sendEval(t, inW, 1, `console.log('PULLS:' + pulls)`)
	waitLog(t, br, logs, "PULLS:", 3*time.Second)
	for _, m := range *logs {
		if strings.HasPrefix(m, "PULLS:") {
			n, _ := strconv.Atoi(strings.TrimPrefix(m, "PULLS:"))
			// The first MiB, Go's 64 KiB buffer, and what the sockets hold.
			if n*len(chunk) > 8<<20 {
				t.Fatalf("pulled %d KiB while the server had read 1 MiB: no backpressure", n*len(chunk)>>10)
			}
		}
	}
	close(release)
	waitLog(t, br, logs, "UPLOADED:ok", 10*time.Second)
	if g, w := <-got, fmt.Sprintf("%d %s [chunked]", total, hex.EncodeToString(want.Sum(nil))); g != w {
		t.Fatalf("server got %s, want %s", g, w)
	}
}

// TestFetchUploadAbort aborts a fetch while its stream body is still
// uploading: the fetch rejects with the reason, the stream is cancelled with
// it, and the server's read of the body fails.
func TestFetchUploadAbort(t *testing.T) {
	reading := make(chan struct{})
	readErr := make(chan error, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		buf := make([]byte, 1024)
		if _, err := io.ReadFull(r.Body, buf); err != nil {
			readErr <- err
			return
		}
		close(reading)
		_, err := io.Copy(io.Discard, r.Body)
		readErr <- err
	}))
	defer srv.Close()

	script := readRealPrelude(t) + `
var ctrl = new AbortController();
var body = new ReadableStream({
  pull(c) { c.enqueue(new Uint8Array(1024)); return new Promise(function (r) { setTimeout(r, 5); }); },
  cancel(reason) { console.log('CANCEL:' + reason.name); }
});
fetch('` + srv.URL + `', { method: 'PUT', body: body, duplex: 'half', signal: ctrl.signal })
  .then(function () { console.log('RESOLVED'); }, function (e) { console.log('REJECTED:' + e.name); });
function update(prev, current_time, initial_time) { return { lights: [] }; }
`
	br, inW, _, _, _, logs, commit := newSandbox(t, script)
	defer inW.Close()
	commit()
	select {
	case <-reading:
	case err := <-readErr:
		t.Fatalf("server read failed early: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("the upload never started")
	}
	sendEval(t, inW, 1, `ctrl.abort()`)
	waitLog(t, br, logs, "REJECTED:AbortError", 3*time.Second)
	waitLog(t, br, logs, "CANCEL:AbortError", 3*time.Second)
	select {
	case err := <-readErr:
		if err == nil {
			t.Fatal("the server read the whole body of an aborted upload")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the server's read never ended")
	}
}

// TestFetchRedirectStreamBody follows a 303 with a stream body (as a GET,
// the body dropped) but fails a 307, which would have to send the body again.
func TestFetchRedirectStreamBody(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/303":
			io.Copy(io.Discard, r.Body)
			http.Redirect(w, r, "/target", http.StatusSeeOther)
		case "/307":
			io.Copy(io.Discard, r.Body)
			http.Redirect(w, r, "/target", http.StatusTemporaryRedirect)
		default:
			b, _ := io.ReadAll(r.Body)
			fmt.Fprintf(w, "%s %d %q", r.Method, len(b), r.Header.Get("Content-Type"))
		}
	}))
	defer srv.Close()

	script := readRealPrelude(t) + `
var u = '` + srv.URL + `';
function body() {
  return new ReadableStream({ start(c) { c.enqueue(new TextEncoder().encode('data')); c.close(); } });
}
(async function () {
  const r = await fetch(u + '/303', { method: 'POST', body: body(), duplex: 'half', headers: { 'Content-Type': 'text/plain' } });
  console.log('303:' + r.redirected + '|' + await r.text());
  try {
    await fetch(u + '/307', { method: 'POST', body: body(), duplex: 'half' });
    console.log('307:resolved');
  } catch (e) {
    console.log('307:' + e.name);
  }
  console.log('DONE');
})().catch(function (e) { console.log('ERR:' + e); });
function update(prev, current_time, initial_time) { return { lights: [] }; }
`
	br, inW, _, _, _, logs, commit := newSandbox(t, script)
	defer inW.Close()
	commit()
	waitLog(t, br, logs, "DONE", 5*time.Second)
	waitLog(t, br, logs, `303:true|GET 0 ""`, time.Second)
	waitLog(t, br, logs, "307:TypeError", time.Second)
}

// TestFetchRequestHead pins what goes out besides the shader's headers: its
// User-Agent in place of Go's, a name's values on one line, and the Accept
// and Accept-Language defaults. (WPT's request-headers-case checks the case
// of names on the wire.)
func TestFetchRequestHead(t *testing.T) {
	got := make(chan http.Header, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got <- r.Header.Clone()
		w.Header().Add("Set-Cookie", "a=1")
		w.Header().Add("Set-Cookie", "b=2")
	}))
	defer srv.Close()

	script := readRealPrelude(t) + `
fetch('` + srv.URL + `', { headers: [['user-agent', 'lamp/1'], ['X-Multi', 'a'], ['x-multi', 'b']] })
  .then(function (r) { console.log('COOKIES:' + JSON.stringify(r.headers.getSetCookie())); },
        function (e) { console.log('ERR:' + e); });
function update(prev, current_time, initial_time) { return { lights: [] }; }
`
	br, inW, _, _, _, logs, commit := newSandbox(t, script)
	defer inW.Close()
	commit()
	waitLog(t, br, logs, `COOKIES:["a=1","b=2"]`, 3*time.Second)
	h := <-got
	if ua := h.Values("User-Agent"); len(ua) != 1 || ua[0] != "lamp/1" {
		t.Errorf("User-Agent = %q, want just lamp/1", ua)
	}
	if v := h.Values("X-Multi"); len(v) != 1 || v[0] != "a, b" {
		t.Errorf("X-Multi = %q, want one line, a, b", v)
	}
	if h.Get("Accept") != "*/*" || h.Get("Accept-Language") != "*" {
		t.Errorf("Accept = %q, Accept-Language = %q, want */* and *", h.Get("Accept"), h.Get("Accept-Language"))
	}
}

// TestFetchAbortDuringIntegrity aborts a fetch while it is still reading the
// body to check its integrity: the fetch rejects with the reason, and the
// sandbox goes on (the half-read body doesn't spin).
func TestFetchAbortDuringIntegrity(t *testing.T) {
	sent := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/ok" {
			io.WriteString(w, "ok")
			return
		}
		io.WriteString(w, "first part")
		w.(http.Flusher).Flush()
		close(sent)
		<-r.Context().Done()
	}))
	defer srv.Close()

	script := readRealPrelude(t) + `
var ctrl = new AbortController();
fetch('` + srv.URL + `/slow', { integrity: 'sha256-AAAA', signal: ctrl.signal })
  .then(function () { console.log('RESOLVED'); }, function (e) { console.log('REJECTED:' + e.name); });
function update(prev, current_time, initial_time) { return { lights: [] }; }
`
	br, inW, _, _, _, logs, commit := newSandbox(t, script)
	defer inW.Close()
	commit()
	select {
	case <-sent:
	case <-time.After(5 * time.Second):
		t.Fatal("the server never sent the first part")
	}
	time.Sleep(50 * time.Millisecond) // let the first part reach the integrity read
	sendEval(t, inW, 1, `ctrl.abort()`)
	waitLog(t, br, logs, "REJECTED:AbortError", 3*time.Second)
	sendEval(t, inW, 2, `fetch('`+srv.URL+`/ok').then(function (r) { return r.text(); }).then(function (s) { console.log('ALIVE:' + s); })`)
	waitLog(t, br, logs, "ALIVE:ok", 3*time.Second)
}

// TestFetchManyQueuedUploadsAbort aborts 200 stream-body fetches at once, 64
// in flight on a server that never answers and the rest queued, then
// reloads: closing their uploads must not block the Run loop (it once sent
// each close's wake on a channel only the Run loop drains).
func TestFetchManyQueuedUploadsAbort(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.Copy(io.Discard, r.Body) // until the client goes
	}))
	defer srv.Close()

	script := readRealPrelude(t) + `
var ctrl = new AbortController(), rejected = 0;
for (var i = 0; i < 200; i++) {
  var body = new ReadableStream({ pull(c) { c.enqueue(new Uint8Array(1024)); } });
  fetch('` + srv.URL + `', { method: 'POST', body: body, duplex: 'half', signal: ctrl.signal })
    .catch(function () { if (++rejected === 200) console.log('ALL-REJECTED'); });
}
function update(prev, current_time, initial_time) { return { lights: [] }; }
`
	br, inW, _, _, _, logs, commit := newSandbox(t, script)
	defer inW.Close()
	commit()
	time.Sleep(300 * time.Millisecond) // let the uploads fill their buffers
	sendEval(t, inW, 1, `ctrl.abort()`)
	waitLog(t, br, logs, "ALL-REJECTED", 5*time.Second)
	sendEval(t, inW, 2, `console.log('ALIVE')`)
	waitLog(t, br, logs, "ALIVE", 3*time.Second)
}

// TestFetchLockedStreamBody locks a stream body after fetch() took it: the
// fetch fails without holding one of the 64 open-fetch slots, so a fetch
// after 70 of them still goes out.
func TestFetchLockedStreamBody(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.Copy(io.Discard, r.Body)
		io.WriteString(w, "ok")
	}))
	defer srv.Close()

	script := readRealPrelude(t) + `
var u = '` + srv.URL + `', failed = 0;
for (var i = 0; i < 70; i++) {
  var rs = new ReadableStream({ pull(c) { c.enqueue(new Uint8Array(8)); } });
  fetch(u, { method: 'POST', body: rs, duplex: 'half' }).then(function () {}, function (e) {
    if (e instanceof TypeError && ++failed === 70) {
      fetch(u).then(function (r) { return r.text(); }).then(function (s) { console.log('AFTER:' + s); });
    }
  });
  rs.getReader();
}
function update(prev, current_time, initial_time) { return { lights: [] }; }
`
	br, inW, _, _, _, logs, commit := newSandbox(t, script)
	defer inW.Close()
	commit()
	waitLog(t, br, logs, "AFTER:ok", 5*time.Second)
}

// TestFetchKeepaliveQuotaAfterAbort aborts a keepalive request with a 60 KB
// body: the 64 KiB quota for keepalive bodies in flight gets it back, so the
// next keepalive request goes out.
func TestFetchKeepaliveQuotaAfterAbort(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.Copy(io.Discard, r.Body)
		if r.URL.Path == "/slow" {
			<-r.Context().Done()
			return
		}
		io.WriteString(w, "ok")
	}))
	defer srv.Close()
	defer srv.CloseClientConnections()

	script := readRealPrelude(t) + `
var u = '` + srv.URL + `';
fetch(u + '/slow', { method: 'POST', body: 'x'.repeat(60000), keepalive: true, signal: AbortSignal.timeout(100) })
  .catch(function (e) {
    console.log('FIRST:' + e.name);
    return fetch(u, { method: 'POST', body: 'y'.repeat(10000), keepalive: true });
  })
  .then(function (r) { return r.text(); })
  .then(function (s) { console.log('SECOND:' + s); }, function (e) { console.log('SECOND-ERR:' + e); });
function update(prev, current_time, initial_time) { return { lights: [] }; }
`
	br, inW, _, _, _, logs, commit := newSandbox(t, script)
	defer inW.Close()
	commit()
	waitLog(t, br, logs, "FIRST:TimeoutError", 3*time.Second)
	waitLog(t, br, logs, "SECOND:ok", 3*time.Second)
}

// TestFetchUnderHostilePrototype defines an Object.prototype.then that
// swallows any object a promise is resolved with but a Response (which, a
// thenable, any promise would hand it, by JS's rules): fetch() still
// settles, since no record of its own passes through a promise as a plain
// object, Go's response head included.
func TestFetchUnderHostilePrototype(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, "hello")
	}))
	defer srv.Close()

	script := readRealPrelude(t) + `
var hijacked = 0;
Object.defineProperty(Object.prototype, 'then', {
  configurable: true,
  get: function () {
    if (this instanceof Response || !('status' in this)) return undefined;
    hijacked++;
    return function () {};
  }
});
fetch('` + srv.URL + `').then(function (res) {
  delete Object.prototype.then;
  return res.text();
}).then(function (s) { console.log('TEXT:' + s + '|' + hijacked); }, function (e) { console.log('ERR:' + e); });
function update(prev, current_time, initial_time) { return { lights: [] }; }
`
	br, inW, _, _, _, logs, commit := newSandbox(t, script)
	defer inW.Close()
	commit()
	waitLog(t, br, logs, "TEXT:hello|0", 3*time.Second)
}

// TestDependentSignalsSurviveGC collects garbage between making a dependent
// signal and aborting its source: one held only by what its abort affects (a
// listener's {signal}, a fetch's body) must still abort it.
func TestDependentSignalsSurviveGC(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, "small body")
	}))
	defer srv.Close()

	script := readRealPrelude(t) + `
var et = new EventTarget(), ac = new AbortController(), calls = 0, body = null;
et.addEventListener('x', function () { calls++; }, { signal: AbortSignal.any([ac.signal]) });
fetch('` + srv.URL + `', { signal: ac.signal }).then(function (res) {
  body = res.body; // the Response itself goes
  setTimeout(function () {
    gc();
    setTimeout(function () {
      ac.abort();
      et.dispatchEvent(new Event('x'));
      console.log('CALLS:' + calls);
      body.getReader().read().then(function () { console.log('READ:resolved'); },
        function (e) { console.log('READ:' + e.name); });
    }, 0);
  }, 50);
});
function update(prev, current_time, initial_time) { return { lights: [] }; }
`
	br, inW, _, _, _, logs, commit := newSandbox(t, script)
	defer inW.Close()
	commit()
	waitLog(t, br, logs, "CALLS:0", 3*time.Second)
	waitLog(t, br, logs, "READ:AbortError", 3*time.Second)
}

// TestFormDataNewlines encodes a FormData whose name and value hold runs of
// newlines of every kind: each becomes one CRLF (HTML's multipart/form-data
// encoding), and the name's are then escaped.
func TestFormDataNewlines(t *testing.T) {
	script := readRealPrelude(t) + `
var fd = new FormData();
fd.append('a\n\nb', 'one\n\ntwo\r\rthree\r\n\nfour');
new Response(fd).text().then(function (s) { console.log('BODY:' + JSON.stringify(s)); });
function update(prev, current_time, initial_time) { return { lights: [] }; }
`
	br, inW, _, _, _, logs, commit := newSandbox(t, script)
	defer inW.Close()
	commit()
	waitLog(t, br, logs, `name=\"a%0D%0A%0D%0Ab\"\r\n\r\none\r\n\r\ntwo\r\n\r\nthree\r\n\r\nfour\r\n`, 3*time.Second)
}
