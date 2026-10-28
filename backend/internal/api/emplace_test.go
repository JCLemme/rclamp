package api

import (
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
)

// --- emplacing, through the scheduler (schedule.go) ---

func emplaceScheduler(t *testing.T) *scheduler {
	t.Helper()
	return newScheduler(schedulerTestManager(t), slog.New(slog.NewTextHandler(io.Discard, nil)))
}

// admitOp admits rec.op(n), due at due, by token tok with these names.
func admitOp(sc *scheduler, rec *recordingOp, n int, due time.Time, tok auth.TokenID, id, emplace string) (admission, *scheduledJob) {
	return sc.admit(tok, schedNames{id: id, emplace: emplace}, &scheduledJob{due: due, op: rec.op(n)}, time.Now())
}

// firedAfter waits past due (and a few frames), then says what fired.
func firedAfter(rec *recordingOp, due time.Time) []int {
	time.Sleep(time.Until(due) + 100*time.Millisecond)
	rec.mu.Lock()
	defer rec.mu.Unlock()
	return append([]int(nil), rec.fired...)
}

func sameInts(a, b []int) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// TestEmplaceDropsQueued: a request emplacing one still queued takes its
// place; the one it emplaced never fires.
func TestEmplaceDropsQueued(t *testing.T) {
	sc, rec := emplaceScheduler(t), &recordingOp{}
	due := time.Now().Add(200 * time.Millisecond)
	if v, _ := admitOp(sc, rec, 0, due, "tok", "a", ""); v != admitted {
		t.Fatalf("original: %v", v)
	}
	v, dropped := admitOp(sc, rec, 1, due, "tok", "r", "a")
	if v != admitted || dropped == nil {
		t.Fatalf("replacement: %v, dropped %v; want admitted, the original dropped", v, dropped)
	}
	if got := firedAfter(rec, due); !sameInts(got, []int{1}) {
		t.Fatalf("fired %v, want [1]", got)
	}
}

// TestEmplaceBeforeOriginal: a replacement that overtakes the request it
// emplaces is queued, and the original, arriving after, is refused.
func TestEmplaceBeforeOriginal(t *testing.T) {
	sc, rec := emplaceScheduler(t), &recordingOp{}
	due := time.Now().Add(200 * time.Millisecond)
	if v, dropped := admitOp(sc, rec, 1, due, "tok", "r", "a"); v != admitted || dropped != nil {
		t.Fatalf("replacement: %v, dropped %v; want admitted, nothing dropped", v, dropped)
	}
	if v, _ := admitOp(sc, rec, 0, due, "tok", "a", ""); v != superseded {
		t.Fatalf("late original: %v, want superseded", v)
	}
	// Not queued either, inline.
	if v, _ := sc.admit("tok", schedNames{id: "a"}, nil, time.Now()); v != superseded {
		t.Fatalf("late original, inline: %v, want superseded", v)
	}
	if got := firedAfter(rec, due); !sameInts(got, []int{1}) {
		t.Fatalf("fired %v, want [1]", got)
	}
}

// TestEmplaceChainAnyOrder: a chain a ← r ← r2 (each emplacing the one
// before) ends at r2 whatever order its links arrive in, because an emplace
// stands even when its own request is superseded.
func TestEmplaceChainAnyOrder(t *testing.T) {
	links := []struct {
		n           int
		id, emplace string
	}{{0, "a", ""}, {1, "r", "a"}, {2, "r2", "r"}}
	orders := [][]int{{0, 1, 2}, {0, 2, 1}, {1, 0, 2}, {1, 2, 0}, {2, 0, 1}, {2, 1, 0}}
	var wg sync.WaitGroup
	for _, order := range orders {
		wg.Add(1)
		go func() {
			defer wg.Done()
			sc, rec := emplaceScheduler(t), &recordingOp{}
			due := time.Now().Add(200 * time.Millisecond)
			for _, i := range order {
				l := links[i]
				admitOp(sc, rec, l.n, due, "tok", l.id, l.emplace)
			}
			if got := firedAfter(rec, due); !sameInts(got, []int{2}) {
				t.Errorf("order %v: fired %v, want [2]", order, got)
			}
		}()
	}
	wg.Wait()
}

