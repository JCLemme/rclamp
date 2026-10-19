package sandbox

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

// TestReloadDropsOldAsyncWork pins a hot reload (a new SET_SCRIPT to a live
// sandbox) as a fresh start for the old script's async work, as it already is
// for its UDP sockets: an in-flight fetch is cancelled and never settles, and
// its timers never fire again, so none of the old script's code runs after
// the new one is loaded.
func TestReloadDropsOldAsyncWork(t *testing.T) {
	var once sync.Once
	cancelled := make(chan struct{})
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
			once.Do(func() { close(cancelled) })
		case <-release:
			io.WriteString(w, "late")
		}
	}))
	defer srv.Close()
	defer close(release)

	scriptA := readRealPrelude(t) + `
fetch('` + srv.URL + `').then(function () { console.log('A:fetched'); })
  .catch(function (e) { console.log('A:fetch failed ' + e); });
setInterval(function () { console.log('A:interval'); }, 20);
setTimeout(function () { console.log('A:timeout'); }, 300);
function update(prev, current_time, initial_time) { return { lights: [] }; }
`
	scriptB := readRealPrelude(t) + `
setTimeout(function () { console.log('B:ready'); }, 500);
function update(prev, current_time, initial_time) { return { lights: [] }; }
`
	br, inW, _, _, _, logs, _ := newSandbox(t, scriptA)
	defer inW.Close()
	waitLog(t, br, logs, "A:interval", 3*time.Second)

	setScriptFrame(t, inW, 0, scriptB)
	waitLogCount(t, br, logs, "shader loaded", 2, 5*time.Second)
	select {
	case <-cancelled:
	case <-time.After(3 * time.Second):
		t.Fatal("the old script's in-flight fetch was not cancelled by the reload")
	}
	// B:ready lands 500 ms after the reload: by then A's interval would have
	// fired ~25 more times and its 300 ms timeout once.
	waitLog(t, br, logs, "B:ready", 3*time.Second)

	loads := 0
	for _, m := range *logs {
		if strings.Contains(m, "shader loaded") {
			loads++
			continue
		}
		if loads == 2 && strings.HasPrefix(m, "A:") {
			t.Fatalf("the old script ran after the reload: %q", m)
		}
	}
}
