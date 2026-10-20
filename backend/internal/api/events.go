package api

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"sync"
	"time"

	"arclamp/internal/scene"
)

// Event streams (Server-Sent Events): GET /v1/scene/events, GET
// /v1/scene/health/events, and GET /v1/shader/{id}/logs?follow=1. Each is
// one-way, plain HTTP: what it watches as it is now, then each change, every
// event with an id; a client that reconnects with Last-Event-ID carries on
// from there when it can.

const (
	sceneWatchEvery  = 100 * time.Millisecond
	healthWatchEvery = time.Second
	// sceneReplay is how many scene events are kept for clients picking up
	// where they left off; healthReplay the same for health.
	sceneReplay  = 4096
	healthReplay = 64
	// streamBuffer is how many events a subscriber may fall behind before
	// it's dropped (it reconnects, and resumes from its last id).
	streamBuffer = 256
	// streamPing keeps an idle stream from being taken for a dead one.
	streamPing = 15 * time.Second
	// streamWriteWait is how long one write may take before the client is
	// given up on.
	streamWriteWait = 10 * time.Second
)

// sse writes one Server-Sent Events response.
type sse struct {
	w  http.ResponseWriter
	rc *http.ResponseController
}

func startSSE(w http.ResponseWriter) *sse {
	h := w.Header()
	h.Set("Content-Type", "text/event-stream")
	h.Set("Cache-Control", "no-cache")
	// Proxies that buffer (nginx) pass it straight through.
	h.Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)
	s := &sse{w: w, rc: http.NewResponseController(w)}
	_ = s.rc.Flush()
	return s
}

// event writes one event; data is a line of JSON.
func (s *sse) event(id uint64, name string, data []byte) error {
	_ = s.rc.SetWriteDeadline(time.Now().Add(streamWriteWait))
	if _, err := fmt.Fprintf(s.w, "id: %d\nevent: %s\ndata: %s\n\n", id, name, data); err != nil {
		return err
	}
	return s.rc.Flush()
}

func (s *sse) ping() error {
	_ = s.rc.SetWriteDeadline(time.Now().Add(streamWriteWait))
	if _, err := fmt.Fprint(s.w, ": ping\n\n"); err != nil {
		return err
	}
	return s.rc.Flush()
}

// lastEventID is where a client says it got to: the Last-Event-ID header an
// EventSource sends when it reconnects, or ?last_event_id= (for a first
// connection, which can't set headers).
func lastEventID(r *http.Request) (uint64, bool) {
	v := r.Header.Get("Last-Event-ID")
	if v == "" {
		v = r.URL.Query().Get("last_event_id")
	}
	if v == "" {
		return 0, false
	}
	n, err := strconv.ParseUint(v, 10, 64)
	return n, err == nil
}

type event struct {
	id   uint64
	name string
	data []byte
}

// watch turns something polled into a stream of events. While anyone's
// subscribed it looks every `every`, and look emits an event for each change
// it finds; with no one left it stops, and starts afresh with the next
// subscriber. Events are numbered in one sequence for the life of the
// process, and the last `keep` are kept so a subscriber can resume.
type watch struct {
	every time.Duration
	keep  int
	// look compares the watched thing with what it last saw, emitting each
	// difference. On the first look after a start (fresh) it only takes it
	// in, emitting nothing.
	look func(fresh bool, emit func(name string, data []byte))
	// current is a subscriber's starting point: the whole thing, as last
	// looked at.
	current func() (name string, data []byte)

	mu      sync.Mutex
	seq     uint64 // the last event's id
	base    uint64 // events past base are in log
	log     []event
	subs    map[chan event]struct{}
	running bool
}

func (wt *watch) emit(name string, data []byte) {
	wt.seq++
	ev := event{id: wt.seq, name: name, data: data}
	wt.log = append(wt.log, ev)
	if len(wt.log) > wt.keep {
		drop := len(wt.log) - wt.keep
		wt.base = wt.log[drop-1].id
		wt.log = slices.Delete(wt.log, 0, drop)
	}
	for ch := range wt.subs {
		select {
		case ch <- ev:
		default:
			// Too far behind: drop it; it can resume from its last id.
			delete(wt.subs, ch)
			close(ch)
		}
	}
}

// subscribe returns what a new subscriber starts with, and a channel of every
// event after it. Resuming from `after` (when resume, and it's still kept)
// starts with the events since; otherwise with the current state, as one
// event under the latest id.
func (wt *watch) subscribe(after uint64, resume bool) ([]event, <-chan event, func()) {
	wt.mu.Lock()
	defer wt.mu.Unlock()
	if !wt.running {
		wt.running = true
		wt.look(true, nil)
		// A fresh start: nothing before it can be resumed from.
		wt.seq++
		wt.base, wt.log = wt.seq, nil
		go wt.run()
	}
	var start []event
	if resume && after >= wt.base && after <= wt.seq {
		for _, ev := range wt.log {
			if ev.id > after {
				start = append(start, ev)
			}
		}
	} else {
		name, data := wt.current()
		start = []event{{id: wt.seq, name: name, data: data}}
	}
	ch := make(chan event, streamBuffer)
	if wt.subs == nil {
		wt.subs = map[chan event]struct{}{}
	}
	wt.subs[ch] = struct{}{}
	stop := func() {
		wt.mu.Lock()
		defer wt.mu.Unlock()
		if _, ok := wt.subs[ch]; ok {
			delete(wt.subs, ch)
			close(ch)
		}
	}
	return start, ch, stop
}

