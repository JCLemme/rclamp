package sink

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"sync"

	"arclamp/internal/state"
)

// LogSink prints one JSON line per state to stdout (typically stdout) usable
// in --dry-run and tests (§9).
type LogSink struct {
	mu sync.Mutex
	w  io.Writer
}

func NewLogSink(w io.Writer) *LogSink { return &LogSink{w: w} }

func (l *LogSink) Name() string { return "log" }

func (l *LogSink) Run(ctx context.Context, in <-chan *state.State) error {
	for {
		select {
		case <-ctx.Done():
			return nil
		case st, ok := <-in:
			if !ok {
				return nil
			}
			l.emit(st)
		}
	}
}

func (l *LogSink) emit(st *state.State) {
	var out []map[string]any
	for _, ls := range st.Lights {
		m := map[string]any{"id": ls.ID}
		for k, v := range ls.Channels {
			m[k] = v
		}
		out = append(out, m)
	}
	rec, _ := json.Marshal(map[string]any{"t": st.InitialTime, "lights": out})
	l.mu.Lock()
	defer l.mu.Unlock()
	fmt.Fprintln(l.w, string(rec))
}
