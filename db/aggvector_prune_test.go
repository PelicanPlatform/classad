package db

import (
	"fmt"
	"math"
	"sort"
	"strings"
	"testing"

	"github.com/PelicanPlatform/classad/classad"
	"github.com/PelicanPlatform/classad/collections"
)

// The aggregate rungs under a selective indexed predicate. The columnar count, NumStats and grouped
// passes decline a constraint an index can prune (indexCanPrune), and the vectorized rung below them
// then took it: it walked every segment, where the record scan it displaced visited only the index's
// candidates. These hold the vectorized rung to the scan's pruning, and its answers to the scan's and
// a brute force's.

// pruneUsers is the User of record i: "needle" on two short runs, which land in a few segments, and
// one of 40 users elsewhere. Owner is categorical too, on every record.
func pruneUser(i int) string {
	if (i >= 1200 && i < 1260) || (i >= 6100 && i < 6130) {
		return "needle"
	}
	return fmt.Sprintf("user%02d", i%40)
}

func pruneAd(i int) string {
	var b strings.Builder
	fmt.Fprintf(&b, "ClusterId = %d\nCpus = %d\nWall = %d\nStatus = %d\nUser = %q\nOwner = %q\n",
		i, 1+i%4, (i*37)%5000, 1+i%4, pruneUser(i), fmt.Sprintf("own%d", i%3))
	if i%5 == 0 {
		fmt.Fprintf(&b, "Ratio = %d.5\n", i%7)
	}
	return b.String()
}

type pruneFixture struct {
	arch *ArchiveTable
	mut  *DB
	ads  []*classad.ClassAd
	// mutAds is the mutable table's records, which diverge from the archive's after the fixture
	// rewrites some of them.
	mutAds []*classad.ClassAd
}

// newPruneFixture builds an archive of n records in small segments, with a categorical index on
// User and Owner, a value index on ClusterId and a columnar accelerator; and a mutable table of the
// same records with the same indexes, some of them then rewritten through delta records and some
// deleted, so its candidate walk meets superseded versions, deltas and an unindexed tail.
func newPruneFixture(tb testing.TB, n int) *pruneFixture {
	tb.Helper()
	cat, err := OpenCatalogConfig(CatalogConfig{Dir: tb.TempDir()})
	if err != nil {
		tb.Fatal(err)
	}
	tb.Cleanup(func() { cat.Close() })
	a, err := cat.CreateArchiveTable("history", ArchiveConfig{
		SegmentSize:      1 << 12,
		CategoricalAttrs: []string{"User", "Owner"},
		ValueAttrs:       []string{"ClusterId"},
	})
	if err != nil {
		tb.Fatal(err)
	}
	d, err := OpenConfig(Config{Dir: tb.TempDir(), CategoricalAttrs: []string{"User", "Owner"},
		ValueAttrs: []string{"ClusterId"}, DeltaMax: 4})
	if err != nil {
		tb.Fatal(err)
	}
	tb.Cleanup(func() { d.Close() })
	f := &pruneFixture{arch: a, mut: d}
	for i := 0; i < n; i++ {
		ad, err := classad.ParseOld(pruneAd(i))
		if err != nil {
			tb.Fatal(err)
		}
		if err := a.Append(ad); err != nil {
			tb.Fatal(err)
		}
		if err := d.Put(fmt.Sprint(i), ad); err != nil {
			tb.Fatal(err)
		}
		f.ads = append(f.ads, ad)
	}
	if !a.BuildAndEnableSchemaScan(4000, 8) {
		tb.Fatal("no columnar state")
	}
	a.Reindex()
	d.EnableSchemaScan(4000, 8)

	// over is the attributes rewritten per record; deleted the records removed.
	over := map[int]map[string]string{}
	deleted := map[int]bool{}
	// set rewrites attr of every record i with i%every == 0 through a delta record.
	set := func(every int, attr, expr string) {
		tx := d.Begin()
		for i := 0; i < n; i += every {
			if err := tx.SetAttribute(fmt.Sprint(i), attr, expr); err != nil {
				tb.Fatal(err)
			}
			if over[i] == nil {
				over[i] = map[string]string{}
			}
			over[i][attr] = expr
		}
		if err := tx.Commit(); err != nil {
			tb.Fatal(err)
		}
	}
	// Inside the prefix the index then covers: deltas carrying User, which the index posts, and
	// deltas of Wall alone, which inherit User from the record they amend -- needles among them --
	// and which only the delta scope can admit.
	set(37, "User", `"needle"`)
	set(7, "Wall", "7777")
	d.Reindex()
	// Past it: the unindexed tail.
	set(53, "Wall", "9999")
	set(41, "User", `"user07"`)
	for i := 5; i < n; i += 101 {
		if _, err := d.Delete(fmt.Sprint(i)); err != nil {
			tb.Fatal(err)
		}
		deleted[i] = true
	}
	for i := 0; i < n; i++ {
		if deleted[i] {
			continue
		}
		ad := f.ads[i]
		if len(over[i]) > 0 {
			var err error
			if ad, err = classad.ParseOld(pruneAd(i)); err != nil {
				tb.Fatal(err)
			}
			for attr, expr := range over[i] {
				e, err := classad.ParseExprOld(expr)
				if err != nil {
					tb.Fatal(err)
				}
				ad.InsertExpr(attr, e)
			}
		}
		f.mutAds = append(f.mutAds, ad)
	}
	return f
}

