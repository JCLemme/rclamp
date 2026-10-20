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
	"reflect"
	"regexp"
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

// sceneShape is the scene as a batch can change it: each shader's id,
// position, script, mute and mask, and the roomtone's template.
func sceneShape(t *testing.T, ts *httptest.Server) string {
	t.Helper()
	_, body := do(t, ts, "GET", "/v1/scene", "")
	var nodes []scene.ShaderDescriptor
	if err := json.Unmarshal([]byte(body), &nodes); err != nil {
		t.Fatal(err)
	}
	var b strings.Builder
	for _, d := range nodes {
		fmt.Fprintf(&b, "%d@%d %q muted %v mask %v %s; ", d.ID, d.Position, d.Script, d.Muted, d.Mask, d.Template)
	}
	return b.String()
}

type batchResponse struct {
	Batch   string                   `json:"batch"`
	Results []batchResult            `json:"results"`
	Shaders []scene.ShaderDescriptor `json:"shaders"`
	Removed []int64                  `json:"removed"`
}

type auditRec struct {
	Action   string `json:"action"`
	ShaderID int64  `json:"shader_id"`
	From     string `json:"from"`
	To       string `json:"to"`
	Batch    string `json:"batch"`
}

func auditLines(t *testing.T, buf *bytes.Buffer) []auditRec {
	t.Helper()
	var out []auditRec
	for _, line := range strings.Split(strings.TrimSpace(buf.String()), "\n") {
		if line == "" {
			continue
		}
		var rec auditRec
		if err := json.Unmarshal([]byte(line), &rec); err != nil {
			t.Fatalf("audit line not JSON: %q: %v", line, err)
		}
		out = append(out, rec)
	}
	return out
}

// TestBatch: one batch creates a shader (with a ref), masks and mutes it,
// moves others right after and right before it, deletes one and merges the
// room tone. The scene ends up as those changes would leave it one by one,
// and the response says what each op did and gives every changed shader's
// descriptor.
func TestBatch(t *testing.T) {
	ts, audit := batchServer(t)
	threeShaders(t, ts) // [0 1 2 3]
	audit.Reset()
	code, body := do(t, ts, "POST", "/v1/scene/batch", `{"ops":[
		{"op":"create","ref":"n","type":"js","script":"function update(p,c,i){return {lights:[]}}","position":{"before":2}},
		{"op":"mask","shader":"n","mask":[33]},
		{"op":"muted","shader":"n","muted":true},
		{"op":"move","shader":3,"position":{"after":"n"}},
		{"op":"move","shader":2,"position":{"before":"n"}},
		{"op":"delete","shader":1},
		{"op":"move","shader":3,"position":"top"},
		{"op":"roomtone","lights":{"33":{"on":1}}}
	]}`)
	if code != http.StatusOK {
		t.Fatalf("batch: %d %s", code, body)
	}
	var res batchResponse
	if err := json.Unmarshal([]byte(body), &res); err != nil {
		t.Fatal(err)
	}
	if !regexp.MustCompile(`^[0-9a-f]{12}$`).MatchString(res.Batch) {
		t.Fatalf("batch id %q", res.Batch)
	}
	want := []batchResult{
		{Op: "create", ID: 4, Ref: "n"}, {Op: "mask", ID: 4}, {Op: "muted", ID: 4},
		{Op: "move", ID: 3, From: 4, To: 3}, {Op: "move", ID: 2, From: 4, To: 2},
		{Op: "delete", ID: 1}, {Op: "move", ID: 3, From: 3, To: 1}, {Op: "roomtone", ID: 0},
	}
	if !reflect.DeepEqual(res.Results, want) {
		t.Fatalf("results = %+v\nwant %+v", res.Results, want)
	}
	if !reflect.DeepEqual(res.Removed, []int64{1}) {
		t.Fatalf("removed = %v, want [1]", res.Removed)
	}
	_, got := do(t, ts, "GET", "/v1/scene", "")
	var nodes []scene.ShaderDescriptor
	if err := json.Unmarshal([]byte(got), &nodes); err != nil {
		t.Fatal(err)
	}
	var order []int64
	for _, d := range nodes {
		order = append(order, d.ID)
	}
	if !reflect.DeepEqual(order, []int64{0, 3, 2, 4}) {
		t.Fatalf("order = %v, want [0 3 2 4]", order)
	}
	// Every shader changed: the roomtone's template, 3 and 2 moved, 4 new;
	// each as GET now has it.
	if len(res.Shaders) != len(nodes) {
		t.Fatalf("%d descriptors, want all %d", len(res.Shaders), len(nodes))
	}
	for i, d := range res.Shaders {
		n := nodes[i]
		if d.ID != n.ID || d.Position != n.Position || d.Muted != n.Muted || !reflect.DeepEqual(d.Mask, n.Mask) || d.Script != n.Script || !bytes.Equal(d.Template, n.Template) {
			t.Fatalf("descriptor %+v, but GET has %+v", d, n)
		}
	}
	if n := nodes[3]; !n.Muted || !reflect.DeepEqual(n.Mask, []int{33}) {
		t.Fatalf("new shader muted %v, mask %v; want muted, [33]", n.Muted, n.Mask)
	}
	if !strings.Contains(string(nodes[0].Template), `"33":{"on":1}`) {
		t.Fatalf("room tone: %s", nodes[0].Template)
	}

	// One audit line per op, as its endpoint writes it, each with the batch.
	lines := auditLines(t, audit)
	wantLines := []auditRec{
		{Action: "scene.create", ShaderID: 4}, {Action: "shader.mask", ShaderID: 4}, {Action: "shader.mute", ShaderID: 4},
		{Action: "shader.move", ShaderID: 3, From: "4", To: "3"}, {Action: "shader.move", ShaderID: 2, From: "4", To: "2"},
		{Action: "shader.delete", ShaderID: 1}, {Action: "shader.move", ShaderID: 3, From: "3", To: "1"},
		{Action: "roomtone.set"},
	}
	for i := range wantLines {
		wantLines[i].Batch = res.Batch
	}
	if !reflect.DeepEqual(lines, wantLines) {
		t.Fatalf("audit = %+v\nwant %+v", lines, wantLines)
	}
}

