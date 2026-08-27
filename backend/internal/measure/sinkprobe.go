package measure

import (
	"context"
	"sync"
	"time"

	"arclamp/internal/state"
)

// SinkProbe is a Sink that times how fast light state actually arrives at a
// consumer. It holds the pipeline's governing tick period so it can infer how
// many pump beats were lost between two deliveries (latest-value drops). It
// implements sink.Sink structurally (Name + Run) so measure does not import
// the sink package and stays dependency-light.
type SinkProbe struct {
	name     string
	interval time.Duration

	mu       sync.Mutex
	cadence  Dur // wall-clock gap between successive deliveries
	latency  Dur // wall-now - State.InitialTime at receipt (e2e staleness of
	//     the value that reached the sink)
	source   Dur // gap in State.InitialTime between deliveries (pump cadence seen)
	skipped  int64
	lastInit int64
	lastAt   time.Time
	first    time.Time
}

// NewSinkProbe creates a probe sink. pumpInterval is the scene pump period
// (10ms) used for drop inference.
func NewSinkProbe(name string, pumpInterval time.Duration) *SinkProbe {
	return &SinkProbe{name: name, interval: pumpInterval}
}

func (s *SinkProbe) Name() string { return s.name }

func (s *SinkProbe) Run(ctx context.Context, in <-chan *state.State) error {
	for {
		select {
		case <-ctx.Done():
			return nil
		case st, ok := <-in:
			if !ok {
				return nil
			}
			s.observe(st, time.Now())
		}
	}
}

func (s *SinkProbe) observe(st *state.State, at time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.first.IsZero() {
		s.first = at
	}
	if !s.lastAt.IsZero() {
		s.cadence.Add(at.Sub(s.lastAt))
	}
	if init := st.InitialTime; init > 0 {
		if s.lastInit > 0 {
			delta := float64(init - s.lastInit)
			if delta > 0 {
				s.source.Add(time.Duration(delta) * time.Millisecond)
				perBeat := float64(s.interval) / float64(time.Millisecond)
				missing := int64(delta/perBeat + 0.5) - 1
				if missing > 0 {
					s.skipped += missing
				}
			}
		}
		if d := at.UnixMilli() - init; d > 0 {
			s.latency.Add(time.Duration(d) * time.Millisecond)
		}
		s.lastInit = init
	}
	s.lastAt = at
}

// SinkResult is the reduced, reportable form of a SinkProbe.
type SinkResult struct {
	Name     string
	Received int64
	Skipped  int64 // frames inferred lost to latest-value drops
	Cadence  Dur   // delivery gap (jitter of what the lights see)
	Latency  Dur   // end-to-end staleness of delivered values
	Source   Dur   // gaps in the value's pump timestamp
	Elapsed  time.Duration
}

// Result returns a snapshot of the sink's timing.
func (s *SinkProbe) Result() SinkResult {
	s.mu.Lock()
	defer s.mu.Unlock()
	el := time.Duration(0)
	if !s.first.IsZero() {
		el = time.Since(s.first)
	}
	return SinkResult{
		Name:     s.name,
		Received: int64(s.cadence.Count()),
		Skipped:  s.skipped,
		Cadence:  s.cadence,
		Latency:  s.latency,
		Source:   s.source,
		Elapsed:  el,
	}
}