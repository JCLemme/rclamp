package api

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"regexp"
	"strconv"
	"sync"
	"time"

	"arclamp/internal/auth"
	"arclamp/internal/scene"
)

// Request scheduling (§10.1): a mutating request carrying a future
// X-Arclamp-Schedule time is validated on arrival, queued, and applied for
// its frame: the first frame at or after its due time (scene.FrameFor). The
// pump applies every scene mutation due by a frame at the start of the chain
// that makes it, which is up to a frame before the due time (frameHook), in
// arrival order and in one transaction, so the frame shows the whole batch
// and no frame shows part of it. Eval jobs are the exception: evals run in
// the shader's own sandbox process and cannot join the scene transaction, so
// a scheduled eval queues to its shader at its due time and holds ordering
// within that one shader only. The queue is in-memory: a restart drops
// pending jobs.
//
// Emplacing: a request may name itself (X-Arclamp-Schedule-Id, the sender's
// own id, one per request) and name a request it takes the place of
// (X-Arclamp-Schedule-Emplace). The one it emplaces is dropped if it's still
// queued, and its id is tombstoned: a request with that id arriving later,
// scheduled or not, is refused (409 superseded). Then the request itself is
// handled as any other, at its own time (inline, if that's passed). So
// however it races the one it replaces (queued, fired already, or not here
// yet), the scene ends as the replacement leaves it. An emplace takes effect
// even when its own request turns out superseded, so a chain of them (each
// emplacing the one before) ends at its newest, whatever order they arrive
// in. Ids are per token: one token can't name, or emplace, another's.
const (
	ScheduleHeader        = "X-Arclamp-Schedule"
	ScheduleIDHeader      = "X-Arclamp-Schedule-Id"
	ScheduleEmplaceHeader = "X-Arclamp-Schedule-Emplace"
	// ScheduleEmplacedHeader answers a request that emplaced: "true" if the
	// one it named was still queued (and is dropped), else "false".
	ScheduleEmplacedHeader = "X-Arclamp-Schedule-Emplaced"
)

const (
	// scheduleResolution groups jobs: due times truncated to the same
	// instant share one transaction.
	scheduleResolution = time.Millisecond
	// maxScheduledJobs and maxScheduleHorizon bound the queue. Everything
	// pending is memory a restart sheds anyway, so unbounded growth buys
	// nothing; over either limit the request is rejected at once.
	maxScheduledJobs   = 1024
	maxScheduleHorizon = 24 * time.Hour
	// maxTombstones bounds the ids emplaced, kept for the horizon; past it
	// the oldest go first. A tombstone only has to outlast the request it
	// stops, which is in flight when it's made: seconds, not hours.
	maxTombstones = 4 * maxScheduledJobs
)

// scheduleIDPattern is what an X-Arclamp-Schedule-Id (or -Emplace) may be.
var scheduleIDPattern = regexp.MustCompile(`^[A-Za-z0-9._:~-]{1,128}$`)

// opResult is one mutation's outcome: the HTTP status, and for 4xx/5xx a
// machine code and message. A scheduled op has no HTTP response to answer
// with, so its outcome goes to the audit log (success) and server log
// (failure) at fire time.
type opResult struct {
	status int
	code   string
	msg    string
}

// schedOp is one validated mutation, ready to apply. apply runs inside
// scene.Manager.Transact — under the scene lock — and may only call the Tx's
// methods (and RoomTone.Merge, which is self-locked); any locking Manager
// call would deadlock. audit and reply run after the transaction (no scene
// lock held): audit emits the §11 audit line from results apply captured;
// reply writes the inline (unscheduled) response and is unused for
// scheduled jobs. discard, if set, releases what the op holds when it's
// turned away unapplied (a full queue): a create's prepared shader. created
// is the id of the shader a create makes, which its 202 gives.
type schedOp struct {
	apply   func(tx *scene.Tx) opResult
	audit   func(res opResult)
	reply   func(w http.ResponseWriter, res opResult)
	discard func()
	created int64
}

