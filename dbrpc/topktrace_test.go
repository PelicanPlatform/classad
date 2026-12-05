package dbrpc

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/PelicanPlatform/classad/collections"
)

// stepLine renders a traced query's steps for a failure message.
func stepLine(p *collections.QueryPhases) string {
	var b strings.Builder
	for _, s := range p.RecordedSteps() {
		fmt.Fprintf(&b, " %s[%s rows=%d scanned=%d skipped=%d %v]", s.Step.Name(), s.Outcome.Name(), s.Rows,
			s.SegmentsScanned, s.SegmentsSkipped, s.Duration().Round(time.Microsecond))
	}
	return b.String()
}

// checkSteps asserts a traced query recorded exactly want, in order, each inside the query and
// none overlapping the next.
func checkSteps(t *testing.T, name string, r TraceResult, want []collections.Step) []collections.StepSpan {
	t.Helper()
	p := &r.Query.Phases
	got := p.RecordedSteps()
	if len(got) != len(want) {
		t.Fatalf("%s: steps%s, want %d of them", name, stepLine(p), len(want))
	}
	var prevEnd time.Duration
	for i, s := range got {
		if s.Step != want[i] {
			t.Errorf("%s: step %d is %s, want %s:%s", name, i, s.Step.Name(), want[i].Name(), stepLine(p))
		}
		if s.First < prevEnd || s.End < s.First || s.End > r.Query.Duration {
			t.Errorf("%s: step %s spans [%v, %v], after a step ending %v in a %v query", name, s.Step.Name(),
				s.First, s.End, prevEnd, r.Query.Duration)
		}
		prevEnd = s.End
	}
	return got
}

