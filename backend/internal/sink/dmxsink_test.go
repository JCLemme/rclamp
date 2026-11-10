package sink

import (
	"context"
	"io"
	"log/slog"
	"testing"
	"time"

	"arclamp/internal/dmx"
	"arclamp/internal/state"
)

type captureSender struct {
	frames chan dmx.Frame
	closed chan struct{}
}

func newCaptureSender() *captureSender {
	return &captureSender{frames: make(chan dmx.Frame, 32), closed: make(chan struct{})}
}

func (c *captureSender) Send(f dmx.Frame) error {
	select {
	case c.frames <- f:
	default: // the test only needs a recent frame
	}
	return nil
}

func (c *captureSender) Close() error {
	close(c.closed)
	return nil
}

func TestDMXSinkPublishesRenderedFrames(t *testing.T) {
	cfg := &dmx.Config{
		Universes: map[string]dmx.UniverseConfig{
			"u": {ArtNet: &dmx.ArtNetUniverse{Universe: 1}},
		},
		Profiles: map[string]dmx.Profile{
			"dim": {Color: dmx.ColorDim},
		},
		Bindings: []dmx.Binding{
			{Light: 1, Universe: "u", Address: 1, Profile: "dim"},
		},
	}
	sender := newCaptureSender()
	hub := dmx.NewHub([]*dmx.Output{{
		Name:      "capture",
		Universes: []string{"u"},
		Refresh:   5 * time.Millisecond,
		Sender:    sender,
	}}, slog.New(slog.NewTextHandler(io.Discard, nil)))

	ctx, cancel := context.WithCancel(context.Background())
	hub.Start(ctx)
	defer cancel()

	s := NewDMXSink(dmx.NewRouter(cfg), hub)
	in := make(chan *state.State, 1)
	done := make(chan error, 1)
	go func() { done <- s.Run(ctx, in) }()

	in <- &state.State{Lights: []state.LightState{
		{ID: 1, Channels: map[string]float32{"brightness": 0.5}},
	}}

	deadline := time.After(2 * time.Second)
	for {
		select {
		case f := <-sender.frames:
			if len(f.Slots) > 0 && f.Slots[0] == 128 {
				cancel()
				if err := <-done; err != nil {
					t.Fatalf("Run: %v", err)
				}
				hub.Stop()
				select {
				case <-sender.closed:
				case <-time.After(time.Second):
					t.Fatal("sender not closed")
				}
				return
			}
		case <-deadline:
			t.Fatal("no frame with slot 1 = 128")
		}
	}
}