// evalSchedOp is a scheduled eval. It cannot join the scene transaction
// (§10.1), so it fires separately, at its due time, into the shader's eval
// queue; co-scheduled evals run one after another, in arrival order. audit
// runs after the eval completes, whatever the outcome — the record is the
// statement that ran.
type evalSchedOp struct {
	shader int64
	code   string
	audit  func()
}

// scheduledJob is one queued request, scene mutation or eval.
type scheduledJob struct {
	id    uint64
	due   time.Time
	actor auth.Identity
	name  jobName  // its X-Arclamp-Schedule-Id, if it has one
	op    *schedOp // non-nil for scene mutations
	eval  *evalSchedOp
	res   opResult // filled at fire time (scene mutations)
}

// jobName is a request's own id, as its token's: ids are the senders', so
// two tokens' can't collide.
type jobName struct {
	token auth.TokenID
	id    string
}

// schedNames are a request's X-Arclamp-Schedule-Id and -Emplace ("" for none).
type schedNames struct {
	id, emplace string
}

// scheduler is the server's due-time queue. Scene mutations wait in ops for
// the pump's frame hook; evals wait in jobs, which one lazily started
// goroutine fires; enqueue only sorts and wakes.
type scheduler struct {
	mgr    *scene.Manager
	logger *slog.Logger

	mu      sync.Mutex
	ops     []*scheduledJob // scene mutations, sorted by due, ties in arrival order
	jobs    []*scheduledJob // evals, the same
	wake    chan struct{}
	started bool
	nextID  uint64
	// named are the queued jobs with an X-Arclamp-Schedule-Id; tombs the
	// ids emplaced, each till it's forgotten, oldest first in tombOrder.
	named     map[jobName]*scheduledJob
	tombs     map[jobName]time.Time
	tombOrder []jobName
}

func newScheduler(mgr *scene.Manager, logger *slog.Logger) *scheduler {
	sc := &scheduler{
		mgr:    mgr,
		logger: logger,
		wake:   make(chan struct{}, 1),
		named:  map[jobName]*scheduledJob{},
		tombs:  map[jobName]time.Time{},
	}
	mgr.SetFrameHook(sc.frameHook)
	return sc
}

// frameHook applies, at a frame's start, every scene mutation due by the
// frame its chain makes, in arrival order, through the pump's transaction;
// audit lines and failures are logged after it. Called by the pump with the
// scene lock held: only tx may touch the scene.
func (sc *scheduler) frameHook(tx *scene.Tx, frame time.Time) func() {
	sc.mu.Lock()
	n := 0
	for n < len(sc.ops) && !sc.ops[n].due.After(frame) {
		n++
	}
	if n == 0 {
		sc.mu.Unlock()
		return nil
	}
	due := sc.ops[:n]
	sc.ops = append([]*scheduledJob(nil), sc.ops[n:]...)
	sc.forget(due)
	sc.mu.Unlock()

	for _, j := range due {
		j.res = j.op.apply(tx)
	}
	return func() {
		for _, j := range due {
			j.op.audit(j.res)
			if j.res.status >= 400 {
				sc.logger.Warn("scheduled mutation failed", "job", j.id, "user", j.actor.Name(),
					"status", j.res.status, "code", j.res.code, "err", j.res.msg)
			}
		}
	}
}

// scheduledDue reads X-Arclamp-Schedule: absent, or a time at or before now,
// means not scheduled (inline); malformed or over-horizon is an error. Two
// value forms are accepted: RFC 3339, or integer milliseconds since the Unix
// epoch (UTC). Due times are truncated to the resolution so requests naming
// the same instant group into one transaction.
//
// The epoch form is always *milli*seconds — a bare 10-digit integer (epoch
// seconds) is a valid millisecond time decades past, applies inline, and is
// almost certainly a caller bug; nothing can catch it here without guessing.
func scheduledDue(r *http.Request, now time.Time) (time.Time, bool, error) {
	h := r.Header.Get(ScheduleHeader)
	if h == "" {
		return time.Time{}, false, nil
	}
	t, err := time.Parse(time.RFC3339, h)
	if err != nil {
		ms, perr := strconv.ParseInt(h, 10, 64)
		if perr != nil {
			return time.Time{}, false, fmt.Errorf("bad %s value (want RFC 3339 or epoch milliseconds): %v", ScheduleHeader, err)
		}
		t = time.UnixMilli(ms)
	}
	due := t.UTC().Truncate(scheduleResolution)
	if !due.After(now) {
		return time.Time{}, false, nil
	}
	if due.Sub(now) > maxScheduleHorizon {
		return time.Time{}, false, fmt.Errorf("scheduled time too far ahead (max %s)", maxScheduleHorizon)
	}
	return due, true, nil
}

