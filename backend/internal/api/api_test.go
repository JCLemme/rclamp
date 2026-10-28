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
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	"arclamp/internal/auth"
	"arclamp/internal/room"
	"arclamp/internal/scene"
	"arclamp/internal/sink"
	"arclamp/internal/state"
)

// testDevToken is the exact secret the DevProvider in testServer accepts.
const testDevToken = "dev-secret"

// shimSandbox builds an executable fake sandbox: exits 0 for --check, else
// says its script loaded (one LOADED frame, codec's TestLoadedOKOnWire bytes,
// so a create isn't held for PrepareWait) and idles consuming stdin, alive
// without emitting anything more.
func shimSandbox(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	p := filepath.Join(dir, "sandbox")
	script := `#!/bin/sh
if [ "$1" = "--check" ]; then exit 0; fi
printf '\002\000\000\000\014\000'
while read x; do :; done
`
	if err := os.WriteFile(p, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return p
}

// shimScene is a scene manager on shimSandbox, which never renders: so no
// warm-up renders for a create to wait out.
func shimScene(t *testing.T, cfg *state.Config, cfgRaw string, logger *slog.Logger) *scene.Manager {
	t.Helper()
	mgr := scene.New(cfg, []byte(cfgRaw), shimSandbox(t), func() string { return "" }, logger)
	mgr.WarmRenders = 0
	return mgr
}

// newTestStore builds a temp-registry token store (full-access-capable).
func newTestStore(t *testing.T) *auth.TokenStore {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "token.key"), []byte("test-key-0123456789abcdef"), 0o600); err != nil {
		t.Fatal(err)
	}
	store, err := auth.NewTokenStore(filepath.Join(dir, "tokens.json"), filepath.Join(dir, "token.key"))
	if err != nil {
		t.Fatal(err)
	}
	return store
}

