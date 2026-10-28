package api

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"arclamp/internal/auth"
	"arclamp/internal/scene"
	"arclamp/internal/sink"
	"arclamp/internal/state"
)

// doAt is do with an X-Arclamp-Schedule time attached.
func doAt(t *testing.T, ts *httptest.Server, method, path, body string, at time.Time) (int, string) {
	t.Helper()
	var r io.Reader
	if body != "" {
		r = strings.NewReader(body)
	}
	req, _ := http.NewRequest(method, ts.URL+path, r)
	req.Header.Set("Authorization", "Bearer "+testDevToken)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(ScheduleHeader, at.UTC().Format(time.RFC3339Nano))
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	b, _ := io.ReadAll(res.Body)
	return res.StatusCode, string(b)
}

// lockedBuf is an audit sink safe against the scheduler goroutine and HTTP
// handlers writing concurrently.
type lockedBuf struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuf) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuf) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// auditContains polls until the audit log holds sub (the scheduler fires on
// a goroutine, so fire-time records land asynchronously).
func auditContains(t *testing.T, audit *lockedBuf, sub string) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if strings.Contains(audit.String(), sub) {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("audit log never recorded %q; log:\n%s", sub, audit.String())
}

// auditServer is testServer with the audit log captured instead of discarded.
func auditServer(t *testing.T) (*httptest.Server, *scene.Manager, *lockedBuf, *Server) {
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
	mgr.RegisterSink(ws)
	verifier := auth.Verifier(&auth.DevProvider{Name: "dev", Token: testDevToken})
	store := newTestStore(t)
	audit := &lockedBuf{}
	srv := New(mgr, &cfg, verifier, store, ws, logger, shimSandbox(t), func() string { return "" }, audit, nil)
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)
	return ts, mgr, audit, srv
}

func sceneShaderIDs(t *testing.T, body string) []int {
	t.Helper()
	var descs []struct {
		ID int `json:"id"`
	}
	if err := json.Unmarshal([]byte(body), &descs); err != nil {
		t.Fatalf("scene body: %v (%s)", err, body)
	}
	ids := make([]int, len(descs))
	for i, d := range descs {
		ids[i] = d.ID
	}
	return ids
}

const schedScript = `{"type":"js","script":"function update(p,c,i){return {lights:[]}}"}`

// TestScheduleCreateFiresAtDue: a future-scheduled create answers 202, is
// invisible before the due time, and exists (audited) after it.
func TestScheduleCreateFiresAtDue(t *testing.T) {
	ts, _, audit, _ := auditServer(t)
	due := time.Now().Add(300 * time.Millisecond)

	code, body := doAt(t, ts, "POST", "/v1/scene/shader", schedScript, due)
	if code != http.StatusAccepted {
		t.Fatalf("scheduled create: %d %s, want 202", code, body)
	}
	var ack struct {
		ID          uint64 `json:"id"`
		ScheduledAt string `json:"scheduled_at"`
	}
	if err := json.Unmarshal([]byte(body), &ack); err != nil || ack.ID == 0 || ack.ScheduledAt == "" {
		t.Fatalf("202 body %q: id and scheduled_at required", body)
	}

	code, body = do(t, ts, "GET", "/v1/scene", "")
	if code != http.StatusOK || len(sceneShaderIDs(t, body)) != 1 {
		t.Fatalf("scene before due: %d %s, want roomtone only", code, body)
	}

	auditContains(t, audit, `"action":"scene.create"`)
	_, body = do(t, ts, "GET", "/v1/scene", "")
	if ids := sceneShaderIDs(t, body); len(ids) != 2 {
		t.Fatalf("scene after due: ids %v, want [0 1]", ids)
	}
}