// scheduleNamesOf reads X-Arclamp-Schedule-Id and -Emplace: each absent, or
// an id of the sender's (scheduleIDPattern). A request can't emplace itself.
func scheduleNamesOf(r *http.Request) (schedNames, error) {
	n := schedNames{id: r.Header.Get(ScheduleIDHeader), emplace: r.Header.Get(ScheduleEmplaceHeader)}
	for _, h := range [...]struct{ name, value string }{{ScheduleIDHeader, n.id}, {ScheduleEmplaceHeader, n.emplace}} {
		if h.value != "" && !scheduleIDPattern.MatchString(h.value) {
			return schedNames{}, fmt.Errorf("bad %s value (want 1 to 128 of A-Z a-z 0-9 . _ : ~ -)", h.name)
		}
	}
	if n.id != "" && n.id == n.emplace {
		return schedNames{}, fmt.Errorf("a request can't emplace its own %s", ScheduleIDHeader)
	}
	return n, nil
}

// scheduling reads a request's schedule and names, writing the 400 if either's bad.
func scheduling(w http.ResponseWriter, r *http.Request) (due time.Time, scheduled bool, names schedNames, ok bool) {
	due, scheduled, err := scheduledDue(r, time.Now())
	if err == nil {
		names, err = scheduleNamesOf(r)
	}
	if err != nil {
		writeErr(w, http.StatusBadRequest, "bad_schedule", err.Error())
		return time.Time{}, false, schedNames{}, false
	}
	return due, scheduled, names, true
}

// scheduleOrApply is the mutating handlers' tail: with a future
// X-Arclamp-Schedule it queues op and answers 202 (the op's audit line lands
// when it fires); otherwise it applies inline in a one-op transaction and
// answers exactly as an unscheduled request. Either way, emplacing as its
// names say.
func (s *Server) scheduleOrApply(w http.ResponseWriter, r *http.Request, actor auth.Identity, op *schedOp) {
	due, scheduled, names, ok := scheduling(w, r)
	if !ok {
		return
	}
	s.scheduleOrApplyAt(w, actor, due, scheduled, names, op)
}

// admitted makes what admit made of a request known: the request it
// emplaced, if it was queued, let go (a create's prepared shader released);
// whether it was, in ScheduleEmplacedHeader; and, refused, why. True if
// the request goes ahead.
func (s *Server) admitted(w http.ResponseWriter, actor auth.Identity, names schedNames, verdict admission, dropped *scheduledJob) bool {
	if dropped != nil {
		if dropped.op != nil && dropped.op.discard != nil {
			dropped.op.discard()
		}
		s.logger.Info("scheduled request emplaced", "user", actor.Name(), "job", dropped.id, "schedule_id", names.emplace)
	}
	if names.emplace != "" && (verdict == admitted || verdict == superseded) {
		w.Header().Set(ScheduleEmplacedHeader, strconv.FormatBool(dropped != nil))
	}
	switch verdict {
	case superseded:
		writeErr(w, http.StatusConflict, "superseded", "a request has emplaced this one's "+ScheduleIDHeader)
	case idTaken:
		writeErr(w, http.StatusConflict, "schedule_id_taken", "a queued request has this "+ScheduleIDHeader)
	case queueFull:
		writeErr(w, http.StatusTooManyRequests, "schedule_full", "too many scheduled requests queued")
	default:
		return true
	}
	return false
}