// TestEmplaceAfterFiring: once the one it names has fired there's nothing
// to drop; the replacement goes ahead as any request does.
func TestEmplaceAfterFiring(t *testing.T) {
	sc, rec := emplaceScheduler(t), &recordingOp{}
	due := time.Now().Add(50 * time.Millisecond)
	admitOp(sc, rec, 0, due, "tok", "a", "")
	rec.waitFor(t, 1)
	if v, dropped := sc.admit("tok", schedNames{id: "r", emplace: "a"}, nil, time.Now()); v != admitted || dropped != nil {
		t.Fatalf("replacement: %v, dropped %v; want admitted, nothing dropped", v, dropped)
	}
}

// TestEmplacePerToken: one token's ids are its own: another's emplace of the
// same id touches nothing of it, and the same id can be queued by both.
func TestEmplacePerToken(t *testing.T) {
	sc, rec := emplaceScheduler(t), &recordingOp{}
	due := time.Now().Add(200 * time.Millisecond)
	admitOp(sc, rec, 0, due, "mine", "a", "")
	if v, dropped := admitOp(sc, rec, 1, due, "theirs", "a", ""); v != admitted || dropped != nil {
		t.Fatalf("the same id, another token: %v, dropped %v", v, dropped)
	}
	if v, dropped := admitOp(sc, rec, 2, due, "theirs", "r", "a"); v != admitted || dropped == nil || dropped.name.token != "theirs" {
		t.Fatalf("another token's emplace: %v, dropped %+v; want its own a dropped", v, dropped)
	}
	if got := firedAfter(rec, due); !sameInts(got, []int{0, 2}) {
		t.Fatalf("fired %v, want [0 2]", got)
	}
}

// TestEmplaceRefusedChangesNothing: a request refused before its emplace is
// made (its id already queued, or the queue full) leaves the one it names
// queued, and no tombstone.
func TestEmplaceRefusedChangesNothing(t *testing.T) {
	sc, rec := emplaceScheduler(t), &recordingOp{}
	due := time.Now().Add(200 * time.Millisecond)
	admitOp(sc, rec, 0, due, "tok", "a", "")
	admitOp(sc, rec, 1, due, "tok", "b", "")
	if v, dropped := admitOp(sc, rec, 2, due, "tok", "b", "a"); v != idTaken || dropped != nil {
		t.Fatalf("an id that's queued: %v, dropped %v; want id taken, nothing dropped", v, dropped)
	}
	if got := firedAfter(rec, due); !sameInts(got, []int{0, 1}) {
		t.Fatalf("fired %v, want [0 1]", got)
	}

	// Full: an emplace that frees a place goes ahead; one that doesn't is refused untouched.
	full := emplaceScheduler(t)
	later := time.Now().Add(time.Hour)
	noop := (&recordingOp{}).op(0)
	full.admit("tok", schedNames{id: "q"}, &scheduledJob{due: later, op: noop}, time.Now())
	for i := 1; i < maxScheduledJobs; i++ {
		full.enqueue(&scheduledJob{due: later, op: noop})
	}
	if v, _ := full.admit("tok", schedNames{emplace: "zz"}, &scheduledJob{due: later, op: noop}, time.Now()); v != queueFull {
		t.Fatalf("full, freeing nothing: %v, want full", v)
	}
	if _, ok := full.tombs[jobName{"tok", "zz"}]; ok {
		t.Fatal("a refused request's emplace was made")
	}
	if v, dropped := full.admit("tok", schedNames{emplace: "q"}, &scheduledJob{due: later, op: noop}, time.Now()); v != admitted || dropped == nil {
		t.Fatalf("full, freeing one: %v, dropped %v; want admitted", v, dropped)
	}
}

