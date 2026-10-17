// Package sink defines the scene pipelines' leaves (§9): the log sink, the
// websocket state stream, and the radio sink.
package sink

import (
	"context"

	"arclamp/internal/state"
)

// Sink consumes the final scene state. Each sink receives its own buffered
// channel; the orchestrator drops the oldest in a sink's buffer when it is far
// behind (latest-value semantics, never blocking the pipeline).
type Sink interface {
	// Run drives the sink until ctx cancels, consuming states from `in`.
	Run(ctx context.Context, in <-chan *state.State) error
	Name() string
}

// OnThreshold is the relay cut: a relay light is on when its `on` channel is
// >= OnThreshold (see RadioSink / mapRelays). 1 is on and 0 is off; anything
// in between switches at the halfway point.
const OnThreshold = 0.5

// LumensPerBrightness is what brightness 1.0 means: 1000 lm, a fixed unit
// (§4.2), not any one light's maximum.
const LumensPerBrightness = 1000
