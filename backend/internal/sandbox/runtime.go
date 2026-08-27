// Package sandbox implements the v8go-embedded shader sandbox: the process
// that ferries light state between stdin, the shader's update(), and stdout
// (§5, §7). All V8 calls happen on a single goroutine (the tick loop); Go
// workers only deliver results to it over channels, since V8 isolates are not
// thread-safe. This package links V8 and is consumed only by cmd/sandbox, so
// the orchestrator binary stays free of V8.
package sandbox

import (
	"bufio"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"arclamp/internal/codec"
	"arclamp/internal/state"

	v8 "github.com/tommie/v8go"
)

// Tunables (§5.2, §5.4).
const (
	TickInterval   = 10 * time.Millisecond
	UpdateDeadline = 100 * time.Millisecond
	HeartbeatEvery = time.Second
	// idlePoll is the sandbox's idle wake granularity between master beats.
	// The orchestrator sends a STATE beat every pumpInterval; a short poll
	// captures each beat within ~1ms of arrival (so render cadence tracks the
	// master rather than a drifting local clock) while still letting timers
	// and the STATUS heartbeat run between beats.
	idlePoll = time.Millisecond
)

// Runner is the sandbox process. All V8 access happens on the Run loop.
type Runner struct {
	in    *bufio.Reader
	out   io.Writer
	outMu sync.Mutex

	iso *v8.Isolate
	ctx *v8.Context

	layoutMu sync.RWMutex
	layout   *state.Layout

	scriptCh chan []byte
	stateCh  chan *state.State
	fetchCh  chan fetchResult

	updateFn *v8.Function
	failed   bool

	latest *state.State

	timers    map[int64]*timerEntry
	nextTimer int64
	pending   map[int64]*v8.PromiseResolver
	fetchSeq  atomic.Int64

	tickRunning  atomic.Bool
	tickDeadline atomic.Int64
	watchStop    chan struct{}

	// stdinDone is closed by readLoop when stdin hits EOF, signalling Run to
	// wind down so the orchestrator's graceful stop quits the process instead
	// of degrading to SIGKILL (§8.4).
	stdinDone chan struct{}
	// terminated is closed when v8go terminates execution (update watchdog or
	// the hard heap cap), poisoning the isolate. Run must wind down and let the
	// orchestrator respawn a clean process instead of hanging on the
	// now-unusable isolate (clean#30).
	terminated chan struct{}

	startTime time.Time
}

type timerEntry struct {
	id     int64
	at     time.Time
	period time.Duration // 0 = one-shot
	fn     *v8.Function
}

type fetchResult struct {
	id     int64
	status int
	body   string
	errMsg string
}

// New creates a runner bound to stdin/stdout. The prelude + script arrive
// already concatenated on SET_SCRIPT.
func New(in io.Reader, out io.Writer) (*Runner, error) {
	r := &Runner{
		in:         bufio.NewReader(in),
		out:        out,
		scriptCh:   make(chan []byte, 1),
		stateCh:    make(chan *state.State, 1),
		fetchCh:    make(chan fetchResult, 64),
		timers:     map[int64]*timerEntry{},
		pending:    map[int64]*v8.PromiseResolver{},
		startTime:  time.Now(),
		watchStop:  make(chan struct{}),
		stdinDone:  make(chan struct{}),
		terminated: make(chan struct{}),
	}
	// Pi-sized heap constraints: most shaders are tiny, so cap the initial heap
	// at 1 MiB (V8 GCs early and the nursery stays small instead of growing to
	// 32 MiB of committed-but-idle pages) and the hard max at 64 MiB. v8go maps
	// the hard limit to TerminateExecution (clean#30: process exits, worker
	// respawns) rather than an in-process abort, so a shader that genuinely
	// needs more memory fails loudly and respawns instead of corrupting
	// anything.
	r.iso = v8.NewIsolate(v8.WithResourceConstraints(1<<20, 64<<20))
	global := v8.NewObjectTemplate(r.iso)
	r.bindGlobals(global)
	r.ctx = v8.NewContext(r.iso, global)
	return r, nil
}