func testServer(t *testing.T) (*httptest.Server, *scene.Manager) {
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
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	mgr := shimScene(t, &cfg, cfgRaw, logger)
	ctx, cancel := context.WithCancel(context.Background())
	go mgr.Run(ctx)
	t.Cleanup(cancel)

	ws := sink.NewWebSocketSink(mgr.Layout(), logger)
	mgr.RegisterSink(ws) // as main does, so /v1/scene/ws streams frames
	verifier := auth.Verifier(&auth.DevProvider{Name: "dev", Token: testDevToken})
	store := newTestStore(t)
	srv := New(mgr, &cfg, verifier, store, ws, logger, shimSandbox(t), func() string { return "" }, io.Discard, nil)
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
	if !strings.Contains(body, `"channels":["a","b","brightness","fidelity"]`) || !strings.Contains(body, `"channels":["on"]`) {
		t.Fatalf("lights not ordered-channeled: %s", body)
	}
	if !strings.Contains(body, `"tags":[]`) || !strings.Contains(body, `"coords":null`) || !strings.Contains(body, `"rail":null`) {
		t.Fatalf("lights missing tags/coords/rail: %s", body)
	}
	if !strings.Contains(body, `"rails":[]`) {
		t.Fatalf("lights missing the rails list: %s", body)
	}

	// create a shader
	code, body = do(t, ts, "POST", "/v1/scene/shader", `{"type":"js","script":"function update(p,c,i){return {lights:[]}}","position":"bottom"}`)
	if code != http.StatusCreated {
		t.Fatalf("create: %d %s", code, body)
	}
	var d map[string]any
	_ = json.Unmarshal([]byte(body), &d)
	id := int64(d["id"].(float64))
	if d["type"].(string) != "js" {
		t.Fatalf("type: %v", d["type"])
	}
	if d["position"].(float64) != 1 {
		t.Fatalf("position: %v", d["position"])
	}

	// scene now has 2
	code, body = do(t, ts, "GET", "/v1/scene", "")
	if !strings.Contains(body, `"type":"roomtone"`) {
		t.Fatalf("scene roomtone missing type: %s", body)
	}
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

	// mask it from light 33; a light that doesn't exist, and the roomtone, are refused
	code, _ = do(t, ts, "POST", "/v1/shader/"+itoa(id)+"/mask", `{"mask":[33]}`)
	if code != 204 {
		t.Fatalf("mask: %d", code)
	}
	code, body = do(t, ts, "GET", "/v1/scene", "")
	if !strings.Contains(body, `"mask":[33]`) {
		t.Fatalf("mask not reflected: %s", body)
	}
	if code, _ = do(t, ts, "POST", "/v1/shader/"+itoa(id)+"/mask", `{"mask":[2]}`); code != http.StatusBadRequest {
		t.Fatalf("mask an unknown light: %d, want 400", code)
	}
	if code, _ = do(t, ts, "POST", "/v1/shader/0/mask", `{"mask":[1]}`); code != http.StatusConflict {
		t.Fatalf("mask the roomtone: %d, want 409", code)
	}

	// move to top
	code, _ = do(t, ts, "POST", "/v1/shader/"+itoa(id)+"/position", `{"position":"top"}`)
	if code != 204 {
		t.Fatalf("move: %d", code)
	}

	// roomtone template update (merge delta: one light, every channel)
	code, body = do(t, ts, "PUT", "/v1/shader/0", `{"lights":{"1":{"a":-0.02,"b":-0.08,"brightness":1.5,"fidelity":0.25}}}`)
	if code != 200 || !strings.Contains(body, `"brightness":1.5`) || !strings.Contains(body, `"a":-0.02`) {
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
	script := `{"type":"js","script":"function update(p,c,i){return {lights:[]}}","position":"bottom"}`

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

// TestCreateRequiresType ensures POST /v1/scene/shader demands a "js" type:
// an absent, unknown, or reserved (roomtone) type is rejected with 400
// bad_type before any compile work: the roomtone exists only from boot and
// cannot be minted through the API.
func TestCreateRequiresType(t *testing.T) {
	ts, _ := testServer(t)
	for _, body := range []string{
		`{"script":"function update(p,c,i){return {lights:[]}}"}`,                      // missing
		`{"type":"roomtone","script":"function update(p,c,i){return {lights:[]}}"}`,    // reserved
		`{"type":"python","script":"function update(p,c,i){return {lights:[]}}"}`,     // unknown
	} {
		code, resp := do(t, ts, "POST", "/v1/scene/shader", body)
		if code != http.StatusBadRequest || !strings.Contains(resp, "bad_type") {
			t.Fatalf("create with %s: code=%d body=%s, want 400 bad_type", body, code, resp)
		}
	}
}

// createBody is a create request for an idle shader, with `extra` (fields,
// each led by a comma) added to it.
func createBody(extra string) string {
	return `{"type":"js","script":"function update(p,c,i){return {lights:[]}}"` + extra + `}`
}

// TestCreateMaskedAndMuted: a shader can be created masked and muted, and
// its descriptor says so; one created without them (or with them empty) is
// neither, as before.
func TestCreateMaskedAndMuted(t *testing.T) {
	ts, _ := testServer(t)
	code, body := do(t, ts, "POST", "/v1/scene/shader", createBody(`,"mask":[33,1,33],"muted":true`))
	if code != http.StatusCreated {
		t.Fatalf("create: %d %s", code, body)
	}
	var d scene.ShaderDescriptor
	if err := json.Unmarshal([]byte(body), &d); err != nil {
		t.Fatal(err)
	}
	if !d.Muted || !reflect.DeepEqual(d.Mask, []int{1, 33}) {
		t.Fatalf("created muted = %v, mask = %v, want muted, [1 33]", d.Muted, d.Mask)
	}
	if _, got := do(t, ts, "GET", "/v1/shader/"+itoa(d.ID), ""); !strings.Contains(got, `"muted":true`) || !strings.Contains(got, `"mask":[1,33]`) {
		t.Fatalf("GET after create: %s, want muted, mask [1,33]", got)
	}

	for _, extra := range []string{``, `,"mask":[],"muted":false`, `,"mask":null,"muted":null`} {
		code, body := do(t, ts, "POST", "/v1/scene/shader", createBody(extra))
		if code != http.StatusCreated {
			t.Fatalf("create with %q: %d %s", extra, code, body)
		}
		if strings.Contains(body, `"mask"`) || !strings.Contains(body, `"muted":false`) {
			t.Fatalf("created with %q: %s, want unmasked and unmuted", extra, body)
		}
	}
}

// TestCreateRejectsBadMask: create refuses a mask that POST
// /v1/shader/{id}/mask refuses, with the same error, and creates nothing.
func TestCreateRejectsBadMask(t *testing.T) {
	ts, _ := testServer(t)
	code, body := do(t, ts, "POST", "/v1/scene/shader", createBody(""))
	if code != http.StatusCreated {
		t.Fatalf("create: %d %s", code, body)
	}
	var d scene.ShaderDescriptor
	if err := json.Unmarshal([]byte(body), &d); err != nil {
		t.Fatal(err)
	}
	for _, mask := range []string{`[2]`, `[1,2]`, `"1"`} {
		setCode, setBody := do(t, ts, "POST", "/v1/shader/"+itoa(d.ID)+"/mask", `{"mask":`+mask+`}`)
		code, body := do(t, ts, "POST", "/v1/scene/shader", createBody(`,"mask":`+mask))
		if code != http.StatusBadRequest || code != setCode || body != setBody {
			t.Fatalf("mask %s: create = %d %s, set = %d %s, want the same 400", mask, code, body, setCode, setBody)
		}
	}
	_, body = do(t, ts, "GET", "/v1/scene", "")
	var nodes []scene.ShaderDescriptor
	if err := json.Unmarshal([]byte(body), &nodes); err != nil {
		t.Fatal(err)
	}
	if len(nodes) != 2 {
		t.Fatalf("scene has %d nodes, want 2: a refused create created something", len(nodes))
	}
}

// TestCreateAuditsMaskAndMute: a create with a mask and muted is audited as
// the create, then the mask and the mute, as if they'd been set just after.
func TestCreateAuditsMaskAndMute(t *testing.T) {
	cfgRaw := `{"id_width":1,"light_types":[{"name":"br30","channels":["red"]}],"lights":[{"id":1,"type":"br30"}]}`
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
	srv := New(mgr, &cfg, auth.Verifier(&auth.DevProvider{Name: "dev", Token: testDevToken}), newTestStore(t),
		ws, logger, shimSandbox(t), func() string { return "" }, &buf, nil)
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	if code, body := do(t, ts, "POST", "/v1/scene/shader", createBody(`,"mask":[1],"muted":true`)); code != http.StatusCreated {
		t.Fatalf("create: %d %s", code, body)
	}
	var actions []string
	for _, line := range strings.Split(strings.TrimSpace(buf.String()), "\n") {
		var rec struct {
			Action   string `json:"action"`
			ShaderID int64  `json:"shader_id"`
		}
		if err := json.Unmarshal([]byte(line), &rec); err != nil {
			t.Fatalf("audit line not JSON: %q: %v", line, err)
		}
		if rec.ShaderID != 1 {
			t.Fatalf("audit line %q: shader_id %d, want 1", line, rec.ShaderID)
		}
		actions = append(actions, rec.Action)
	}
	if want := []string{"scene.create", "shader.mask", "shader.mute"}; !reflect.DeepEqual(actions, want) {
		t.Fatalf("audited %v, want %v", actions, want)
	}
}

// TestCORSAllowlist ensures the CORS origin policy follows the allowlist:
// empty allowlist = dev permissive "*", non-empty = echo an allowed origin,
// and a disallowed origin gets no Allow-Origin header (M5).
func TestCORSAllowlist(t *testing.T) {
	cfgRaw := `{"id_width":1,"light_types":[{"name":"br30","channels":["red"]}],"lights":[{"id":1,"type":"br30"}]}`
	var cfg state.Config
	if err := json.Unmarshal([]byte(cfgRaw), &cfg); err != nil {
		t.Fatal(err)
	}
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	mgr := shimScene(t, &cfg, cfgRaw, logger)
	ctx, cancel := context.WithCancel(context.Background())
	go mgr.Run(ctx)
	t.Cleanup(cancel)
	ws := sink.NewWebSocketSink(mgr.Layout(), logger)

	// Dev (empty allowlist): permissive.
	store := newTestStore(t)
	dev := New(mgr, &cfg, auth.Verifier(&auth.DevProvider{Name: "dev", Token: testDevToken}), store,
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

	authPath := filepath.Join(t.TempDir(), "auth.json")
	if err := os.WriteFile(authPath, []byte(`{"cors_allowed_origins":["https://ui.example"]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	authCfg, err := auth.LoadFile(authPath)
	if err != nil {
		t.Fatal(err)
	}
	locked := New(mgr, &cfg, auth.Verifier(&auth.DevProvider{Name: "dev", Token: testDevToken}), store,
		ws, logger, shimSandbox(t), func() string { return "" }, io.Discard, authCfg.CorsAllowedOrigins)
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
// the runtime heal path is the trust boundary (M6). A create doesn't run
// --check (its own sandbox compiles it), so the write here is a PUT.
func TestCheckBestEffort(t *testing.T) {
	cfgRaw := `{"id_width":1,"light_types":[{"name":"br30","channels":["red"]}],"lights":[{"id":1,"type":"br30"}]}`
	var cfg state.Config
	if err := json.Unmarshal([]byte(cfgRaw), &cfg); err != nil {
		t.Fatal(err)
	}
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	mgr := shimScene(t, &cfg, cfgRaw, logger)
	ctx, cancel := context.WithCancel(context.Background())
	go mgr.Run(ctx)
	t.Cleanup(cancel)
	ws := sink.NewWebSocketSink(mgr.Layout(), logger)

	// sandboxBin points to a non-existent binary: validateScript must pass.
	store := newTestStore(t)
	srv := New(mgr, &cfg, auth.Verifier(&auth.DevProvider{Name: "dev", Token: testDevToken}), store,
		ws, logger, filepath.Join(t.TempDir(), "no-such-sandbox"), func() string { return "" }, io.Discard, nil)
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	code, body := do(t, ts, "POST", "/v1/scene/shader", `{"type":"js","script":"function update(p,c,i){return {lights:[]}}"}`)
	if code != http.StatusCreated {
		t.Fatalf("create = %d %s, want 201", code, body)
	}
	code, body = do(t, ts, "PUT", "/v1/shader/1", `{"script":"function update(p,c,i){return {lights:[]}}"}`)
	if code != http.StatusOK {
		t.Fatalf("write with missing check binary = %d %s, want 200 (best-effort)", code, body)
	}
}

// TestCreateWithoutSandbox: when the shader's own sandbox can't start, a
// create still succeeds (best-effort, as the --check it replaces was), and
// at once rather than after PrepareWait.
func TestCreateWithoutSandbox(t *testing.T) {
	cfgRaw := `{"id_width":1,"light_types":[{"name":"br30","channels":["red"]}],"lights":[{"id":1,"type":"br30"}]}`
	var cfg state.Config
	if err := json.Unmarshal([]byte(cfgRaw), &cfg); err != nil {
		t.Fatal(err)
	}
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	missing := filepath.Join(t.TempDir(), "no-such-sandbox")
	mgr := scene.New(&cfg, []byte(cfgRaw), missing, func() string { return "" }, logger)
	ctx, cancel := context.WithCancel(context.Background())
	go mgr.Run(ctx)
	t.Cleanup(cancel)
	ws := sink.NewWebSocketSink(mgr.Layout(), logger)
	srv := New(mgr, &cfg, auth.Verifier(&auth.DevProvider{Name: "dev", Token: testDevToken}), newTestStore(t),
		ws, logger, missing, func() string { return "" }, io.Discard, nil)
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	start := time.Now()
	code, body := do(t, ts, "POST", "/v1/scene/shader", `{"type":"js","script":"function update(p,c,i){return {lights:[]}}"}`)
	if code != http.StatusCreated {
		t.Fatalf("create with no sandbox = %d %s, want 201 (best-effort)", code, body)
	}
	if took := time.Since(start); took > time.Second {
		t.Fatalf("create with no sandbox took %v", took)
	}
}

// TestCreatedAtPopulated ensures every shader descriptor carries a created_at
// timestamp (and created_by the acting identity), not just the id (low: created_at
// was declared in the descriptor but never populated).
func TestCreatedAtPopulated(t *testing.T) {
	ts, _ := testServer(t)
	code, body := do(t, ts, "POST", "/v1/scene/shader", `{"type":"js","script":"function update(p,c,i){return {lights:[]}}"}`)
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

// TestModifiedByAtPopulated ensures PUT updates the descriptor's
// modified_by/modified_at authoring fields (item 11).
func TestModifiedByAtPopulated(t *testing.T) {
	ts, _ := testServer(t)
	code, body := do(t, ts, "POST", "/v1/scene/shader",
		`{"type":"js","script":"function update(p,c,i){return {lights:[]}}"}`)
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
	cfgRaw := `{"id_width":1,"light_types":[{"name":"br30","channels":["red"]}],"lights":[{"id":1,"type":"br30"}]}`
	var cfg state.Config
	if err := json.Unmarshal([]byte(cfgRaw), &cfg); err != nil {
		t.Fatal(err)
	}
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	mgr := shimScene(t, &cfg, cfgRaw, logger)
	ctx, cancel := context.WithCancel(context.Background())
	go mgr.Run(ctx)
	t.Cleanup(cancel)
	ws := sink.NewWebSocketSink(mgr.Layout(), logger)
	var buf bytes.Buffer
	store := newTestStore(t)
	srv := New(mgr, &cfg, auth.Verifier(&auth.DevProvider{Name: "dev", Token: testDevToken}), store,
		ws, logger, shimSandbox(t), func() string { return "" }, &buf, nil)
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	do(t, ts, "POST", "/v1/scene/shader", `{"type":"js","script":"function update(p,c,i){return {lights:[]}}"}`)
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
	cfgRaw := `{"id_width":1,"light_types":[{"name":"br30","channels":["red","green","blue","cold","warm"]}],"lights":[{"id":1,"type":"br30"}]}`
	var cfg state.Config
	if err := json.Unmarshal([]byte(cfgRaw), &cfg); err != nil {
		t.Fatal(err)
	}
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	mgr := shimScene(t, &cfg, cfgRaw, logger)
	ctx, cancel := context.WithCancel(context.Background())
	go mgr.Run(ctx)
	t.Cleanup(cancel)
	ws := sink.NewWebSocketSink(mgr.Layout(), logger)
	verifier := auth.Verifier(&auth.DevProvider{Name: "dev", Token: testDevToken})

	// Live rig shape: radios present, dry_run false.
	store := newTestStore(t)
	srv := New(mgr, &cfg, verifier, store, ws, logger, shimSandbox(t), func() string { return "" }, io.Discard, nil,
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
	mgr := shimScene(t, &cfg, cfgRaw, logger)
	ctx, cancel := context.WithCancel(context.Background())
	go mgr.Run(ctx)
	t.Cleanup(cancel)
	ws := sink.NewWebSocketSink(mgr.Layout(), logger)
	verifier := auth.Verifier(&auth.DevProvider{Name: "dev", Token: testDevToken})
	// No WithRadioHealth: broadcast never built in dry-run -> empty radios.
	store := newTestStore(t)
	srv := New(mgr, &cfg, verifier, store, ws, logger, shimSandbox(t), func() string { return "" }, io.Discard, nil, WithDryRun())
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	code, body := do(t, ts, "GET", "/v1/scene/health", "")
	if code != 200 || !strings.Contains(body, `"dry_run":true`) || !strings.Contains(body, `"radios":[]`) {
		t.Fatalf("dry-run health: %d %s", code, body)
	}
}

// TestTime: the clock frames are stamped with, to the microsecond, read
// while the request's out; only with a token.
func TestTime(t *testing.T) {
	ts, _ := testServer(t)
	before := float64(time.Now().UnixMicro()) / 1000
	code, body := do(t, ts, "GET", "/v1/time", "")
	after := float64(time.Now().UnixMicro()) / 1000
	var got struct {
		NowMs *float64 `json:"now_ms"`
	}
	if code != 200 || json.Unmarshal([]byte(body), &got) != nil || got.NowMs == nil {
		t.Fatalf("time: %d %s", code, body)
	}
	if *got.NowMs < before || *got.NowMs > after {
		t.Fatalf("now_ms %f not between %f and %f", *got.NowMs, before, after)
	}
	res, err := http.Get(ts.URL + "/v1/time")
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != http.StatusUnauthorized {
		t.Fatalf("time without a token: %d, want 401", res.StatusCode)
	}
}

// TestTokenAPI exercises the token-management endpoints end to end: mint with
// a full-access token, enforce mint permission (403 for a non-mint token), and
// revoke-with-cascade over the API.
func TestTokenAPI(t *testing.T) {
	cfgRaw := `{"id_width":1,"light_types":[{"name":"br30","channels":["red"]}],"lights":[{"id":1,"type":"br30"}]}`
	var cfg state.Config
	if err := json.Unmarshal([]byte(cfgRaw), &cfg); err != nil {
		t.Fatal(err)
	}
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	mgr := shimScene(t, &cfg, cfgRaw, logger)
	ctx, cancel := context.WithCancel(context.Background())
	go mgr.Run(ctx)
	t.Cleanup(cancel)
	ws := sink.NewWebSocketSink(mgr.Layout(), logger)
	store := newTestStore(t)
	// The verifier chain is exactly main.go's: the token store first (real
	// service tokens), then the dev hatch.
	verifier := auth.Verifier(auth.Any{store, &auth.DevProvider{Name: "dev", Token: testDevToken}})
	srv := New(mgr, &cfg, verifier, store, ws, logger, shimSandbox(t), func() string { return "" }, io.Discard, nil)
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)

	req := func(token, method, path, body string) (int, string) {
		t.Helper()
		var r io.Reader
		if body != "" {
			r = strings.NewReader(body)
		}
		req, _ := http.NewRequest(method, ts.URL+path, r)
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Content-Type", "application/json")
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		b, _ := io.ReadAll(res.Body)
		return res.StatusCode, string(b)
	}

	// Mint via API with the full-access dev token → 201 + plaintext once.
	code, body := req(testDevToken, "POST", "/v1/tokens", `{"name":"demo","permissions":["control"],"tags":["site"]}`)
	if code != http.StatusCreated {
		t.Fatalf("mint = %d %s", code, body)
	}
	var minted struct {
		ID    string `json:"id"`
		Token string `json:"token"`
	}
	if err := json.Unmarshal([]byte(body), &minted); err != nil || minted.Token == "" || minted.ID == "" {
		t.Fatalf("mint response unparsable: %s", body)
	}

	// The minted token authenticates (control perms) but cannot mint → 403.
	if code, _ := req(minted.Token, "GET", "/v1/lights", ""); code != http.StatusOK {
		t.Errorf("minted token on /v1/lights = %d, want 200", code)
	}
	if code, _ := req(minted.Token, "POST", "/v1/tokens", `{"name":"x"}`); code != http.StatusForbidden {
		t.Errorf("non-mint token minting = %d, want 403", code)
	}

	// List shows the entry without secrets.
	code, body = req(testDevToken, "GET", "/v1/tokens", "")
	if code != http.StatusOK || !strings.Contains(body, `"name":"demo"`) || strings.Contains(body, "sha256") {
		t.Errorf("list = %d %s", code, body)
	}

	// Revoke the minted token (and any descendants) via the API.
	code, body = req(testDevToken, "DELETE", "/v1/tokens/"+minted.ID, "")
	if code != http.StatusOK {
		t.Fatalf("revoke = %d %s", code, body)
	}
	if code, _ := req(minted.Token, "GET", "/v1/lights", ""); code != http.StatusUnauthorized {
		t.Errorf("revoked token on /v1/lights = %d, want 401", code)
	}

	// Unknown revoke id → 404.
	if code, _ := req(testDevToken, "DELETE", "/v1/tokens/ffffffffffff", ""); code != http.StatusNotFound {
		t.Errorf("revoke unknown = %d, want 404", code)
	}
}

// TestRoomtoneMergePartial ensures PUT /v1/shader/0 acts as a delta: naming
// one light changes only that light (and only the channels named) — every
// other light keeps its current template value.
func TestRoomtoneMergePartial(t *testing.T) {
	ts, _ := testServer(t)
	// Default roomtone: 3000 K at brightness 0.7, old bulbs off. Tune only light 33.
	code, body := do(t, ts, "PUT", "/v1/shader/0", `{"lights":{"33":{"on":1}}}`)
	if code != http.StatusOK {
		t.Fatalf("roomtone merge: %d %s", code, body)
	}
	code, body = do(t, ts, "GET", "/v1/shader/0", "")
	if code != http.StatusOK {
		t.Fatalf("get roomtone: %d", code)
	}
	if !strings.Contains(body, `"33":{"on":1}`) {
		t.Fatalf("merged value missing: %s", body)
	}
	var got struct {
		Template struct {
			Lights map[string]map[string]float32 `json:"lights"`
		} `json:"template"`
	}
	if err := json.Unmarshal([]byte(body), &got); err != nil {
		t.Fatal(err)
	}
	// Light 1 has the Lemtone channels, so it gets those of the default.
	want := map[string]float32{}
	for _, name := range []string{"a", "b", "brightness", "fidelity"} {
		want[name] = room.Default[name]
	}
	if !reflect.DeepEqual(got.Template.Lights["1"], want) {
		t.Fatalf("untouched light value not preserved: %v, want %v", got.Template.Lights["1"], want)
	}
}

// TestRoomtoneEmptyBodyNoop pins the anti-P0 guarantee: a PUT with nothing to
// merge in (empty object, or a body that only names keys the template does
// not use, like a script) must leave the roomtone exactly as it was — it can
// never darken the room.
func TestRoomtoneEmptyBodyNoop(t *testing.T) {
	ts, _ := testServer(t)
	_, before := do(t, ts, "GET", "/v1/shader/0", "")
	for _, body := range []string{`{}`, `{"script":"function update(p,c,i){return {lights:[]}}"}`} {
		code, resp := do(t, ts, "PUT", "/v1/shader/0", body)
		if code != http.StatusOK {
			t.Fatalf("noop put %s = %d %s", body, code, resp)
		}
		_, after := do(t, ts, "GET", "/v1/shader/0", "")
		if before != after {
			t.Fatalf("noop put changed roomtone\nbefore: %s\nafter: %s", before, after)
		}
	}
}

// TestInvalidPathIDUnknown pins the pathID fix: a non-numeric {id} must 404,
// never alias id 0 and rewrite the roomtone template.
func TestInvalidPathIDUnknown(t *testing.T) {
	ts, _ := testServer(t)
	_, before := do(t, ts, "GET", "/v1/shader/0", "")
	put := `{"lights":{"1":{"brightness":0.3}}}`
	if code, _ := do(t, ts, "GET", "/v1/shader/abc", ""); code != http.StatusNotFound {
		t.Fatalf("GET /v1/shader/abc = %d, want 404", code)
	}
	if code, _ := do(t, ts, "PUT", "/v1/shader/abc", put); code != http.StatusNotFound {
		t.Fatalf("PUT /v1/shader/abc = %d, want 404", code)
	}
	if code, _ := do(t, ts, "DELETE", "/v1/shader/abc", ""); code != http.StatusNotFound {
		t.Fatalf("DELETE /v1/shader/abc = %d, want 404", code)
	}
	if code, _ := do(t, ts, "POST", "/v1/shader/abc/position", `{"position":1}`); code != http.StatusNotFound {
		t.Fatalf("POST /v1/shader/abc/position = %d, want 404", code)
	}
	if code, _ := do(t, ts, "POST", "/v1/shader/abc/muted", `{"muted":true}`); code != http.StatusNotFound {
		t.Fatalf("POST /v1/shader/abc/muted = %d, want 404", code)
	}
	_, after := do(t, ts, "GET", "/v1/shader/0", "")
	if before != after {
		t.Fatalf("invalid path id mutated roomtone\nbefore: %s\nafter: %s", before, after)
	}
}

// TestRoomTemplateRejectsNonNumbers ensures PUT /v1/shader/0 rejects a value
// that isn't a number, rather than storing it as 0.
func TestRoomTemplateRejectsNonNumbers(t *testing.T) {
	ts, _ := testServer(t)
	_, before := do(t, ts, "GET", "/v1/shader/0", "")
	for _, body := range []string{`{"lights":{"1":{"brightness":"bright"}}}`, `{"lights":{"1":{"brightness":null}}}`} {
		if code, resp := do(t, ts, "PUT", "/v1/shader/0", body); code != http.StatusBadRequest {
			t.Errorf("PUT roomtone %s: code=%d body=%s, want 400", body, code, resp)
		}
	}
	if _, after := do(t, ts, "GET", "/v1/shader/0", ""); before != after {
		t.Fatalf("rejected put changed roomtone\nbefore: %s\nafter: %s", before, after)
	}
}

// TestRoomTemplateRejectsUnknownChannel ensures PUT /v1/shader/0 rejects a
// channel name the config does not define for the light.
func TestRoomTemplateRejectsUnknownChannel(t *testing.T) {
	ts, _ := testServer(t)
	code, body := do(t, ts, "PUT", "/v1/shader/0", `{"lights":{"1":{"nope":5}}}`)
	if code != http.StatusBadRequest {
		t.Fatalf("PUT roomtone unknown channel: code=%d body=%s, want 400", code, body)
	}
}
