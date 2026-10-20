package api

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"arclamp/internal/auth"
	"arclamp/internal/scene"
	"arclamp/internal/sink"
	"arclamp/internal/state"
)

// batchServer is testServer's, with a sandbox whose --check fails any
// script that says BROKEN, and its audit log.
func batchServer(t *testing.T) (*httptest.Server, *bytes.Buffer) {
	t.Helper()
	dir := t.TempDir()
	bin := filepath.Join(dir, "sandbox")
	script := `#!/bin/sh
if [ "$1" = "--check" ]; then
  if grep -q BROKEN; then echo "SyntaxError: BROKEN" >&2; exit 1; fi
  exit 0
fi
while read x; do :; done
`
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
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
	mgr := scene.New(&cfg, []byte(cfgRaw), bin, func() string { return "" }, logger)
	ctx, cancel := context.WithCancel(context.Background())
	go mgr.Run(ctx)
	t.Cleanup(cancel)
	ws := sink.NewWebSocketSink(mgr.Layout(), logger)
	var audit bytes.Buffer
	srv := New(mgr, &cfg, auth.Verifier(&auth.DevProvider{Name: "dev", Token: testDevToken}), newTestStore(t),
		ws, logger, bin, func() string { return "" }, &audit, nil)
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)
	return ts, &audit
}

// threeShaders creates shaders 1, 2 and 3, in that order.
func threeShaders(t *testing.T, ts *httptest.Server) {
	t.Helper()
	for range 3 {
		if code, body := do(t, ts, "POST", "/v1/scene/shader", createBody("")); code != http.StatusCreated {
			t.Fatalf("create: %d %s", code, body)
		}
	}
}

// TestAnchorsOnEndpoints: a create or a move by itself can be placed right
// after or right before a shader, too.
func TestAnchorsOnEndpoints(t *testing.T) {
	ts, _ := batchServer(t)
	threeShaders(t, ts) // [0 1 2 3]
	order := func() string {
		_, body := do(t, ts, "GET", "/v1/scene", "")
		var nodes []scene.ShaderDescriptor
		if err := json.Unmarshal([]byte(body), &nodes); err != nil {
			t.Fatal(err)
		}
		var ids []string
		for _, d := range nodes {
			ids = append(ids, fmt.Sprint(d.ID))
		}
		return strings.Join(ids, " ")
	}
	steps := []struct {
		method, path, body string
		code               int
		order              string
	}{
		{"POST", "/v1/scene/shader", createBody(`,"position":{"after":1}`), 201, "0 1 4 2 3"},
		{"POST", "/v1/scene/shader", createBody(`,"position":{"before":1}`), 201, "0 5 1 4 2 3"},
		{"POST", "/v1/shader/3/position", `{"position":{"after":5}}`, 204, "0 5 3 1 4 2"},
		{"POST", "/v1/shader/5/position", `{"position":{"before":2}}`, 204, "0 3 1 4 5 2"},
		{"POST", "/v1/shader/2/position", `{"position":{"after":0}}`, 204, "0 2 3 1 4 5"},
		// Refused, changing nothing:
		{"POST", "/v1/shader/2/position", `{"position":{"after":99}}`, 404, "0 2 3 1 4 5"},
		{"POST", "/v1/shader/2/position", `{"position":{"before":0}}`, 400, "0 2 3 1 4 5"},
		{"POST", "/v1/shader/2/position", `{"position":{"after":2}}`, 400, "0 2 3 1 4 5"},
		{"POST", "/v1/shader/2/position", `{"position":{"after":"a"}}`, 400, "0 2 3 1 4 5"},
		{"POST", "/v1/shader/2/position", `{"position":{"after":1,"before":3}}`, 400, "0 2 3 1 4 5"},
		{"POST", "/v1/shader/99/position", `{"position":{"after":1}}`, 404, "0 2 3 1 4 5"},
		{"POST", "/v1/scene/shader", createBody(`,"position":{"before":99}`), 404, "0 2 3 1 4 5"},
	}
	for _, st := range steps {
		code, body := do(t, ts, st.method, st.path, st.body)
		if code != st.code {
			t.Fatalf("%s %s %s: %d %s, want %d", st.method, st.path, st.body, code, body, st.code)
		}
		if got := order(); got != st.order {
			t.Fatalf("after %s %s %s: order %s, want %s", st.method, st.path, st.body, got, st.order)
		}
	}
	// The messages say which shader is missing.
	if _, body := do(t, ts, "POST", "/v1/shader/2/position", `{"position":{"after":99}}`); !strings.Contains(body, `"no such shader 99 to put it after"`) {
		t.Fatalf("missing anchor: %s", body)
	}
	if _, body := do(t, ts, "POST", "/v1/shader/99/position", `{"position":{"after":1}}`); !strings.Contains(body, `"error":"no such shader"`) {
		t.Fatalf("missing shader: %s", body)
	}
}