// pruneShape is one aggregate request of the regression shape.
type pruneShape struct {
	name   string
	groups []GroupCol
	aggs   []AggSpec
}

func pruneShapes() []pruneShape {
	return []pruneShape{
		{name: "count", aggs: []AggSpec{{Func: AggCount, Arg: "*"}}},
		{name: "numstats", aggs: []AggSpec{
			{Func: AggSum, Arg: "Wall"}, {Func: AggMin, Arg: "Wall"}, {Func: AggMax, Arg: "Wall"},
			{Func: AggAvg, Arg: "Cpus"}, {Func: AggCount, Arg: "Ratio"},
		}},
		{name: "groupstats", groups: []GroupCol{{Attr: "Status"}}, aggs: []AggSpec{
			{Func: AggCount, Arg: "*"}, {Func: AggSum, Arg: "Wall"}, {Func: AggMax, Arg: "Cpus"},
		}},
		{name: "expression", groups: []GroupCol{{Expr: "Cpus * 10"}}, aggs: []AggSpec{
			{Func: AggSum, Expr: "Wall * Cpus"}, {Func: AggCount, Arg: "*", Filter: "Wall > 1000"},
		}},
		{name: "distribution", aggs: []AggSpec{
			{Func: AggMedian, Arg: "Wall"}, {Func: AggPercentile, Arg: "Wall", Param: 0.9},
			{Func: AggMedian, Expr: "Wall + Cpus"},
		}},
	}
}

// TestVectorRungPrunesBySelectiveIndex is the regression: each shape under `User == "needle"` is
// answered by the vectorized rung, equal to the reference scan and a brute force, having skipped the
// segments the User index proves hold no needle.
func TestVectorRungPrunesBySelectiveIndex(t *testing.T) {
	f := newPruneFixture(t, 9000)
	const constraint = `User == "needle"`
	needleSegs := 0
	{
		var st collections.ScanStats
		if _, err := f.arch.AggregateColsStats("true", nil, []AggSpec{{Func: AggSum, Expr: "Cpus"}}, &st); err != nil {
			t.Fatal(err)
		}
		if st.SegmentsTotal < 200 {
			t.Fatalf("fixture has %d segments, want at least 200", st.SegmentsTotal)
		}
		t.Logf("segments: %d", st.SegmentsTotal)
	}
	{
		var st collections.ScanStats
		seq, err := f.arch.QueryProjectStats(constraint, []string{"User"}, &st)
		if err != nil {
			t.Fatal(err)
		}
		for range seq {
		}
		needleSegs = st.SegmentsIndexed + st.SegmentsUnindexed
		t.Logf("scan: %+v", st)
	}
	for _, sh := range pruneShapes() {
		t.Run(sh.name, func(t *testing.T) {
			var st collections.ScanStats
			got, err := f.arch.AggregateColsStats(constraint, sh.groups, sh.aggs, &st)
			if err != nil {
				t.Fatal(err)
			}
			if st.Tier != collections.TierVector {
				t.Fatalf("answered by %v, want the vectorized rung", st.Tier)
			}
			t.Logf("segments scanned=%d pruned=%d of %d; index-skipped=%d; records visited=%d matched=%d",
				st.SegmentsScanned, st.SegmentsPruned, st.SegmentsTotal, st.SegmentsIndexSkipped, st.RecordsVisited, st.RowsMatched)
			if st.SegmentsPruned == 0 {
				t.Errorf("no segment pruned: %+v", st)
			}
			if st.SegmentsScanned > needleSegs {
				t.Errorf("scanned %d segments, the index leaves %d: %+v", st.SegmentsScanned, needleSegs, st)
			}
			if st.SegmentsIndexSkipped == 0 {
				t.Errorf("no segment skipped by its index: %+v", st)
			}
			if st.RowsMatched != 90 {
				t.Errorf("matched %d rows, want 90", st.RowsMatched)
			}
			want := bruteAggregateQ(t, f.ads, constraint, sh.groups, sh.aggs)
			compareVecAgg(t, "vector", got, want)
			compareVecAgg(t, "scan", pruneScan(t, f.arch, constraint, sh.groups, sh.aggs), want)
		})
	}
}

// pruneScan is the archive's reference scan rung, driven alone.
func pruneScan(t *testing.T, a *ArchiveTable, constraint string, groups []GroupCol, aggs []AggSpec) []AggRow {
	t.Helper()
	ladder := a.aggLadder(nil, nil, false)
	rows, ok, err := ladder[len(ladder)-1].Answer(AggRequest{Constraint: constraint, GroupCols: groups, Aggs: aggs})
	if err != nil || !ok {
		t.Fatalf("scan: ok=%v err=%v", ok, err)
	}
	return rows
}

