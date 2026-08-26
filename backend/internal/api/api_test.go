package api

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"arclamp/internal/auth"
	"arclamp/internal/scene"
	"arclamp/internal/sink"
	"arclamp/internal/state"
)

// testDevToken is the exact secret the DevProvider in testServer accepts.
const testDevToken = "dev-secret"

// shimSandbox builds an executable fake sandbox: exits 0 for --check, else
// idles consuming stdin so the worker stays alive without emitting frames.
func shimSandbox(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	p := filepath.Join(dir, "sandbox")
	script := `#!/bin/sh
if [ "$1" = "--check" ]; then exit 0; fi
while read x; do :; done
`
	if err := os.WriteFile(p, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return p
}

func testServer(t *testing.T) (*httptest.Server, *scene.Manager) {
	t.Helper()
	cfgRaw := `{"id_width":1,"lights":[
      {"id":1,"type":"br30","channels":{"red":8,"green":8,"blue":8,"cold":8,"warm":8}},
      {"id":33,"type":"par30","channels":{"brightness":8}}]}`
	var cfg state.Config
	if err := json.Unmarshal([]byte(cfgRaw), &cfg); err != nil {
		t.Fatal(err)
	}
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	mgr := scene.New(&cfg, []byte(cfgRaw), shimSandbox(t), func() string { return "" }, logger)
	ctx, cancel := context.WithCancel(context.Background())
	go mgr.Run(ctx)
	t.Cleanup(cancel)

	ws := sink.NewWebSocketSink(mgr.Layout(), logger)
	verifier := auth.Verifier(&auth.DevProvider{Name: "dev", Token: testDevToken})
	srv := New(mgr, &cfg, verifier, ws, logger, shimSandbox(t), func() string { return "" }, io.Discard, nil)
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)
	return ts, mgr
}

func do(t *testing.T, ts *httptest.Server, method, path, body string) (int, string) {
	t.Helper()
	var r io.Reader
	if body != "" {
		r = strings.NewReader(body)
	}
	req, _ := http.NewRequest(method, ts.URL+path, r)
	req.Header.Set("Authorization", "Bearer "+testDevToken)
	req.Header.Set("Content-Type", "application/json")
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	b, _ := io.ReadAll(res.Body)
	return res.StatusCode, string(b)
}