// Run drives the sandbox until stdin closes. Single-V8-thread loop.
func (r *Runner) Run() error {
	// Close the isolate only after the context: v8go's Context.Close frees a
	// handle owned by the isolate, so disposing the isolate first corrupts it.
	defer r.iso.Dispose()
	defer r.ctx.Close()

	if err := r.writeOut(codec.TypeHello, codec.HelloPayload()); err != nil {
		return err
	}
	go r.readLoop()

	// One persistent watchdog goroutine owning a single timer, instead of a
	// goroutine + time.After per 10 ms tick (§5.4).
	go r.watchLoop()
	defer close(r.watchStop)

	lastBeat := time.Now()
	var latencyMS, latCount int64

	for {
		select {
		case <-r.stdinDone:
			return nil // stdin closed → process winds down (§8.4)
		case <-r.terminated:
			return nil // isolate poisoned → respawn a clean process
		default:
		}
		// Master-beat model: rendering is edge-triggered on STATE arrival — the
		// orchestrator sends one STATE per pump beat, so update() runs at master
		// cadence with all sandboxes phase-locked, instead of each process
		// re-running on its own free-running clock. A state that arrives while
		// update() is running coalesces in stateCh (cap 1, latest wins): a slow
		// shader drops beats for its own lights only, never stalling anyone.
		var beat bool
		select {
		case raw := <-r.scriptCh:
			r.applyScript(raw)
			beat = true // render promptly after a (re)load
		case st := <-r.stateCh:
			r.latest = st
			beat = true
		case fr := <-r.fetchCh:
			r.resolveFetch(fr)
		default:
		}

		now := time.Now()
		r.runDueTimers(now)

		if beat && r.updateFn != nil && !r.failed && r.latest != nil {
			t0 := time.Now()
			r.tick(now)
			latencyMS += int64(time.Since(t0) / time.Millisecond)
			latCount++
		}

		r.ctx.PerformMicrotaskCheckpoint()

		if now.Sub(lastBeat) >= HeartbeatEvery {
			up := uint32(now.Sub(r.startTime) / time.Second)
			avg := uint16(0)
			if latCount > 0 {
				avg = uint16(latencyMS / latCount)
			}
			_ = r.writeOut(codec.TypeStatus, codec.StatusPayload(up, avg, 0))
			lastBeat = now
			latencyMS, latCount = 0, 0
		}

		// Pace by beat arrival: idle-poll briefly between beats (timers and
		// heartbeat still get serviced) so each STATE is rendered within ~1ms
		// of arrival and cadence tracks the master's beats.
		time.Sleep(idlePoll)
	}
}

// readLoop reads wire frames from stdin; never touches V8.
func (r *Runner) readLoop() {
	for {
		fr, err := codec.ReadFrame(r.in)
		if err != nil {
			close(r.stdinDone)
			return
		}
		switch fr.Type {
		case codec.TypeSetLayout:
			var cfg state.Config
			if err := json.Unmarshal(fr.Payload, &cfg); err != nil {
				_ = r.writeOut(codec.TypeError, []byte(err.Error()))
				continue
			}
			r.layoutMu.Lock()
			r.layout = state.LayoutFromConfig(&cfg)
			r.layoutMu.Unlock()
		case codec.TypeSetScript:
			select {
			case r.scriptCh <- fr.Payload:
			default:
				<-r.scriptCh
				r.scriptCh <- fr.Payload
			}
		case codec.TypeState:
			r.layoutMu.RLock()
			layout := r.layout
			r.layoutMu.RUnlock()
			if layout == nil {
				continue
			}
			st, err := state.Unpack(fr.Payload, layout)
			if err != nil {
				r.logInfo("bad state frame: " + err.Error())
				continue
			}
			select {
			case r.stateCh <- st:
			default:
				<-r.stateCh
				r.stateCh <- st
			}
		}
	}
}

