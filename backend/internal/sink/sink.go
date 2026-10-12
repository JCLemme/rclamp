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
// channel is >= OnThreshold (see RadioSink / mapRelays).
const OnThreshold = 128
