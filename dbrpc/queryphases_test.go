package dbrpc

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/PelicanPlatform/classad/collections"
	"github.com/PelicanPlatform/classad/db"
)

// phaseCorpus serves a catalog shaped like the tables traced queries hit: an archive of
// history-shaped ads in several sealed segments with a columnar accelerator, a value index, a
// categorical index and zone maps, plus an unsealed tail appended after the accelerator was
// built; and a persistent mutable table with indexes. Every request the returned client makes
// under tracedCtx is traced, and next returns its TraceResult.
func phaseCorpus(t testing.TB, archiveRows, tableRows int) (*Client, func() TraceResult) {
	t.Helper()
	cat, err := db.OpenCatalog(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	results := make(chan TraceResult, 64)
	s := NewServerCatalog(cat)
	cconn, sconn := netPipe()
	go func() {
		_ = s.ServeConnOpts(sconn, ServeOptions{Privileged: true, IncludePrivate: true,
			TraceRequest: func(context.Context, TracedRequest) func(TraceResult) {
				return func(r TraceResult) { results <- r }
			}})
	}()
	c := NewClient(cconn, WithPeerSessionAttrs(ServerSessionAttrs()), WithTraceContext(TraceContextFromContext))
	t.Cleanup(func() { c.Close(); s.Close(); cat.Close() })

	a, err := cat.CreateArchiveTable("history", db.ArchiveConfig{
		SegmentSize:      1 << 18,
		ZoneAttrs:        []string{"ClusterId", "CompletionDate"},
		ValueAttrs:       []string{"ClusterId"},
		CategoricalAttrs: []string{"Owner"},
	})
	if err != nil {
		t.Fatal(err)
	}
	for i := range archiveRows {
		if aerr := a.AppendOld(historyAd(i)); aerr != nil {
			t.Fatal(aerr)
		}
	}
	if ferr := a.Flush(); ferr != nil {
		t.Fatal(ferr)
	}
	if !a.BuildAndEnableSchemaScan(2000, 8) {
		t.Fatal("no sealed segments: the corpus would not exercise the columnar paths")
	}
	a.Reindex()
	// An unsealed tail, appended after the accelerator and the index were built: walked by
	// record, and indexed only through the read-time catch-up.
	for i := archiveRows; i < archiveRows+archiveRows/20; i++ {
		if aerr := a.AppendOld(historyAd(i)); aerr != nil {
			t.Fatal(aerr)
		}
	}
	if ferr := a.Flush(); ferr != nil {
		t.Fatal(ferr)
	}

	d, err := cat.CreateTable("jobs")
	if err != nil {
		t.Fatal(err)
	}
	d.AddIndex([]string{"Owner"}, []string{"ClusterId"})
	ctx := context.Background()
	for lo := 0; lo < tableRows; lo += 500 {
		tx, err := c.BeginTable(ctx, "jobs")
		if err != nil {
			t.Fatal(err)
		}
		for i := lo; i < min(lo+500, tableRows); i++ {
			if err := tx.NewClassAd(ctx, fmt.Sprintf("%d.0", i), historyAd(i)); err != nil {
				t.Fatal(err)
			}
		}
		if err := tx.Commit(ctx); err != nil {
			t.Fatal(err)
		}
	}
	d.Reindex()

	next := func() TraceResult {
		t.Helper()
		select {
		case r := <-results:
			return r
		case <-time.After(30 * time.Second):
			t.Fatal("no TraceResult delivered")
			return TraceResult{}
		}
	}
	return c, next
}

// historyAd is one completed-job-shaped ad: some thirty attributes, a mix of numbers and strings
// the accelerator columnizes, and an expression (Requirements) a refs projection has to close over.
func historyAd(i int) string {
	var b strings.Builder
	fmt.Fprintf(&b, "ClusterId = %d\nProcId = %d\nOwner = \"user%d\"\nJobStatus = %d\n", i, i%10, i%37, 1+i%5)
	fmt.Fprintf(&b, "CompletionDate = %d\nQDate = %d\nRequestMemory = %d\nRequestCpus = %d\n", 1700000000+i*7, 1700000000+i*7-3600, 512*(1+i%16), 1+i%8)
	fmt.Fprintf(&b, "RemoteWallClockTime = %d.5\nExitCode = %d\nCmd = \"/home/user%d/run.sh\"\nIwd = \"/home/user%d/work/%d\"\n", i%86400, i%3, i%37, i%37, i%100)
	fmt.Fprintf(&b, "Requirements = (TARGET.Memory >= RequestMemory) && (TARGET.Cpus >= RequestCpus)\n")
	for k := range 16 {
		fmt.Fprintf(&b, "Attr%02d = %d\nSAttr%02d = \"v%d\"\n", k, (i*k)%1000, k, (i+k)%50)
	}
	return b.String()
}

// phaseCase is one traced query of the corpus, how to run it, and the phases its path must
// record: a phase too small to move the accounted fraction is still checked by name.
type phaseCase struct {
	name string
	want []collections.Phase
	run  func(ctx context.Context, c *Client) error
}

func phaseCases() []phaseCase {
	proj := []string{"ClusterId", "Owner", "RequestMemory", "Requirements"}
	discard := func([]byte) bool { return true }
	discardStr := func(string) bool { return true }
	return []phaseCase{
		{"wire refs: archive, column-decided filter", []collections.Phase{collections.PhaseParse, collections.PhasePlan, collections.PhaseSnapshot, collections.PhaseZonePrune, collections.PhaseRecords, collections.PhaseWorkerWait, collections.PhaseEmit, collections.PhaseWrite}, func(ctx context.Context, c *Client) error {
			return c.QueryRawWireRefsStream(ctx, "history", "JobStatus == 4", proj, 0, false, discard)
		}},
		{"wire refs: archive, indexed range", []collections.Phase{collections.PhaseParse, collections.PhasePlan, collections.PhaseIndexCatchUp, collections.PhaseSnapshot, collections.PhaseIndexProbe, collections.PhaseRecords, collections.PhaseWrite}, func(ctx context.Context, c *Client) error {
			return c.QueryRawWireRefsStream(ctx, "history", "ClusterId >= 1000 && ClusterId < 3000", proj, 0, false, discard)
		}},
		{"wire refs: archive, reassembling filter", []collections.Phase{collections.PhaseParse, collections.PhasePlan, collections.PhaseRecords, collections.PhaseWorkerWait, collections.PhaseEmit}, func(ctx context.Context, c *Client) error {
			return c.QueryRawWireRefsStream(ctx, "history", `regexp("run", Cmd) && ExitCode == 1`, nil, 0, false, discard)
		}},
		{"wire refs: archive, unconstrained", []collections.Phase{collections.PhasePlan, collections.PhaseSnapshot, collections.PhaseRecords, collections.PhaseWorkerWait, collections.PhaseEmit}, func(ctx context.Context, c *Client) error {
			return c.QueryRawWireRefsStream(ctx, "history", "true", proj, 0, false, discard)
		}},
		{"wire refs: table", []collections.Phase{collections.PhaseParse, collections.PhasePlan, collections.PhaseSnapshot}, func(ctx context.Context, c *Client) error {
			return c.QueryRawWireRefsStream(ctx, "jobs", "JobStatus == 2", proj, 0, false, discard)
		}},
		{"text project refs: archive", []collections.Phase{collections.PhaseParse, collections.PhasePlan, collections.PhaseSnapshot, collections.PhaseRecords, collections.PhaseWrite}, func(ctx context.Context, c *Client) error {
			return c.QueryRawProjectRefsStream(ctx, "history", "JobStatus == 4", proj, 0, discardStr)
		}},
		{"text project refs: table, indexed", []collections.Phase{collections.PhaseParse, collections.PhasePlan, collections.PhaseIndexCatchUp, collections.PhaseIndexProbe, collections.PhaseRecords}, func(ctx context.Context, c *Client) error {
			return c.QueryRawProjectRefsStream(ctx, "jobs", `Owner == "user3"`, proj, 0, discardStr)
		}},
		{"values: archive, column source", []collections.Phase{collections.PhaseParse, collections.PhaseColumnar, collections.PhaseEncode, collections.PhaseWrite}, func(ctx context.Context, c *Client) error {
			_, err := c.QueryValues(ctx, "history", "JobStatus == 4", []string{"ClusterId", "RequestMemory", "Owner"}, 0, false)
			return err
		}},
		{"values: archive, record scan (limit)", []collections.Phase{collections.PhaseParse, collections.PhasePlan, collections.PhaseRecords, collections.PhaseEncode}, func(ctx context.Context, c *Client) error {
			_, err := c.QueryValues(ctx, "history", "JobStatus == 4", []string{"ClusterId", "RequestMemory", "Owner"}, 100000, false)
			return err
		}},
		{"aggregate: archive, columnar group", []collections.Phase{collections.PhaseDeclined, collections.PhaseAggregate, collections.PhaseEncode}, func(ctx context.Context, c *Client) error {
			_, err := c.ArchiveAggregate(ctx, "history", "JobStatus == 4", []string{"Owner"}, []AggSpec{{Func: db.AggCount, Arg: "*"}})
			return err
		}},
		{"aggregate: archive, scan rung", []collections.Phase{collections.PhaseDeclined, collections.PhaseParse, collections.PhasePlan, collections.PhaseRecords, collections.PhaseAggregate, collections.PhaseEncode}, func(ctx context.Context, c *Client) error {
			// Grouped by an expression, which no column holds: the columnar rungs decline.
			_, err := c.ArchiveAggregate(ctx, "history", "JobStatus == 4", []string{"Requirements"}, []AggSpec{{Func: db.AggSum, Arg: "RemoteWallClockTime"}})
			return err
		}},
		{"aggregate: table", []collections.Phase{collections.PhaseParse, collections.PhasePlan, collections.PhaseRecords, collections.PhaseDeclined, collections.PhaseAggregate}, func(ctx context.Context, c *Client) error {
			_, err := c.AggregateTable(ctx, "jobs", "JobStatus == 3", []string{"Owner"}, []AggSpec{{Func: db.AggSum, Arg: "RemoteWallClockTime"}})
			return err
		}},
		{"topk: archive, cutoff narrows", []collections.Phase{collections.PhaseParse, collections.PhaseColumnar, collections.PhasePlan, collections.PhaseEncode, collections.PhaseWrite}, func(ctx context.Context, c *Client) error {
			_, err := c.TopK(ctx, "history", "JobStatus == 4", proj, "CompletionDate", true, 50)
			return err
		}},
		{"topk: archive, zone-ordered walk", []collections.Phase{collections.PhaseParse, collections.PhasePlan, collections.PhaseSnapshot, collections.PhaseRecords, collections.PhaseEncode}, func(ctx context.Context, c *Client) error {
			_, err := c.TopK(ctx, "history", `Owner == "user3"`, proj, "CompletionDate", true, 50)
			return err
		}},
		{"topk: table", []collections.Phase{collections.PhaseParse, collections.PhasePlan, collections.PhaseRecords, collections.PhaseEncode}, func(ctx context.Context, c *Client) error {
			_, err := c.TopK(ctx, "jobs", "JobStatus == 4", proj, "ClusterId", false, 50)
			return err
		}},
		{"topk rows: archive", []collections.Phase{collections.PhaseParse, collections.PhasePlan, collections.PhaseAggregate, collections.PhaseEncode}, func(ctx context.Context, c *Client) error {
			_, err := c.TopKRowsPerGroupTable(ctx, "history", "JobStatus == 4", db.TopKRowsSpec{
				GroupCols: []GroupCol{{Attr: "Owner"}}, OrderBy: []db.TopKOrderTerm{{Attr: "CompletionDate", Desc: true}},
				K: 3, Attrs: []string{"ClusterId", "Owner", "CompletionDate"}})
			return err
		}},
	}
}

// phaseFraction runs one case reps times and returns the trace result whose accounted fraction is
// the median, with that fraction.
func phaseFraction(t testing.TB, c *Client, next func() TraceResult, pc phaseCase, reps int) (TraceResult, float64) {
	t.Helper()
	type obs struct {
		r TraceResult
		f float64
	}
	var all []obs
	for range reps {
		if err := pc.run(tracedCtx(), c); err != nil {
			t.Fatalf("%s: %v", pc.name, err)
		}
		r := next()
		if !r.HasQuery {
			t.Fatalf("%s: the trace carries no query", pc.name)
		}
		f := float64(r.Query.Phases.Accounted()) / float64(r.Query.Duration)
		all = append(all, obs{r, f})
	}
	slices.SortFunc(all, func(a, b obs) int {
		switch {
		case a.f < b.f:
			return -1
		case a.f > b.f:
			return 1
		}
		return 0
	})
	m := all[len(all)/2]
	return m.r, m.f
}

func phaseLine(r TraceResult) string {
	var b strings.Builder
	p := r.Query.Phases
	for ph := range collections.NumPhases {
		if d := p.Dur[ph]; d > 0 {
			fmt.Fprintf(&b, " %s=%v", ph.Name(), d.Round(time.Microsecond))
		}
	}
	if p.Workers > 0 {
		fmt.Fprintf(&b, " [workers=%d busy=%v]", p.Workers, p.WorkerBusy.Round(time.Microsecond))
	}
	if sc := r.Query.Scan; sc.SegmentsTotal > 0 || sc.Tier != collections.TierUnreported {
		fmt.Fprintf(&b, " {tier=%s segs=%d/%d visited=%d coldecided=%d reassembled=%d matched=%d idx=%d/%d/%d cand=%d}",
			sc.Tier, sc.SegmentsScanned, sc.SegmentsTotal, sc.RecordsVisited, sc.RecordsColumnDecided, sc.RecordsReassembled,
			sc.RowsMatched, sc.SegmentsIndexed, sc.SegmentsIndexSkipped, sc.SegmentsUnindexed, sc.IndexCandidates)
	}
	return b.String()
}

// minAccounted is how much of a traced query's duration its phases must explain. What they do
// not reach is time no phase claimed -- request decoding, table resolution, the gaps between one
// recorded interval and the next -- and a phase missing from the instrumentation shows up as a
// large share of it.
const minAccounted = 0.90

// TestPhasesAccountForDuration is the acceptance test for the phase timings: on a corpus that
// exercises the sealed and unsealed, indexed and unindexed, columnar and reassembling paths of the
// ops traced queries spend their time in, the recorded phases must account for most of each
// query's Duration.
func TestPhasesAccountForDuration(t *testing.T) {
	if testing.Short() {
		t.Skip("builds a 40k-record corpus")
	}
	c, next := phaseCorpus(t, 40000, 10000)
	for _, pc := range phaseCases() {
		r, f := phaseFraction(t, c, next, pc, 5)
		t.Logf("%-42s %-9v accounted %5.1f%%:%s", pc.name, r.Query.Duration.Round(time.Microsecond), 100*f, phaseLine(r))
		if f < minAccounted {
			t.Errorf("%s: phases account for %.1f%% of %v, want >= %.0f%%:%s",
				pc.name, 100*f, r.Query.Duration, 100*minAccounted, phaseLine(r))
		}
		if f > 1.0001 {
			t.Errorf("%s: phases sum to %.1f%% of the duration; exclusive phases cannot exceed it", pc.name, 100*f)
		}
		for _, ph := range pc.want {
			if r.Query.Phases.Dur[ph] <= 0 {
				t.Errorf("%s: phase %s not recorded:%s", pc.name, ph.Name(), phaseLine(r))
			}
		}
		if w := r.Query.Phases.Dur[collections.PhaseWrite]; w != r.WriteBlocked {
			t.Errorf("%s: write phase %v != WriteBlocked %v", pc.name, w, r.WriteBlocked)
		}
	}
}

// Only a traced request is timed. QueryLog sees every query, and its Phases are zero -- no start,
// nothing accounted -- for one that arrived without a trace context or reached a server with no
// TraceRequest hook; the same query traced reports them to both the hook and QueryLog.
func TestOnlyTracedQueriesAreTimed(t *testing.T) {
	logs := make(chan QueryLog, 16)
	results := make(chan TraceResult, 16)
	c, _ := tracePair(t, ServeOptions{
		QueryLog: func(q QueryLog) { logs <- q },
		TraceRequest: func(context.Context, TracedRequest) func(TraceResult) {
			return func(r TraceResult) { results <- r }
		},
	}, WithPeerSessionAttrs(ServerSessionAttrs()), WithTraceContext(TraceContextFromContext))
	ctx := context.Background()
	tx, err := c.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for i := range 50 {
		if err = tx.NewClassAd(ctx, fmt.Sprintf("k%d", i), fmt.Sprintf("X = %d", i)); err != nil {
			t.Fatal(err)
		}
	}
	if err = tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	query := func(ctx context.Context) {
		t.Helper()
		if _, err := c.QueryRawProjectRefs(ctx, DefaultTable, "X >= 10", []string{"X"}, 0); err != nil {
			t.Fatal(err)
		}
	}
	nextLog := func() QueryLog {
		t.Helper()
		select {
		case q := <-logs:
			return q
		case <-time.After(5 * time.Second):
			t.Fatal("no QueryLog record")
			return QueryLog{}
		}
	}

	query(ctx)
	if q := nextLog(); !q.Phases.Start.IsZero() || q.Phases.Accounted() != 0 || q.Phases.Dur != ([collections.NumPhases]time.Duration{}) {
		t.Errorf("an untraced query was timed: %+v", q.Phases)
	}

	query(tracedCtx())
	q := nextLog()
	if q.Phases.Start.IsZero() || q.Phases.Dur[collections.PhaseRecords] <= 0 {
		t.Errorf("a traced query's QueryLog carries no phases: %+v", q.Phases)
	}
	if q.Scan.Phases != nil {
		t.Error("QueryLog.Scan carries the request's phase pointer")
	}
	select {
	case r := <-results:
		if r.Query.Phases.Dur != q.Phases.Dur {
			t.Errorf("the trace's phases %v differ from QueryLog's %v", r.Query.Phases.Dur, q.Phases.Dur)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("no TraceResult")
	}
}
