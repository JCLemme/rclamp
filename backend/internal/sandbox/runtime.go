// Package sandbox implements the v8go-embedded shader sandbox: the process
// that ferries light state between stdin, the shader's update(), and stdout
// (§5, §7). All V8 calls happen on a single goroutine (the tick loop); Go
// workers only deliver results to it over channels, since V8 isolates are not
// thread-safe. This package links V8 and is consumed only by cmd/sandbox, so
// the orchestrator binary stays free of V8.
package sandbox

import (
	"bufio"
	"bytes"
	"container/heap"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"arclamp/internal/codec"
	"arclamp/internal/state"

	v8 "github.com/tommie/v8go"
)

// Tunables (§5.2, §5.4).
const (
	UpdateDeadline = 100 * time.Millisecond
	// SetupDeadline bounds top-level script execution (applyScript), which the
	// watchdog would otherwise not cover: a shader whose prelude+setup loops
	// forever must be terminated and respawned like any other hang.
	SetupDeadline = 100 * time.Millisecond
	// FetchTimeout bounds connecting and waiting for a fetch's response
	// headers. A body has no deadline: it streams for as long as the shader
	// reads it, and TCP keepalives notice a peer that has gone (fetchClient).
	FetchTimeout = 30 * time.Second
	HeartbeatEvery = time.Second
	// EvalDeadline bounds one EVAL (POST /v1/shader/{id}/eval). Same budget
	// as update(): a runaway statement is terminated like a hung tick, which
	// poisons the isolate and respawns the process.
	EvalDeadline = 100 * time.Millisecond
	// evalQueue caps EVAL requests waiting for the Run loop; past it readLoop
	// answers busy at once instead of buffering without bound.
	evalQueue = 16
	// MaxEvalResult caps the EVAL_RESP message. A result near the 16 MiB frame
	// cap would make the orchestrator's ReadFrame fail and drop the pipe.
	MaxEvalResult = 64 << 10
	// idlePoll is the longest the Run loop idles between passes. Input wakes
	// it at once (idleWake); the poll is for timers, streaming bodies and the
	// STATUS heartbeat, which run between renders.
	idlePoll = time.Millisecond
)

// Runner is the sandbox process. All V8 access happens on the Run loop.
type Runner struct {
	in    *bufio.Reader
	out   io.Writer
	outMu sync.Mutex

	iso *v8.Isolate
	ctx *v8.Context
	// global is the context's global object, fetched once: every
	// ctx.Global() call makes a fresh handle.
	global *v8.Object

	// v8go keeps every handle it hands Go (a bridge call's this, its args
	// and its return value; anything Go creates or Gets) alive until it is
	// Released or the context closes, and the context lives as long as the
	// process. Handles nothing keeps go on retired, and releaseRetired frees
	// them at the end of each Run pass: late enough that V8 has already
	// copied a bridge's return value out of its handle.
	retired []*v8.Value
	// passHook, when set (tests only), runs on the V8 thread at the end of
	// every Run pass, after releaseRetired.
	passHook func()
	// jsDeadline, when set (tests only), is the watchdog's deadline for every
	// run of JS, in place of SetupDeadline, UpdateDeadline and EvalDeadline.
	jsDeadline time.Duration
	// typeErrorCtor is the context's own TypeError, fetched before any shader
	// runs: bridges throw errors made with it (typeError).
	typeErrorCtor *v8.Function

	layoutMu sync.RWMutex
	layout   *state.Layout

	scriptCh chan []byte
	stateCh  chan stateIn
	fetchCh  chan fetchResult
	evalCh   chan evalReq

	// readSeq numbers the frames readLoop reads, in wire order (readLoop
	// only). An EVAL and a RENDER arrive on separate channels, so the Run
	// loop's select can't tell which came first; their numbers can.
	// evalHeld are evals taken off evalCh that were read after a render
	// that was run first: they run next, in order (Run loop only).
	readSeq  uint64
	evalHeld []evalReq

	updateFn *v8.Function
	failed   bool

	// Channel values update() returned that weren't numbers (NaN, Infinity,
	// null, strings, ...): dropped, and reported at most once per
	// badValueEvery so a broken shader can't flood the log at 100 Hz.
	badValues   int
	badValueLog time.Time

	latest *state.State
	// frameMS is the frame the latest input is to be rendered for (a RENDER),
	// in ms; 0 for a plain STATE or a reload's own render, which render for
	// now.
	frameMS int64

	// timers is a FIFO priority queue: entries ordered by (at, id), so
	// co-due timers fire in scheduling order, not Go-map iteration order
	// (container/heap is deliberately used instead of a map scan).
	timers timerHeap
	// timerIdx finds a pending timer by id for clearTimeout; the entry's own
	// index (which timerHeap keeps current as entries move) is where it is.
	timerIdx  map[int64]*timerEntry
	nextTimer int64
	// firing is the timer whose callback (or its microtasks) is running. It is
	// out of the heap meanwhile, so clearTimer finds it here instead.
	firing *timerEntry

	pending  map[int64]*v8.PromiseResolver // fetch resolvers by fetch id
	fetchSeq atomic.Int64
	// queued holds fetches waiting for one of maxOpenFetches to finish.
	queued []*fetchJob
	// inflight holds the cancel func of every open fetch (in flight, or with
	// a body the shader hasn't finished), so a script reload can cancel the
	// old script's requests. V8 thread only.
	inflight map[int64]context.CancelFunc
	// bodies maps fetch id → its response body (body.go), from the fetch
	// until the shader reads it to the end or cancels it (V8 thread only).
	// bodyWake carries wakes from the fetch workers.
	bodies   map[int64]*fetchBody
	bodyWake chan *fetchBody
	// uploads maps fetch id → its streamed request body (body.go), until the
	// platform ends it or the fetch finishes (V8 thread only). uploadWake
	// carries wakes from the fetch workers.
	uploads    map[int64]*fetchUpload
	uploadWake chan *fetchUpload
	// uploadNudge holds wakes the V8 thread itself has for the platform (an
	// upload's fetch has started, or finished), delivered with the others.
	uploadNudge []*fetchUpload
	// keepalive maps fetch id → its body's length, for the keepalive
	// requests not yet finished (V8 thread only).
	keepalive map[int64]int

	// udpSockets maps socket key -> live socket. Owned by the V8 thread
	// (bind/recv/send/close/closeAllUDP); the per-socket reader goroutine
	// only touches its own conn and ring and never this map (§5.3).
	udpSockets map[int64]*udpSocket
	udpSeq     atomic.Int64

	tickRunning  atomic.Bool
	tickDeadline atomic.Int64
	watchStop    chan struct{}
	// watchFired is set when watchLoop terminates execution. A terminated
	// microtask checkpoint returns no error, so this is how drainMicrotasks
	// learns the isolate is poisoned.
	watchFired atomic.Bool

	// stdinDone is closed by readLoop when stdin hits EOF, signalling Run to
	// wind down so the orchestrator's graceful stop quits the process instead
	// of degrading to SIGKILL (§8.4).
	stdinDone chan struct{}
	// terminated is closed when v8go terminates execution (update watchdog or
	// the hard heap cap), poisoning the isolate. Run must wind down and let the
	// orchestrator respawn a clean process instead of hanging on the
	// now-unusable isolate (clean#30).
	terminated chan struct{}
	// idleWake rouses the Run loop from its idle wait when readLoop has
	// queued something (cap 1, signalled without blocking): a RENDER is
	// rendered on arrival, not on the next idle poll, so a chain of shaders
	// isn't slowed a poll at every step.
	idleWake chan struct{}

	startTime time.Time
}

