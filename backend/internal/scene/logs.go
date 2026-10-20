package scene

import (
	"strings"
	"sync"
	"time"
)

// LogLines is how many of a shader's latest log lines are kept, for
// GET /v1/shader/{id}/logs.
const LogLines = 500

// followBuffer is how many lines a follower may fall behind before it's
// dropped (its channel closed); it can pick up again from its last seq.
const followBuffer = 256

// LogLine is one thing a shader logged (console.log, .warn or .error), or an
// error it threw. Seq counts up from 1 for the life of the shader.
type LogLine struct {
	Seq   uint64 `json:"seq"`
	Time  string `json:"ts"`    // RFC 3339, UTC, to the millisecond
	Level string `json:"level"` // "log" | "warn" | "error"
	Text  string `json:"text"`
}

// logRing keeps a shader's latest LogLines lines, and hands each new one to
// whoever's following.
type logRing struct {
	mu    sync.Mutex
	lines []LogLine // oldest first
	seq   uint64
	subs  map[chan LogLine]struct{}
	done  bool // the shader's gone: no more lines, no more followers
}

// consoleLine splits the prelude's console tag off a LOG frame: "[error] x"
// and "[warn] x" are console.error and console.warn; anything else is a log.
func consoleLine(s string) (level, text string) {
	if t, ok := strings.CutPrefix(s, "[error] "); ok {
		return "error", t
	}
	if t, ok := strings.CutPrefix(s, "[warn] "); ok {
		return "warn", t
	}
	return "log", s
}

func (r *logRing) add(level, text string, now time.Time) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.done {
		return
	}
	r.seq++
	l := LogLine{Seq: r.seq, Time: now.UTC().Format("2006-01-02T15:04:05.000Z07:00"), Level: level, Text: text}
	if len(r.lines) == LogLines {
		copy(r.lines, r.lines[1:])
		r.lines = r.lines[:LogLines-1]
	}
	r.lines = append(r.lines, l)
	for ch := range r.subs {
		select {
		case ch <- l:
		default:
			// Too far behind: let it go rather than hold up the shader.
			delete(r.subs, ch)
			close(ch)
		}
	}
}

// after returns the kept lines with a seq past `seq`, oldest first.
func (r *logRing) after(seq uint64) []LogLine {
	out := []LogLine{}
	for _, l := range r.lines {
		if l.Seq > seq {
			out = append(out, l)
		}
	}
	return out
}

// since returns the kept lines past seq.
func (r *logRing) since(seq uint64) []LogLine {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.after(seq)
}

// follow returns the kept lines past seq and a channel of each line after
// them, until stop is called, the shader's gone, or the follower falls too
// far behind (then the channel is closed).
func (r *logRing) follow(seq uint64) ([]LogLine, <-chan LogLine, func()) {
	r.mu.Lock()
	defer r.mu.Unlock()
	ch := make(chan LogLine, followBuffer)
	if r.done {
		close(ch)
		return r.after(seq), ch, func() {}
	}
	if r.subs == nil {
		r.subs = map[chan LogLine]struct{}{}
	}
	r.subs[ch] = struct{}{}
	stop := func() {
		r.mu.Lock()
		defer r.mu.Unlock()
		if _, ok := r.subs[ch]; ok {
			delete(r.subs, ch)
			close(ch)
		}
	}
	return r.after(seq), ch, stop
}

// close ends every follow: the shader's been removed.
func (r *logRing) close() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.done = true
	for ch := range r.subs {
		delete(r.subs, ch)
		close(ch)
	}
}
