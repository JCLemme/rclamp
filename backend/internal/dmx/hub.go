package dmx

import (
	"context"
	"log/slog"
	"sync"
	"time"
)

// Sender is one DMX transport instance (one Art-Net socket, one sACN socket,
// one USB interface). It maps logical universe names to its own addressing and
// owns packetisation and sequencing.
type Sender interface {
	Send(Frame) error
	Close() error
}

// Output is one sender plus the universes it carries and how often it must
// refresh them.
type Output struct {
	Name      string
	Universes []string
	Refresh   time.Duration
	Sender    Sender
}

type runner struct {
	out       *Output
	latest    map[string][]byte
	lastErrAt time.Time
}

// Hub holds the latest slot buffer per universe and re-sends each output's
// universes on that output's cadence. New states replace the buffers; the
// refresh keeps the wire alive when the scene is static.
type Hub struct {
	logger *slog.Logger

	mu      sync.Mutex
	runners []*runner

	cancel context.CancelFunc
	wg     sync.WaitGroup
}

// NewHub builds a hub with every output universe initialised to black. The
// caller supplies built outputs: their refresh and universes are already valid.
func NewHub(outputs []*Output, logger *slog.Logger) *Hub {
	h := &Hub{logger: logger}
	for _, out := range outputs {
		r := &runner{out: out, latest: make(map[string][]byte, len(out.Universes))}
		for _, name := range out.Universes {
			r.latest[name] = make([]byte, MaxSlots)
		}
		h.runners = append(h.runners, r)
	}
	return h
}

// SetFrames publishes the latest complete buffers. Frames for universes no
// output carries are ignored. Non-blocking and safe to call from the sink.
func (h *Hub) SetFrames(frames []Frame) {
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, r := range h.runners {
		for _, f := range frames {
			if _, ok := r.latest[f.Universe]; ok {
				r.latest[f.Universe] = f.Slots
			}
		}
	}
}

// Start begins one refresh goroutine per output. Each closes its sender when
// ctx is done.
func (h *Hub) Start(ctx context.Context) {
	ctx, h.cancel = context.WithCancel(ctx)
	for _, r := range h.runners {
		h.wg.Add(1)
		go func(r *runner) {
			defer h.wg.Done()
			r.run(ctx, h)
		}(r)
	}
}

// Stop cancels the refresh goroutines and waits for senders to close.
func (h *Hub) Stop() {
	if h.cancel != nil {
		h.cancel()
	}
	h.wg.Wait()
}

func (r *runner) run(ctx context.Context, h *Hub) {
	defer func() {
		if err := r.out.Sender.Close(); err != nil {
			h.logger.Warn("dmx close", "output", r.out.Name, "err", err)
		}
	}()

	ticker := time.NewTicker(r.out.Refresh)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			for _, f := range h.snapshot(r) {
				if err := r.out.Sender.Send(f); err != nil {
					r.warn(h, err)
				}
			}
		}
	}
}

// snapshot returns this runner's current frames in configured universe order.
func (h *Hub) snapshot(r *runner) []Frame {
	h.mu.Lock()
	defer h.mu.Unlock()
	frames := make([]Frame, 0, len(r.out.Universes))
	for _, name := range r.out.Universes {
		if slots, ok := r.latest[name]; ok {
			frames = append(frames, Frame{Universe: name, Slots: slots})
		}
	}
	return frames
}

// warn logs a send error at most once a second per output: at refresh rates a
// dead destination must not flood the log or stall the hub.
func (r *runner) warn(h *Hub, err error) {
	now := time.Now()
	if now.Sub(r.lastErrAt) < time.Second {
		return
	}
	r.lastErrAt = now
	h.logger.Warn("dmx send", "output", r.out.Name, "err", err)
}