func (wt *watch) run() {
	t := time.NewTicker(wt.every)
	defer t.Stop()
	for range t.C {
		wt.mu.Lock()
		if len(wt.subs) == 0 {
			wt.running = false
			wt.mu.Unlock()
			return
		}
		wt.look(false, wt.emit)
		wt.mu.Unlock()
	}
}

// serve streams a watch to one client until it goes, or falls behind.
func serve(w http.ResponseWriter, r *http.Request, wt *watch) {
	after, resume := lastEventID(r)
	start, next, stop := wt.subscribe(after, resume)
	defer stop()
	out := startSSE(w)
	for _, ev := range start {
		if out.event(ev.id, ev.name, ev.data) != nil {
			return
		}
	}
	ping := time.NewTicker(streamPing)
	defer ping.Stop()
	for {
		select {
		case <-r.Context().Done():
			return
		case ev, ok := <-next:
			if !ok || out.event(ev.id, ev.name, ev.data) != nil {
				return
			}
		case <-ping.C:
			if out.ping() != nil {
				return
			}
		}
	}
}

// sceneWatch watches the scene for GET /v1/scene/events: each shader that's
// new or different is a `shader` event (its descriptor, without the script:
// script_hash says which), and each one gone a `removed` event. A new
// subscriber starts with a `snapshot`: every descriptor, in scene order.
func sceneWatch(mgr *scene.Manager) *watch {
	var last map[int64][]byte
	var order []int64
	look := func(fresh bool, emit func(string, []byte)) {
		snap := mgr.Snapshot()
		seen := make(map[int64][]byte, len(snap))
		order = order[:0]
		for _, d := range snap {
			d.Script = ""
			b, err := json.Marshal(d)
			if err != nil {
				continue
			}
			seen[d.ID] = b
			order = append(order, d.ID)
			if !fresh && !bytes.Equal(last[d.ID], b) {
				emit("shader", b)
			}
		}
		if !fresh {
			var gone []int64
			for id := range last {
				if _, ok := seen[id]; !ok {
					gone = append(gone, id)
				}
			}
			slices.Sort(gone)
			for _, id := range gone {
				emit("removed", fmt.Appendf(nil, `{"id":%d}`, id))
			}
		}
		last = seen
	}
	current := func() (string, []byte) {
		buf := []byte{'['}
		for i, id := range order {
			if i > 0 {
				buf = append(buf, ',')
			}
			buf = append(buf, last[id]...)
		}
		return "snapshot", append(buf, ']')
	}
	return &watch{every: sceneWatchEvery, keep: sceneReplay, look: look, current: current}
}

// healthWatch watches GET /v1/scene/health for GET /v1/scene/health/events:
// a `health` event with the whole of it each time it's different.
func healthWatch(health func() any) *watch {
	var last []byte
	look := func(fresh bool, emit func(string, []byte)) {
		b, err := json.Marshal(health())
		if err != nil {
			return
		}
		if !fresh && !bytes.Equal(last, b) {
			emit("health", b)
		}
		last = b
	}
	current := func() (string, []byte) { return "health", last }
	return &watch{every: healthWatchEvery, keep: healthReplay, look: look, current: current}
}

func (s *Server) getSceneEvents(w http.ResponseWriter, r *http.Request) {
	serve(w, r, s.sceneEvents)
}

func (s *Server) getHealthEvents(w http.ResponseWriter, r *http.Request) {
	serve(w, r, s.healthEvents)
}

// getShaderLogs is a shader's latest log lines (console.log, .warn, .error,
// and errors it threw): as JSON, or with ?follow=1 as an event stream of
// those and each line after (`log` events, ids their seq), ending with a
// `removed` event if the shader's removed.
func (s *Server) getShaderLogs(w http.ResponseWriter, r *http.Request) {
	sid, ok := pathID(w, r)
	if !ok {
		return
	}
	if sid == 0 {
		writeErr(w, http.StatusConflict, "roomtone", "the roomtone has no logs")
		return
	}
	if r.URL.Query().Get("follow") != "1" {
		lines, ok := s.mgr.Logs(sid, 0)
		if !ok {
			writeErr(w, http.StatusNotFound, "not_found", "no such shader")
			return
		}
		writeJSON(w, http.StatusOK, lines)
		return
	}
	after, _ := lastEventID(r)
	lines, next, stop, ok := s.mgr.FollowLogs(sid, after)
	if !ok {
		writeErr(w, http.StatusNotFound, "not_found", "no such shader")
		return
	}
	defer stop()
	out := startSSE(w)
	seq := after
	send := func(l scene.LogLine) bool {
		seq = l.Seq
		b, _ := json.Marshal(l)
		return out.event(l.Seq, "log", b) == nil
	}
	for _, l := range lines {
		if !send(l) {
			return
		}
	}
	ping := time.NewTicker(streamPing)
	defer ping.Stop()
	for {
		select {
		case <-r.Context().Done():
			return
		case l, ok := <-next:
			if !ok {
				// Removed, or too far behind (then it can resume from its last seq).
				if _, there := s.mgr.GetShader(sid); !there {
					_ = out.event(seq, "removed", fmt.Appendf(nil, `{"id":%d}`, sid))
				}
				return
			}
			if !send(l) {
				return
			}
		case <-ping.C:
			if out.ping() != nil {
				return
			}
		}
	}
}
