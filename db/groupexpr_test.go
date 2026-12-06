package db

import (
	"fmt"
	"strings"
	"testing"

	"github.com/PelicanPlatform/classad/classad"
	"github.com/PelicanPlatform/classad/collections"
)

// GROUP BY an expression (GroupCol.Expr), served by a table's reference scan.

// groupExprAd is one seeded record. RequestMemory is an EXPRESSION over MemoryUsage on every
// third record, so the group key reads an attribute whose value exists only through its
// closure. Wall is a real on odd records and an int on even ones, with integral values, so an
// expression that tells the two apart (`Wall / 3600`) groups differently from one that does
// not. L is a list, absent on every fifth record.
func groupExprAd(i int) string {
	var b strings.Builder
	fmt.Fprintf(&b, "ClusterId = %d\nOwner = \"%s\"\nJobStatus = %d\nCpus = %d\n",
		i, []string{"alice", "bob", "carol"}[i%3], 1+i%5, 1+i%4)
	fmt.Fprintf(&b, "ResidentSetSize = %d\nMemoryUsage = ((ResidentSetSize + 1023) / 1024)\n", (1+i%6)*1024*1024)
	if i%3 == 0 {
		b.WriteString("RequestMemory = ifThenElse(MemoryUsage =!= undefined, MemoryUsage, 2048)\n")
	} else {
		fmt.Fprintf(&b, "RequestMemory = %d\n", 1024*(1+i%4))
	}
	if i%2 == 1 {
		fmt.Fprintf(&b, "Wall = %d.0\n", 3600+i%3)
	} else {
		fmt.Fprintf(&b, "Wall = %d\n", 3600+i%3)
	}
	if i%5 != 0 {
		fmt.Fprintf(&b, "L = { %s }\n", strings.TrimSuffix(strings.Repeat("1, ", 1+i%3), ", "))
	}
	return b.String()
}

// groupExprTables builds the same records into a mutable table and an archive, each with its
// accelerators built: the archive keeps a categorical index on Owner and both are columnarized,
// so a rung that groups by attribute is available to answer -- and must not.
func groupExprTables(t *testing.T, n int) (*DB, *ArchiveTable) {
	t.Helper()
	cat, err := OpenCatalogConfig(CatalogConfig{Dir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cat.Close() })
	d, err := cat.CreateTable("jobs")
	if err != nil {
		t.Fatal(err)
	}
	a, err := cat.CreateArchiveTable("history", ArchiveConfig{
		SegmentSize:      1 << 14,
		CategoricalAttrs: []string{"Owner"},
	})
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < n; i++ {
		ad, err := classad.ParseOld(groupExprAd(i))
		if err != nil {
			t.Fatal(err)
		}
		if err := d.Put(fmt.Sprint(i), ad); err != nil {
			t.Fatal(err)
		}
		if err := a.Append(ad); err != nil {
			t.Fatal(err)
		}
	}
	d.EnableSchemaScan(4000, 8)
	a.BuildAndEnableSchemaScan(4000, 8)
	return d, a
}

// wholeAdGroups is the reference: the expression evaluated against each WHOLE matching ad --
// no projection -- reduced by COUNT(*) and SUM(Cpus).
func wholeAdGroups(t *testing.T, ads func(string) (func(func(*classad.ClassAd) bool), error),
	constraint, expr string, width int64) map[string][]string {
	t.Helper()
	ex, err := classad.ParseExpr(expr)
	if err != nil {
		t.Fatal(err)
	}
	seq, err := ads(constraint)
	if err != nil {
		t.Fatal(err)
	}
	rows, err := AggregateValues(func(yield func([]classad.Value) bool) {
		for ad := range seq {
			if !yield([]classad.Value{ex.Eval(ad), ad.EvaluateAttr("Cpus")}) {
				return
			}
		}
	}, []string{"k", "Cpus"}, []GroupCol{{Attr: "k", BucketWidth: width}}, groupExprAggs, []int{0}, []int{-1, 1}, nil)
	if err != nil {
		t.Fatal(err)
	}
	return aggRowMap(t, rows)
}

var groupExprAggs = []AggSpec{{Func: AggCount, Arg: "*"}, {Func: AggSum, Arg: "Cpus"}}

