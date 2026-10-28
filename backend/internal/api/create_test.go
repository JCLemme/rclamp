package api

import (
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"
)

// create_test.go covers a create starting its shader before it goes in
// (scene.PrepareShader), with the real sandbox.

// TestCreateCompileError: the shader's own sandbox is the write-time compile
// check, with no --check: a script that doesn't compile is a 400 js_compile
// and the scene is unchanged.
func TestCreateCompileError(t *testing.T) {
	ts, _ := evalTestServer(t)
	code, body := do(t, ts, "POST", "/v1/scene/shader", `{"type":"js","script":"function update(p,c,i){ return {"}`)
	if code != http.StatusBadRequest || !strings.Contains(body, "js_compile") || !strings.Contains(body, "SyntaxError") {
		t.Fatalf("create = %d %s, want 400 js_compile with the SyntaxError", code, body)
	}
	_, body = do(t, ts, "GET", "/v1/scene", "")
	if ids := sceneShaderIDs(t, body); len(ids) != 1 {
		t.Fatalf("scene after a compile error: ids %v, want the roomtone only", ids)
	}
}

// TestScheduledCreateSetsUpOnArrival: a scheduled create's setup runs when
// the request arrives, not when it's due, and the shader goes in at the due
// time. Setup fetches from a test server, so the fetch says when it ran.
func TestScheduledCreateSetsUpOnArrival(t *testing.T) {
	ts, _ := evalTestServer(t)
	fetched := make(chan time.Time, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case fetched <- time.Now():
		default:
		}
	}))
	defer srv.Close()

	script := `fetch(` + strconv.Quote(srv.URL) + `); function update(p, c, i) { return { lights: [] }; }`
	due := time.Now().Add(2 * time.Second)
	code, body := doAt(t, ts, "POST", "/v1/scene/shader", `{"type":"js","script":`+strconv.Quote(script)+`}`, due)
	if code != http.StatusAccepted {
		t.Fatalf("scheduled create: %d %s, want 202", code, body)
	}
	select {
	case at := <-fetched:
		if !at.Before(due) {
			t.Fatalf("setup ran at the due time, not on arrival")
		}
	case <-time.After(time.Until(due)):
		t.Fatal("setup hadn't run by the due time")
	}
	_, body = do(t, ts, "GET", "/v1/scene", "")
	if ids := sceneShaderIDs(t, body); len(ids) != 1 {
		t.Fatalf("scene before due: ids %v, want the roomtone only", ids)
	}

	deadline := due.Add(3 * time.Second)
	for {
		_, body = do(t, ts, "GET", "/v1/scene", "")
		if len(sceneShaderIDs(t, body)) == 2 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("shader not in the scene after its due time: %s", body)
		}
		time.Sleep(20 * time.Millisecond)
	}
	// It goes in at the start of the chain that makes its frame: up to a
	// frame before it's due, never more.
	if time.Now().Before(due.Add(-10 * time.Millisecond)) {
		t.Fatal("shader went in more than a frame before its due time")
	}
}