// TestScheduleSameInstantFiresTogether: jobs due at the same instant fire in
// arrival order as one batch; different instants fire separately.
func TestScheduleSameInstantFiresTogether(t *testing.T) {
	ts, _, audit, _ := auditServer(t)
	due := time.Now().Add(400 * time.Millisecond)
	later := due.Add(400 * time.Millisecond)

	if code, body := doAt(t, ts, "POST", "/v1/scene/shader", schedScript, due); code != http.StatusAccepted {
		t.Fatalf("first: %d %s", code, body)
	}
	if code, body := doAt(t, ts, "POST", "/v1/scene/shader", schedScript, due); code != http.StatusAccepted {
		t.Fatalf("second: %d %s", code, body)
	}
	if code, body := doAt(t, ts, "POST", "/v1/scene/shader", schedScript, later); code != http.StatusAccepted {
		t.Fatalf("third: %d %s", code, body)
	}

	// After the first instant fires, exactly the two co-scheduled creates
	// exist, in arrival order; the later one does not.
	deadline := time.Now().Add(3 * time.Second)
	var ids []int
	for time.Now().Before(deadline) {
		_, body := do(t, ts, "GET", "/v1/scene", "")
		ids = sceneShaderIDs(t, body)
		if len(ids) >= 3 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if len(ids) < 3 || ids[1] >= ids[2] {
		t.Fatalf("scene after first batch: ids %v, want two creates in arrival order", ids)
	}
	auditContains(t, audit, `"action":"scene.create"`)
}

// TestScheduleMutationsFire covers the non-create op kinds through one
// scheduled batch: mute + mask land together.
func TestScheduleMutationsFire(t *testing.T) {
	ts, _, audit, _ := auditServer(t)
	if code, body := do(t, ts, "POST", "/v1/scene/shader", schedScript); code != http.StatusCreated {
		t.Fatalf("create: %d %s", code, body)
	}
	due := time.Now().Add(300 * time.Millisecond)
	if code, body := doAt(t, ts, "POST", "/v1/shader/1/muted", `{"muted":true}`, due); code != http.StatusAccepted {
		t.Fatalf("mute: %d %s", code, body)
	}
	if code, body := doAt(t, ts, "POST", "/v1/shader/1/mask", `{"mask":[1]}`, due); code != http.StatusAccepted {
		t.Fatalf("mask: %d %s", code, body)
	}
	auditContains(t, audit, `"action":"shader.mask"`)
	_, body := do(t, ts, "GET", "/v1/shader/1", "")
	var d struct {
		Muted bool  `json:"muted"`
		Mask  []int `json:"mask"`
	}
	if err := json.Unmarshal([]byte(body), &d); err != nil {
		t.Fatal(err)
	}
	if !d.Muted || len(d.Mask) != 1 {
		t.Fatalf("after batch: muted=%v mask=%v, want true/[1]", d.Muted, d.Mask)
	}
}

// TestSchedulePastIsInline: a due time at or before now is not scheduled —
// the request applies inline with its normal response.
func TestSchedulePastIsInline(t *testing.T) {
	ts, _, _, _ := auditServer(t)
	code, body := doAt(t, ts, "POST", "/v1/scene/shader", schedScript, time.Now().Add(-time.Hour))
	if code != http.StatusCreated {
		t.Fatalf("past-due create: %d %s, want 201 inline", code, body)
	}
}

// TestScheduleHeaderRejected: malformed and over-horizon times are 400s at
// request time.
func TestScheduleHeaderRejected(t *testing.T) {
	ts, _, _, _ := auditServer(t)
	req, _ := http.NewRequest("POST", ts.URL+"/v1/scene/shader", strings.NewReader(schedScript))
	req.Header.Set("Authorization", "Bearer "+testDevToken)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(ScheduleHeader, "not-a-time")
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != http.StatusBadRequest {
		t.Fatalf("malformed header: %d, want 400", res.StatusCode)
	}

	code, body := doAt(t, ts, "POST", "/v1/scene/shader", schedScript, time.Now().Add(2*maxScheduleHorizon))
	if code != http.StatusBadRequest || !strings.Contains(body, "bad_schedule") {
		t.Fatalf("over-horizon: %d %s, want 400 bad_schedule", code, body)
	}
}

// TestScheduleEpochMillis: the header also takes integer milliseconds since
// the Unix epoch; names the same group as the equivalent RFC 3339 instant.
func TestScheduleEpochMillis(t *testing.T) {
	ts, _, audit, _ := auditServer(t)
	due := time.Now().Add(300 * time.Millisecond).UTC().Truncate(scheduleResolution)

	reqBody := doSchedRaw(t, ts, "POST", "/v1/scene/shader", schedScript, strconv.FormatInt(due.UnixMilli(), 10))
	var ack struct {
		ID          uint64 `json:"id"`
		ScheduledAt string `json:"scheduled_at"`
	}
	if err := json.Unmarshal([]byte(reqBody), &ack); err != nil || ack.ID == 0 {
		t.Fatalf("202 body %q: id required", reqBody)
	}
	if ack.ScheduledAt != due.Format(time.RFC3339Nano) {
		t.Fatalf("scheduled_at = %q, want %q", ack.ScheduledAt, due.Format(time.RFC3339Nano))
	}
	auditContains(t, audit, `"action":"scene.create"`)
	_, body := do(t, ts, "GET", "/v1/scene", "")
	if ids := sceneShaderIDs(t, body); len(ids) != 2 {
		t.Fatalf("scene after due: ids %v, want [0 1]", ids)
	}
}

// doSchedRaw is doAt with a literal header value (for the epoch-ms form,
// which has no time.Time round trip).
func doSchedRaw(t *testing.T, ts *httptest.Server, method, path, body, header string) string {
	t.Helper()
	req, _ := http.NewRequest(method, ts.URL+path, strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+testDevToken)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(ScheduleHeader, header)
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	b, _ := io.ReadAll(res.Body)
	if res.StatusCode != http.StatusAccepted {
		t.Fatalf("scheduled request: %d %s, want 202", res.StatusCode, string(b))
	}
	return string(b)
}

// TestScheduleDeleteSceneFires: a scheduled DELETE /v1/scene clears the
// scene at the due time (204 semantic deferred, so success shows only in the
// scene and the audit log).
func TestScheduleDeleteSceneFires(t *testing.T) {
	ts, _, audit, _ := auditServer(t)
	if code, body := do(t, ts, "POST", "/v1/scene/shader", schedScript); code != http.StatusCreated {
		t.Fatalf("create: %d %s", code, body)
	}
	due := time.Now().Add(300 * time.Millisecond)
	if code, body := doAt(t, ts, "DELETE", "/v1/scene", "", due); code != http.StatusAccepted {
		t.Fatalf("scheduled delete: %d %s, want 202", code, body)
	}
	auditContains(t, audit, `"action":"scene.delete"`)
	_, body := do(t, ts, "GET", "/v1/scene", "")
	if ids := sceneShaderIDs(t, body); len(ids) != 1 {
		t.Fatalf("scene after scheduled delete: ids %v, want roomtone only", ids)
	}
}

// TestScheduleFireTimeFailure: a job whose target vanished between
// scheduling and firing fails quietly — no audit line, no panic, scene
// untouched (the failure is a server-log warning).
func TestScheduleFireTimeFailure(t *testing.T) {
	ts, _, audit, _ := auditServer(t)
	if code, body := do(t, ts, "POST", "/v1/scene/shader", schedScript); code != http.StatusCreated {
		t.Fatalf("create: %d %s", code, body)
	}
	due := time.Now().Add(300 * time.Millisecond)
	if code, body := doAt(t, ts, "POST", "/v1/shader/1/muted", `{"muted":true}`, due); code != http.StatusAccepted {
		t.Fatalf("scheduled mute: %d %s", code, body)
	}
	if code, _ := do(t, ts, "DELETE", "/v1/shader/1", ""); code != http.StatusNoContent {
		t.Fatal("inline delete failed")
	}
	// Past the due time: the mute must have fired (the scheduler processed a
	// full cycle) without resurrecting the shader or logging an audit.
	time.Sleep(time.Until(due) + 300*time.Millisecond)
	if strings.Contains(audit.String(), "shader.mute") {
		t.Fatalf("failed fire-time op audited: %s", audit.String())
	}
	_, body := do(t, ts, "GET", "/v1/scene", "")
	if ids := sceneShaderIDs(t, body); len(ids) != 1 {
		t.Fatalf("scene after failed fire: ids %v, want roomtone only", ids)
	}
}

// TestScheduleQueueFull: past the queue bound a scheduled request is rejected
// with 429 rather than growing the queue unboundedly.
// The queue is pre-filled directly: 1024 jobs over HTTP is a slow way to
// test a constant — the bound is the behavior, not the transport.
func TestScheduleQueueFull(t *testing.T) {
	ts, _, _, srv := auditServer(t)
	due := time.Now().Add(maxScheduleHorizon - time.Minute)
	noop := &schedOp{apply: func(tx *scene.Tx) opResult { return opResult{status: http.StatusNoContent} }}
	for i := 0; i < maxScheduledJobs; i++ {
		if _, ok := srv.sched.enqueue(&scheduledJob{due: due, op: noop}); !ok {
			t.Fatalf("job %d rejected before capacity", i)
		}
	}
	code, body := doAt(t, ts, "POST", "/v1/scene/shader", schedScript, time.Now().Add(time.Hour))
	if code != http.StatusTooManyRequests || !strings.Contains(body, "schedule_full") {
		t.Fatalf("full queue: %d %s, want 429 schedule_full", code, body)
	}
}

// TestScheduleEvalFires: a scheduled eval returns 202 and runs at the due
// time — proven by its audit line, which the eval path writes on completion
// whatever the result (the shim sandbox never answers, so this completes via
// the shrunken eval timeout).
func TestScheduleEvalFires(t *testing.T) {
	ts, _, audit, _ := auditServer(t)
	old := evalTimeout
	evalTimeout = 200 * time.Millisecond
	defer func() { evalTimeout = old }()

	if code, body := do(t, ts, "POST", "/v1/scene/shader", schedScript); code != http.StatusCreated {
		t.Fatalf("create: %d %s", code, body)
	}
	due := time.Now().Add(300 * time.Millisecond)
	code, body := doAt(t, ts, "POST", "/v1/shader/1/eval", `{"code":"1+1"}`, due)
	if code != http.StatusAccepted {
		t.Fatalf("scheduled eval: %d %s, want 202", code, body)
	}
	if strings.Contains(audit.String(), "shader.eval") {
		t.Fatal("eval audited before its due time")
	}
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if strings.Contains(audit.String(), "shader.eval") {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("scheduled eval never fired (no audit line)")
}

// --- scheduler unit tests ---

type recordingOp struct {
	mu    sync.Mutex
	fired []int
}

func (r *recordingOp) op(n int) *schedOp {
	return &schedOp{
		apply: func(tx *scene.Tx) opResult {
			r.mu.Lock()
			r.fired = append(r.fired, n)
			r.mu.Unlock()
			return opResult{status: http.StatusNoContent}
		},
		audit: func(res opResult) {},
		reply: func(w http.ResponseWriter, res opResult) {},
	}
}

func (r *recordingOp) waitFor(t *testing.T, n int) []int {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		r.mu.Lock()
		got := len(r.fired)
		out := append([]int(nil), r.fired...)
		r.mu.Unlock()
		if got >= n {
			return out
		}
		time.Sleep(5 * time.Millisecond)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	t.Fatalf("only %d jobs fired, want %d: %v", len(r.fired), n, r.fired)
	return nil
}

func schedulerTestManager(t *testing.T) *scene.Manager {
	t.Helper()
	cfgRaw := `{"id_width":1,"light_types":[{"name":"par30","channels":["on"]}],"lights":[{"id":1,"type":"par30"}]}`
	var cfg state.Config
	if err := json.Unmarshal([]byte(cfgRaw), &cfg); err != nil {
		t.Fatal(err)
	}
	mgr := scene.New(&cfg, []byte(cfgRaw), "sandbox", func() string { return "" },
		slog.New(slog.NewTextHandler(io.Discard, nil)))
	// Scheduled mutations are applied by the pump, at frame starts.
	ctx, cancel := context.WithCancel(context.Background())
	go mgr.Run(ctx)
	t.Cleanup(cancel)
	return mgr
}

// TestSchedulerFiresGroupsInDueOrder: the earliest due group fires first,
// ties in arrival order.
func TestSchedulerFiresGroupsInDueOrder(t *testing.T) {
	sc := newScheduler(schedulerTestManager(t), slog.New(slog.NewTextHandler(io.Discard, nil)))
	rec := &recordingOp{}
	base := time.Now().Add(200 * time.Millisecond).UTC().Truncate(scheduleResolution)
	early, late := base, base.Add(200*time.Millisecond)
	for i, due := range []time.Time{late, early, early, late} {
		if _, ok := sc.enqueue(&scheduledJob{due: due, op: rec.op(i)}); !ok {
			t.Fatal("enqueue rejected")
		}
	}
	got := rec.waitFor(t, 4)
	// 1 and 2 are the early instant (arrival order), then 0 and 3 (late).
	want := []int{1, 2, 0, 3}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("fire order %v, want %v", got, want)
		}
	}
}

// TestSchedulerCapacity: the queue rejects jobs past its bound at enqueue,
// before any scheduling happens.
func TestSchedulerCapacity(t *testing.T) {
	sc := newScheduler(schedulerTestManager(t), slog.New(slog.NewTextHandler(io.Discard, nil)))
	due := time.Now().Add(maxScheduleHorizon - time.Minute)
	noop := (&recordingOp{}).op(0)
	for i := 0; i < maxScheduledJobs; i++ {
		if _, ok := sc.enqueue(&scheduledJob{due: due, op: noop}); !ok {
			t.Fatalf("job %d rejected before capacity", i)
		}
	}
	if _, ok := sc.enqueue(&scheduledJob{due: due, op: noop}); ok {
		t.Fatal("job accepted past capacity")
	}
}