func sameGroups(t *testing.T, what string, got, want map[string][]string) {
	t.Helper()
	if len(got) != len(want) {
		t.Errorf("%s: %d groups, want %d\n got  %v\n want %v", what, len(got), len(want), got, want)
	}
	for k, w := range want {
		g, ok := got[k]
		if !ok || strings.Join(g, ",") != strings.Join(w, ",") {
			t.Errorf("%s: group %q = %v, want %v", what, k, g, w)
		}
	}
}

func TestGroupExprMatchesWholeAdEval(t *testing.T) {
	d, a := groupExprTables(t, 3000)
	tables := []struct {
		name string
		ads  func(string) (func(func(*classad.ClassAd) bool), error)
		agg  func(string, []GroupCol, []AggSpec, *collections.ScanStats) ([]AggRow, error)
	}{
		{"mutable", func(c string) (func(func(*classad.ClassAd) bool), error) {
			s, err := d.Query(c)
			return s, err
		}, func(c string, g []GroupCol, ag []AggSpec, st *collections.ScanStats) ([]AggRow, error) {
			return d.AggregateColsStats(c, g, ag, st, nil)
		}},
		{"archive", func(c string) (func(func(*classad.ClassAd) bool), error) {
			s, err := a.Query(c)
			return s, err
		}, a.AggregateColsStats},
		{"mutable-redacted", func(c string) (func(func(*classad.ClassAd) bool), error) {
			s, err := d.Query(c)
			return s, err
		}, func(c string, g []GroupCol, ag []AggSpec, st *collections.ScanStats) ([]AggRow, error) {
			return d.AggregateColsStatsRedacted(c, g, ag, st, nil)
		}},
		{"archive-redacted", func(c string) (func(func(*classad.ClassAd) bool), error) {
			s, err := a.Query(c)
			return s, err
		}, a.AggregateColsStatsRedacted},
	}
	for _, tc := range []struct {
		expr, constraint string
		width            int64
	}{
		{"RequestMemory + 1", "true", 0}, // reads an attribute that is an expression on some records
		{"Wall / 3600", "true", 0},       // int division on some records, real on others
		{"size(L)", "true", 0},           // a list binds as a list, not undefined
		{`Owner == "alice"`, "JobStatus > 2", 0},
		{`strcat(Owner, "-", JobStatus)`, "true", 0},
		{"Wall * 10", "true", 7}, // bucketed
		{"42", "true", 0},        // reads no attribute at all
	} {
		for _, tb := range tables {
			var st collections.ScanStats
			rows, err := tb.agg(tc.constraint, []GroupCol{{Expr: tc.expr, BucketWidth: tc.width}}, groupExprAggs, &st)
			if err != nil {
				t.Fatalf("%s %q: %v", tb.name, tc.expr, err)
			}
			want := wholeAdGroups(t, tb.ads, tc.constraint, tc.expr, tc.width)
			if len(want) < 2 && tc.expr != "42" {
				t.Fatalf("%q: the reference has %d groups; the fixture does not exercise it", tc.expr, len(want))
			}
			sameGroups(t, tb.name+" "+tc.expr, aggRowMap(t, rows), want)
		}
	}
}

// TestGroupExprIntRealDistinct pins the case a client-side shortcut (group by the inputs, then
// evaluate) gets wrong: the store folds 3601.0 into 3601 as a GROUP of Wall, but `Wall / 3600`
// is 1 for the int and 1.0002... for the real.
func TestGroupExprIntRealDistinct(t *testing.T) {
	_, a := groupExprTables(t, 60)
	rows, err := a.AggregateCols("Wall == 3601", []GroupCol{{Expr: "Wall / 3600"}}, []AggSpec{{Func: AggCount, Arg: "*"}})
	if err != nil {
		t.Fatal(err)
	}
	got := aggRowMap(t, rows)
	if len(got) != 2 {
		t.Fatalf("Wall / 3600 over int and real 3601: got groups %v, want the int's 1 and the real's quotient", got)
	}
	if _, ok := got["1"]; !ok {
		t.Errorf("no group for the int quotient 1: %v", got)
	}
}