// A traced top-K reports, for the span its server draws, every pass it ran as a step -- the
// columnar cutoff, the zone-ordered walk or the projection, then the encode -- with the ORDER BY,
// the scan counts and the phases inside them; and the same query untraced records none of it.
func TestTopKTraceSteps(t *testing.T) {
	c, next := phaseCorpus(t, 8000, 1000)
	proj := []string{"ClusterId", "Owner", "CompletionDate"}
	const k = 20

	t.Run("archive, cutoff narrows", func(t *testing.T) {
		rows, err := c.TopK(tracedCtx(), "history", "JobStatus == 4", proj, "CompletionDate", true, k)
		if err != nil {
			t.Fatal(err)
		}
		r := next()
		q := r.Query
		if !r.HasQuery || q.Op != "TopK" || q.Table != "history" || q.Limit != k || q.Rows != len(rows) || q.Rows != k {
			t.Fatalf("query %+v, want TopK on history, k=%d, %d rows", q, k, len(rows))
		}
		if q.OrderAttr != "CompletionDate" || !q.Desc {
			t.Errorf("order %q desc=%v, want CompletionDate desc", q.OrderAttr, q.Desc)
		}
		if q.Scan.SegmentsTotal == 0 || q.Scan.Phases != nil {
			t.Errorf("scan %+v: want the cutoff's counts, without the phase pointer", q.Scan)
		}
		steps := checkSteps(t, "archive cutoff", r, []collections.Step{collections.StepTopKCutoff, collections.StepTopKProject, collections.StepEncode})
		if steps[0].Outcome != collections.OutcomeNarrowed || int(steps[0].Rows) <= k {
			t.Errorf("cutoff %s rows=%d, want narrowed over more than %d", steps[0].Outcome.Name(), steps[0].Rows, k)
		}
		if steps[1].Rows != k || steps[2].Rows != k {
			t.Errorf("project kept %d and encode wrote %d, want %d each", steps[1].Rows, steps[2].Rows, k)
		}
		if steps[1].SegmentsScanned == 0 {
			t.Errorf("the projection step counts no segment:%s", stepLine(&q.Phases))
		}
		for _, ph := range []collections.Phase{collections.PhasePlan, collections.PhaseEncode, collections.PhaseWrite} {
			if q.Phases.Dur[ph] <= 0 {
				t.Errorf("phase %s not recorded:%s", ph.Name(), phaseLine(r))
			}
		}
	})

	t.Run("archive, string filter walks in zone order", func(t *testing.T) {
		// A string comparison is not a numeric conjunction, so the columnar cutoff declines and the
		// projection walks the segments best bound first, stopping early.
		rows, err := c.TopK(tracedCtx(), "history", `Owner == "user3"`, proj, "CompletionDate", true, k)
		if err != nil {
			t.Fatal(err)
		}
		r := next()
		steps := checkSteps(t, "zone walk", r, []collections.Step{collections.StepTopKCutoff, collections.StepTopKZoneWalk, collections.StepEncode})
		if steps[0].Outcome != collections.OutcomeDeclined {
			t.Errorf("cutoff outcome %q, want declined", steps[0].Outcome.Name())
		}
		if int(steps[1].Rows) != len(rows) || steps[1].SegmentsScanned == 0 {
			t.Errorf("zone walk rows=%d scanned=%d, want %d rows from at least one segment", steps[1].Rows, steps[1].SegmentsScanned, len(rows))
		}
		if sc := r.Query.Scan; sc.SegmentsOrderSkipped == 0 || int(steps[1].SegmentsSkipped) < sc.SegmentsOrderSkipped {
			t.Errorf("scan order-skipped %d, step skipped %d: want the walk to stop early and its step to count it",
				sc.SegmentsOrderSkipped, steps[1].SegmentsSkipped)
		}
	})

	t.Run("mutable table", func(t *testing.T) {
		if _, err := c.TopK(tracedCtx(), "jobs", "JobStatus == 4", proj, "ClusterId", false, k); err != nil {
			t.Fatal(err)
		}
		r := next()
		if r.Query.OrderAttr != "ClusterId" || r.Query.Desc {
			t.Errorf("order %q desc=%v, want ClusterId asc", r.Query.OrderAttr, r.Query.Desc)
		}
		checkSteps(t, "table", r, []collections.Step{collections.StepTopKCutoff, collections.StepTopKProject, collections.StepEncode})
	})

	t.Run("TopKStats keeps its trailer", func(t *testing.T) {
		var stats collections.ScanStats
		if _, err := c.TopKStats(tracedCtx(), "history", "JobStatus == 4", proj, "CompletionDate", true, k, &stats); err != nil {
			t.Fatal(err)
		}
		r := next()
		if r.Query.Op != "TopK" || stats.SegmentsTotal == 0 || stats.SegmentsScanned != r.Query.Scan.SegmentsScanned {
			t.Errorf("trailer %+v, trace scan %+v: want the same cutoff counts", stats, r.Query.Scan)
		}
		checkSteps(t, "TopKStats", r, []collections.Step{collections.StepTopKCutoff, collections.StepTopKProject, collections.StepEncode})
	})

	t.Run("QueryRaw reports its scan", func(t *testing.T) {
		if _, err := c.QueryRawTable(tracedCtx(), "jobs", "JobStatus == 4", 0); err != nil {
			t.Fatal(err)
		}
		r := next()
		if r.Query.Op != "QueryRaw" || r.Query.Scan.SegmentsTotal == 0 || r.Query.Scan.RowsMatched == 0 {
			t.Errorf("QueryRaw scan %+v: want its counts", r.Query.Scan)
		}
		for _, ph := range []collections.Phase{collections.PhaseParse, collections.PhasePlan, collections.PhaseRecords} {
			if r.Query.Phases.Dur[ph] <= 0 {
				t.Errorf("QueryRaw phase %s not recorded:%s", ph.Name(), phaseLine(r))
			}
		}
	})

	t.Run("untraced records nothing", func(t *testing.T) {
		logs := make(chan QueryLog, 4)
		cl, _ := tracePair(t, ServeOptions{QueryLog: func(q QueryLog) { logs <- q }})
		if _, err := cl.TopK(context.Background(), DefaultTable, "true", []string{"X"}, "X", true, 3); err != nil {
			t.Fatal(err)
		}
		select {
		case q := <-logs:
			if q.Phases.NSteps != 0 || !q.Phases.Start.IsZero() || q.OrderAttr != "X" || !q.Desc {
				t.Errorf("untraced top-K log %+v: want the ORDER BY and no steps", q)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("no QueryLog record")
		}
	})
}
