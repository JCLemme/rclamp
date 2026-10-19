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

// TestFetchStreamAbortCancelBreak: an abort mid-stream rejects the next read
// "Aborted", reader.cancel() ends the stream, and breaking out of a for await
// cancels it, and each of them closes the connection.
func TestFetchStreamAbortCancelBreak(t *testing.T) {
	gone := map[string]chan struct{}{
		"/abort":  make(chan struct{}),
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
  try { await reader.read(); console.log('ABORT:read'); } catch (e) { console.log('ABORT:' + e); }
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
	waitLog(t, br, logs, "ABORT:Aborted", 3*time.Second)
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
	const text = "h€llo wörld 😀"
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
	waitLog(t, br, logs, `DECODE:["hi","h`+"�"+`i"]`, 3*time.Second)
	waitLog(t, br, logs, fmt.Sprintf("BYTES:%d bad=-1", nbytes), 5*time.Second)
	waitLog(t, br, logs, fmt.Sprintf("BUF:%d true 1", nbytes), 5*time.Second)
	waitLog(t, br, logs, "STREAMED:"+text, 5*time.Second)
	waitLog(t, br, logs, "TEXT:"+text, 5*time.Second)
}

// TestFetchResponseBodyUsed: text()/json() read the body once however many of
// them are called (as before streaming), and refuse a body a reader holds.
func TestFetchResponseBodyUsed(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, `{"v":42}`)
	}))
	defer srv.Close()

	script := readRealPrelude(t) + `
fetch('` + srv.URL + `').then(function (res) {
  console.log('USED:' + res.bodyUsed);
  return res.json().then(function (a) {
    return res.text().then(function (s) { console.log('USED:' + res.bodyUsed + ' ' + a.v + ' ' + s); });
  });
});
fetch('` + srv.URL + `').then(function (res) {
  res.body.getReader();
  return res.text();
}).catch(function (e) { console.log('LOCKED:' + e.message); });
function update(prev, current_time, initial_time) { return { lights: [] }; }
`
	br, inW, _, _, _, logs, commit := newSandbox(t, script)
	defer inW.Close()
	commit()
	waitLog(t, br, logs, "USED:false", 3*time.Second)
	waitLog(t, br, logs, `USED:true 42 {"v":42}`, 3*time.Second)
	waitLog(t, br, logs, "LOCKED:Body has already been consumed", 3*time.Second)
}

// TestFetchTextSizeCap: text() gives up on a body past 8 MiB, and closes it.
func TestFetchTextSizeCap(t *testing.T) {
	gone := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer close(gone)
		chunk := make([]byte, 64<<10)
		for i := 0; i < 9<<4; i++ { // 9 MiB
			if _, err := w.Write(chunk); err != nil {
				return
			}
		}
		<-r.Context().Done()
	}))
	defer srv.Close()

	script := readRealPrelude(t) + `
fetch('` + srv.URL + `').then(function (res) { return res.text(); })
  .then(function (s) { console.log('CAP:resolved ' + s.length); })
  .catch(function (e) { console.log('CAP:' + e.message); });
function update(prev, current_time, initial_time) { return { lights: [] }; }
`
	br, inW, _, _, _, logs, commit := newSandbox(t, script)
	defer inW.Close()
	commit()
	waitLog(t, br, logs, "CAP:response body over 8 MiB", 5*time.Second)
	select {
	case <-gone:
	case <-time.After(3 * time.Second):
		t.Fatal("the connection stayed open after text() gave up")
	}
}

// TestFetchOpenLimit: past maxOpenFetches open bodies, fetch rejects until one
// is cancelled.
func TestFetchOpenLimit(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, "x")
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	}))
	defer srv.Close()

	script := readRealPrelude(t) + fmt.Sprintf(`
var held = [];
for (var i = 0; i < %d; i++) {
  fetch('%s').then(function (res) { held.push(res); if (held.length === %d) more(); });
}
function more() {
  fetch('%s').then(function () { console.log('LIMIT:over the limit resolved'); }, function (e) {
    console.log('LIMIT:' + e);
    held[0].body.cancel()
      .then(function () { return fetch('%s'); })
      .then(function () { console.log('LIMIT:after cancel ok'); },
            function (e) { console.log('LIMIT:after cancel ' + e); });
  });
}
function update(prev, current_time, initial_time) { return { lights: [] }; }
`, maxOpenFetches, srv.URL, maxOpenFetches, srv.URL, srv.URL)
	br, inW, _, _, _, logs, commit := newSandbox(t, script)
	defer inW.Close()
	commit()
	waitLog(t, br, logs, fmt.Sprintf("LIMIT:fetch: %d fetches already open", maxOpenFetches), 5*time.Second)
	waitLog(t, br, logs, "LIMIT:after cancel ok", 5*time.Second)
	for _, m := range *logs {
		if strings.Contains(m, "over the limit resolved") {
			t.Fatal("a fetch past the open limit went through")
		}
	}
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