// TestBatchAuditsAsEndpoints: a batch writes the audit lines its ops'
// endpoints would, one after another, but for the batch id.
func TestBatchAuditsAsEndpoints(t *testing.T) {
	type req struct{ method, path, body string }
	singles := []req{
		{"POST", "/v1/scene/shader", createBody(`,"mask":[1],"muted":true`)},
		{"PUT", "/v1/shader/1", `{"script":"function update(p,c,d){return {lights:[]}}"}`},
		{"POST", "/v1/shader/1/position", `{"position":"top"}`},
		{"POST", "/v1/shader/1/mask", `{"mask":[]}`},
		{"POST", "/v1/shader/1/muted", `{"muted":false}`},
		{"PUT", "/v1/shader/0", `{"lights":{"1":{"brightness":0.5}}}`},
		{"PUT", "/v1/shader/0", `{"lights":{}}`},
		{"DELETE", "/v1/shader/1", ""},
	}
	ts1, audit1 := batchServer(t)
	for _, r := range singles {
		if code, body := do(t, ts1, r.method, r.path, r.body); code >= 300 {
			t.Fatalf("%s %s: %d %s", r.method, r.path, code, body)
		}
	}
	ts2, audit2 := batchServer(t)
	code, body := do(t, ts2, "POST", "/v1/scene/batch", `{"ops":[
		{"op":"create","ref":"a","type":"js","script":"function update(p,c,i){return {lights:[]}}","mask":[1],"muted":true},
		{"op":"script","shader":"a","script":"function update(p,c,d){return {lights:[]}}"},
		{"op":"move","shader":"a","position":"top"},
		{"op":"mask","shader":"a","mask":[]},
		{"op":"muted","shader":"a","muted":false},
		{"op":"roomtone","lights":{"1":{"brightness":0.5}}},
		{"op":"roomtone","lights":{}},
		{"op":"delete","shader":"a"}
	]}`)
	if code != http.StatusOK {
		t.Fatalf("batch: %d %s", code, body)
	}
	var res batchResponse
	if err := json.Unmarshal([]byte(body), &res); err != nil {
		t.Fatal(err)
	}
	want := auditLines(t, audit1)
	for i := range want {
		if want[i].Batch != "" {
			t.Fatalf("a single endpoint's audit line has a batch: %+v", want[i])
		}
		want[i].Batch = res.Batch
	}
	if got := auditLines(t, audit2); !reflect.DeepEqual(got, want) {
		t.Fatalf("batch audited %+v\nendpoints %+v", got, want)
	}
}

