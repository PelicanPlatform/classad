package collections

import (
	"fmt"
	"reflect"
	"testing"

	"github.com/PelicanPlatform/classad/classad"
)

// EvalExprRows through the segment indexes (exprRowsReadPlan), held to a brute force over the whole
// ads under every read: the planner's, forced through the index, and forced to a full walk. The
// fixture is built so each part of the candidate walk is reached: segments the index rules out,
// blocks inside a surviving segment holding no candidate, a prefix whose postings intersect to
// nothing, a disjunction over indexed attributes, plans impossible on their face, and segments
// sealed before an attribute was indexed, which no index covers.

// exprIdxAd is record i. User is "needle" on one short run, which lands in a few blocks of one
// segment; a needle's Owner is always own0, so `User == "needle" && Owner == "own2"` meets two
// non-empty postings in that segment and intersects to nothing.
func exprIdxAd(i int) string {
	user, owner := fmt.Sprintf("user%02d", i%20), fmt.Sprintf("own%d", i%3)
	if i >= 300 && i < 312 {
		user, owner = "needle", "own0"
	}
	return fmt.Sprintf("Key = %d\nClusterId = %d\nUser = %q\nOwner = %q\nGrp = \"g%d\"\nWall = %d\n",
		i, i, user, owner, i%7, (i*37)%5000)
}

func TestEvalExprRowsIndexRead(t *testing.T) {
	a, err := OpenArchive(ArchiveOptions{
		Dir: t.TempDir(), SegmentSize: 1 << 14, RowGroupBytes: 1536,
		CategoricalAttrs: []string{"User", "Owner"}, ValueAttrs: []string{"ClusterId"},
		// An index added later reaches only the newest segments: the rest are sealed without it.
		IndexBackfillBytes: 1 << 14,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	var ads []*classad.ClassAd
	appendN := func(from, to int) {
		for i := from; i < to; i++ {
			ad, err := classad.ParseOld(exprIdxAd(i))
			if err != nil {
				t.Fatal(err)
			}
			if err := a.Append(ad); err != nil {
				t.Fatal(err)
			}
			ads = append(ads, ad)
		}
	}
	appendN(0, 1200)
	if !a.BuildAndEnableSchemaScan(4000, 8) {
		t.Fatal("no columnar state")
	}
	for a.c.ColumnarizeSealed() > 0 {
	}
	a.Reindex()
	if !a.AddIndex([]string{"Grp"}, nil) {
		t.Fatal("AddIndex changed nothing")
	}
	appendN(1200, 1300)

	exprs := []string{"Key", "Wall * 2"}
	cases := []struct {
		cons string
		// want says what the planner's read must show: a segment skipped by its index, a segment no
		// index covers, or nothing read at all.
		indexSkip, unindexed, nothing bool
	}{
		{cons: `User == "needle"`, indexSkip: true},
		{cons: `User == "needle" && Owner == "own2"`, indexSkip: true},
		{cons: `User == "needle" || User == "user03"`},
		{cons: `User == "needle" || ClusterId < 20`, indexSkip: true},
		// Impossible on their face: equalities on a value-indexed attribute the planner folds to
		// nothing, alone and as every disjunct of a disjunction.
		{cons: `User == "needle" && ClusterId == 5 && ClusterId == 7`, nothing: true},
		{cons: `(ClusterId == 1 && ClusterId == 2) || (ClusterId == 3 && ClusterId > 900)`, nothing: true},
		{cons: `User == "needle" && User == "user01"`},
		{cons: `Grp == "g3" && ClusterId >= 600`, unindexed: true},
		{cons: `User != "needle"`},
		{cons: `Wall > 4900`},
	}
	reads := []struct {
		name string
		read ExprRowsRead
	}{{"planned", ExprRowsReadPlanned}, {"index", ExprRowsReadIndex}, {"full", ExprRowsReadFull}}
	for _, r := range reads {
		restore := SetExprRowsReadForTest(r.read)
		for _, tc := range cases {
			var st ScanStats
			got, ok := exprRowsTail(t, a, tc.cons, exprs, &st)
			if !ok {
				t.Errorf("%s %q: declined", r.name, tc.cons)
				continue
			}
			if want := exprRowsWholeAdRef(t, ads, tc.cons, exprs); !reflect.DeepEqual(got, want) {
				t.Errorf("%s %q: %d rows, brute force %d", r.name, tc.cons, len(got), len(want))
			}
			if st.SegmentsTotal != st.SegmentsPruned+st.SegmentsScanned {
				t.Errorf("%s %q: segments total %d != pruned %d + scanned %d", r.name, tc.cons, st.SegmentsTotal, st.SegmentsPruned, st.SegmentsScanned)
			}
			if r.read == ExprRowsReadFull {
				if st.SegmentsIndexed+st.SegmentsIndexSkipped+st.SegmentsUnindexed != 0 {
					t.Errorf("full %q consulted an index: %+v", tc.cons, st)
				}
				continue
			}
			switch {
			case tc.nothing && (st.SegmentsScanned != 0 || st.RecordsVisited != 0):
				t.Errorf("%s %q: an impossible plan read %d segments, %d records", r.name, tc.cons, st.SegmentsScanned, st.RecordsVisited)
			case tc.indexSkip && st.SegmentsIndexSkipped == 0:
				t.Errorf("%s %q: no segment skipped by its index: %+v", r.name, tc.cons, st)
			case tc.unindexed && (st.SegmentsUnindexed == 0 || st.SegmentsIndexed == 0):
				t.Errorf("%s %q: want indexed and unindexed segments: %+v", r.name, tc.cons, st)
			}
		}
		restore()
	}
}