// applyScript compiles the SET_SCRIPT payload (prelude already prepended) on
// the live context, runs top-level setup, and binds `update`.
func (r *Runner) applyScript(raw []byte) {
	script, initial, ok := parseScriptPayload(raw)
	if !ok {
		r.failStatus("setup", fmt.Errorf("malformed SET_SCRIPT payload"))
		return
	}
	us, err := r.iso.CompileUnboundScript(string(script), ".prelude+shader.js", v8.CompileOptions{})
	if err != nil {
		r.failStatus("compile", err)
		return
	}
	if _, err := us.Run(r.ctx); err != nil {
		r.failStatus("setup", err)
		return
	}
	upVal, err := r.ctx.Global().Get("update")
	if err != nil || !upVal.IsFunction() {
		r.failStatus("setup", fmt.Errorf("update is not a function"))
		return
	}
	fn, err := upVal.AsFunction()
	if err != nil {
		r.failStatus("setup", err)
		return
	}
	r.updateFn = fn
	r.failed = false
	// Optional initial_state (§7.2) seeds a freshly spawned shader with the
	// current scene so it can run before its first STATE frame arrives.
	// Layout is read under the lock: readLoop publishes SET_LAYOUT on another
	// goroutine.
	r.layoutMu.RLock()
	layout := r.layout
	r.layoutMu.RUnlock()
	if initial != nil && layout != nil {
		if st, err := state.Unpack(initial, layout); err == nil {
			state.Complete(st, layout)
			r.latest = st
		}
	}
	r.logInfo("shader loaded")
}

// parseScriptPayload decodes the §7.2 SET_SCRIPT payload: shader_id (u32 LE),
// script string (u32 LE inner length-prefix), and an optional initial_state
// (u8 presence flag + u32 length-prefixed §7.3-packed state). Returns the
// script and the packed initial state (nil when absent).
func parseScriptPayload(b []byte) (script, initial []byte, ok bool) {
	if len(b) < 9 {
		return nil, nil, false
	}
	sl := int(binary.LittleEndian.Uint32(b[4:8]))
	off := 8
	if off+sl > len(b) {
		return nil, nil, false
	}
	script = b[off : off+sl]
	off += sl
	if off >= len(b) {
		return nil, nil, false
	}
	if b[off] == 0 {
		return script, nil, true
	}
	off++
	if off+4 > len(b) {
		return nil, nil, false
	}
	il := int(binary.LittleEndian.Uint32(b[off:]))
	off += 4
	if off+il > len(b) {
		return nil, nil, false
	}
	return script, b[off : off+il], true
}

func (r *Runner) failStatus(kind string, err error) {
	r.updateFn = nil
	r.failed = true
	r.logErrorf("shader %s error: %v", kind, err)
	_ = r.writeOut(codec.TypeError, []byte(err.Error()))
}

func (r *Runner) logInfo(msg string) { _ = r.writeOut(codec.TypeLog, []byte(msg)) }

func (r *Runner) logErrorf(f string, a ...any) {
	_ = r.writeOut(codec.TypeLog, []byte(fmt.Sprintf(f, a...)))
}