// TestBatchRefusedChangesNothing: a batch with an op that can't be made,
// after ops of every kind that could, changes nothing and audits nothing,
// and its error names the op and why, with the status and code the op's
// endpoint would answer with.
func TestBatchRefusedChangesNothing(t *testing.T) {
	for _, tc := range []struct {
		name, bad string
		code      int
		errCode   string
		msg       string
	}{
		{"no such shader", `{"op":"muted","shader":99,"muted":true}`, 404, "not_found", "op 5: no such shader 99"},
		{"deleted earlier", `{"op":"mask","shader":1,"mask":[]}`, 404, "not_found", "op 5: no such shader 1 (op 4 deleted it)"},
		{"ref that names nothing", `{"op":"delete","shader":"zz"}`, 400, "bad_body", `op 5: ref "zz" names no create before it`},
		{"no anchor", `{"op":"move","shader":2,"position":{"after":99}}`, 404, "not_found", "op 5: no such shader 99 to put it after"},
		{"bad mask", `{"op":"mask","shader":2,"mask":[2]}`, 400, "bad_body", "op 5: no light 2"},
		{"bad create mask", `{"op":"create","type":"js","mask":[1,2]}`, 400, "bad_body", "op 5: no light 2"},
		{"compile error", `{"op":"script","shader":2,"script":"BROKEN"}`, 400, "js_compile", "op 5: script failed to compile: SyntaxError: BROKEN\n"},
		{"the roomtone", `{"op":"delete","shader":0}`, 409, "roomtone", "op 5: roomtone cannot be deleted"},
		{"bad template", `{"op":"roomtone","lights":{"1":{"nope":1}}}`, 400, "bad_template", `op 5: unknown channel "nope" for light 1`},
		{"bad type", `{"op":"create","type":"python"}`, 400, "bad_type", `op 5: only "js" shaders can be created`},
		{"no shader", `{"op":"delete"}`, 400, "bad_body", "op 5: shader required"},
		{"muted missing", `{"op":"muted","shader":2}`, 400, "bad_body", "op 5: muted required"},
		{"bad position", `{"op":"move","shader":2,"position":{"next":2}}`, 400, "bad_body", `op 5: position must be an index, "top", "bottom", {"after": <shader>} or {"before": <shader>}`},
		{"unknown op", `{"op":"paint"}`, 400, "bad_body", `op 5: unknown op "paint"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ts, audit := batchServer(t)
			threeShaders(t, ts)
			was := sceneShape(t, ts)
			audit.Reset()
			code, body := do(t, ts, "POST", "/v1/scene/batch", `{"ops":[
				{"op":"create","ref":"a","type":"js","script":"function update(p,c,i){return {lights:[]}}","mask":[1]},
				{"op":"muted","shader":2,"muted":true},
				{"op":"move","shader":3,"position":{"after":0}},
				{"op":"roomtone","lights":{"33":{"on":1}}},
				{"op":"delete","shader":1},
				`+tc.bad+`,
				{"op":"script","shader":"a","script":"function update(p,c,d){return {lights:[]}}"}
			]}`)
			var e struct {
				Error string `json:"error"`
				Code  string `json:"code"`
				Op    *int   `json:"op"`
			}
			if err := json.Unmarshal([]byte(body), &e); err != nil {
				t.Fatalf("%d %s: %v", code, body, err)
			}
			if code != tc.code || e.Code != tc.errCode || e.Error != tc.msg || e.Op == nil || *e.Op != 5 {
				t.Fatalf("got %d %s\nwant %d %s %q, op 5", code, body, tc.code, tc.errCode, tc.msg)
			}
			if now := sceneShape(t, ts); now != was {
				t.Fatalf("a refused batch changed the scene\nbefore: %s\nafter:  %s", was, now)
			}
			if audit.Len() != 0 {
				t.Fatalf("a refused batch was audited: %s", audit)
			}
		})
	}
}

// TestBatchRefusesAsEndpoints: an op is refused with what its endpoint
// answers, after "op N: ".
func TestBatchRefusesAsEndpoints(t *testing.T) {
	ts, _ := batchServer(t)
	threeShaders(t, ts)
	for _, tc := range []struct{ method, path, body, op string }{
		{"DELETE", "/v1/shader/0", "", `{"op":"delete","shader":0}`},
		{"POST", "/v1/shader/0/position", `{"position":1}`, `{"op":"move","shader":0,"position":1}`},
		{"POST", "/v1/shader/0/muted", `{"muted":true}`, `{"op":"muted","shader":0,"muted":true}`},
		{"POST", "/v1/shader/0/mask", `{"mask":[1]}`, `{"op":"mask","shader":0,"mask":[1]}`},
		{"POST", "/v1/shader/1/mask", `{"mask":[2]}`, `{"op":"mask","shader":1,"mask":[2]}`},
		{"POST", "/v1/shader/1/mask", `{}`, `{"op":"mask","shader":1}`},
		{"POST", "/v1/shader/1/muted", `{}`, `{"op":"muted","shader":1}`},
		{"POST", "/v1/scene/shader", createBody(`,"mask":[1,2]`), `{"op":"create","type":"js","mask":[1,2]}`},
		{"POST", "/v1/scene/shader", `{"type":"roomtone"}`, `{"op":"create","type":"roomtone"}`},
		{"PUT", "/v1/shader/1", `{"script":"BROKEN"}`, `{"op":"script","shader":1,"script":"BROKEN"}`},
		{"PUT", "/v1/shader/0", `{"lights":{"9":{"on":1}}}`, `{"op":"roomtone","lights":{"9":{"on":1}}}`},
	} {
		code, body := do(t, ts, tc.method, tc.path, tc.body)
		var single map[string]string
		if err := json.Unmarshal([]byte(body), &single); err != nil {
			t.Fatalf("%s %s: %d %s", tc.method, tc.path, code, body)
		}
		bcode, bbody := do(t, ts, "POST", "/v1/scene/batch", `{"ops":[`+tc.op+`]}`)
		var batch struct {
			Error, Code string
		}
		if err := json.Unmarshal([]byte(bbody), &batch); err != nil {
			t.Fatal(err)
		}
		if code < 400 || bcode != code || batch.Code != single["code"] || batch.Error != "op 0: "+single["error"] {
			t.Fatalf("%s %s: %d %s\nbatch %s: %d %s", tc.method, tc.path, code, body, tc.op, bcode, bbody)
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

// TestBatchBodyCaps: a batch can carry more than one request's 256 KiB in
// scripts, but each script is held to 256 KiB, the batch to 4 MiB and
// 1000 ops.
func TestBatchBodyCaps(t *testing.T) {
	ts, _ := batchServer(t)
	script := func(n int) string {
		return `function update(p,c,i){return {lights:[]}}` + strings.Repeat(" ", n)
	}
	create := func(s string) string { return `{"op":"create","type":"js","script":"` + s + `"}` }
	// 3 × 200 KiB: more than a request may be, fine for a batch.
	big := create(script(200 << 10))
	if code, body := do(t, ts, "POST", "/v1/scene/batch", `{"ops":[`+big+`,`+big+`,`+big+`]}`); code != http.StatusOK {
		t.Fatalf("600 KiB batch: %d %.200s", code, body)
	}
	if code, body := do(t, ts, "POST", "/v1/scene/batch", `{"ops":[`+create(script(257<<10))+`]}`); code != http.StatusRequestEntityTooLarge || !strings.Contains(body, `"op 0: script exceeds 256 KiB limit"`) {
		t.Fatalf("257 KiB script: %d %s", code, body)
	}
	huge := strings.Repeat(big+",", 21) + big // 22 × 200 KiB > 4 MiB
	if code, body := do(t, ts, "POST", "/v1/scene/batch", `{"ops":[`+huge+`]}`); code != http.StatusRequestEntityTooLarge || !strings.Contains(body, "body exceeds 4 MiB limit") {
		t.Fatalf("4.4 MiB batch: %d %s", code, body)
	}
	many := strings.Repeat(`{"op":"muted","shader":1,"muted":true},`, 1000) + `{"op":"muted","shader":1,"muted":true}`
	if code, body := do(t, ts, "POST", "/v1/scene/batch", `{"ops":[`+many+`]}`); code != http.StatusRequestEntityTooLarge || !strings.Contains(body, "batch has 1001 ops; the limit is 1000") {
		t.Fatalf("1001 ops: %d %s", code, body)
	}
}

// TestBatchEmpty: a batch of no ops changes nothing; one without "ops" is
// refused.
func TestBatchEmpty(t *testing.T) {
	ts, audit := batchServer(t)
	code, body := do(t, ts, "POST", "/v1/scene/batch", `{"ops":[]}`)
	if code != http.StatusOK || !strings.Contains(body, `"results":[],"shaders":[],"removed":[]`) {
		t.Fatalf("empty batch: %d %s", code, body)
	}
	if code, body := do(t, ts, "POST", "/v1/scene/batch", `{}`); code != http.StatusBadRequest || !strings.Contains(body, "ops required") {
		t.Fatalf("no ops: %d %s", code, body)
	}
	if audit.Len() != 0 {
		t.Fatalf("audited: %s", audit)
	}
}