// scheduleOrApplyAt is scheduleOrApply with the schedule already read, for a
// handler that reads it before slow work (createShader). A due time that has
// passed since is still queued, and lands in the next frame it can; the 202's
// frame_at says which frame it lands in.
func (s *Server) scheduleOrApplyAt(w http.ResponseWriter, actor auth.Identity, due time.Time, scheduled bool, names schedNames, op *schedOp) {
	var j *scheduledJob
	if scheduled {
		j = &scheduledJob{due: due, actor: actor, op: op}
	}
	verdict, dropped := s.sched.admit(actor.TokenID(), names, j, time.Now())
	if !s.admitted(w, actor, names, verdict, dropped) {
		if op.discard != nil {
			op.discard()
		}
		return
	}
	if scheduled {
		frame := scene.LandsIn(due, time.Now())
		s.logger.Info("request scheduled", "user", actor.Name(), "job", j.id, "due", due.Format(time.RFC3339), "frame", frame.Format(time.RFC3339Nano))
		ack := map[string]any{
			"id":           j.id,
			"scheduled_at": due.Format(time.RFC3339Nano),
			"frame_at":     frame.UTC().Format(time.RFC3339Nano),
		}
		if names.id != "" {
			ack["schedule_id"] = names.id
		}
		if op.created != 0 {
			ack["shader_id"] = op.created
		}
		writeJSON(w, http.StatusAccepted, ack)
		return
	}
	var res opResult
	s.mgr.Transact(func(tx *scene.Tx) { res = op.apply(tx) })
	op.audit(res)
	if res.status >= 400 {
		writeErr(w, res.status, res.code, res.msg)
		return
	}
	op.reply(w, res)
}

// admission is what admit made of a request.
type admission int

const (
	admitted   admission = iota
	superseded           // a request has emplaced its id
	idTaken              // its id is a queued request's
	queueFull
)

// admit takes a request in, by its names, and queues it if it's scheduled (j
// non-nil), under one lock, so nothing fires between. Refused as it is if
// its id is a queued request's, or the queue's full. Else its emplace is
// made: the request it names dropped if queued (returned, for the caller to
// let go outside the lock) and that id tombstoned. Then refused if its own
// id has been emplaced (its emplace stands), else queued.
func (sc *scheduler) admit(token auth.TokenID, names schedNames, j *scheduledJob, now time.Time) (verdict admission, dropped *scheduledJob) {
	sc.mu.Lock()
	defer sc.mu.Unlock()
	own := jobName{token, names.id}
	if names.id != "" && sc.named[own] != nil {
		return idTaken, nil
	}
	target := jobName{token, names.emplace}
	if names.emplace != "" {
		dropped = sc.named[target]
	}
	if j != nil {
		n := len(sc.ops) + len(sc.jobs)
		if dropped != nil {
			n--
		}
		if n >= maxScheduledJobs {
			return queueFull, nil
		}
	}
	if names.emplace != "" {
		if dropped != nil {
			sc.drop(dropped)
		}
		sc.tombstone(target, now)
	}
	if names.id != "" {
		if until, ok := sc.tombs[own]; ok && until.After(now) {
			return superseded, dropped
		}
	}
	if j != nil {
		if names.id != "" {
			j.name = own
			sc.named[own] = j
		}
		sc.insert(j)
	}
	return admitted, dropped
}

// drop takes a queued job out, unfired. Its eval timer, if it was the next,
// finds the next one not yet due, and waits again (fireGroup).
func (sc *scheduler) drop(j *scheduledJob) {
	remove := func(list []*scheduledJob) []*scheduledJob {
		for i, x := range list {
			if x == j {
				return append(list[:i:i], list[i+1:]...)
			}
		}
		return list
	}
	sc.ops = remove(sc.ops)
	sc.jobs = remove(sc.jobs)
	delete(sc.named, j.name)
}

// forget lets go of fired jobs' ids: they name nothing queued now.
func (sc *scheduler) forget(fired []*scheduledJob) {
	for _, j := range fired {
		if j.name.id != "" && sc.named[j.name] == j {
			delete(sc.named, j.name)
		}
	}
}