// TestEmplaceEval: an emplaced eval never runs, and the one after it runs in
// its own frame: taken at that frame's start, at most a frame before it's
// due, never at the emplaced one's.
func TestEmplaceEval(t *testing.T) {
	sc := emplaceScheduler(t)
	var mu sync.Mutex
	var ran []time.Time
	eval := func() *evalSchedOp {
		return &evalSchedOp{shader: 99, code: "1", audit: func() {
			mu.Lock()
			ran = append(ran, time.Now())
			mu.Unlock()
		}}
	}
	first := time.Now().Add(100 * time.Millisecond)
	second := first.Add(400 * time.Millisecond)
	sc.admit("tok", schedNames{id: "a"}, &scheduledJob{due: first, eval: eval()}, time.Now())
	sc.admit("tok", schedNames{id: "b"}, &scheduledJob{due: second, eval: eval()}, time.Now())
	if v, dropped := sc.admit("tok", schedNames{emplace: "a"}, nil, time.Now()); v != admitted || dropped == nil {
		t.Fatalf("emplace: %v, dropped %v", v, dropped)
	}
	time.Sleep(time.Until(second) + 200*time.Millisecond)
	mu.Lock()
	defer mu.Unlock()
	const frame = 10 * time.Millisecond // the pump's frame interval
	if earliest := second.Add(-frame); len(ran) != 1 || ran[0].Before(earliest) {
		t.Fatalf("evals ran at %v, want one, in its frame (from %v)", ran, earliest)
	}
}

// TestTombstonesBounded: past the bound, the oldest tombstones go first.
func TestTombstonesBounded(t *testing.T) {
	sc := emplaceScheduler(t)
	now := time.Now()
	for i := 0; i <= maxTombstones; i++ {
		sc.tombstone(jobName{"tok", "id-" + strconv.Itoa(i)}, now)
	}
	if len(sc.tombs) != maxTombstones || len(sc.tombOrder) != maxTombstones {
		t.Fatalf("%d tombstones (%d in order), want %d", len(sc.tombs), len(sc.tombOrder), maxTombstones)
	}
	// Each lasts the horizon, then goes with the next one made.
	sc.tombstone(jobName{"tok", "last"}, now.Add(maxScheduleHorizon+time.Second))
	if len(sc.tombs) != 1 {
		t.Fatalf("%d tombstones after the horizon, want 1", len(sc.tombs))
	}
}

// --- over HTTP ---

