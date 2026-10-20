package sandbox

// V8 handle lifetime. v8go keeps every handle it gives Go alive until it is
// released or the context closes, and a sandbox's context lives as long as its
// process, so a handle left behind per bridge call or per fetch is a leak that
// only a respawn clears. These tests run real shaders through the real
// prelude and watch the context's retained-handle count and heap.

import (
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

// TestBridgeHandlesReleased calls every bridge from a running shader for
// hundreds of beats (and keeps a fetch loop, an interval and a timeout chain
// going) and checks that the context's retained handles stop growing. Before
// handles were released, each call, response and timer fire left some behind.
func TestBridgeHandlesReleased(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Test", "1")
		io.WriteString(w, `{"v":1}`)
	}))
	defer srv.Close()

	script := readRealPrelude(t) + `
var sock = udp.bind({ host: '127.0.0.1', port: 0 });
var fetches = 0, beats = 0;
function poll() {
  var c = new AbortController();
  fetch('` + srv.URL + `', { method: 'post', body: { n: fetches }, headers: { 'X-A': 'b' }, signal: c.signal })
    .then(function (res) { res.headers.get('x-test'); return res.json(); })
    .then(function () { fetches++; poll(); });
}
poll();
setInterval(function (a, b) {}, 2, 'x', 7);
function chain(tag) { setTimeout(chain, 1, tag); }
chain('t');
function update(prev, current_time, initial_time) {
  beats++;
  if (beats % 50 === 0) { console.log('beat ' + beats + ' fetches ' + fetches); }
  crypto.randomUUID();
  atob(btoa('héllo'));
  try { atob('%%%'); } catch (e) {}
  try { btoa('Ā'); } catch (e) {}
  sock.send('127.0.0.1', sock.local.port, 'ping');
  sock.recv();
  sock.stats();
  clearTimeout(setTimeout(function () {}, 1000));
  try { setTimeout('not a function', 1); } catch (e) {}
  new AbortController().abort();
  fetch().catch(function () {});
  if (beats % 10 === 0) { fetch('http://127.0.0.1:1/').catch(function () {}); }
  return { lights: [] };
}
`
	var retained atomic.Int64
	_, inW, _, _, _, logs, commit := newSandboxWith(t, script, func(r *Runner) {
		r.passHook = func() { retained.Store(int64(r.ctx.RetainedValueCount())) }
	})
	defer inW.Close()

	for i := 0; i < 100; i++ { // warm up: setup, first fetches, JIT
		commit()
	}
	base := retained.Load()
	for i := 0; i < 400; i++ {
		commit()
	}
	grown := retained.Load() - base
	t.Logf("retained handles: %d after warm-up, %+d over 400 beats (%s)", base, grown, lastLog(*logs))
	// In flight at any moment: the poll fetch, a refused fetch or two, the
	// timers' kept callbacks and args. Leaking, it was thousands.
	if grown > 50 {
		t.Fatalf("retained handles grew by %d over 400 beats; bridge calls are leaking handles", grown)
	}
	if !strings.Contains(strings.Join(*logs, "\n"), "beat 500") {
		t.Fatalf("shader stopped beating: %v", *logs)
	}
}

// TestFetchPollingDoesNotFillHeap polls a 64 KiB response 1500 times, 94 MiB
// in all, and watches the heap. Each response used to stay pinned until the
// process exited, so the heap grew by every byte fetched. Every poll passes
// the same signal, which must not keep each request's own (dependent) signal.
func TestFetchPollingDoesNotFillHeap(t *testing.T) {
	body := strings.Repeat("x", 64<<10)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, body)
	}))
	defer srv.Close()

	const polls = 1500
	script := readRealPrelude(t) + fmt.Sprintf(`
var n = 0, ctrl = new AbortController();
function poll() {
  fetch('%s', { signal: ctrl.signal }).then(function (res) { return res.text(); }).then(function (s) {
    if (s.length !== %d) { console.log('POLL:short ' + s.length); return; }
    if (++n === %d) {
      // After a collection, in a later task, the requests' signals are gone.
      setTimeout(function () {
        gc();
        setTimeout(function () {
          var live = __arclamp_web.signalState(ctrl.signal).dependents.filter(function (r) { return r.deref(); });
          console.log('POLL:done ' + live.length);
        }, 0);
      }, 0);
      return;
    }
    poll();
  }).catch(function (e) { console.log('POLL:error ' + e); });
}
poll();
function update(prev, current_time, initial_time) { return { lights: [] }; }
`, srv.URL, len(body), polls)
	var peak atomic.Uint64
	br, inW, _, _, _, logs, commit := newSandboxWith(t, script, func(r *Runner) {
		r.passHook = func() {
			if used := r.iso.GetHeapStatistics().UsedHeapSize; used > peak.Load() {
				peak.Store(used)
			}
		}
	})
	defer inW.Close()
	commit()
	waitLog(t, br, logs, "POLL:done", 60*time.Second)
	t.Logf("peak heap %.1f MiB over %d MiB fetched", float64(peak.Load())/(1<<20), polls*len(body)>>20)
	for _, m := range *logs {
		if n, ok := strings.CutPrefix(m, "POLL:done "); ok {
			// The last few requests' may still be in reach; not one per request.
			if d, _ := strconv.Atoi(n); d > 10 {
				t.Fatalf("the signal still holds %d of %d requests' signals", d, polls)
			}
		}
	}
	if peak.Load() > 24<<20 {
		t.Fatalf("heap peaked at %.1f MiB; fetch responses are being kept", float64(peak.Load())/(1<<20))
	}
}

func lastLog(logs []string) string {
	if len(logs) == 0 {
		return "no logs"
	}
	return logs[len(logs)-1]
}