// watchLoop terminates an update() that exceeds UpdateDeadline. It owns a
// single timer of its own and reads the current deadline from an atomic the
// Run loop publishes, so no Stop/Reset ever races a concurrent receive
// (the old shared tickTimer violated the go time.Timer contract). It shares
// the isolate with the Run loop, which is the one safe pattern for
// TerminateExecution (stop-via-deadline is an out-of-band interrupt; normal
// V8 calls stay on the Run goroutine).
func (r *Runner) watchLoop() {
	// This goroutine owns t exclusively; the Run loop only publishes the
	// deadline and tickRunning atoms. Owning the timer means Stop/Reset never
	// race a concurrent channel receive — the shared-timer contract violation
	// that could drop a watchdog arm on a genuinely hung update().
	t := time.NewTimer(UpdateDeadline)
	if !t.Stop() {
		select {
		case <-t.C:
		default:
		}
	}
	defer t.Stop()
	for {
		var wait time.Duration
		if r.tickRunning.Load() {
			wait = time.Until(time.Unix(0, r.tickDeadline.Load()))
			if wait <= 0 {
				r.iso.TerminateExecution()
				wait = time.Millisecond // update() should unwind shortly
			}
		} else {
			wait = UpdateDeadline // idle poll; cheap 10 Hz wake
		}
		if !t.Stop() {
			select {
			case <-t.C:
			default:
			}
		}
		t.Reset(wait)
		select {
		case <-r.watchStop:
			return
		case <-t.C:
		}
	}
}

// tick runs one update() and writes the resulting STATE frame (§5.2).
func (r *Runner) tick(now time.Time) {
	r.layoutMu.RLock()
	layout := r.layout
	r.layoutMu.RUnlock()
	input := r.latest
	if layout == nil || input == nil {
		return
	}
	curMS := now.UnixMilli()
	initMS := input.InitialTime
	if initMS == 0 {
		initMS = curMS
	}
	j, _ := json.Marshal(input.ToJSObject(layout))
	prevVal, err := v8.JSONParse(r.ctx, string(j))
	if err != nil {
		r.updateFailure(err)
		return
	}
	// Every v8.Value created here is a host-created local handle that v8go does
	// NOT garbage-collect (no finalizer); each must be explicitly Released or it
	// leaks into the V8 heap. At 100 ticks/s, a leaked handle per tick drives
	// the isolate up to the hard heap cap (128 MB) in minutes, at which point
	// v8go Terminates execution and the sandbox dies (the original freeze).
	defer prevVal.Release()
	// Timestamps travel as JS Numbers (float64) — exact below 2^53 — because
	// BigInts are not serializable by JSON.stringify.
	curVal, _ := v8.NewValue(r.iso, float64(curMS))
	defer curVal.Release()
	initVal, _ := v8.NewValue(r.iso, float64(initMS))
	defer initVal.Release()

	r.tickRunning.Store(true)
	r.tickDeadline.Store(time.Now().Add(UpdateDeadline).UnixNano())
	resVal, err := r.updateFn.Call(r.ctx.Global(), prevVal, curVal, initVal)
	r.tickRunning.Store(false)
	if err != nil {
		r.updateFailure(err)
		return
	}
	if resVal.IsUndefined() || resVal.IsNull() {
		resVal.Release()
		r.updateFailure(fmt.Errorf("update returned %s", resVal.TypeOf()))
		return
	}
	defer resVal.Release()

	outJSON, err := v8.JSONStringify(r.ctx, resVal)
	if err != nil {
		r.updateFailure(err)
		return
	}
	var out updateResult
	if err := json.Unmarshal([]byte(outJSON), &out); err != nil {
		r.updateFailure(fmt.Errorf("update returned non-state: %w", err))
		return
	}
	// update() no longer emits initial_time: the sandbox stamps the output
	// with the input's timestamp, so shaders cannot corrupt it and it survives
	// the pipeline by construction (§7.4).
	st := &state.State{InitialTime: initMS}
	for _, l := range out.Lights {
		ls := state.LightState{ID: l.ID, Channels: map[string]uint8{}}
		for name, v := range l.Channels {
			ls.Channels[name] = uint8(clamp8(v))
		}
		st.Lights = append(st.Lights, ls)
	}
	packed, err := state.Pack(st, layout)
	if err != nil {
		r.updateFailure(err)
		return
	}
	_ = r.writeOut(codec.TypeStateResp, packed)
}

type updateResult struct {
	Lights []updateLight `json:"lights"`
}
type updateLight struct {
	ID       int            `json:"id"`
	Channels map[string]int `json:"channels"`
}

