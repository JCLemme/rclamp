// Package measure is the jitter-harness instrumentation spine. It is purely a
// testing aid: production leaves the scene probe nil (zero cost), and the urn
// package imports nothing beyond the standard library. It provides three
// pieces:
//
//   - Dur, an exact duration sampler that reduces raw samples to the summary a
//     jitter report shows (min/max/mean/p50/p90/p99/stddev).
//   - Probe, an in-pipeline recorder that the scene Manager feeds from its
//     worker hot path (update round-trips, per-node cadence and staleness,
//     input-frame skips), so a jitter test gets per-stage attribution.
//   - SinkProbe, a sink that times how fast the final state actually reaches a
//     sink: arrival cadence, end-to-end staleness, source pitch, and inferred
//     dropped frames.
//
// "Jitter" here is measured as the variance of end-to-end latency and of
// delivery cadence: a smooth gradient shader is only as smooth as the tick
// phases let it be. Each stage is a 10ms ticker; three or more independent
// tickers with arbitrary phase offsets mean a value rendered from its own
// wall-clock ms is quantum it shows in 10ms steps and its transit time from
// source to sink drifts (that drift is what the eye reads as jitter/stepping).
package measure

import (
	"math"
	"sort"
	"time"
)

// Dur is an exact duration sampler. All values are retained so percentiles
// are exact rather than bucket-approximated; a jitter run records a few
// hundred to a few thousand samples, so that is cheap.
type Dur struct {
	n    int
	min  float64
	max  float64
	sum  float64
	sum2 float64
	s    []float64
}

// Add records one duration sample.
func (d *Dur) Add(v time.Duration) {
	f := float64(v)
	if d.n == 0 || f < d.min {
		d.min = f
	}
	if d.n == 0 || f > d.max {
		d.max = f
	}
	d.sum += f
	d.sum2 += f * f
	d.s = append(d.s, f)
	d.n++
}

// Count returns the number of samples recorded.
func (d *Dur) Count() int { return d.n }

// Summary reduces the samples to the values a report prints.
func (d *Dur) Summary() DurStats {
	if d.n == 0 {
		return DurStats{}
	}
	mean := d.sum / float64(d.n)
	variance := d.sum2/float64(d.n) - mean*mean
	if variance < 0 {
		variance = 0
	}
	sorted := make([]float64, len(d.s))
	copy(sorted, d.s)
	sort.Float64s(sorted)
	return DurStats{
		Count:  d.n,
		Min:    time.Duration(d.min),
		Max:    time.Duration(d.max),
		Mean:   time.Duration(mean),
		Stddev: time.Duration(math.Sqrt(variance)),
		P50:    quantile(sorted, 0.50),
		P90:    quantile(sorted, 0.90),
		P99:    quantile(sorted, 0.99),
	}
}

func quantile(sorted []float64, q float64) time.Duration {
	if len(sorted) == 0 {
		return 0
	}
	i := int(math.Ceil(q*float64(len(sorted)))) - 1
	if i < 0 {
		i = 0
	}
	if i >= len(sorted) {
		i = len(sorted) - 1
	}
	return time.Duration(sorted[i])
}

// DurStats is the reduced form printed by a jitter report.
type DurStats struct {
	Count  int
	Min    time.Duration
	Max    time.Duration
	Mean   time.Duration
	Stddev time.Duration
	P50    time.Duration
	P90    time.Duration
	P99    time.Duration
}