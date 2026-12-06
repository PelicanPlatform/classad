package db

import (
	"testing"

	"github.com/PelicanPlatform/classad/collections"
)

// TestArchiveAggregateStopReachesTheRecordRungs: the stop callback of AggregateColsStatsStop and
// AggregateColsStatsRedactedStop is polled by the archive rungs that read records -- the
// vectorized pass and the projected scan -- so a stop that fires abandons the reduce after the
// rows it has read rather than reading the whole archive.
func TestArchiveAggregateStopReachesTheRecordRungs(t *testing.T) {
	f := newVecAggFixture(t, 3000, 300)
	req := AggRequest{
		Constraint: "Committed >= 0",
		GroupCols:  []GroupCol{{Expr: "Wall + Committed", BucketWidth: 1000}},
		Aggs:       []AggSpec{{Func: AggCount, Arg: "*"}},
	}
	counted := func(rows []AggRow) int64 {
		var n int64
		for _, r := range rows {
			v, _ := r.TypedValues[0].IntValue()
			n += v
		}
		return n
	}
	// stopAfter returns a stop that fires on its second poll.
	stopAfter := func() func() bool {
		polls := 0
		return func() bool { polls++; return polls > 1 }
	}
	full, err := f.arch.AggregateColsStats(req.Constraint, req.GroupCols, req.Aggs, nil)
	if err != nil {
		t.Fatal(err)
	}
	all := counted(full)
	if all < 1000 {
		t.Fatalf("the fixture matched %d records; the test needs many", all)
	}

	for _, tc := range []struct {
		name string
		agg  func(string, []GroupCol, []AggSpec, *collections.ScanStats, func() bool) ([]AggRow, error)
	}{
		{"keyed", f.arch.AggregateColsStatsStop},
		{"redacted", f.arch.AggregateColsStatsRedactedStop},
	} {
		t.Run(tc.name+"/vector", func(t *testing.T) {
			var st collections.ScanStats
			rows, err := tc.agg(req.Constraint, req.GroupCols, req.Aggs, &st, stopAfter())
			if err != nil {
				t.Fatal(err)
			}
			if st.Tier != collections.TierVector {
				t.Fatalf("answered by %v, want the vectorized rung", st.Tier)
			}
			if n := counted(rows); n >= all {
				t.Errorf("a stopped reduce counted %d of %d records", n, all)
			}
		})
	}
	t.Run("scan", func(t *testing.T) {
		for _, redact := range []bool{false, true} {
			ladder := f.arch.aggLadder(nil, stopAfter(), redact)
			rows, ok, err := ladder[len(ladder)-1].Answer(req)
			if err != nil || !ok {
				t.Fatalf("redact=%v: ok=%v err=%v", redact, ok, err)
			}
			if n := counted(rows); n >= all {
				t.Errorf("redact=%v: a stopped scan counted %d of %d records", redact, n, all)
			}
		}
	})
}