// TestGroupExprSkipsAttributeRungs is the reason the ladder hands a group expression straight
// to its reference scan: every rung above it reads a group column by ATTRIBUTE. Attr is set to
// an attribute those rungs can serve -- Owner is categorically indexed and columnar -- so a
// rung that answered would group by Owner, and the answer would be visibly wrong.
func TestGroupExprSkipsAttributeRungs(t *testing.T) {
	d, a := groupExprTables(t, 3000)
	groups := []GroupCol{{Attr: "Owner", Expr: "JobStatus * 100"}}
	aggs := []AggSpec{{Func: AggCount, Arg: "*"}}

	// Unconstrained COUNT(*) is the archive's index rung; constrained, its columnar one.
	for _, constraint := range []string{"true", "Cpus > 1"} {
		// Without the Expr, a rung other than the scan answers -- or this test proves nothing.
		var plain collections.ScanStats
		if _, err := a.AggregateColsStats(constraint, []GroupCol{{Attr: "Owner"}}, aggs, &plain); err != nil {
			t.Fatal(err)
		}
		if plain.Tier == collections.TierScan {
			t.Fatalf("archive %q: GROUP BY Owner fell to the scan; the fixture has no rung to skip", constraint)
		}
		var st collections.ScanStats
		rows, err := a.AggregateColsStats(constraint, groups, aggs, &st)
		if err != nil {
			t.Fatal(err)
		}
		if st.Tier != collections.TierScan && st.Tier != collections.TierVector {
			t.Errorf("archive %q: answered by %v, want the vectorized rung or the record scan", constraint, st.Tier)
		}
		for _, r := range rows {
			if !strings.HasSuffix(r.Group[0], "00") {
				t.Errorf("archive %q: group %q is not a JobStatus*100 value: grouped by Attr", constraint, r.Group[0])
			}
		}
		rows, err = d.AggregateColsStats(constraint, groups, aggs, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		for _, r := range rows {
			if !strings.HasSuffix(r.Group[0], "00") {
				t.Errorf("mutable %q: group %q is not a JobStatus*100 value: grouped by Attr", constraint, r.Group[0])
			}
		}
	}
	// The exported columnar entry points decline on their own, for a caller outside a ladder.
	if _, ok := GroupedFromColumns(a, "true", groups, aggs); ok {
		t.Error("GroupedFromColumns served a group expression")
	}
	// The user-aggregate rung serves only a user-defined aggregate over a column; without the
	// Expr it must serve this request, or the decline below proves nothing.
	userAggs := []AggSpec{{Func: AggUser, UserFunc: registerOnce(t, "groupexpr_sum_col", ladderSumColAgg{}), Arg: "Cpus"}}
	if _, ok, err := GroupedUserFromColumns(d, "true", []GroupCol{{Attr: "Owner"}}, userAggs); err != nil || !ok {
		t.Fatalf("GroupedUserFromColumns declined GROUP BY Owner (err %v); the decline below proves nothing", err)
	}
	if _, ok, _ := GroupedUserFromColumns(d, "true", groups, userAggs); ok {
		t.Error("GroupedUserFromColumns served a group expression")
	}
}

func TestGroupExprProjection(t *testing.T) {
	attrs, groupCol, aggCol := AggProjection(
		[]GroupCol{{Attr: "Owner"}, {Expr: "RequestMemory / Cpus"}},
		[]AggSpec{{Func: AggSum, Arg: "Cpus"}})
	if strings.Join(attrs, ",") != "Owner,RequestMemory,Cpus" {
		t.Errorf("attrs = %v", attrs)
	}
	if groupCol[0] != 0 || groupCol[1] != -1 || aggCol[0] != 2 {
		t.Errorf("groupCol = %v, aggCol = %v", groupCol, aggCol)
	}
}

func TestGroupExprRefusedOffTheScan(t *testing.T) {
	g := []GroupCol{{Attr: "Owner", Expr: "Cpus + 1"}}
	if err := (TopKRowsSpec{K: 1, OrderBy: []TopKOrderTerm{{Attr: "Cpus"}}, GroupCols: g}).validate(); err == nil {
		t.Error("top-k rows accepted a group expression")
	}
	if _, err := compileJoinAgg(JoinAggSpec{GroupCols: g, Aggs: []AggSpec{{Func: AggCount, Arg: "*"}}}); err == nil {
		t.Error("a join aggregate accepted GroupCol.Expr")
	}
}
