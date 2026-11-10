package dmx

import (
	"context"
	"io"
	"log/slog"
	"sync"
	"testing"
	"time"
)

type fakeSender struct {
	mu     sync.Mutex
	frames []Frame
	closed bool
}

func (f *fakeSender) Send(fr Frame) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.frames = append(f.frames, fr)
	return nil
}

func (f *fakeSender) Close() error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.closed = true
	return nil
}

func (f *fakeSender) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.frames)
}

func (f *fakeSender) last() Frame {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.frames) == 0 {
		return Frame{}
	}
	return f.frames[len(f.frames)-1]
}

func (f *fakeSender) isClosed() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.closed
}

func TestHubRefreshesLatestFrames(t *testing.T) {
	fs := &fakeSender{}
	h := NewHub([]*Output{{
		Name:      "fake",
		Universes: []string{"u"},
		Refresh:   5 * time.Millisecond,
		Sender:    fs,
	}}, slog.New(slog.NewTextHandler(io.Discard, nil)))

	ctx, cancel := context.WithCancel(context.Background())
	h.Start(ctx)
	defer func() {
		cancel()
		h.Stop()
	}()

	// The hub sends black before the first state, and keeps refreshing.
	waitFor(t, func() bool { return fs.count() >= 2 })
	first := fs.last()
	if first.Universe != "u" || len(first.Slots) != MaxSlots {
		t.Fatalf("initial frame = %+v", first)
	}
	for i, v := range first.Slots {
		if v != 0 {
			t.Fatalf("initial slot %d = %d, want 0", i+1, v)
		}
	}

	slots := make([]byte, MaxSlots)
	slots[0] = 42
	h.SetFrames([]Frame{{Universe: "u", Slots: slots}})
	waitFor(t, func() bool {
		last := fs.last()
		return len(last.Slots) > 0 && last.Slots[0] == 42
	})

	// Static state still refreshes.
	before := fs.count()
	waitFor(t, func() bool { return fs.count() >= before+2 })

	cancel()
	h.Stop()
	if !fs.isClosed() {
		t.Fatal("sender not closed on stop")
	}
}

func TestHubMirrorsUniverseToEveryOutput(t *testing.T) {
	a, b := &fakeSender{}, &fakeSender{}
	h := NewHub([]*Output{
		{Name: "a", Universes: []string{"u"}, Refresh: 5 * time.Millisecond, Sender: a},
		{Name: "b", Universes: []string{"u"}, Refresh: 5 * time.Millisecond, Sender: b},
	}, slog.New(slog.NewTextHandler(io.Discard, nil)))

	ctx, cancel := context.WithCancel(context.Background())
	h.Start(ctx)
	defer cancel()

	slots := make([]byte, MaxSlots)
	slots[9] = 77
	h.SetFrames([]Frame{{Universe: "u", Slots: slots}})
	waitFor(t, func() bool {
		af, bf := a.last(), b.last()
		return len(af.Slots) > 9 && af.Slots[9] == 77 && len(bf.Slots) > 9 && bf.Slots[9] == 77
	})

	cancel()
	h.Stop()
	if !a.isClosed() || !b.isClosed() {
		t.Fatal("outputs not all closed on stop")
	}
}

func TestHubIgnoresUncarriedUniverses(t *testing.T) {
	fs := &fakeSender{}
	h := NewHub([]*Output{{
		Name:      "fake",
		Universes: []string{"u"},
		Refresh:   5 * time.Millisecond,
		Sender:    fs,
	}}, slog.New(slog.NewTextHandler(io.Discard, nil)))

	ctx, cancel := context.WithCancel(context.Background())
	h.Start(ctx)
	defer cancel()

	h.SetFrames([]Frame{{Universe: "other", Slots: []byte{9}}})
	waitFor(t, func() bool { return fs.count() >= 2 })
	last := fs.last()
	if last.Universe != "u" || last.Slots[0] != 0 {
		t.Fatalf("uncarried universe reached a sender: %+v", last)
	}

	cancel()
	h.Stop()
}

func waitFor(t *testing.T, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatal("condition not met within 2s")
}