// timerEntry is one scheduled timer. `index` is maintained by timerHeap for
// heap.Remove.
type timerEntry struct {
	id     int64
	at     time.Time
	period time.Duration // 0 = one-shot
	fn     *v8.Function  // nil once released
	args   []*v8.Value   // extra args forwarded to the callback
	index  int
}

// timerHeap orders timers by (at, id): deterministic FIFO for equal due
// times, matching browser timer ordering instead of Go map iteration order.
type timerHeap []*timerEntry

func (h timerHeap) Len() int { return len(h) }
func (h timerHeap) Less(i, j int) bool {
	if h[i].at.Equal(h[j].at) {
		return h[i].id < h[j].id
	}
	return h[i].at.Before(h[j].at)
}
func (h timerHeap) Swap(i, j int) {
	h[i], h[j] = h[j], h[i]
	h[i].index = i
	h[j].index = j
}
func (h *timerHeap) Push(x any) {
	e := x.(*timerEntry)
	e.index = len(*h)
	*h = append(*h, e)
}
func (h *timerHeap) Pop() any {
	old := *h
	n := len(old)
	e := old[n-1]
	old[n-1] = nil
	e.index = -1
	*h = old[:n-1]
	return e
}

// fetchResult is a fetch's response head, or its failure before it. The body
// follows separately (r.bodies). headers are name, value, name, value, ...,
// as JS byte strings.
type fetchResult struct {
	id         int64
	status     int
	statusText string
	headers    []string
	errMsg     string
	aborted    bool
}

