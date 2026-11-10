package sink

import (
	"context"

	"arclamp/internal/dmx"
	"arclamp/internal/state"
)

// DMXSink is the leaf between the scene pipeline and a set of DMX senders. It
// resolves each complete state to protocol-neutral frames and publishes them to
// the refresh hub; packetisation, pacing and the wire belong to the outputs.
type DMXSink struct {
	router *dmx.Router
	hub    *dmx.Hub
}

// NewDMXSink wraps a validated router and a hub.
func NewDMXSink(router *dmx.Router, hub *dmx.Hub) *DMXSink {
	return &DMXSink{router: router, hub: hub}
}

func (s *DMXSink) Name() string { return "dmx" }

// Run consumes complete states until the sink context cancels. A state change
// only replaces the hub's latest buffers; the hub keeps refreshing them.
func (s *DMXSink) Run(ctx context.Context, in <-chan *state.State) error {
	for {
		select {
		case <-ctx.Done():
			return nil
		case st, ok := <-in:
			if !ok {
				return nil
			}
			s.hub.SetFrames(s.router.Frames(st))
		}
	}
}
