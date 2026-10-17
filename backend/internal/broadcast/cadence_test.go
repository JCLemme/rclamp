package broadcast

import (
	"context"
	"io"
	"strconv"
	"sync"
	"testing"
	"time"

	"arclamp/internal/radio"
)

// recClockWriter is an io.ReadWriteCloser that records the wall-clock time of
// every write. Read returns EOF immediately so the device's readLoop exits;
// the send path is purely write-side, which is exactly what the worker does.
type recClockWriter struct {
	mu     sync.Mutex
	writes []writeRec
}

type writeRec struct {
	t time.Time
	n int
}

func (w *recClockWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	w.writes = append(w.writes, writeRec{time.Now(), len(p)})
	w.mu.Unlock()
	return len(p), nil
}

func (w *recClockWriter) Read([]byte) (int, error) { return 0, io.EOF }
func (w *recClockWriter) Close() error             { return nil }

func (w *recClockWriter) count() int {
	w.mu.Lock()
	defer w.mu.Unlock()
	return len(w.writes)
}

func (w *recClockWriter) snapshot() []writeRec {
	w.mu.Lock()
	defer w.mu.Unlock()
	return append([]writeRec(nil), w.writes...)
}

// TestWorkerMetronome pins the fixed-cadence contract: a wake (state change)
// emits one burst at the configured rate — evenly spaced slots anchored to the
// wake, no sleep past the last slot — and the burst never waits on a status
// round trip (the fake device never replies; a regulator-era worker would
// block a second on Status and trigger a reconnect). 55 bulbs = 5 packets at
// the default 500 pps = 2 ms spacing.
func TestWorkerMetronome(t *testing.T) {
	const bulbs = 55 // 5 packets per burst (11 entries/packet)
	bindings := make([]BulbBinding, bulbs)
	for i := range bindings {
		bindings[i] = BulbBinding{Light: LightID(strconv.Itoa(i + 1)), ID: uint8(i + 1)}
	}
	st := &Station{Name: "t", Bulbs: bindings, Pacing: PacingConfig{HoldRefresh: time.Hour}}
	o := New([]*Station{st})

	fw := &recClockWriter{}
	d := radio.NewDevice(fw)
	st.dev.Store(d)
	defer func() {
		d.Close()
		st.dev.Store(nil)
	}()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go st.worker(ctx, o)

	// First burst: 5 packets, ~2 ms spacing, bounded duration.
	o.SetLights(map[LightID]Lemtone{"1": {Lm: 1000, F: 1}})

	deadline := time.Now().Add(2 * time.Second)
	for fw.count() < 5 {
		if time.Now().After(deadline) {
			t.Fatalf("first burst stalled at %d writes", fw.count())
		}
		time.Sleep(5 * time.Millisecond)
	}
	checkBurst(t, fw.snapshot(), 5, 15*time.Millisecond)

	// Second burst after another state change re-anchors from the new wake.
	time.Sleep(20 * time.Millisecond)
	o.SetLights(map[LightID]Lemtone{"1": {Lm: 500, F: 1}})

	deadline = time.Now().Add(2 * time.Second)
	for fw.count() < 10 {
		if time.Now().After(deadline) {
			t.Fatalf("second burst stalled at %d writes", fw.count())
		}
		time.Sleep(5 * time.Millisecond)
	}
	// Only the writes of the second burst are examined: the first five are
	// from the earlier window.
	checkBurst(t, fw.snapshot()[5:], 5, 15*time.Millisecond)
}

// checkBurst asserts `want` writes are evenly spaced: each gap between 1 ms and
// 6 ms (target 2 ms at default 500 pps; the window is generous for loaded CI)
// and the whole burst lands within `maxSpan` of its first write.
func checkBurst(t *testing.T, writes []writeRec, want int, maxSpan time.Duration) {
	t.Helper()
	if len(writes) != want {
		t.Fatalf("burst wrote %d packets, want %d", len(writes), want)
	}
	if writes[0].n <= 0 {
		t.Fatalf("zero-length write")
	}
	for i := 1; i < len(writes); i++ {
		gap := writes[i].t.Sub(writes[i-1].t)
		if gap < time.Millisecond || gap > 6*time.Millisecond {
			t.Fatalf("burst gap %d = %v, want ~2 ms even spacing", i, gap)
		}
	}
	if span := writes[len(writes)-1].t.Sub(writes[0].t); span > maxSpan {
		t.Fatalf("burst span %v exceeds %v (sleeped past the last slot?)", span, maxSpan)
	}
}

// TestWorkerSendsRelayFrame pins that a station with relays appends exactly one
// RelaysUpdate frame per wake after its bulb frames (2 bulbs -> 1 bulb packet).
func TestWorkerSendsRelayFrame(t *testing.T) {
	st := &Station{
		Name:   "t",
		Bulbs:  []BulbBinding{{Light: "1", ID: 1}, {Light: "2", ID: 2}},
		Relays: []RelayBinding{{Light: "64", ID: 64}},
		Pacing: PacingConfig{HoldRefresh: time.Hour},
	}
	o := New([]*Station{st})

	fw := &recClockWriter{}
	d := radio.NewDevice(fw)
	st.dev.Store(d)
	defer func() {
		d.Close()
		st.dev.Store(nil)
	}()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go st.worker(ctx, o)

	o.SetRelays(map[LightID]bool{"64": true})
	deadline := time.Now().Add(2 * time.Second)
	for fw.count() < 2 {
		if time.Now().After(deadline) {
			t.Fatalf("burst stalled at %d writes, want 2 (bulbs + relays)", fw.count())
		}
		time.Sleep(5 * time.Millisecond)
	}
	time.Sleep(50 * time.Millisecond)
	if n := fw.count(); n != 2 {
		t.Fatalf("writes = %d, want 2 (one bulb packet + one RelaysUpdate)", n)
	}
}