func TestAPIFlow(t *testing.T) {
	ts, _ := testServer(t)

	// good dev secret -> authenticated
	if code, _ := do(t, ts, "GET", "/v1/scene", ""); code != http.StatusOK {
		t.Fatal("dev token should authenticate")
	}
	// wrong dev token -> 401 (the dev secret must be exact, not any token)
	wrongReq, _ := http.NewRequest("GET", ts.URL+"/v1/scene", nil)
	wrongReq.Header.Set("Authorization", "Bearer not-the-secret")
	wrongRes, err := http.DefaultClient.Do(wrongReq)
	if err != nil {
		t.Fatal(err)
	}
	wrongRes.Body.Close()
	if wrongRes.StatusCode != http.StatusUnauthorized {
		t.Fatalf("wrong dev token = %d, want 401", wrongRes.StatusCode)
	}
	// missing auth -> 401
	req, _ := http.NewRequest("GET", ts.URL+"/v1/scene", nil)
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != http.StatusUnauthorized {
		t.Fatalf("missing auth = %d, want 401", res.StatusCode)
	}
	// scene starts with roomtone
	code, body := do(t, ts, "GET", "/v1/scene", "")
	if code != 200 || !strings.Contains(body, `"id":0`) {
		t.Fatalf("scene: %d %s", code, body)
	}

	// lights return ordered channels
	code, body = do(t, ts, "GET", "/v1/lights", "")
	if code != 200 {
		t.Fatalf("lights: %d", code)
	}
	if !strings.Contains(body, `"name":"red"`) || !strings.Contains(body, `"name":"green"`) {
		t.Fatalf("lights not ordered-channeled: %s", body)
	}

	// create a shader
	code, body = do(t, ts, "POST", "/v1/scene/shader", `{"script":"function update(p,c,i){return {lights:[]}}","position":"bottom"}`)
	if code != http.StatusCreated {
		t.Fatalf("create: %d %s", code, body)
	}
	var d map[string]any
	_ = json.Unmarshal([]byte(body), &d)
	id := int64(d["id"].(float64))
	if d["position"].(float64) != 1 {
		t.Fatalf("position: %v", d["position"])
	}

	// scene now has 2
	code, body = do(t, ts, "GET", "/v1/scene", "")
	if !strings.Contains(body, `"id":1`) {
		t.Fatalf("scene missing shader: %s", body)
	}

	// update it
	code, _ = do(t, ts, "PUT", "/v1/shader/"+itoa(id), `{"script":"function update(p,c,d){return {lights:[]}}"}`)
	if code != http.StatusOK {
		t.Fatalf("put: %d", code)
	}

	// mute then unmute
	code, _ = do(t, ts, "POST", "/v1/shader/"+itoa(id)+"/muted", `{"muted":true}`)
	if code != 204 {
		t.Fatalf("mute: %d", code)
	}
	code, body = do(t, ts, "GET", "/v1/scene", "")
	if !strings.Contains(body, `"muted":true`) {
		t.Fatalf("muted not reflected: %s", body)
	}

	// move to top
	code, _ = do(t, ts, "POST", "/v1/shader/"+itoa(id)+"/position", `{"position":"top"}`)
	if code != 204 {
		t.Fatalf("move: %d", code)
	}

	// roomtone template update
	code, body = do(t, ts, "PUT", "/v1/shader/0", `{"all":{"red":0,"green":0,"blue":0,"cold":255,"warm":255}}`)
	if code != 200 || !strings.Contains(body, `"cold":255`) {
		t.Fatalf("roomtone set: %d %s", code, body)
	}

	// roomtone guard rails
	if code, _ := do(t, ts, "DELETE", "/v1/shader/0", ""); code != 409 {
		t.Fatal("roomtone delete should 409")
	}
	if code, _ := do(t, ts, "POST", "/v1/shader/0/position", `{"position":1}`); code != 409 {
		t.Fatal("roomtone move should 409")
	}

	// delete shader -> back to roomtone
	if code, _ := do(t, ts, "DELETE", "/v1/shader/"+itoa(id), ""); code != 204 {
		t.Fatalf("delete: %d", code)
	}
	code, body = do(t, ts, "GET", "/v1/scene", "")
	if strings.Contains(body, `"id":1`) {
		t.Fatalf("scene still has shader: %s", body)
	}

	// health endpoint
	code, body = do(t, ts, "GET", "/v1/scene/health", "")
	if code != 200 || !strings.Contains(body, `"id":0`) {
		t.Fatalf("health: %d %s", code, body)
	}
}

func itoa(n int64) string {
	return strconv.FormatInt(n, 10)
}

// TestCreateBottomAppends regression: a shader created at "bottom" into a
// non-trivial scene must land at the end, not second-to-last (H2).
func TestCreateBottomAppends(t *testing.T) {
	ts, _ := testServer(t)
	script := `{"script":"function update(p,c,i){return {lights:[]}}","position":"bottom"}`

	if code, body := do(t, ts, "POST", "/v1/scene/shader", script); code != http.StatusCreated {
		t.Fatalf("create shader1: %d %s", code, body)
	}
	var d1 map[string]any
	if code, body := do(t, ts, "POST", "/v1/scene/shader", script); code != http.StatusCreated {
		t.Fatalf("create shader2: %d %s", code, body)
	} else if err := json.Unmarshal([]byte(body), &d1); err != nil {
		t.Fatal(err)
	}
	id2 := int64(d1["id"].(float64))

	// Scene order must be [roomtone, shader1, shader2].
	_, body := do(t, ts, "GET", "/v1/scene", "")
	var scene []map[string]any
	if err := json.Unmarshal([]byte(body), &scene); err != nil {
		t.Fatalf("scene decode: %v (%s)", err, body)
	}
	if len(scene) != 3 {
		t.Fatalf("scene len = %d, want 3", len(scene))
	}
	if int64(scene[0]["id"].(float64)) != 0 {
		t.Fatalf("scene[0] = %v, want roomtone", scene[0]["id"])
	}
	if int64(scene[2]["id"].(float64)) != id2 {
		t.Fatalf("scene[2] = %v, want last-added shader %d at bottom", scene[2]["id"], id2)
	}
}

