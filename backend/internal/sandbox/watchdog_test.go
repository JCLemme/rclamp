package sandbox

import (
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

// TestMicrotaskHangTerminates pins the watchdog over promise continuations
// (.then callbacks, the code after an await): they are shader code as much as
// update() is, so one that never returns must be terminated and the process
// wound down for a respawn, not left spinning the Run loop. Each case starts
// its hang from the first update(), after that beat's STATE_RESP is out.
func TestMicrotaskHangTerminates(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()

	hangs := map[string]string{
		"after update":  `Promise.resolve().then(function () { while (true) {} });`,
		"after a timer": `setTimeout(function () { Promise.resolve().then(function () { while (true) {} }); }, 1);`,
		"after a fetch": `fetch('` + srv.URL + `').then(function () { while (true) {} });`,
		"in an async function": `(async function () {
  await fetch('` + srv.URL + `');
  while (true) {}
})();`,
	}
	for name, hang := range hangs {
		t.Run(name, func(t *testing.T) {
			script := readRealPrelude(t) + `
var started = false;
function update(prev, current_time, initial_time) {
  if (!started) {
    started = true;
    ` + hang + `
  }
  return { lights: [] };
}
`
			br, inW, outR, done, _, _, _ := newSandbox(t, script)
			defer inW.Close()
			defer outR.Close()
			go io.Copy(io.Discard, br) // the sandbox must never block writing a frame
			select {
			case err := <-done:
				if err != nil {
					t.Fatalf("Run returned error: %v", err)
				}
			case <-time.After(3 * time.Second):
				t.Fatal("a hung promise continuation was never terminated")
			}
		})
	}
}
