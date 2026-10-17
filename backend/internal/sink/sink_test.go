package sink

import (
	"bytes"
	"encoding/json"
	"io"
	"log/slog"
	"strings"
	"testing"

	"arclamp/internal/state"
)

// TestLogSinkEmitsJSON ensures LogSink writes one JSON line per state with all
// lights present.
func TestLogSinkEmitsJSON(t *testing.T) {
	var buf bytes.Buffer
	l := NewLogSink(&buf)
	st := &state.State{
		InitialTime: 1710000000000,
		Lights: []state.LightState{
			{ID: 1, Channels: map[string]float32{"red": 1, "warm": 255}},
			{ID: 33, Channels: map[string]float32{"brightness": 128}},
		},
	}
	l.emit(st)
	l.emit(st)

	lines := strings.Split(strings.TrimRight(buf.String(), "\n"), "\n")
	if len(lines) != 2 {
		t.Fatalf("lines = %d, want 2", len(lines))
	}
	var rec map[string]any
	if err := json.Unmarshal([]byte(lines[0]), &rec); err != nil {
		t.Fatal(err)
	}
	lights := rec["lights"].([]any)
	if len(lights) != 2 {
		t.Fatalf("lights in log = %d, want 2", len(lights))
	}
}

func discardLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

// TestOnThreshold ensures the relay on/off cut is at brightness >= 0.4
// (400 lm), until the old bulbs are measured.
func TestOnThreshold(t *testing.T) {
	if OnThreshold != 0.4 {
		t.Fatalf("OnThreshold = %v, want 0.4", OnThreshold)
	}
}