// TestCORSAllowlist ensures the CORS origin policy follows the allowlist:
// empty allowlist = dev permissive "*", non-empty = echo an allowed origin,
// and a disallowed origin gets no Allow-Origin header (M5).
func TestCORSAllowlist(t *testing.T) {
	cfgRaw := `{"id_width":1,"lights":[{"id":1,"type":"br30","channels":{"red":8}}]}`
	var cfg state.Config
	if err := json.Unmarshal([]byte(cfgRaw), &cfg); err != nil {
		t.Fatal(err)
	}
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	mgr := scene.New(&cfg, []byte(cfgRaw), shimSandbox(t), func() string { return "" }, logger)
	ctx, cancel := context.WithCancel(context.Background())
	go mgr.Run(ctx)
	t.Cleanup(cancel)
	ws := sink.NewWebSocketSink(mgr.Layout(), logger)

	// Dev (empty allowlist): permissive.
	dev := New(mgr, &cfg, auth.Verifier(&auth.DevProvider{Name: "dev", Token: testDevToken}),
		ws, logger, shimSandbox(t), func() string { return "" }, io.Discard, nil)
	ts := httptest.NewServer(dev.Handler())
	req, _ := http.NewRequest("GET", ts.URL+"/v1/scene", nil)
	req.Header.Set("Authorization", "Bearer "+testDevToken)
	req.Header.Set("Origin", "http://example.com")
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if got := res.Header.Get("Access-Control-Allow-Origin"); got != "*" {
		t.Fatalf("dev allow-origin = %q, want *", got)
	}

	locked := New(mgr, &cfg, auth.Verifier(&auth.DevProvider{Name: "dev", Token: testDevToken}),
		ws, logger, shimSandbox(t), func() string { return "" }, io.Discard, []string{"https://ui.example"})
	ts2 := httptest.NewServer(locked.Handler())
	defer ts2.Close()

	// Allowed origin is echoed.
	req, _ = http.NewRequest("GET", ts2.URL+"/v1/scene", nil)
	req.Header.Set("Authorization", "Bearer "+testDevToken)
	req.Header.Set("Origin", "https://ui.example")
	res, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if got := res.Header.Get("Access-Control-Allow-Origin"); got != "https://ui.example" {
		t.Fatalf("allowed origin echo = %q, want https://ui.example", got)
	}

	// Disallowed origin: no Allow-Origin header.
	req, _ = http.NewRequest("GET", ts2.URL+"/v1/scene", nil)
	req.Header.Set("Authorization", "Bearer "+testDevToken)
	req.Header.Set("Origin", "https://evil.example")
	res, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if got := res.Header.Get("Access-Control-Allow-Origin"); got != "" {
		t.Fatalf("disallowed origin allow-origin = %q, want none", got)
	}
	ts.Close()
}

// TestCheckBestEffort ensures a write succeeds when the --check sandbox binary
// is unavailable (exit 2 / cannot start): the compile pre-check is best-effort,
// the runtime heal path is the trust boundary (M6).
func TestCheckBestEffort(t *testing.T) {
	cfgRaw := `{"id_width":1,"lights":[{"id":1,"type":"br30","channels":{"red":8}}]}`
	var cfg state.Config
	if err := json.Unmarshal([]byte(cfgRaw), &cfg); err != nil {
		t.Fatal(err)
	}
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	mgr := scene.New(&cfg, []byte(cfgRaw), shimSandbox(t), func() string { return "" }, logger)
	ctx, cancel := context.WithCancel(context.Background())
	go mgr.Run(ctx)
	t.Cleanup(cancel)
	ws := sink.NewWebSocketSink(mgr.Layout(), logger)

	// sandboxBin points to a non-existent binary: validateScript must pass.
	srv := New(mgr, &cfg, auth.Verifier(&auth.DevProvider{Name: "dev", Token: testDevToken}),
		ws, logger, filepath.Join(t.TempDir(), "no-such-sandbox"), func() string { return "" }, io.Discard, nil)
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	code, body := do(t, ts, "POST", "/v1/scene/shader", `{"script":"function update(p,c,i){return {lights:[]}}"}`)
	if code != http.StatusCreated {
		t.Fatalf("write with missing check binary = %d %s, want 201 (best-effort)", code, body)
	}
}