// TestVectorRungIndexDifferential: across selective and unselective predicates -- disjunctions,
// conjunctions with value ranges, negations, =?= -- every shape on the archive's ladder and the
// mutable table's equals the reference scan and a brute force.
func TestVectorRungIndexDifferential(t *testing.T) {
	f := newPruneFixture(t, 6000)
	constraints := []string{
		`User == "needle"`,
		`User =?= "needle"`,
		`User == "needle" || User == "user07"`,
		`User == "needle" || Owner == "own1"`,
		`User == "needle" && ClusterId >= 1210 && ClusterId < 1240`,
		`User == "user03" && Wall > 2500`,
		`ClusterId >= 100 && ClusterId < 400`,
		`ClusterId == 1234 || ClusterId == 4321`,
		`User != "needle"`,
		`!(User == "needle")`,
		`User =!= "needle" && Status == 2`,
		`User == "nobody"`,
		`User == "needle" && User == "user01"`,
		`Owner == "own2"`,
		`Wall > 4000`,
		`true`,
		`(User == "needle" || ClusterId < 50) && Cpus > 1`,
		`toLower(User) == "needle"`,
	}
	for _, c := range constraints {
		for _, sh := range pruneShapes() {
			t.Run(c+"/"+sh.name, func(t *testing.T) {
				want := bruteAggregateQ(t, f.ads, c, sh.groups, sh.aggs)
				var st collections.ScanStats
				got, err := f.arch.AggregateColsStats(c, sh.groups, sh.aggs, &st)
				if err != nil {
					t.Fatal(err)
				}
				compareVecAgg(t, fmt.Sprintf("archive (%v)", st.Tier), got, want)
				compareVecAgg(t, "scan", pruneScan(t, f.arch, c, sh.groups, sh.aggs), want)

				var mst collections.ScanStats
				mrows, err := f.mut.AggregateColsStats(c, sh.groups, sh.aggs, &mst, nil)
				if err != nil {
					t.Fatal(err)
				}
				compareVecAgg(t, fmt.Sprintf("mutable (%v)", mst.Tier), mrows, bruteAggregateQ(t, f.mutAds, c, sh.groups, sh.aggs))
				t.Logf("archive %v idx=%d skip=%d unidx=%d pruned=%d/%d; mutable %v idx=%d skip=%d unidx=%d",
					st.Tier, st.SegmentsIndexed, st.SegmentsIndexSkipped, st.SegmentsUnindexed, st.SegmentsPruned, st.SegmentsTotal,
					mst.Tier, mst.SegmentsIndexed, mst.SegmentsIndexSkipped, mst.SegmentsUnindexed)
			})
		}
	}
}

// bruteAggregateQ is bruteAggregate plus the exact distribution aggregates, computed over the whole
// ads with their own sort.
func bruteAggregateQ(t *testing.T, ads []*classad.ClassAd, constraint string, groups []GroupCol, aggs []AggSpec) map[string][]classad.Value {
	t.Helper()
	want := bruteAggregate(t, ads, constraint, groups, aggs)
	var dist []int
	for i, a := range aggs {
		if a.Func == AggMedian || a.Func == AggPercentile {
			dist = append(dist, i)
		}
	}
	if len(dist) == 0 {
		return want
	}
	if len(groups) != 0 {
		t.Fatal("bruteAggregateQ: distribution aggregates are brute-forced ungrouped only")
	}
	cons, err := classad.ParseExpr(constraint)
	if err != nil {
		t.Fatal(err)
	}
	for _, i := range dist {
		a := aggs[i]
		src := a.Expr
		if src == "" {
			src = a.Arg
		}
		e, err := classad.ParseExpr(src)
		if err != nil {
			t.Fatal(err)
		}
		var xs []float64
		allInt := true
		for _, ad := range ads {
			if b, err := cons.Eval(ad).BoolValue(); err != nil || !b {
				continue
			}
			v := e.Eval(ad)
			if !v.IsInteger() && !v.IsReal() {
				continue
			}
			if v.IsReal() {
				allInt = false
			}
			x, _ := v.NumberValue()
			xs = append(xs, x)
		}
		sort.Float64s(xs)
		var v classad.Value
		switch {
		case len(xs) == 0:
			v = classad.NewUndefinedValue()
		case a.Func == AggMedian && len(xs)%2 == 0:
			v = classad.NewRealValue((xs[len(xs)/2-1] + xs[len(xs)/2]) / 2)
		default:
			k := len(xs) / 2
			if a.Func == AggPercentile {
				k = int(math.Floor(a.Param * float64(len(xs))))
				k = min(max(k, 0), len(xs)-1)
			}
			if allInt {
				v = classad.NewIntValue(int64(xs[k]))
			} else {
				v = classad.NewRealValue(xs[k])
			}
		}
		for key := range want {
			want[key][i] = v
		}
	}
	return want
}
