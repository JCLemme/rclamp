package api

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"arclamp/internal/auth"
	"arclamp/internal/scene"
	"arclamp/internal/sink"
	"arclamp/internal/state"
)

// TestMain builds cmd/sandbox once per package run (~2s, like the scene
// package's TestMain): POST /eval can only prove the wire end to end against
// a process that actually answers. apiSandboxBin is set before any test runs.
var apiSandboxBin string

func TestMain(m *testing.M) {
	dir, err := os.MkdirTemp("", "arclamp-api-sandbox-*")
	if err != nil {
		panic("mkdtemp: " + err.Error())
	}
	defer os.RemoveAll(dir)
	apiSandboxBin = filepath.Join(dir, "sandbox")
	cmd := exec.Command("go", "build", "-o", apiSandboxBin, "arclamp/cmd/sandbox")
	cmd.Stderr = os.Stderr
	if err := cmd.Run(); err != nil {
		panic("build sandbox: " + err.Error())
	}
	os.Exit(m.Run())
}

// evalTestServer is testServer with the real sandbox binary spawning workers
// and a captured audit stream.
func evalTestServer(t *testing.T) (*httptest.Server, *bytes.Buffer) {
	t.Helper()
	cfgRaw := `{"id_width":1,"light_types":[
      {"name":"br30","channels":["a","b","brightness","fidelity"]},
      {"name":"par30","channels":["on"]}],
 "lights":[
      {"id":1,"type":"br30"},
      {"id":33,"type":"par30"}]}`
	var cfg state.Config
	if err := json.Unmarshal([]byte(cfgRaw), &cfg); err != nil {
		t.Fatal(err)
	}
	logOut := io.Discard
	if os.Getenv("ARCLAMP_TEST_LOGS") != "" {
		logOut = os.Stderr
	}
	logger := slog.New(slog.NewTextHandler(logOut, &slog.HandlerOptions{Level: slog.LevelDebug}))
	mgr := scene.New(&cfg, []byte(cfgRaw), apiSandboxBin, func() string { return "" }, logger)
	// A starved CI runner can take seconds to start a sandbox; a create that
	// waits on one shouldn't give up first.
	mgr.PrepareWait = 30 * time.Second
	ctx, cancel := context.WithCancel(context.Background())
	go mgr.Run(ctx)
	t.Cleanup(cancel)
	ws := sink.NewWebSocketSink(mgr.Layout(), logger)
	store := newTestStore(t)
	audit := &bytes.Buffer{}
	srv := New(mgr, &cfg, auth.Verifier(&auth.DevProvider{Name: "dev", Token: testDevToken}), store,
		ws, logger, apiSandboxBin, func() string { return "" }, audit, nil)
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)
	return ts, audit
}

// evalReply posts one eval and returns the decoded body.
func evalReply(t *testing.T, ts *httptest.Server, id int, code string) (int, map[string]any) {
	t.Helper()
	body := `{"code": ` + strconv.Quote(code) + `}`
	status, raw := do(t, ts, "POST", "/v1/shader/"+strconv.Itoa(id)+"/eval", body)
	var m map[string]any
	if err := json.Unmarshal([]byte(raw), &m); err != nil {
		t.Fatalf("eval response not JSON (%d): %q", status, raw)
	}
	return status, m
}

