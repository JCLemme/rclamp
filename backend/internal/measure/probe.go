package measure

import (
	"sync"
	"time"
)

// Probe is the in-pipeline supertimer. It is stored on the scene Manager and
// fed from the worker hot path (update round-trip duration, per-node output
// cadence/staleness, and coalesced input frames). Production leaves the
// Manager's probe field nil and no call is ever made; a jitter test installs
// one before starting the manager. Every method is goroutine-safe: the pump
// and the worker goroutines call it concurrently.
type Probe struct {
	mu    sync.Mutex
	nodes map[int64]*probeNode
}

// probeNode is the per-shader timing record.
type probeNode struct {
	id int64

	// Update is the push->STATE_RESP round-trip at this node: it is the real
	// cost of one shader tick as seen by the Go orchestrator, including
	// sandbox marshalling and V8 update(). It is what ultimately gates how
	// fast this stage can turn input into output.
	Update Dur

	// Cadence is the wall-clock spacing between successive outputs published
	// by this node. Deviations from 10ms reveal ticker phase and scheduling
	// jitter at that stage.
	Cadence Dur

	// Stall is the age of output at publish: wall-now - InitialTime. InitialTime
	// is stamped at the pump for the roomtone and carried unchanged, so this
	// accumulates the latency this node contributes to the tail.
	Stall Dur

	// InStall is the wall-clock age of the input frame (now - InitialTime) when
	// this node pushed it into its sandbox.
	InStall Dur

	// Sandbox is the sandbox's self-reported average update() duration per
	// heartbeat (STATUS last_tick_ms, ~1 sample/s). It isolates the cost of
	// V8 update() inside the process from the Go-side round-trip skew.
	Sandbox Dur

	// InSkip counts input frames the node never processed: a new mailbox value
	// arrived before the worker pushed the previous one (latest-value drop
	// upstream of this shader).
	InSkip int64

	lastOut time.Time
}

// NewProbe builds an empty probe.
func NewProbe() *Probe {
	return &Probe{nodes: make(map[int64]*probeNode)}
}

func (p *Probe) node(id int64) *probeNode {
	n, ok := p.nodes[id]
	if !ok {
		n = &probeNode{id: id}
		p.nodes[id] = n
	}
	return n
}

// Update records one push->STATE_RESP round-trip for shader id.
func (p *Probe) Update(id int64, dur time.Duration) {
	p.mu.Lock()
	p.node(id).Update.Add(dur)
	p.mu.Unlock()
}

// Out records a shader publishing its output: cadence from the previous
// publish and the output's cumulative staleness (init is the State.InitialTime
// carried from the pump, in ms).
func (p *Probe) Out(id int64, at time.Time, init int64) {
	p.mu.Lock()
	defer p.mu.Unlock()
	n := p.node(id)
	if !n.lastOut.IsZero() {
		n.Cadence.Add(at.Sub(n.lastOut))
	}
	nowMS := at.UnixMilli()
	if init > 0 {
		if d := nowMS - init; d > 0 {
			n.Stall.Add(time.Duration(d) * time.Millisecond)
		}
	}
	n.lastOut = at
}

// Sandbox records one STATUS last_tick_ms sample for a node. last_tick_ms is
// truncated to whole milliseconds inside the sandbox, so 0 = update() ran in
// under 1ms that second — that is a legitimate (and here, meaningful) sample.
func (p *Probe) Sandbox(id int64, lastTickMs uint16) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.node(id).Sandbox.Add(time.Duration(lastTickMs) * time.Millisecond)
}

// Push records an input frame pushed into a node's sandbox: skipped counts
// frames coalesced since the previous push, and init is the input's InitialTime.
func (p *Probe) Push(id int64, skipped uint64, at time.Time, init int64) {
	p.mu.Lock()
	defer p.mu.Unlock()
	n := p.node(id)
	n.InSkip += int64(skipped)
	nowMS := at.UnixMilli()
	if init > 0 {
		if d := nowMS - init; d > 0 {
			n.InStall.Add(time.Duration(d) * time.Millisecond)
		}
	}
}

// nodeStats is a single node's measurement surfaces.
type NodeStats struct {
	ID      int64
	Update  Dur
	Cadence Dur
	Stall   Dur
	InStall Dur
	Sandbox Dur
	InSkip  int64
}

// Nodes returns a stable snapshot of every recorded shader node.
func (p *Probe) Nodes() []NodeStats {
	p.mu.Lock()
	defer p.mu.Unlock()
	ids := make([]int64, 0, len(p.nodes))
	for id := range p.nodes {
		ids = append(ids, id)
	}
	sortInts(ids)
	out := make([]NodeStats, 0, len(ids))
	for _, id := range ids {
		n := p.nodes[id]
		out = append(out, NodeStats{
			ID:      id,
			Update:  n.Update,
			Cadence: n.Cadence,
			Stall:   n.Stall,
			InStall: n.InStall,
			Sandbox: n.Sandbox,
			InSkip:  n.InSkip,
		})
	}
	return out
}

func sortInts(ids []int64) {
	for i := 1; i < len(ids); i++ {
		for j := i; j > 0 && ids[j] < ids[j-1]; j-- {
			ids[j], ids[j-1] = ids[j-1], ids[j]
		}
	}
}