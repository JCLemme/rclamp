// Package sink defines the scene pipelines' leaves (§9): the log sink, the
// websocket state stream, and the transmitter stub.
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

// Transmitter maps the logical state onto physical commands. The transport
// encoding is unknown, so it is a stub seam a real driver fills later (§9).
type Transmitter interface {
	Write(ctx context.Context, msg []byte) error
}

// Req relays (brightness)*>=128 -> on.
const OnThreshold = 128