// TestCreatedAtPopulated ensures every shader descriptor carries a created_at
// timestamp (and created_by the acting identity), not just the id (low: created_at
// was declared in the descriptor but never populated).
func TestCreatedAtPopulated(t *testing.T) {
	ts, _ := testServer(t)
	code, body := do(t, ts, "POST", "/v1/scene/shader", `{"script":"function update(p,c,i){return {lights:[]}}"}`)
	if code != http.StatusCreated {
		t.Fatalf("create: %d %s", code, body)
	}
	var d map[string]any
	if err := json.Unmarshal([]byte(body), &d); err != nil {
		t.Fatal(err)
	}
	if ca, _ := d["created_at"].(string); ca == "" {
		t.Fatalf("created_at empty in %s", body)
	}
	if cb, _ := d["created_by"].(string); cb != "dev" {
		t.Fatalf("created_by = %q, want dev", cb)
	}
}

// TestRoomTemplateRejectsUnknownLightID ensures PUT /v1/shader/0 rejects a
// per-light override keyed by a light id that does not exist in the config
// (an unknown id is otherwise silently ignored by NewBlankState).
func TestRoomTemplateRejectsUnknownLightID(t *testing.T) {
	ts, _ := testServer(t)
	code, body := do(t, ts, "PUT", "/v1/shader/0",
		`{"lights":{"999":{"red":5}}}`)
	if code != http.StatusBadRequest {
		t.Fatalf("PUT roomtone unknown light: code=%d body=%s, want 400", code, body)
	}
}

// TestOversizeBodyRejected ensures a request body past the 256 KiB §10.1 cap
// is rejected with 413, not silently truncated into a partial decode (item 34).
func TestOversizeBodyRejected(t *testing.T) {
	ts, _ := testServer(t)
	script := `function update(p,c,i){return {lights:[]}}` + strings.Repeat(" ", 300<<10)
	code, body := do(t, ts, "POST", "/v1/scene/shader", `{"script":"`+script+`"}`)
	if code != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversize create: code=%d body=%s, want 413", code, body)
	}
}

// TestModifiedByAtPopulated ensures PUT updates the descriptor's
// modified_by/modified_at authoring fields (item 11).
func TestModifiedByAtPopulated(t *testing.T) {
	ts, _ := testServer(t)
	code, body := do(t, ts, "POST", "/v1/scene/shader",
		`{"script":"function update(p,c,i){return {lights:[]}}"}`)
	if code != http.StatusCreated {
		t.Fatalf("create: %d %s", code, body)
	}
	var d map[string]any
	if err := json.Unmarshal([]byte(body), &d); err != nil {
		t.Fatal(err)
	}
	fid, _ := d["id"].(float64)
	id := strconv.FormatFloat(fid, 'f', -1, 64)
	code, body = do(t, ts, "PUT", "/v1/shader/"+id,
		`{"script":"function update(p,c,i){return {lights:[],blink:1}}"}`)
	if code != http.StatusOK {
		t.Fatalf("put: %d %s", code, body)
	}
	var d2 map[string]any
	if err := json.Unmarshal([]byte(body), &d2); err != nil {
		t.Fatal(err)
	}
	if mb, _ := d2["modified_by"].(string); mb != "dev" {
		t.Fatalf("modified_by = %q, want dev", mb)
	}
	if ma, _ := d2["modified_at"].(string); ma == "" {
		t.Fatalf("modified_at empty in %s", body)
	}
}