// TestEvalAPIEndToEnd drives the whole route: auth, handler, manager, worker,
// wire, real V8, back over HTTP; then a thrown error and the audit line.
func TestEvalAPIEndToEnd(t *testing.T) {
	ts, audit := evalTestServer(t)

	// update() must not touch n, or the assertion races the pump's beats.
	code, body := do(t, ts, "POST", "/v1/scene/shader",
		`{"type":"js","script":"let n = 41; function update(p,c,i){ return {lights:[]} }","position":"bottom"}`)
	if code != 201 {
		t.Fatalf("create: %d %s", code, body)
	}
	var d struct {
		ID int `json:"id"`
	}
	if err := json.Unmarshal([]byte(body), &d); err != nil {
		t.Fatal(err)
	}

	// Wait for the sandbox to spawn, then prove the answer came from the
	// shader's live context: n started at 41, so ++n is exactly 42.
	n := 0
	deadline := time.Now().Add(10 * time.Second)
	for {
		status, m := evalReply(t, ts, d.ID, "++n")
		if status == 200 {
			if got, ok := m["ok"].(bool); !ok || !got {
				t.Fatalf("ok field: %v", m)
			}
			r, _ := m["result"].(string)
			v, err := strconv.Atoi(r)
			if err != nil || v != 42 {
				t.Fatalf("result %q not from the live context", r)
			}
			n = v
			break
		}
		if status != 409 || time.Now().After(deadline) {
			t.Fatalf("eval before spawn converged: %d %v", status, m)
		}
		time.Sleep(100 * time.Millisecond)
	}
	// The count keeps advancing on evals alone: the shader state is the same
	// global object across statements.
	_, m := evalReply(t, ts, d.ID, "n")
	if r, _ := m["result"].(string); r != strconv.Itoa(n) {
		t.Fatalf("second eval saw %q, want %d", r, n)
	}

	// A thrown error is a 200 with ok:false and the exception text.
	_, m = evalReply(t, ts, d.ID, "(() => { throw new RangeError('zap') })()")
	if got, _ := m["ok"].(bool); got {
		t.Fatalf("throw came back ok: %v", m)
	}
	if msg, _ := m["error"].(string); !strings.Contains(msg, "RangeError") {
		t.Fatalf("error text: %v", m)
	}
	// The shader survived: another eval still answers.
	_, m = evalReply(t, ts, d.ID, "1+1")
	if r, _ := m["result"].(string); r != "2" {
		t.Fatalf("eval after throw: %v", m)
	}

	// Only mutating actions audit; eval is one, with the statement logged.
	line := audit.String()
	found := false
	for _, l := range strings.Split(strings.TrimSpace(line), "\n") {
		if strings.Contains(l, `"shader.eval"`) && strings.Contains(l, `"++n"`) {
			found = true
		}
	}
	if !found {
		t.Fatalf("no shader.eval audit line with code: %q", line)
	}
}

// TestEvalAPIErrors maps every pre-flight failure onto its status.
func TestEvalAPIErrors(t *testing.T) {
	ts, _ := testServer(t) // shim sandbox: workers spawn but never answer

	if code, body := do(t, ts, "POST", "/v1/shader/77/eval", `{"code":"1"}`); code != 404 {
		t.Fatalf("unknown id: %d %s", code, body)
	}
	if code, body := do(t, ts, "POST", "/v1/shader/0/eval", `{"code":"1"}`); code != 409 {
		t.Fatalf("roomtone: %d %s", code, body)
	}
	code, body := do(t, ts, "POST", "/v1/scene/shader",
		`{"type":"js","script":"function update(p,c,i){return {lights:[]}}"}`)
	if code != 201 {
		t.Fatalf("create: %d %s", code, body)
	}
	var d struct {
		ID int `json:"id"`
	}
	if err := json.Unmarshal([]byte(body), &d); err != nil {
		t.Fatal(err)
	}
	if code, body := do(t, ts, "POST", "/v1/shader/"+strconv.Itoa(d.ID)+"/eval", `{}`); code != 400 {
		t.Fatalf("missing code: %d %s", code, body)
	}
	if code, _ := do(t, ts, "POST", "/v1/shader/abc/eval", `{"code":"1"}`); code != 404 {
		t.Fatalf("bad id: %d", code)
	}
}

// TestEvalAPITimeout proves a sandbox that never answers turns into 504, not
// a hung connection — the shim consumes stdin without ever replying.
func TestEvalAPITimeout(t *testing.T) {
	defer func() { evalTimeout = 5 * time.Second }()
	evalTimeout = 150 * time.Millisecond
	ts, _ := testServer(t)
	code, body := do(t, ts, "POST", "/v1/scene/shader",
		`{"type":"js","script":"function update(p,c,i){return {lights:[]}}"}`)
	if code != 201 {
		t.Fatalf("create: %d %s", code, body)
	}
	var d struct {
		ID int `json:"id"`
	}
	if err := json.Unmarshal([]byte(body), &d); err != nil {
		t.Fatal(err)
	}
	// The shim spawns but never replies; retry while the process is still
	// coming up (409), then demand the 504.
	deadline := time.Now().Add(5 * time.Second)
	for {
		code, body = do(t, ts, "POST", "/v1/shader/"+strconv.Itoa(d.ID)+"/eval", `{"code":"1+1"}`)
		if code == 504 {
			return
		}
		if code != 409 || time.Now().After(deadline) {
			t.Fatalf("want 504, got %d %s", code, body)
		}
		time.Sleep(50 * time.Millisecond)
	}
}
