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

// OnThreshold is the relay cut: a relay light is on when its `brightness`
// channel is >= OnThreshold (see RadioSink / mapRelays). Brightness 1.0 is
// 1000 lm, so this is 400 lm: about half an old bulb's output, until they're
// measured.
const OnThreshold = 0.4

// LumensPerBrightness is what brightness 1.0 means: 1000 lm, a fixed unit
// (§4.2), not any one light's maximum.
const LumensPerBrightness = 1000