// New creates a runner bound to stdin/stdout. The prelude + script arrive
// already concatenated on SET_SCRIPT.
func New(in io.Reader, out io.Writer) (*Runner, error) {
	r := &Runner{
		in:         bufio.NewReader(in),
		out:        out,
		scriptCh:   make(chan []byte, 1),
		stateCh:    make(chan stateIn, 1),
		fetchCh:    make(chan fetchResult, 64),
		evalCh:     make(chan evalReq, evalQueue),
		timers:     timerHeap{},
		timerIdx:   map[int64]*timerEntry{},
		pending:    map[int64]*v8.PromiseResolver{},
		inflight:   map[int64]context.CancelFunc{},
		bodies:     map[int64]*fetchBody{},
		bodyWake:   make(chan *fetchBody, 2*maxOpenFetches),
		uploads:    map[int64]*fetchUpload{},
		keepalive:  map[int64]int{},
		uploadWake: make(chan *fetchUpload, 2*maxOpenFetches),
		udpSockets: map[int64]*udpSocket{},
		startTime:  time.Now(),
		watchStop:  make(chan struct{}),
		stdinDone:  make(chan struct{}),
		terminated: make(chan struct{}),
		idleWake:   make(chan struct{}, 1),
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
	r.global = r.ctx.Global()
	if tv, err := r.global.Get("TypeError"); err == nil && tv.IsFunction() {
		r.typeErrorCtor, _ = tv.AsFunction()
	}
	if err := r.loadWeb(); err != nil {
		r.ctx.Close()
		r.iso.Dispose()
		return nil, err
	}
	return r, nil
}

// bridge makes a Go callback into a JS function template whose per-call
// handles (this, every argument, the return value, a thrown TypeError) are
// retired. A callback that keeps an argument past the call can't use it;
// timerCallback retires by hand instead.
func (r *Runner) bridge(cb func(*v8.FunctionCallbackInfo) (*v8.Value, error)) *v8.FunctionTemplate {
	return v8.NewFunctionTemplateWithError(r.iso, func(info *v8.FunctionCallbackInfo) (*v8.Value, error) {
		v, err := cb(info)
		r.retireCall(info)
		r.retire(v)
		if e, ok := err.(*v8.Exception); ok {
			r.retire(e.Value)
		}
		return v, err
	})
}

// typeError is a TypeError for a bridge to throw, made by the context's own
// TypeError constructor: v8.NewTypeError makes one in v8go's internal
// context, which `e instanceof TypeError` in the shader rejects.
func (r *Runner) typeError(msg string) *v8.Exception {
	if r.typeErrorCtor != nil {
		m, _ := v8.NewValue(r.iso, msg)
		r.retire(m)
		if obj, err := r.typeErrorCtor.NewInstance(m); err == nil {
			return &v8.Exception{Value: obj.Value}
		}
	}
	return v8.NewTypeError(r.iso, msg)
}

// limit is the watchdog deadline for a run of JS whose usual deadline is d.
func (r *Runner) limit(d time.Duration) time.Duration {
	if r.jsDeadline > 0 {
		return r.jsDeadline
	}
	return d
}

// plain adapts a callback that can't throw to bridge's signature.
func plain(cb func(*v8.FunctionCallbackInfo) *v8.Value) func(*v8.FunctionCallbackInfo) (*v8.Value, error) {
	return func(info *v8.FunctionCallbackInfo) (*v8.Value, error) { return cb(info), nil }
}

// retire queues handles for release at the end of the Run pass. Each handle
// must be retired once and never used after the pass: a second Release frees
// v8go's wrapper twice.
func (r *Runner) retire(vs ...*v8.Value) {
	for _, v := range vs {
		// v8go's null and undefined are one shared handle per isolate:
		// releasing them would break every later use.
		if v != nil && v != v8.Null(r.iso) && v != v8.Undefined(r.iso) {
			r.retired = append(r.retired, v)
		}
	}
}

// retireCall retires the handles v8go made for one bridge call: this and every
// argument.
func (r *Runner) retireCall(info *v8.FunctionCallbackInfo) {
	r.retire(info.This().Value)
	r.retire(info.Args()...)
}

// get reads obj[key] and retires the handle it comes back in; nil when the
// read throws.
func (r *Runner) get(obj *v8.Object, key string) *v8.Value {
	v, err := obj.Get(key)
	if err != nil {
		return nil
	}
	r.retire(v)
	return v
}

// object is v.Object() with the new handle retired.
func (r *Runner) object(v *v8.Value) *v8.Object {
	o := v.Object()
	r.retire(o.Value)
	return o
}

// releaseRetired frees every retired handle. V8 thread only, outside any JS
// call.
func (r *Runner) releaseRetired() {
	for i, v := range r.retired {
		v.Release()
		r.retired[i] = nil
	}
	r.retired = r.retired[:0]
}

// Run drives the sandbox until stdin closes. Single-V8-thread loop.
func (r *Runner) Run() error {
	// Close the isolate only after the context: v8go's Context.Close frees a
	// handle owned by the isolate, so disposing the isolate first corrupts it.
	defer r.iso.Dispose()
	defer r.ctx.Close()
	// Close shader sockets before the isolate goes away; the kernel frees
	// the fds on process exit regardless, but the SOCKETS report keeps the
	// orchestrator's cached `ports` honest during graceful teardown.
	defer r.closeAllUDP()
	defer r.closeAllFetches()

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
	idle := time.NewTimer(idlePoll)
	defer idle.Stop()

	for {
		select {
		case <-r.stdinDone:
			return nil // stdin closed → process winds down (§8.4)
		case <-r.terminated:
			return nil // isolate poisoned → respawn a clean process
		default:
		}
		// Rendering is edge-triggered on input arrival: the orchestrator's
		// chain sends a RENDER when it's this shader's turn in a frame (scene,
		// chain.go), so update() runs on the frame clock, not on a free-running
		// one of its own. An input that arrives while update() is running
		// coalesces in stateCh (cap 1, latest wins).
		var beat bool
		select {
		case raw := <-r.scriptCh:
			r.applyScript(raw)
			beat = true // render promptly after a (re)load
		case in := <-r.stateCh:
			// Evals read before this render run before it: one scheduled
			// for a frame is written ahead of that frame's RENDER (§10.1).
			if r.runEvalsBefore(in.seq) {
				beat = true
			}
			r.latest, r.frameMS = in.st, in.frameMS
			beat = true
		case fr := <-r.fetchCh:
			r.resolveFetch(fr)
		case ev := <-r.evalCh:
			r.evalHeld = append(r.evalHeld, ev)
			if r.runHeldEvals() {
				beat = true
			}
		default:
		}
		// Every pass, like the timers: bodies stream between beats.
		r.deliverWakes()

		now := time.Now()
		// Unconditional, every loop pass: timers fire on the loop's own ~1 ms
		// cadence, never deferred until a STATE beat arrives.
		r.runDueTimers(now)

		if beat && r.updateFn != nil && !r.failed && r.latest != nil {
			t0 := time.Now()
			r.tick(now)
			latencyMS += int64(time.Since(t0) / time.Millisecond)
			latCount++
		}
		// Evals read after the render just run, now it's done. (A script
		// they bring in renders with the next RENDER, a frame away.)
		if len(r.evalHeld) > 0 {
			r.runHeldEvals()
		}

		r.drainMicrotasks(nil)
		r.releaseRetired()
		if r.passHook != nil {
			r.passHook()
		}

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

		// Idle until readLoop queues something (a RENDER is rendered on
		// arrival), or idlePoll passes: timers, streaming bodies and the
		// heartbeat are serviced at least that often.
		idle.Reset(idlePoll)
		select {
		case <-r.idleWake:
		case <-idle.C:
		case <-r.stdinDone:
		case <-r.terminated:
		}
	}
}

// poke wakes the Run loop from its idle wait, if it isn't awake already.
func (r *Runner) poke() {
	select {
	case r.idleWake <- struct{}{}:
	default:
	}
}

// stateIn is an input to render: from a STATE (frameMS 0, rendered for now)
// or a RENDER (rendered for the frame frameMS, ms since the Unix epoch).
type stateIn struct {
	st      *state.State
	frameMS int64
	seq     uint64 // where it was read (readSeq)
}

// readLoop reads wire frames from stdin; never touches V8.
func (r *Runner) readLoop() {
	for {
		fr, err := codec.ReadFrame(r.in)
		if err != nil {
			close(r.stdinDone)
			return
		}
		r.readSeq++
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
		case codec.TypeState, codec.TypeRender:
			r.layoutMu.RLock()
			layout := r.layout
			r.layoutMu.RUnlock()
			if layout == nil {
				continue
			}
			in := stateIn{seq: r.readSeq}
			packed := fr.Payload
			if fr.Type == codec.TypeRender {
				var err error
				if in.frameMS, packed, err = codec.ParseRender(fr.Payload); err != nil {
					r.logInfo("bad render frame: " + err.Error())
					continue
				}
			}
			st, err := state.Unpack(packed, layout)
			if err != nil {
				r.logInfo("bad state frame: " + err.Error())
				continue
			}
			in.st = st
			select {
			case r.stateCh <- in:
			default:
				<-r.stateCh
				r.stateCh <- in
			}
		case codec.TypeEval:
			id, code, err := codec.ParseEval(fr.Payload)
			if err != nil {
				r.logInfo("bad eval frame: " + err.Error())
				continue
			}
			select {
			case r.evalCh <- evalReq{id: id, code: code, seq: r.readSeq}:
			default:
				_ = r.writeOut(codec.TypeEvalResp, codec.EvalRespPayload(id, codec.EvalBusy, "sandbox eval queue full"))
			}
		}
		r.poke()
	}
}