// TestAuditLineHasTs ensures every audit line carries a §11 ts timestamp
// (item 32).
func TestAuditLineHasTs(t *testing.T) {
	cfgRaw := `{"id_width":1,"lights":[{"id":1,"type":"br30","channels":{"red":8}}]}`
	var cfg state.Config
	if err := json.Unmarshal([]byte(cfgRaw), &cfg); err != nil {
		t.Fatal(err)
	}
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	mgr := scene.New(&cfg, []byte(cfgRaw), shimSandbox(t), func() string { return "" }, logger)
	ctx, cancel := context.WithCancel(context.Background())
	go mgr.Run(ctx)
	t.Cleanup(cancel)
	ws := sink.NewWebSocketSink(mgr.Layout(), logger)
	var buf bytes.Buffer
	srv := New(mgr, &cfg, auth.Verifier(&auth.DevProvider{Name: "dev", Token: testDevToken}),
		ws, logger, shimSandbox(t), func() string { return "" }, &buf, nil)
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	do(t, ts, "POST", "/v1/scene/shader", `{"script":"function update(p,c,i){return {lights:[]}}"}`)
	line := buf.String()
	var rec map[string]any
	if err := json.Unmarshal([]byte(strings.SplitN(line, "\n", 2)[0]), &rec); err != nil {
		t.Fatalf("audit line not JSON: %q: %v", line, err)
	}
	if ts, _ := rec["ts"].(string); ts == "" {
		t.Fatalf("audit line missing ts: %s", line)
	}
}

func TestHealthPayload(t *testing.T) {
	cfgRaw := `{"id_width":1,"lights":[{"id":1,"type":"br30","channels":{"red":8,"green":8,"blue":8,"cold":8,"warm":8}}]}`
	var cfg state.Config
	if err := json.Unmarshal([]byte(cfgRaw), &cfg); err != nil {
		t.Fatal(err)
	}
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	mgr := scene.New(&cfg, []byte(cfgRaw), shimSandbox(t), func() string { return "" }, logger)
	ctx, cancel := context.WithCancel(context.Background())
	go mgr.Run(ctx)
	t.Cleanup(cancel)
	ws := sink.NewWebSocketSink(mgr.Layout(), logger)
	verifier := auth.Verifier(&auth.DevProvider{Name: "dev", Token: testDevToken})

	// Live rig shape: radios present, dry_run false.
	srv := New(mgr, &cfg, verifier, ws, logger, shimSandbox(t), func() string { return "" }, io.Discard, nil,
		WithRadioHealth(func() []RadioHealth {
			return []RadioHealth{{Name: "base-a", Connected: true, Channel: 3}}
		}))
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	code, body := do(t, ts, "GET", "/v1/scene/health", "")
	if code != 200 {
		t.Fatalf("health: %d", code)
	}
	for _, want := range []string{`"nodes":[`, `"radios":[`, `"name":"base-a"`, `"dry_run":false`, `"connected":true`} {
		if !strings.Contains(body, want) {
			t.Fatalf("health body missing %q: %s", want, body)
		}
	}
}

func TestHealthDryRun(t *testing.T) {
	cfgRaw := `{"id_width":1,"lights":[]}`
	var cfg state.Config
	if err := json.Unmarshal([]byte(cfgRaw), &cfg); err != nil {
		t.Fatal(err)
	}
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	mgr := scene.New(&cfg, []byte(cfgRaw), shimSandbox(t), func() string { return "" }, logger)
	ctx, cancel := context.WithCancel(context.Background())
	go mgr.Run(ctx)
	t.Cleanup(cancel)
	ws := sink.NewWebSocketSink(mgr.Layout(), logger)
	verifier := auth.Verifier(&auth.DevProvider{Name: "dev", Token: testDevToken})
	// No WithRadioHealth: broadcast never built in dry-run -> empty radios.
	srv := New(mgr, &cfg, verifier, ws, logger, shimSandbox(t), func() string { return "" }, io.Discard, nil, WithDryRun())
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	code, body := do(t, ts, "GET", "/v1/scene/health", "")
	if code != 200 || !strings.Contains(body, `"dry_run":true`) || !strings.Contains(body, `"radios":[]`) {
		t.Fatalf("dry-run health: %d %s", code, body)
	}
}
