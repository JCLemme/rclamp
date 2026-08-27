package measure

import (
	"fmt"
	"io"
	"text/tabwriter"
	"time"
)

func fmtDur(d time.Duration) string {
	return d.Round(time.Microsecond).String()
}

// durSummary formats a DurStats as one descriptive line.
func durSummary(d DurStats) string {
	if d.Count == 0 {
		return "no samples"
	}
	return fmt.Sprintf("n=%d mean=%s p50=%s p90=%s p99=%s min=%s max=%s stddev=%s",
		d.Count, fmtDur(d.Mean), fmtDur(d.P50), fmtDur(d.P90), fmtDur(d.P99),
		fmtDur(d.Min), fmtDur(d.Max), fmtDur(d.Stddev))
}

// pps returns "p50/p99" for a stats set, or "-" when empty.
func pps(d DurStats) string {
	if d.Count == 0 {
		return "-"
	}
	return fmt.Sprintf("%s/%s", fmtDur(d.P50), fmtDur(d.P99))
}

// ReportNodeTable writes the per-stage timing table. Every column other than
// skip is a p50/p99 pair of that duration's distribution.
func ReportNodeTable(w io.Writer, nodes []NodeStats) {
	tw := tabwriter.NewWriter(w, 2, 4, 2, ' ', 0)
	fmt.Fprintln(tw, "node\tupdates n\tupdate-roundtrip\tsandbox-avg\tout-n\tout-cadence\tout-stall\tin-stall\tinput-skip")
	for _, n := range nodes {
		u := n.Update.Summary()
		c := n.Cadence.Summary()
		fmt.Fprintf(tw, "%d\t%d\t%s\t%s\t%d\t%s\t%s\t%s\t%d\n",
			n.ID, u.Count, pps(u), pps(n.Sandbox.Summary()), c.Count, pps(c),
			pps(n.Stall.Summary()), pps(n.InStall.Summary()), n.InSkip)
	}
	tw.Flush()
}

// ReportSink writes the end-of-line consumer result: delivery cadence (what a
// smooth gradient is actually rendered at), end-to-end staleness at the light,
// the observed pump cadence, and inferred lost frames.
func ReportSink(w io.Writer, r SinkResult) {
	fmt.Fprintf(w, "sink %q: %d deliveries / %d lost frames\n", r.Name, r.Received, r.Skipped)
	fmt.Fprintf(w, "  delivery cadence (jitter): %s\n", durSummary(r.Cadence.Summary()))
	fmt.Fprintf(w, "  end-to-end latency at light:  %s\n", durSummary(r.Latency.Summary()))
	fmt.Fprintf(w, "  source pump cadence observed: %s\n", durSummary(r.Source.Summary()))
}