// applyScript compiles the SET_SCRIPT payload (prelude already prepended) on
// the live context, runs top-level setup, and binds `update`.
func (r *Runner) applyScript(raw []byte) {
	// Fresh socket world per script execution: close whatever the previous
	// script bound so a hot reload re-runs setup and re-binds idempotently
	// instead of double-binding (EADDRINUSE on the second bind).
	r.closeAllUDP()
	// Likewise its timers and fetches: none of the old script's code may run
	// once the new one is in.
	r.dropAsync()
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
	// Top-level setup is watchdog-covered too: a shader that hangs in
	// prelude+setup gets terminated instead of wedging the process.
	r.tickRunning.Store(true)
	r.tickDeadline.Store(time.Now().Add(r.limit(SetupDeadline)).UnixNano())
	res, err := us.Run(r.ctx)
	r.tickRunning.Store(false)
	r.retire(res)
	if err != nil {
		r.failStatus("setup", err)
		return
	}
	upVal, err := r.global.Get("update")
	if err != nil || !upVal.IsFunction() {
		r.retire(upVal)
		r.failStatus("setup", fmt.Errorf("update is not a function"))
		return
	}
	fn, err := upVal.AsFunction()
	if err != nil {
		r.retire(upVal)
		r.failStatus("setup", err)
		return
	}
	r.setUpdate(fn)
	r.failed = false
	// The render a load makes at once keeps frameMS: a RENDER that arrived
	// while the script was loading is the frame the orchestrator is waiting
	// on, and that render is its answer.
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
	_ = r.writeOut(codec.TypeLoaded, codec.LoadedPayload(codec.LoadedOK, ""))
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

// setUpdate installs the update function, releasing the handle of the one it
// replaces (a reload or a failed setup would otherwise leak it).
func (r *Runner) setUpdate(fn *v8.Function) {
	if r.updateFn != nil {
		r.updateFn.Release()
	}
	r.updateFn = fn
}

// failStatus reports a script that didn't load (kind "compile" or "setup"):
// ERROR first, so the orchestrator has marked the shader errored before the
// LOADED that follows says why.
func (r *Runner) failStatus(kind string, err error) {
	r.setUpdate(nil)
	r.failed = true
	r.logErrorf("shader %s error: %v", kind, err)
	_ = r.writeOut(codec.TypeError, []byte(err.Error()))
	outcome := uint8(codec.LoadedSetup)
	if kind == "compile" {
		outcome = codec.LoadedCompile
	}
	_ = r.writeOut(codec.TypeLoaded, codec.LoadedPayload(outcome, err.Error()))
}

func (r *Runner) logInfo(msg string) { _ = r.writeOut(codec.TypeLog, []byte(msg)) }

func (r *Runner) logErrorf(f string, a ...any) {
	_ = r.writeOut(codec.TypeLog, []byte(fmt.Sprintf(f, a...)))
}

// watchLoop terminates any V8 execution that exceeds the armed deadline
// (update(), a timer callback, top-level setup, or a microtask checkpoint),
// and records that it did in watchFired. It owns a single timer of
// its own and reads the current deadline from an atomic the Run loop
// publishes, so no Stop/Reset ever races a concurrent receive (the old shared
// tickTimer violated the go time.Timer contract). It shares the isolate with
// the Run loop, which is the one safe pattern for TerminateExecution
// (stop-via-deadline is an out-of-band interrupt; normal V8 calls stay on the
// Run goroutine).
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
				r.watchFired.Store(true)
				r.iso.TerminateExecution()
				wait = time.Millisecond // execution should unwind shortly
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
	// A RENDER is for its frame: update() is told that frame's time, and the
	// output is stamped with it, whenever the input below was made.
	curMS := now.UnixMilli()
	if r.frameMS != 0 {
		curMS = r.frameMS
	}
	initMS := input.InitialTime
	if initMS == 0 {
		initMS = curMS
	}
	stampMS := initMS
	if r.frameMS != 0 {
		stampMS = r.frameMS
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
	r.tickDeadline.Store(time.Now().Add(r.limit(UpdateDeadline)).UnixNano())
	resVal, err := r.updateFn.Call(r.global, prevVal, curVal, initVal)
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
	// with the input's timestamp (a RENDER's, its frame's), so shaders cannot
	// corrupt it and it survives the pipeline by construction (§7.4).
	st := &state.State{InitialTime: stampMS}
	for _, l := range out.Lights {
		ls := state.LightState{ID: l.ID, Channels: map[string]float32{}}
		for name, raw := range l.Channels {
			v, ok := channelValue(raw)
			if !ok {
				// As if the shader hadn't set it: the channel keeps the value
				// from below.
				r.noteBadValue(l.ID, name, raw)
				continue
			}
			ls.Channels[name] = v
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
	ID       int                        `json:"id"`
	Channels map[string]json.RawMessage `json:"channels"`
}

// channelValue reads one update() channel value. Any finite number that fits
// a float32 is kept as is, in or out of the channel's usual range (§7.4);
// anything else isn't a value. JSON.stringify writes NaN and ±Infinity as
// null, so they land here too.
func channelValue(raw json.RawMessage) (float32, bool) {
	// Unmarshal treats null as "leave f alone", which would read it as 0.
	if strings.TrimSpace(string(raw)) == "null" {
		return 0, false
	}
	var f float64
	if err := json.Unmarshal(raw, &f); err != nil {
		return 0, false
	}
	v := float32(f)
	if math.IsInf(float64(v), 0) {
		return 0, false // too big for a float32
	}
	return v, true
}

const badValueEvery = time.Second

// noteBadValue reports a dropped channel value: the first right away, then at
// most one summary per badValueEvery.
func (r *Runner) noteBadValue(id int, name string, raw json.RawMessage) {
	r.badValues++
	if now := time.Now(); now.Sub(r.badValueLog) >= badValueEvery {
		what := string(raw)
		if strings.TrimSpace(what) == "null" {
			what = "NaN, Infinity or null"
		}
		r.logErrorf("update(): light %d channel %q is %s, not a number; ignored (%d ignored since the last warning)",
			id, name, what, r.badValues)
		r.badValues = 0
		r.badValueLog = now
	}
}

func (r *Runner) updateFailure(err error) {
	r.logErrorf("update error: %v", err)
	_ = r.writeOut(codec.TypeError, []byte(err.Error()))
	r.failed = true
	r.poisonIfTerminated(err)
}

// poisonIfTerminated signals Run to wind down when v8go terminated execution
// (watchdog deadline or the hard heap cap): the isolate is poisoned and must
// not be reused (clean#30), so the orchestrator respawns a fresh process
// rather than hanging on the dead isolate.
func (r *Runner) poisonIfTerminated(err error) {
	if msg := err.Error(); strings.HasPrefix(msg, "ExecutionTerminated") || r.iso.IsExecutionTerminating() {
		r.poison()
	}
}

// poison signals Run to wind down so the orchestrator respawns the process.
func (r *Runner) poison() {
	select {
	case <-r.terminated:
	default:
		close(r.terminated)
	}
}

func (r *Runner) poisoned() bool {
	select {
	case <-r.terminated:
		return true
	default:
		return false
	}
}

// drainMicrotasks runs settle (nil, or a promise Resolve/Reject from the
// loop) and then the queued promise continuations (.then callbacks, code
// after an await), all under the watchdog: they're shader code as much as
// update() is, and unarmed, one that never returned spun the Run loop until
// the orchestrator gave up on the heartbeat. settle belongs inside: under
// V8's default microtask policy the continuations a Resolve releases run as
// it returns, before any checkpoint. A terminated checkpoint returns no
// error, so watchFired is what says the isolate is now poisoned. Only for the
// loop's own calls: inside a JS call it would re-arm with a fresh deadline
// and then disarm the caller.
func (r *Runner) drainMicrotasks(settle func()) {
	if r.poisoned() {
		return // no more JS on a poisoned isolate
	}
	r.tickDeadline.Store(time.Now().Add(r.limit(UpdateDeadline)).UnixNano())
	r.tickRunning.Store(true)
	if settle != nil {
		settle()
	}
	r.ctx.PerformMicrotaskCheckpoint()
	r.tickRunning.Store(false)
	if r.watchFired.Load() || r.iso.IsExecutionTerminating() {
		r.logErrorf("promise continuation ran past %v; terminated", UpdateDeadline)
		r.poison()
	}
}

// timerError surfaces a timer-callback exception without failing the shader
// (browser `onerror` semantics): the script keeps living and later timers and
// update() still run. A watchdog termination, though, poisons the isolate and
// must respawn the process.
func (r *Runner) timerError(err error) {
	r.logErrorf("timer error: %v", err)
	r.poisonIfTerminated(err)
}

type evalReq struct {
	id   uint32
	code string
	seq  uint64 // where it was read (readSeq)
}

// scriptFirst applies a SET_SCRIPT waiting behind an EVAL on the wire before
// the EVAL runs, or the statement runs against a context with no shader
// loaded (the -race-order select pick): evals always see the newest
// installed script. Reports whether one was applied (a beat is due).
func (r *Runner) scriptFirst() bool {
	select {
	case raw := <-r.scriptCh:
		r.applyScript(raw)
		return true
	default:
		return false
	}
}

// runEvalsBefore runs, in order, every eval read before the render read at
// seq, keeping any read after it for once it's run (evalHeld). An eval
// scheduled for a frame is written just ahead of that frame's RENDER, so
// this puts it in its frame whichever channel the select took first.
// Reports whether a script was applied on the way.
func (r *Runner) runEvalsBefore(seq uint64) (applied bool) {
	for {
		select {
		case ev := <-r.evalCh:
			r.evalHeld = append(r.evalHeld, ev)
			continue
		default:
		}
		break
	}
	kept := r.evalHeld[:0]
	for _, ev := range r.evalHeld {
		if ev.seq >= seq {
			kept = append(kept, ev)
			continue
		}
		if r.scriptFirst() {
			applied = true
		}
		r.runEval(ev)
	}
	r.evalHeld = kept
	return applied
}

// runHeldEvals runs every held eval, in the order they were read. Reports
// whether a script was applied on the way.
func (r *Runner) runHeldEvals() (applied bool) {
	held := r.evalHeld
	r.evalHeld = nil
	for _, ev := range held {
		if r.scriptFirst() {
			applied = true
		}
		r.runEval(ev)
	}
	return applied
}

// runEval runs one EVAL statement in the shader's live context — the same
// globals update() sees — under the watchdog, and answers with its result.
// A thrown error is a result (EvalOK clear), not a shader failure: the shader
// keeps running. Only a watchdog/heap termination kills the process.
func (r *Runner) runEval(ev evalReq) {
	r.tickRunning.Store(true)
	r.tickDeadline.Store(time.Now().Add(r.limit(EvalDeadline)).UnixNano())
	val, err := r.ctx.RunScript(ev.code, "eval.js")
	r.tickRunning.Store(false)
	if err != nil {
		r.replyEval(ev.id, 0, err.Error())
		r.poisonIfTerminated(err)
		return
	}
	defer val.Release()
	r.replyEval(ev.id, codec.EvalOK, r.describe(val))
}

// describe renders an eval result: JSON where JSON can say it (so a string
// comes back quoted and distinguishable from a number), else V8's own
// rendering (undefined, functions, symbols, BigInts, cycles).
func (r *Runner) describe(val *v8.Value) string {
	if val.IsUndefined() || val.IsFunction() || val.IsSymbol() || val.IsBigInt() {
		return val.DetailString()
	}
	s, err := v8.JSONStringify(r.ctx, val)
	if err != nil {
		return val.DetailString()
	}
	return s
}

// replyEval writes the EVAL_RESP, cutting the message to MaxEvalResult on a
// UTF-8 boundary.
func (r *Runner) replyEval(id uint32, flags uint8, msg string) {
	if len(msg) > MaxEvalResult {
		cut := MaxEvalResult
		for cut > 0 && !utf8.RuneStart(msg[cut]) {
			cut--
		}
		msg = msg[:cut]
		flags |= codec.EvalTruncated
	}
	_ = r.writeOut(codec.TypeEvalResp, codec.EvalRespPayload(id, flags, msg))
}

// --- timers (V8 thread only) ---

// scheduleTimer inserts a timer due in `period`. `interval` marks a repeating
// timer (period > 0 re-arms on fire, one-shots are removed).
func (r *Runner) scheduleTimer(period time.Duration, fn *v8.Function, interval bool, args []*v8.Value) int64 {
	r.nextTimer++
	id := r.nextTimer
	p := time.Duration(0)
	if interval {
		p = period
	}
	e := &timerEntry{id: id, at: time.Now().Add(period), period: p, fn: fn, args: args}
	heap.Push(&r.timers, e)
	r.timerIdx[id] = e
	return id
}

// runDueTimers fires every timer due at or before `now` in FIFO (at, id)
// order, with a microtask checkpoint after each callback — the browser's
// task-then-microtasks ordering, so a timer resolving a promise observes it in
// the *next* timer's callback. The watchdog is armed around each call and its
// microtasks, and a callback exception is logged without killing the shader.
func (r *Runner) runDueTimers(now time.Time) {
	for r.timers.Len() > 0 && !r.poisoned() {
		top := r.timers[0]
		if top.at.After(now) {
			break
		}
		heap.Pop(&r.timers)
		delete(r.timerIdx, top.id)
		if top.fn == nil {
			continue
		}
		r.tickRunning.Store(true)
		r.tickDeadline.Store(time.Now().Add(r.limit(UpdateDeadline)).UnixNano())
		var argptr []v8.Valuer
		if len(top.args) > 0 {
			argptr = make([]v8.Valuer, len(top.args))
			for i, a := range top.args {
				argptr[i] = a
			}
		}
		r.firing = top
		res, err := top.fn.Call(r.global, argptr...)
		r.tickRunning.Store(false)
		r.retire(res)
		if err != nil {
			r.timerError(err) // first, so a killed callback isn't blamed on its microtasks
		}
		r.drainMicrotasks(nil)
		r.firing = nil
		if top.period > 0 {
			// An interval keeps its function and args for the next fire.
			top.at = now.Add(top.period)
			heap.Push(&r.timers, top)
			r.timerIdx[top.id] = top
			continue
		}
		top.release()
	}
}

// release frees the handles a timer kept from its setTimeout/setInterval call
// (the callback and its extra args), once it has fired for the last time or
// been cleared.
func (e *timerEntry) release() {
	if e.fn != nil {
		e.fn.Release()
		e.fn = nil
	}
	for _, a := range e.args {
		a.Release()
	}
	e.args = nil
}

// clearTimer removes a pending timer and releases its handles.
func (r *Runner) clearTimer(id int64) {
	e, ok := r.timerIdx[id]
	if !ok {
		// A timer cleared from its own callback is out of the heap while it
		// runs: turning it into a one-shot keeps runDueTimers from re-arming
		// it and has it release the function once the callback returns.
		if r.firing != nil && r.firing.id == id {
			r.firing.period = 0
		}
		return
	}
	heap.Remove(&r.timers, e.index)
	delete(r.timerIdx, id)
	e.release()
}

// dropAsync forgets the previous script's async work on a reload, as
// closeAllUDP does its sockets: its timers are cleared and its in-flight
// fetches cancelled with their promises left unsettled, so none of its code
// runs again. A cancelled fetch's result still arrives on fetchCh, where
// resolveFetch finds no resolver and drops it.
func (r *Runner) dropAsync() {
	for _, e := range r.timers {
		e.release()
	}
	r.timers = timerHeap{}
	clear(r.timerIdx)
	for id, res := range r.pending {
		r.retire(res.Value)
		delete(r.pending, id)
	}
	r.closeAllFetches()
}

// closeAllFetches cancels every open fetch and closes its body: on a reload
// (dropAsync), and at Run teardown so a graceful stop closes the connections
// as it does the sockets. Touches no V8 state.
func (r *Runner) closeAllFetches() {
	for _, cancel := range r.inflight {
		cancel()
	}
	for _, b := range r.bodies {
		b.close()
	}
	for _, u := range r.uploads {
		u.close() // its script is gone: no one to wake
	}
	clear(r.inflight)
	clear(r.bodies)
	clear(r.uploads)
	clear(r.keepalive)
	r.uploadNudge = nil
	r.queued = nil
}

// --- fetch bridge ---

// resolveFetch settles the promise for a fetch whose headers arrived, or that
// failed before they did, on the V8 thread, exactly like the abandoned-era
// promise criterion: a promise must only ever be settled once, here, by the
// loop that owns the resolver. A fetch that resolves stays open (and
// abortable) until its body is done; see freeBody.
func (r *Runner) resolveFetch(fr fetchResult) {
	res := r.pending[fr.id]
	delete(r.pending, fr.id)
	if res == nil {
		return // dropped by a script reload
	}
	// The resolver and the response are settled here and needed no longer;
	// held, they'd pin every response until the process exits. The promise's
	// own handle was retired when fetch() returned it.
	r.retire(res.Value)
	if fr.errMsg != "" {
		if b := r.bodies[fr.id]; b != nil {
			r.freeBody(b)
		} else {
			r.finishFetch(fr.id)
		}
		msg := fr.errMsg
		if fr.aborted {
			msg = "Aborted"
		}
		errVal, _ := v8.NewValue(r.iso, msg)
		r.retire(errVal)
		r.drainMicrotasks(func() { res.Reject(errVal) })
		return
	}
	headers := fr.headers
	if headers == nil {
		headers = []string{}
	}
	// As JSON text, for the platform to parse: a string can't be a thenable,
	// so no Object.prototype.then a shader defines gets between them.
	head, _ := json.Marshal(map[string]any{
		"status":     fr.status,
		"statusText": fr.statusText,
		"headers":    headers,
	})
	hv, err := v8.NewValue(r.iso, string(head))
	if err == nil {
		r.retire(hv)
		r.drainMicrotasks(func() { res.Resolve(hv) })
		return
	}
	r.drainMicrotasks(nil)
}

// fetchJob is one fetch() call's request, from the call until a worker starts
// it: right away, or once an open fetch finishes if maxOpenFetches are open.
type fetchJob struct {
	id      int64
	method  string
	url     string
	headers [][2]string // as sent: byte strings isomorphic-encoded
	body    []byte
	upload  *fetchUpload // a streamed body, in place of body
	fresh   bool         // on a new connection (a 421 retry)
}

// fetchCallback implements __arclamp_fetch({url, method, headers, body,
// keepalive, fresh}): one HTTP request, its redirects not followed. headers
// is a flat [name, value, ...] array of byte strings; body is null, a
// SharedArrayBuffer of the bytes, or true for a body the platform streams
// through __arclamp_upload_write. It returns { id, response }: response is a
// promise that resolves, on the V8 thread through fetchCh, once the response
// head arrives (with its JSON: { status, statusText, headers }) and rejects
// with the failure's message if it never does. A keepalive request whose
// body would take those not yet finished past 64 KiB throws instead. The body then streams into r.bodies[id]
// (body.go). The platform's fetch() (web/fetch.js) owns everything the
// standard defines on top: redirects, the Response and its body stream, and
// aborting (through __arclamp_fetch_abort).
func (r *Runner) fetchCallback(info *v8.FunctionCallbackInfo) (*v8.Value, error) {
	ctx := info.Context()
	args := info.Args()
	if len(args) == 0 || !args[0].IsObject() {
		return nil, r.typeError("fetch: request argument required")
	}
	o := r.object(args[0])
	uv := r.get(o, "url")
	if uv == nil || !uv.IsString() {
		return nil, r.typeError("fetch: url required")
	}
	job := &fetchJob{url: uv.String(), method: "GET"}
	if mv := r.get(o, "method"); mv != nil && mv.IsString() {
		job.method = mv.String()
	}
	if hv := r.get(o, "headers"); hv != nil && hv.IsArray() {
		arr := r.object(hv)
		n := int64(0)
		if lv := r.get(arr, "length"); lv != nil {
			n = lv.Integer()
		}
		for i := int64(0); i+1 < n; i += 2 {
			name, _ := arr.GetIdx(uint32(i))
			value, _ := arr.GetIdx(uint32(i + 1))
			r.retire(name, value)
			if name != nil && value != nil {
				job.headers = append(job.headers, [2]string{isomorphicEncode(name.String()), isomorphicEncode(value.String())})
			}
		}
	}
	if bv := r.get(o, "body"); bv != nil {
		switch {
		case bv.IsSharedArrayBuffer():
			b, release, err := bv.SharedArrayBufferGetContents()
			if err != nil {
				return nil, r.typeError("fetch: " + err.Error())
			}
			job.body = append([]byte{}, b...)
			release()
		case bv.IsBoolean() && bv.Boolean():
			job.upload = newFetchUpload(r)
		}
	}
	if fv := r.get(o, "fresh"); fv != nil && fv.IsBoolean() {
		job.fresh = fv.Boolean()
	}
	keepalive := false
	if kv := r.get(o, "keepalive"); kv != nil && kv.IsBoolean() {
		keepalive = kv.Boolean() && job.body != nil
	}
	if keepalive {
		inflight := 0
		for _, n := range r.keepalive {
			inflight += n
		}
		if inflight+len(job.body) > 64<<10 {
			return nil, r.typeError("keepalive request bodies in flight would pass 64 KiB")
		}
	}
	res, err := v8.NewPromiseResolver(ctx)
	if err != nil {
		return nil, err
	}
	job.id = r.fetchSeq.Add(1)
	if keepalive {
		r.keepalive[job.id] = len(job.body)
	}
	if job.upload != nil {
		job.upload.id = job.id
		r.uploads[job.id] = job.upload
	}
	r.pending[job.id] = res
	if len(r.inflight) < maxOpenFetches {
		r.startFetch(job)
	} else {
		r.queued = append(r.queued, job) // as a browser waits for a connection
	}
	obj, err := v8.JSONParse(r.ctx, fmt.Sprintf(`{"id":%d}`, job.id))
	if err != nil {
		return nil, err
	}
	promise := res.GetPromise()
	r.retire(promise.Value)
	_ = r.object(obj).Set("response", promise)
	return obj, nil
}

// startFetch starts job on a worker: its promise resolves on the response
// head, and the body then streams into r.bodies[job.id].
func (r *Runner) startFetch(job *fetchJob) {
	fetchCtx, cancel := context.WithCancel(context.Background())
	r.inflight[job.id] = cancel
	b := newFetchBody(job.id)
	r.bodies[job.id] = b
	if job.upload != nil {
		// Its bytes can go in now, which the platform hears with a nudge.
		job.upload.started = true
		r.uploadNudge = append(r.uploadNudge, job.upload)
	}
	go func() {
		defer cancel() // release the context once the worker is done
		fr := fetchResult{id: job.id}
		var body io.Reader
		if job.upload != nil {
			body = job.upload
		} else if job.body != nil {
			body = bytes.NewReader(job.body)
		}
		req, err := http.NewRequestWithContext(fetchCtx, job.method, job.url, body)
		if err != nil {
			if job.upload != nil {
				job.upload.Close()
			}
			fr.errMsg = err.Error()
			r.sendFetchResult(fr)
			return
		}
		if job.upload != nil {
			req.ContentLength = -1 // chunked
		}
		setRequestHeaders(req, job.headers)
		client := fetchClient
		if job.fresh {
			client = freshFetchClient
		}
		resp, err := client.Do(req)
		if err != nil {
			fr.errMsg, fr.aborted = fetchError(fetchCtx, err)
			r.sendFetchResult(fr)
			return
		}
		defer resp.Body.Close()
		fr.status = resp.StatusCode
		fr.statusText, fr.headers = responseHead(resp)
		r.sendFetchResult(fr) // the promise resolves on the head
		r.pump(fetchCtx, b, decodeContent(resp))
	}()
}

// setRequestHeaders puts the platform's headers on req. Names keep the case
// they came in, as Fetch's header list does, one line per name with its
// values combined; User-Agent goes in canonical, since net/http looks for it
// to add its own. Without an Accept-Encoding, it offers the codings
// decodeContent undoes.
func setRequestHeaders(req *http.Request, headers [][2]string) {
	var names []string
	values := map[string][]string{}
	sent := map[string]string{}
	for _, h := range headers {
		l := strings.ToLower(h[0])
		if _, ok := sent[l]; !ok {
			sent[l] = h[0]
			names = append(names, l)
		}
		values[l] = append(values[l], h[1])
	}
	for _, l := range names {
		name := sent[l]
		if l == "user-agent" {
			name = "User-Agent"
		}
		req.Header[name] = []string{strings.Join(values[l], ", ")}
	}
	if _, ok := sent["accept-encoding"]; !ok {
		req.Header["Accept-Encoding"] = []string{"gzip, deflate"}
	}
}

// responseHead is a response's status message (none over HTTP/2, which has
// no reason phrase) and its headers, name, value, ..., names lowercased, as
// JS byte strings.
func responseHead(resp *http.Response) (statusText string, headers []string) {
	if resp.ProtoMajor < 2 {
		statusText = isomorphicDecode(strings.TrimPrefix(strings.TrimPrefix(resp.Status, strconv.Itoa(resp.StatusCode)), " "))
	}
	names := make([]string, 0, len(resp.Header))
	for k := range resp.Header {
		names = append(names, k)
	}
	sort.Strings(names)
	for _, k := range names {
		for _, v := range resp.Header[k] {
			headers = append(headers, isomorphicDecode(strings.ToLower(k)), isomorphicDecode(v))
		}
	}
	return statusText, headers
}

// isomorphicEncode is the bytes of a JS byte string (each code point at most
// U+00FF), which v8go hands Go as UTF-8.
func isomorphicEncode(s string) string {
	b := make([]byte, 0, len(s))
	for _, c := range s {
		b = append(b, byte(c))
	}
	return string(b)
}

// isomorphicDecode is the JS byte string for bytes: one code point per byte.
func isomorphicDecode(s string) string {
	var sb strings.Builder
	sb.Grow(len(s))
	for i := 0; i < len(s); i++ {
		sb.WriteRune(rune(s[i]))
	}
	return sb.String()
}

// sendFetchResult hands a worker's result to the Run loop, or drops it if Run
// has returned.
func (r *Runner) sendFetchResult(fr fetchResult) {
	select {
	case r.fetchCh <- fr:
		r.poke()
	case <-r.watchStop:
	}
}

// fetchAbortCallback implements __arclamp_fetch_abort(id): the fetch's signal
// has aborted it, and the platform has already rejected its promise or
// errored its body. This lets the request, the body and the promise go.
func (r *Runner) fetchAbortCallback(info *v8.FunctionCallbackInfo) *v8.Value {
	args := info.Args()
	if len(args) == 0 || !args[0].IsNumber() {
		return nil
	}
	id := args[0].Integer()
	if res := r.pending[id]; res != nil {
		delete(r.pending, id)
		r.retire(res.Value)
	}
	for i, job := range r.queued {
		if job.id == id {
			r.queued = append(r.queued[:i], r.queued[i+1:]...)
			if job.upload != nil {
				job.upload.close() // the platform has stopped it already
				delete(r.uploads, id)
			}
			delete(r.keepalive, id)
			return nil
		}
	}
	if b := r.bodies[id]; b != nil {
		r.freeBody(b)
	} else {
		r.finishFetch(id)
	}
	return nil
}

// fetchError is what a fetch rejects with when its request or its body fails:
// "Aborted" once its context is cancelled (abort(), AbortSignal.timeout(), a
// reload), "fetch timeout" when connecting or the headers take longer than
// FetchTimeout, else the error itself.
func fetchError(ctx context.Context, err error) (msg string, aborted bool) {
	var ne net.Error
	switch {
	case ctx.Err() != nil || errors.Is(err, context.Canceled):
		return "Aborted", true
	case errors.Is(err, context.DeadlineExceeded), errors.As(err, &ne) && ne.Timeout():
		return "fetch timeout", false
	default:
		return err.Error(), false
	}
}

// --- global bindings ---

func (r *Runner) bindGlobals(global *v8.ObjectTemplate) {
	iso := r.iso

	global.Set("__arclamp_fetch", r.bridge(r.fetchCallback), v8.ReadOnly)
	global.Set("__arclamp_body_read", r.bridge(r.bodyReadCallback), v8.ReadOnly)
	global.Set("__arclamp_body_cancel", r.bridge(plain(r.bodyCancelCallback)), v8.ReadOnly)
	global.Set("__arclamp_fetch_abort", r.bridge(plain(r.fetchAbortCallback)), v8.ReadOnly)
	global.Set("__arclamp_upload_write", r.bridge(r.uploadWriteCallback), v8.ReadOnly)
	global.Set("__arclamp_upload_end", r.bridge(plain(r.uploadEndCallback)), v8.ReadOnly)
	global.Set("__arclamp_digest", r.bridge(r.digestCallback), v8.ReadOnly)
	global.Set("__arclamp_encoding_name", r.bridge(r.encodingNameCallback), v8.ReadOnly)
	global.Set("__arclamp_text_decode", r.bridge(r.textDecodeCallback), v8.ReadOnly)
	global.Set("__arclamp_log", r.bridge(plain(r.logCallback)), v8.ReadOnly)
	global.Set("__arclamp_random_uuid", r.bridge(plain(r.randomUUIDCallback)), v8.ReadOnly)
	global.Set("__arclamp_atob", r.bridge(plain(r.atobCallback)), v8.ReadOnly)
	global.Set("__arclamp_btoa", r.bridge(r.btoaCallback), v8.ReadOnly)
	global.Set("__arclamp_udp_bind", r.bridge(r.udpBindCallback), v8.ReadOnly)
	global.Set("__arclamp_udp_recv", r.bridge(r.udpRecvCallback), v8.ReadOnly)
	global.Set("__arclamp_udp_send", r.bridge(r.udpSendCallback), v8.ReadOnly)
	global.Set("__arclamp_udp_close", r.bridge(plain(r.udpCloseCallback)), v8.ReadOnly)
	global.Set("__arclamp_udp_stats", r.bridge(r.udpStatsCallback), v8.ReadOnly)
	// Not bridge(): a timer keeps its callback and extra args, so
	// timerCallback retires the rest by hand.
	global.Set("setTimeout", v8.NewFunctionTemplateWithError(iso, r.setTimeoutCallback), v8.ReadOnly)
	global.Set("setInterval", v8.NewFunctionTemplateWithError(iso, r.setIntervalCallback), v8.ReadOnly)
	clearTpl := r.bridge(plain(r.clearCallback))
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

// randomUUIDCallback returns an RFC 4122 v4 UUID string (crypto/rand), used
// for the prelude's crypto.randomUUID(). The sandbox would otherwise have no
// crypto surface at all.
func (r *Runner) randomUUIDCallback(info *v8.FunctionCallbackInfo) *v8.Value {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return nil
	}
	b[6] = (b[6] & 0x0f) | 0x40 // version 4
	b[8] = (b[8] & 0x3f) | 0x80 // RFC 4122 variant (10xx)
	s := hex.EncodeToString(b)
	u := s[0:8] + "-" + s[8:12] + "-" + s[12:16] + "-" + s[16:20] + "-" + s[20:32]
	val, _ := v8.NewValue(r.iso, u)
	return val
}

// atobCallback decodes a base64 string (with trim padding) to its binary
// latin-1 string, matching the browser's atob. Shaders use it for decoding
// base64 payloads; the return is a JS string.
func (r *Runner) atobCallback(info *v8.FunctionCallbackInfo) *v8.Value {
	args := info.Args()
	if len(args) == 0 || !args[0].IsString() {
		return nil
	}
	raw := args[0].String()
	dec, err := base64.StdEncoding.DecodeString(raw)
	if err != nil {
		// Browser atob throws on invalid input; return nil so the prelude
		// wrapper throws InvalidCharacterError.
		return nil
	}
	// Decode to a latin-1 binary string (byte i -> code point i) so
	// atob(btoa(x)) round-trips byte-exactly and composes with udp datagram
	// data (charCodeAt semantics); the raw-byte string would mis-render
	// bytes >= 0x80 as UTF-8.
	val, _ := v8.NewValue(r.iso, latin1String(dec))
	return val
}

// btoaCallback encodes a latin-1 binary string to base64, matching the
// browser: each code point <= 0xFF becomes one byte, and anything larger
// throws (a browser btoa raises RangeError). The returned error surfaces as
// a JS exception.
func (r *Runner) btoaCallback(info *v8.FunctionCallbackInfo) (*v8.Value, error) {
	args := info.Args()
	if len(args) == 0 || !args[0].IsString() {
		return nil, r.typeError("btoa: string argument required")
	}
	b, err := latin1Bytes(args[0].String())
	if err != nil {
		return nil, r.typeError("btoa: " + err.Error())
	}
	val, _ := v8.NewValue(r.iso, base64.StdEncoding.EncodeToString(b))
	return val, nil
}

func (r *Runner) setTimeoutCallback(info *v8.FunctionCallbackInfo) (*v8.Value, error) {
	return r.timerCallback(info, false)
}
func (r *Runner) setIntervalCallback(info *v8.FunctionCallbackInfo) (*v8.Value, error) {
	return r.timerCallback(info, true)
}
func (r *Runner) timerCallback(info *v8.FunctionCallbackInfo, interval bool) (*v8.Value, error) {
	args := info.Args()
	if len(args) < 2 || !args[0].IsFunction() {
		r.retireCall(info)
		e := r.typeError("callback must be a function")
		r.retire(e.Value)
		return nil, e
	}
	// The timer keeps the callback and the extra args (released by
	// timerEntry.release); this and the delay are only needed for this call.
	r.retire(info.This().Value, args[1])
	fn, _ := args[0].AsFunction()
	// Extra args are forwarded to the callback, browser-style.
	var extra []*v8.Value
	if len(args) > 2 {
		extra = make([]*v8.Value, 0, len(args)-2)
		for _, a := range args[2:] {
			extra = append(extra, a)
		}
	}
	ms := args[1].Integer()
	// Browser clamp semantics: negative delays fire immediately; values above
	// 2^31-1 ms are capped at the max.
	if ms < 0 {
		ms = 0
	} else if ms > int64(^uint32(0)>>1) {
		ms = int64(^uint32(0) >> 1)
	}
	delay := time.Duration(ms) * time.Millisecond
	id := r.scheduleTimer(delay, fn, interval, extra)
	// A Number, as in a browser: v8go turns a Go int64 into a BigInt, which
	// clearCallback's IsNumber check (rightly) rejects.
	val, _ := v8.NewValue(r.iso, float64(id))
	r.retire(val)
	return val, nil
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