// clamp8 bounds an update() channel value to the 8-bit channel range, so a
// shader returning an out-of-range value degrades gracefully instead of
// failing the whole tick.
func clamp8(v int) int {
	if v < 0 {
		return 0
	}
	if v > 255 {
		return 255
	}
	return v
}

func (r *Runner) updateFailure(err error) {
	r.logErrorf("update error: %v", err)
	_ = r.writeOut(codec.TypeError, []byte(err.Error()))
	r.failed = true
	if msg := err.Error(); strings.HasPrefix(msg, "ExecutionTerminated") || r.iso.IsExecutionTerminating() {
		// v8go terminated execution (watchdog deadline or the hard heap cap);
		// the isolate is poisoned and must not be reused (clean#30). Signal Run
		// to wind down so the orchestrator respawns a fresh process rather than
		// hanging on the dead isolate.
		select {
		case <-r.terminated:
		default:
			close(r.terminated)
		}
	}
}

// --- timers (V8 thread only) ---

func (r *Runner) scheduleTimer(period time.Duration, fn *v8.Function) int64 {
	r.nextTimer++
	id := r.nextTimer
	r.timers[id] = &timerEntry{id: id, at: time.Now().Add(period), period: period, fn: fn}
	return id
}

func (r *Runner) runDueTimers(now time.Time) {
	for id, t := range r.timers {
		if now.Before(t.at) {
			continue
		}
		// The returned v8.Value is a host handle v8go never auto-releases (see
		// tick()): leak it here and it accumulates for every timer fire too.
		if res, err := t.fn.Call(r.ctx.Global()); err == nil {
			res.Release()
		}
		if t.period > 0 {
			t.at = now.Add(t.period)
		} else {
			delete(r.timers, id)
		}
	}
	r.ctx.PerformMicrotaskCheckpoint()
}

func (r *Runner) clearTimer(id int64) { delete(r.timers, id) }

// --- fetch bridge ---

func (r *Runner) resolveFetch(fr fetchResult) {
	res := r.pending[fr.id]
	delete(r.pending, fr.id)
	if res == nil {
		return
	}
	if fr.errMsg != "" {
		errVal, _ := v8.NewValue(r.iso, fr.errMsg)
		res.Reject(errVal)
	} else {
		body, _ := json.Marshal(map[string]any{
			"status": fr.status,
			"ok":     fr.status >= 200 && fr.status < 300,
			"body":   fr.body,
		})
		obj, err := v8.JSONParse(r.ctx, string(body))
		if err == nil {
			res.Resolve(obj)
		}
	}
	r.ctx.PerformMicrotaskCheckpoint()
}

