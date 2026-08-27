package measure

import (
	"math"
	"testing"
	"time"
)

// TestDurSummary verifies the Dur sampler's reduction: count, min/max, mean,
// percentiles, and stddev. Exact values are checked so a regression in the
// stat math (e.g. a sign error in the variance) fails loudly instead of
// silently skewing every jitter report.
func TestDurSummary(t *testing.T) {
	var d Dur
	for _, v := range []time.Duration{
		1, 2, 3, 4, 5, 6, 7, 8, 9, 10,
	} {
		d.Add(v)
	}
	s := d.Summary()
	if s.Count != 10 {
		t.Fatalf("count = %d, want 10", s.Count)
	}
	if s.Min != 1*time.Nanosecond || s.Max != 10*time.Nanosecond {
		t.Fatalf("min/max = %v/%v, want 1ns/10ns", s.Min, s.Max)
	}
	if math.Abs(float64(s.Mean)-5.5) > 1.0 {
		t.Fatalf("mean = %v, want 5.5ns", s.Mean)
	}
	if s.P50 != 5*time.Nanosecond && s.P50 != 6*time.Nanosecond {
		t.Fatalf("median = %v, want 5 or 6ns", s.P50)
	}
	// absolute deviation: 4.5,3.5,...,0.5,0.5,...,4.5 -> mean 2.5; stddev
	// = sqrt(sum sq / n). exact population sd:
	var sum, sum2 float64
	for i := 1.0; i <= 10; i++ {
		sum += i
		sum2 += i * i
	}
	want := math.Sqrt(sum2/10 - math.Pow(sum/10, 2))
	if math.Abs(float64(s.Stddev)-want) > 1.0 {
		t.Fatalf("stddev = %v, want %v", s.Stddev, want)
	}
	if s.P90 != 9*time.Nanosecond || s.P99 != 10*time.Nanosecond {
		t.Fatalf("p90/p99 = %v/%v, want 9ns/10ns", s.P90, s.P99)
	}
}

// TestDurEmpty guards against divide-by-zero / garbage on an empty sampler.
func TestDurEmpty(t *testing.T) {
	var d Dur
	if d.Count() != 0 {
		t.Fatalf("count = %d, want 0", d.Count())
	}
	if got := d.Summary(); got.Count != 0 || got.Mean != 0 || got.Max != 0 {
		t.Fatalf("empty summary = %+v, want zero", got)
	}
}

// TestProbeConcurrent exercises the Probe under parallel worker-style calls to
// ensure the goroutine-safe recorder neither races nor loses samples.
func TestProbeConcurrent(t *testing.T) {
	p := NewProbe()
	done := make(chan struct{})
	// Mimic N nodes each calling Out/Update/Push at 100Hz.
	for id := int64(1); id <= 4; id++ {
		go func(node int64) {
			defer func() { done <- struct{}{} }()
			tick := time.NewTicker(time.Millisecond)
			defer tick.Stop()
			for range 50 {
				select {
				case now := <-tick.C:
					p.Out(node, now, now.UnixMilli()-9)
					p.Update(node, 2*time.Millisecond)
					p.Push(node, 0, now, now.UnixMilli()-8)
				}
			}
		}(id)
	}
	for range 4 {
		<-done
	}
	nodes := p.Nodes()
	if len(nodes) != 4 {
		t.Fatalf("got %d nodes, want 4", len(nodes))
	}
	for _, n := range nodes {
		if n.Update.Count() == 0 || n.Cadence.Count() == 0 {
			t.Fatalf("node %d lost samples (update=%d cadence=%d)", n.ID, n.Update.Count(), n.Cadence.Count())
		}
	}
}