// doNamed is doAt with X-Arclamp-Schedule-Id and -Emplace ("" leaves one
// off; a zero at, the schedule), with the response's headers.
func doNamed(t *testing.T, ts *httptest.Server, method, path, body string, at time.Time, id, emplace string) (int, string, http.Header) {
	t.Helper()
	req, _ := http.NewRequest(method, ts.URL+path, strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+testDevToken)
	req.Header.Set("Content-Type", "application/json")
	if !at.IsZero() {
		req.Header.Set(ScheduleHeader, at.UTC().Format(time.RFC3339Nano))
	}
	if id != "" {
		req.Header.Set(ScheduleIDHeader, id)
	}
	if emplace != "" {
		req.Header.Set(ScheduleEmplaceHeader, emplace)
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	b, _ := io.ReadAll(res.Body)
	return res.StatusCode, string(b), res.Header
}

type shaderState struct {
	Muted bool  `json:"muted"`
	Mask  []int `json:"mask"`
}

func stateOf(t *testing.T, ts *httptest.Server, id string) shaderState {
	t.Helper()
	code, body := do(t, ts, "GET", "/v1/shader/"+id, "")
	if code != http.StatusOK {
		t.Fatalf("shader %s: %d %s", id, code, body)
	}
	var s shaderState
	if err := json.Unmarshal([]byte(body), &s); err != nil {
		t.Fatal(err)
	}
	return s
}

// TestEmplaceHTTP: the headers end to end: a queued mute emplaced by a later
// mask never lands, and says so; the original, arriving late, is refused; a
// queued id can't be reused; an emplace of one that's fired runs inline.
func TestEmplaceHTTP(t *testing.T) {
	ts, _, _, _ := auditServer(t)
	if code, body := do(t, ts, "POST", "/v1/scene/shader", schedScript); code != http.StatusCreated {
		t.Fatalf("create: %d %s", code, body)
	}
	mute := time.Now().Add(300 * time.Millisecond)
	mask := mute.Add(300 * time.Millisecond)
	code, body, _ := doNamed(t, ts, "POST", "/v1/shader/1/muted", `{"muted":true}`, mute, "a", "")
	if code != http.StatusAccepted || !strings.Contains(body, `"schedule_id":"a"`) {
		t.Fatalf("mute: %d %s, want 202 naming a", code, body)
	}
	code, body, h := doNamed(t, ts, "POST", "/v1/shader/1/mask", `{"mask":[1]}`, mask, "r", "a")
	if code != http.StatusAccepted || h.Get(ScheduleEmplacedHeader) != "true" {
		t.Fatalf("emplacing mask: %d %s, emplaced %q; want 202, true", code, body, h.Get(ScheduleEmplacedHeader))
	}
	time.Sleep(time.Until(mute) + 100*time.Millisecond)
	if s := stateOf(t, ts, "1"); s.Muted {
		t.Fatal("the emplaced mute landed")
	}
	time.Sleep(time.Until(mask) + 100*time.Millisecond)
	if s := stateOf(t, ts, "1"); s.Muted || len(s.Mask) != 1 {
		t.Fatalf("after the mask: %+v, want unmuted, masked [1]", s)
	}

	// The original, late (now inline): refused.
	if code, body, _ := doNamed(t, ts, "POST", "/v1/shader/1/muted", `{"muted":true}`, time.Time{}, "a", ""); code != http.StatusConflict || !strings.Contains(body, "superseded") {
		t.Fatalf("late original: %d %s, want 409 superseded", code, body)
	}
	if s := stateOf(t, ts, "1"); s.Muted {
		t.Fatal("the late original landed")
	}

	// An id that's queued can't be used again.
	later := time.Now().Add(time.Hour)
	doNamed(t, ts, "POST", "/v1/shader/1/muted", `{"muted":true}`, later, "b", "")
	if code, body, _ := doNamed(t, ts, "POST", "/v1/shader/1/muted", `{"muted":true}`, later, "b", ""); code != http.StatusConflict || !strings.Contains(body, "schedule_id_taken") {
		t.Fatalf("a queued id again: %d %s, want 409 schedule_id_taken", code, body)
	}

	// Emplacing one that's fired: nothing dropped, and it runs now.
	soon := time.Now().Add(100 * time.Millisecond)
	doNamed(t, ts, "POST", "/v1/shader/1/muted", `{"muted":true}`, soon, "c", "")
	time.Sleep(time.Until(soon) + 100*time.Millisecond)
	if s := stateOf(t, ts, "1"); !s.Muted {
		t.Fatal("c didn't land")
	}
	code, body, h = doNamed(t, ts, "POST", "/v1/shader/1/muted", `{"muted":false}`, time.Time{}, "", "c")
	if code != http.StatusNoContent || h.Get(ScheduleEmplacedHeader) != "false" {
		t.Fatalf("emplacing a fired one: %d %s, emplaced %q; want 204, false", code, body, h.Get(ScheduleEmplacedHeader))
	}
	if s := stateOf(t, ts, "1"); s.Muted {
		t.Fatal("the replacement didn't run")
	}
}

// TestEmplaceCreate: a scheduled create emplaced by another lands only the other.
func TestEmplaceCreate(t *testing.T) {
	ts, _, _, _ := auditServer(t)
	due := time.Now().Add(400 * time.Millisecond)
	if code, body, _ := doNamed(t, ts, "POST", "/v1/scene/shader", schedScript, due, "c1", ""); code != http.StatusAccepted {
		t.Fatalf("create: %d %s", code, body)
	}
	if code, body, _ := doNamed(t, ts, "POST", "/v1/scene/shader", schedScript, due, "c2", "c1"); code != http.StatusAccepted {
		t.Fatalf("emplacing create: %d %s", code, body)
	}
	time.Sleep(time.Until(due) + 200*time.Millisecond)
	_, body := do(t, ts, "GET", "/v1/scene", "")
	if ids := sceneShaderIDs(t, body); len(ids) != 2 {
		t.Fatalf("scene: ids %v, want the room tone and one create", ids)
	}
}

// TestEmplaceHeadersRejected: a bad id, and a request emplacing itself, are 400s.
func TestEmplaceHeadersRejected(t *testing.T) {
	ts, _, _, _ := auditServer(t)
	for _, c := range []struct{ id, emplace string }{{"has space", ""}, {"", strings.Repeat("x", 129)}, {"same", "same"}} {
		if code, body, _ := doNamed(t, ts, "POST", "/v1/scene/shader", schedScript, time.Time{}, c.id, c.emplace); code != http.StatusBadRequest || !strings.Contains(body, "bad_schedule") {
			t.Fatalf("id %q emplace %q: %d %s, want 400 bad_schedule", c.id, c.emplace, code, body)
		}
	}
}
