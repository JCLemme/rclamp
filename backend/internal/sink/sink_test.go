package sink

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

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
			{ID: 1, Channels: map[string]uint8{"red": 1, "warm": 255}},
			{ID: 33, Channels: map[string]uint8{"brightness": 128}},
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

// stubbing Transmitter driver.
type stubTx struct {
	mu   sync.Mutex
	msgs [][]byte
}

func (s *stubTx) Write(ctx context.Context, msg []byte) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.msgs = append(s.msgs, msg)
	return nil
}

// TestEncodeRelayDeterministicOrder ensures encodeRelay orders a light's
// channels alphabetically so the stub byte stream is stable regardless of map
// iteration order.
func TestEncodeRelayDeterministicOrder(t *testing.T) {
	st := &state.State{Lights: []state.LightState{
		{ID: 1, Channels: map[string]uint8{"warm": 128, "red": 5, "brightness": 200}},
	}}
	// sortedChannels(brightness, red, warm) -> 200, 5, 128; id precedes.
	want := []byte{1, 200, 5, 128}
	got := encodeRelay(st)
	if !bytes.Equal(got, want) {
		t.Fatalf("encodeRelay = %v, want %v", got, want)
	}
}

// TestOnThreshold ensures the relay on/off cut is at brightness >= 128.
func TestOnThreshold(t *testing.T) {
	if OnThreshold != 128 {
		t.Fatalf("OnThreshold = %d, want 128", OnThreshold)
	}
}

// TestLogTransmitterWritesBytes ensures the stub driver logs a frame.
func TestLogTransmitterWritesBytes(t *testing.T) {
	var buf bytes.Buffer
	lt := &LogTransmitter{W: &buf}
	if err := lt.Write(context.Background(), []byte{0x01, 0x02}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(buf.String(), "tx 2 bytes: 0102") {
		t.Fatalf("stub wrote %q", buf.String())
	}
}

// TestTransmitterSinkRunForwards ensures a state flows through TransmitterSink
// to the driver.
func TestTransmitterSinkRunForwards(t *testing.T) {
	tx := &stubTx{}
	ts := &TransmitterSink{tx: tx, logger: discardLogger()}
	in := make(chan *state.State, 1)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { ts.Run(ctx, in); close(done) }()

	in <- &state.State{Lights: []state.LightState{{ID: 5, Channels: map[string]uint8{"brightness": 200}}}}
	// Let Run pick it up.
	waitFor := func() bool {
		for i := 0; i < 200; i++ {
			tx.mu.Lock()
			n := len(tx.msgs)
			tx.mu.Unlock()
			if n > 0 {
				return true
			}
			time.Sleep(time.Millisecond)
		}
		return false
	}
	if !waitFor() {
		t.Fatal("driver never received a message")
	}
	tx.mu.Lock()
	defer tx.mu.Unlock()
	if got := tx.msgs[0]; !bytes.Equal(got, []byte{5, 200}) {
		t.Fatalf("stub msg = %v, want {5,200}", got)
	}
	cancel()
	<-done
}