// tombstone keeps an emplaced id for the horizon, the oldest let go first
// once there are too many.
func (sc *scheduler) tombstone(n jobName, now time.Time) {
	if _, ok := sc.tombs[n]; !ok {
		sc.tombOrder = append(sc.tombOrder, n)
	}
	sc.tombs[n] = now.Add(maxScheduleHorizon)
	for len(sc.tombOrder) > 0 {
		first := sc.tombOrder[0]
		if len(sc.tombOrder) <= maxTombstones && sc.tombs[first].After(now) {
			break
		}
		delete(sc.tombs, first)
		sc.tombOrder = sc.tombOrder[1:]
	}
}

// enqueue inserts the job in due order and returns its id, or false when the
// queue is full. A scene mutation waits for the frame hook; an eval for the
// timer.
func (sc *scheduler) enqueue(j *scheduledJob) (uint64, bool) {
	sc.mu.Lock()
	defer sc.mu.Unlock()
	if len(sc.ops)+len(sc.jobs) >= maxScheduledJobs {
		return 0, false
	}
	sc.insert(j)
	return j.id, true
}

// insert gives the job its id and puts it in its queue (sc.mu held).
func (sc *scheduler) insert(j *scheduledJob) {
	sc.nextID++
	j.id = sc.nextID
	if j.op != nil {
		sc.ops = insertByDue(sc.ops, j)
		return
	}
	sc.jobs = insertByDue(sc.jobs, j)
	i := 0
	for sc.jobs[i] != j {
		i++
	}
	if !sc.started {
		sc.started = true
		go sc.run()
	} else if i == 0 {
		// New earliest job: the sleeper is waiting on a later due time.
		select {
		case sc.wake <- struct{}{}:
		default:
		}
	}
}

// insertByDue puts j into jobs, sorted by due, after any due at the same time.
func insertByDue(jobs []*scheduledJob, j *scheduledJob) []*scheduledJob {
	i := len(jobs)
	for i > 0 && jobs[i-1].due.After(j.due) {
		i--
	}
	jobs = append(jobs, nil)
	copy(jobs[i+1:], jobs[i:])
	jobs[i] = j
	return jobs
}

// run sleeps to the head's due time and fires each due instant's group in
// arrival order. Never stops: it idles on wake alone when the queue empties
// (the server is process-lifetime anyway).
func (sc *scheduler) run() {
	var timer *time.Timer
	var due <-chan time.Time
	arm := func() {
		if timer != nil {
			timer.Stop()
			timer = nil
			due = nil
		}
		sc.mu.Lock()
		if len(sc.jobs) > 0 {
			timer = time.NewTimer(time.Until(sc.jobs[0].due))
			due = timer.C
		}
		sc.mu.Unlock()
	}
	arm()
	for {
		select {
		case <-sc.wake:
		case <-due:
			sc.fireGroup()
		}
		arm()
	}
}

// fireGroup pops the earliest instant's evals and runs each in its shader's
// sandbox, in arrival order. (Scene mutations are the frame hook's.) The
// earliest isn't due yet if the one the timer was set for was emplaced:
// then nothing, and run sets the timer again.
func (sc *scheduler) fireGroup() {
	sc.mu.Lock()
	if len(sc.jobs) == 0 || sc.jobs[0].due.After(time.Now()) {
		sc.mu.Unlock()
		return
	}
	due := sc.jobs[0].due
	n := 0
	for n < len(sc.jobs) && sc.jobs[n].due.Equal(due) {
		n++
	}
	group := sc.jobs[:n]
	sc.jobs = append([]*scheduledJob(nil), sc.jobs[n:]...)
	sc.forget(group)
	sc.mu.Unlock()

	for _, j := range group {
		if j.eval != nil {
			ctx, cancel := context.WithTimeout(context.Background(), evalTimeout)
			res, err := sc.mgr.Eval(ctx, j.eval.shader, j.eval.code)
			cancel()
			j.eval.audit()
			switch {
			case err != nil:
				sc.logger.Warn("scheduled eval failed", "job", j.id, "user", j.actor.Name(),
					"shader", j.eval.shader, "err", err)
			case !res.OK:
				sc.logger.Warn("scheduled eval threw", "job", j.id, "user", j.actor.Name(),
					"shader", j.eval.shader, "err", res.Value)
			}
		}
	}
}