// fetchCallback starts an HTTP request on a worker and returns a promise;
// the result resolves on the V8 thread through fetchCh.
func (r *Runner) fetchCallback(info *v8.FunctionCallbackInfo) *v8.Value {
	ctx := info.Context()
	args := info.Args()
	if len(args) == 0 || !args[0].IsString() {
		return r.rejectPromise(ctx, "fetch: url argument required")
	}
	url := args[0].String()
	method := "GET"
	var body string
	var headerMap map[string]string
	if len(args) > 1 && args[1].IsObject() {
		o := args[1].Object()
		if mv, err := o.Get("method"); err == nil && !mv.IsUndefined() {
			method = mv.String()
		}
		if bv, err := o.Get("body"); err == nil && !bv.IsUndefined() {
			body = bv.String()
		}
		if hv, err := o.Get("headers"); err == nil && !hv.IsUndefined() {
			if hv.IsObject() {
				// Direct __arclamp_fetch callers may pass a headers object.
				if j, err := v8.JSONStringify(ctx, hv); err == nil {
					_ = json.Unmarshal([]byte(j), &headerMap)
				}
			} else if hv.IsString() {
				// The prelude fetch() forwards headers as a JSON string.
				_ = json.Unmarshal([]byte(hv.String()), &headerMap)
			}
		}
	}
	res, err := v8.NewPromiseResolver(ctx)
	if err != nil {
		return nil
	}
	id := r.fetchSeq.Add(1)
	r.pending[id] = res
	client := &http.Client{Timeout: 5 * time.Second}
	go func(id int64) {
		req, err := http.NewRequest(method, url, strings.NewReader(body))
		fr := fetchResult{id: id}
		if err != nil {
			fr.errMsg = err.Error()
			r.fetchCh <- fr
			return
		}
		for k, v := range headerMap {
			req.Header.Set(k, v)
		}
		resp, err := client.Do(req)
		if err != nil {
			fr.errMsg = err.Error()
			r.fetchCh <- fr
			return
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		fr.status = resp.StatusCode
		fr.body = string(b)
		r.fetchCh <- fr
	}(id)
	return res.GetPromise().Value
}

func (r *Runner) rejectPromise(ctx *v8.Context, msg string) *v8.Value {
	res, _ := v8.NewPromiseResolver(ctx)
	errVal, _ := v8.NewValue(ctx.Isolate(), msg)
	res.Reject(errVal)
	return res.GetPromise().Value
}

// --- global bindings ---

func (r *Runner) bindGlobals(global *v8.ObjectTemplate) {
	iso := r.iso

	global.Set("__arclamp_fetch", v8.NewFunctionTemplate(iso, r.fetchCallback), v8.ReadOnly)
	global.Set("__arclamp_log", v8.NewFunctionTemplate(iso, r.logCallback), v8.ReadOnly)
	global.Set("setTimeout", v8.NewFunctionTemplate(iso, r.setTimeoutCallback), v8.ReadOnly)
	global.Set("setInterval", v8.NewFunctionTemplate(iso, r.setIntervalCallback), v8.ReadOnly)
	clearTpl := v8.NewFunctionTemplate(iso, r.clearCallback)
	global.Set("clearTimeout", clearTpl, v8.ReadOnly)
	global.Set("clearInterval", clearTpl, v8.ReadOnly)
}

func (r *Runner) logCallback(info *v8.FunctionCallbackInfo) *v8.Value {
	var parts []string
	for _, a := range info.Args() {
		parts = append(parts, a.String())
	}
	r.logInfo(strings.Join(parts, " "))
	return nil
}

func (r *Runner) setTimeoutCallback(info *v8.FunctionCallbackInfo) *v8.Value {
	return r.timerCallback(info, false)
}
func (r *Runner) setIntervalCallback(info *v8.FunctionCallbackInfo) *v8.Value {
	return r.timerCallback(info, true)
}
func (r *Runner) timerCallback(info *v8.FunctionCallbackInfo, interval bool) *v8.Value {
	args := info.Args()
	if len(args) < 2 || !args[0].IsFunction() {
		return nil
	}
	fn, _ := args[0].AsFunction()
	ms := args[1].Integer()
	delay := time.Duration(ms) * time.Millisecond
	id := r.scheduleTimer(delay, fn)
	if interval {
		r.timers[id].period = delay
	}
	val, _ := v8.NewValue(r.iso, id)
	return val
}
func (r *Runner) clearCallback(info *v8.FunctionCallbackInfo) *v8.Value {
	args := info.Args()
	if len(args) > 0 && args[0].IsNumber() {
		r.clearTimer(args[0].Integer())
	}
	return nil
}

func writeFrame(w io.Writer, typ byte, payload []byte) error {
	return codec.WriteFrame(w, typ, payload)
}

// writeOut emits one frame on r.out. Both the Run loop and readLoop write to
// r.out, and codec.WriteFrame does two separate writes (head, then payload), so
// all outbound frames must go through this mutex or they can interleave and
// desync the orchestrator's strict length-prefixed read.
func (r *Runner) writeOut(typ byte, payload []byte) error {
	r.outMu.Lock()
	defer r.outMu.Unlock()
	return writeFrame(r.out, typ, payload)
}
