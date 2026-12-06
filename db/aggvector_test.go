package db

import (
	"errors"
	"fmt"
	"math"
	"sort"
	"strings"
	"sync"
	"testing"

	"github.com/PelicanPlatform/classad/classad"
	"github.com/PelicanPlatform/classad/collections"
	"github.com/PelicanPlatform/classad/collections/scriptudf"
	"github.com/PelicanPlatform/classad/collections/vm"
)

// The vectorized columnar rung (GroupedFromVectors), held to three things: its answers equal the
// record scan's and an independent brute force over the whole ads; it is the rung that answered
// (TierVector); and the expressions were evaluated as vectors (ExprBlocksVector), with the
// fallbacks the fixture is built to provoke showing up in their own counts. The scan returns the
// same numbers, so only the counts can see a regression to it.

// vecAggScript is a ClassAd Script module registered as native functions: a scalar helper, and one
// reading a nested ad by subscript, which a vector cannot carry.
const vecAggScript = `
def w1units(wall, cpus):
    if (wall ?: 0) <= 0:
        return undefined
    c = cpus ?: 1
    if c < 1:
        c = 1
    return wall * c

def w1files(stats):
    if stats is undefined:
        return undefined
    return (stats["A"] ?: 0) + (stats["B"] ?: 0)
`

var vecAggRegister sync.Once

func registerVecAggScript(t *testing.T) {
	t.Helper()
	var err error
	vecAggRegister.Do(func() {
		mod, perr := vm.ParseScriptModule(vecAggScript)
		if perr != nil {
			err = perr
			return
		}
		for _, name := range mod.Functions() {
			if _, rerr := scriptudf.Register(mod, scriptudf.ClassAdRegistry(), name); rerr != nil {
				err = rerr
				return
			}
		}
	})
	if err != nil {
		t.Fatal(err)
	}
}

// vecAggAd is one record. Sparse is on 1 record in 9 (an expression over Cpus on 1 in 90), Tag on 1
// in 5, OptStats (a nested ad) on 1 in 3, Stats on every record; Owner is absent on 1 in 7.
func vecAggAd(i int) string {
	var b strings.Builder
	fmt.Fprintf(&b, "ClusterId = %d\nCpus = %d\nWall = %d\nCommitted = %d\nStatus = %d\n",
		i, i%5, (i*37)%5000, (i*13)%4000, 1+i%4)
	if i%7 != 0 {
		fmt.Fprintf(&b, "Owner = \"%s\"\n", []string{"alice", "bob", "carol", "dave"}[i%4])
	}
	if i%2 == 0 {
		fmt.Fprintf(&b, "Ratio = %d.25\n", i%11)
	}
	switch {
	case i%90 == 0:
		b.WriteString("Sparse = Cpus * 2\n")
	case i%9 == 0:
		fmt.Fprintf(&b, "Sparse = %d\n", i%100)
	}
	if i%5 == 0 {
		fmt.Fprintf(&b, "Tag = \"t%d\"\n", i%3)
	}
	fmt.Fprintf(&b, "Stats = [ A = %d; B = %d ]\n", i%6, i%4)
	if i%3 == 0 {
		fmt.Fprintf(&b, "OptStats = [ A = %d ]\n", i%5)
	}
	return b.String()
}

type vecAggFixture struct {
	arch *ArchiveTable
	mut  *DB
	ads  []*classad.ClassAd
}

func newVecAggFixture(t *testing.T, sealed, active int) *vecAggFixture {
	t.Helper()
	registerVecAggScript(t)
	cat, err := OpenCatalogConfig(CatalogConfig{Dir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cat.Close() })
	a, err := cat.CreateArchiveTable("history", ArchiveConfig{SegmentSize: 1 << 15})
	if err != nil {
		t.Fatal(err)
	}
	d, err := cat.CreateTable("jobs")
	if err != nil {
		t.Fatal(err)
	}
	f := &vecAggFixture{arch: a, mut: d}
	add := func(i int) {
		ad, err := classad.ParseOld(vecAggAd(i))
		if err != nil {
			t.Fatal(err)
		}
		if err := a.Append(ad); err != nil {
			t.Fatal(err)
		}
		if err := d.Put(fmt.Sprint(i), ad); err != nil {
			t.Fatal(err)
		}
		f.ads = append(f.ads, ad)
	}
	for i := 0; i < sealed; i++ {
		add(i)
	}
	if !a.BuildAndEnableSchemaScan(4000, 8) {
		t.Fatal("no columnar state")
	}
	d.EnableSchemaScan(4000, 8)
	// Appended after the build: a window with no columnar block.
	for i := sealed; i < sealed+active; i++ {
		add(i)
	}
	return f
}

type vecAggCase struct {
	name       string
	constraint string
	groups     []GroupCol
	aggs       []AggSpec
	// wantRecordBlocks says the fixture is built to make the executor decline some expression's
	// blocks (an ad-valued argument); otherwise none may decline.
	wantRecordBlocks bool
	// wantExceptions says some record's tail value is one a vector cannot hold.
	wantExceptions bool
}

func vecAggCases() []vecAggCase {
	return []vecAggCase{
		{
			name:       "expression args and key",
			constraint: "Status != 3",
			groups:     []GroupCol{{Expr: `Owner ?: "UNKNOWN"`}},
			aggs: []AggSpec{
				{Func: AggCount, Arg: "*"},
				{Func: AggSum, Expr: "Wall * w1units(Wall, Cpus)"},
				{Func: AggMax, Expr: "w1units(Wall, Cpus)"},
				{Func: AggMin, Expr: "Committed - Cpus"},
				{Func: AggAvg, Expr: "Ratio * 2"},
				{Func: AggCountDistinct, Expr: "Cpus % 3"},
				{Func: AggCount, Expr: "w1units(Wall, Cpus)"},
			},
		},
		{
			name:       "script and sparse filters",
			constraint: "Wall > 100",
			groups:     []GroupCol{{Attr: "Status"}},
			aggs: []AggSpec{
				{Func: AggCount, Arg: "*", Filter: "Tag isnt undefined"},
				{Func: AggSum, Arg: "Committed", Filter: "(Sparse ?: 0) > 10"},
				{Func: AggCount, Arg: "*", Filter: "w1units(Wall, Cpus) > 4000"},
				{Func: AggCount, Arg: "Tag"},
				{Func: AggCountDistinct, Arg: "Owner"},
			},
			wantExceptions: true, // Sparse is an expression on 1 record in 90
		},
		{
			name:       "sparse expression on a few records",
			constraint: "true",
			groups:     []GroupCol{{Expr: "Cpus * 10"}},
			aggs: []AggSpec{
				{Func: AggSum, Expr: "Sparse ?: 0"},
				{Func: AggCount, Arg: "Sparse"},
			},
			wantExceptions: true,
		},
		{
			name:       "ad-valued arguments",
			constraint: "Status >= 1",
			groups:     []GroupCol{{Expr: `Tag ?: "none"`}},
			aggs: []AggSpec{
				{Func: AggSum, Expr: "w1files(Stats)"},
				{Func: AggSum, Expr: "w1files(OptStats)"},
				{Func: AggSum, Arg: "Cpus", Filter: "OptStats isnt undefined"},
				{Func: AggSum, Expr: "Wall + Cpus"},
			},
			wantRecordBlocks: true,
		},
		{
			name:       "bucketed key expression, ungrouped second",
			constraint: "Committed >= 0",
			groups:     []GroupCol{{Expr: "Wall + Committed", BucketWidth: 1000}},
			aggs:       []AggSpec{{Func: AggCount, Arg: "*"}, {Func: AggSum, Expr: "Cpus * 2"}},
		},
		{
			// MY.X is the row's X wherever it appears; TARGET.X has no target and is undefined.
			name:       "scoped references",
			constraint: "MY.Status != 3",
			groups:     []GroupCol{{Expr: `MY.Owner ?: "UNKNOWN"`}},
			aggs: []AggSpec{
				{Func: AggSum, Expr: "MY.Cpus * 2"},
				{Func: AggCount, Arg: "*", Filter: "MY.Wall > 100"},
				{Func: AggSum, Expr: "TARGET.Cpus ?: 1"},
				{Func: AggMax, Expr: "w1units(MY.Wall, MY.Cpus)"},
			},
			wantRecordBlocks: true, // TARGET.X declines the vector load and is evaluated per record
		},
		{
			name:       "no group",
			constraint: "Cpus > 0",
			aggs:       []AggSpec{{Func: AggSum, Expr: "Wall * Cpus"}, {Func: AggMax, Expr: "Committed / 2.0"}},
		},
	}
}

// TestGroupedFromVectorsDifferential: vector rung against the record scan against brute force,
// with the path asserted.
func TestGroupedFromVectorsDifferential(t *testing.T) {
	f := newVecAggFixture(t, 3000, 300)
	for _, tc := range vecAggCases() {
		t.Run(tc.name, func(t *testing.T) {
			want := bruteAggregate(t, f.ads, tc.constraint, tc.groups, tc.aggs)

			var st collections.ScanStats
			got, err := f.arch.AggregateColsStats(tc.constraint, tc.groups, tc.aggs, &st)
			if err != nil {
				t.Fatal(err)
			}
			if st.Tier != collections.TierVector {
				t.Fatalf("answered by %v, want the vectorized rung", st.Tier)
			}
			if st.ExprBlocksVector == 0 {
				t.Errorf("no (expression, block) was vectorized: %+v", st)
			}
			if st.ExprRowRecords == 0 {
				t.Errorf("the active window's records were not evaluated: %+v", st)
			}
			if tc.wantRecordBlocks != (st.ExprBlocksRecord > 0) {
				t.Errorf("record-evaluated blocks = %d, want them %v: %+v", st.ExprBlocksRecord, tc.wantRecordBlocks, st)
			}
			if tc.wantExceptions != (st.ExprRecordExceptions > 0) {
				t.Errorf("exception records = %d, want them %v: %+v", st.ExprRecordExceptions, tc.wantExceptions, st)
			}
			compareVecAgg(t, "vector", got, want)

			// The reference scan, driven alone.
			ladder := f.arch.aggLadder(nil, nil, false)
			scan, ok, err := ladder[len(ladder)-1].Answer(AggRequest{Constraint: tc.constraint, GroupCols: tc.groups, Aggs: tc.aggs})
			if err != nil || !ok {
				t.Fatalf("scan: ok=%v err=%v", ok, err)
			}
			compareVecAgg(t, "scan", scan, want)

			// The mutable table serves it through the same rung.
			var mst collections.ScanStats
			mrows, err := f.mut.AggregateColsStats(tc.constraint, tc.groups, tc.aggs, &mst, nil)
			if err != nil {
				t.Fatal(err)
			}
			if mst.Tier != collections.TierVector {
				t.Errorf("mutable: answered by %v, want the vectorized rung", mst.Tier)
			}
			compareVecAgg(t, "mutable", mrows, want)
		})
	}
}

// TestGroupedFromVectorsTailLoads pins the cold-tail loader: a query whose only non-schema loads are
// sparse SCALAR attributes vectorizes every block, where the plain loader declined them all.
func TestGroupedFromVectorsTailLoads(t *testing.T) {
	f := newVecAggFixture(t, 3000, 0)
	groups := []GroupCol{{Attr: "Status"}}
	aggs := []AggSpec{
		{Func: AggCount, Arg: "*", Filter: "Tag isnt undefined"},
		{Func: AggSum, Expr: `size(Tag ?: "")`},
		{Func: AggCount, Arg: "*", Filter: "NeverSeenAttr is undefined"},
	}
	var st collections.ScanStats
	got, err := f.arch.AggregateColsStats("Wall >= 0", groups, aggs, &st)
	if err != nil {
		t.Fatal(err)
	}
	if st.Tier != collections.TierVector || st.ExprBlocksVector == 0 || st.ExprBlocksRecord != 0 {
		t.Fatalf("sparse scalar loads did not all vectorize: %+v", st)
	}
	compareVecAgg(t, "vector", got, bruteAggregate(t, f.ads, "Wall >= 0", groups, aggs))
}

// compareVecAgg compares rows to the brute force, as a set keyed by the group text.
func compareVecAgg(t *testing.T, what string, got []AggRow, want map[string][]classad.Value) {
	t.Helper()
	if len(got) != len(want) {
		t.Errorf("%s: %d groups, brute force %d", what, len(got), len(want))
	}
	for _, r := range got {
		key := strings.Join(r.Group, "\x00")
		w, ok := want[key]
		if !ok {
			t.Errorf("%s: group %q not in the brute force", what, key)
			continue
		}
		for i := range w {
			if !vecSameValue(r.TypedValues[i], w[i]) {
				t.Errorf("%s: group %q agg %d = %v, brute force %v", what, key, i, r.TypedValues[i], w[i])
			}
		}
	}
}

// vecSameValue is type-exact: an integer is never equal to a real, so a rung that answers 3.0
// where the reference answers 3 is a difference. Reals compare to the last few bits, since the
// two add a group's values in different orders.
func vecSameValue(a, b classad.Value) bool {
	if a.Type() != b.Type() {
		return false
	}
	if a.IsReal() {
		x, _ := a.NumberValue()
		y, _ := b.NumberValue()
		return x == y || math.Abs(x-y) <= 1e-9*math.Max(math.Abs(x), math.Abs(y))
	}
	return a.Type() == b.Type() && ValueText(a) == ValueText(b)
}

// bruteAggregate evaluates everything against each WHOLE ad and reduces with its own arithmetic,
// independent of aggregateValues.
func bruteAggregate(t *testing.T, ads []*classad.ClassAd, constraint string, groups []GroupCol, aggs []AggSpec) map[string][]classad.Value {
	t.Helper()
	parse := func(s string) *classad.Expr {
		e, err := classad.ParseExpr(s)
		if err != nil {
			t.Fatal(err)
		}
		return e
	}
	cons := parse(constraint)
	type acc struct {
		rows, n  int
		isum     int64
		fsum     float64
		anyReal  bool
		min, max classad.Value
		have     bool
		distinct map[string]bool
	}
	out := map[string][]*acc{}
	var keys []string
	for _, ad := range ads {
		if b, err := cons.Eval(ad).BoolValue(); err != nil || !b {
			continue
		}
		parts := make([]string, len(groups))
		drop := false
		for i, g := range groups {
			src := g.Expr
			if src == "" {
				src = g.Attr
			}
			v := parse(src).Eval(ad)
			if g.BucketWidth > 0 {
				x, err := v.NumberValue()
				if err != nil {
					drop = true
					break
				}
				parts[i] = fmt.Sprint(int64(math.Floor(x/float64(g.BucketWidth))) * g.BucketWidth)
				continue
			}
			parts[i] = GroupValueText(v)
		}
		if drop {
			continue
		}
		key := strings.Join(parts, "\x00")
		as := out[key]
		if as == nil {
			as = make([]*acc, len(aggs))
			for i := range as {
				as[i] = &acc{distinct: map[string]bool{}}
			}
			out[key] = as
			keys = append(keys, key)
		}
		for i, a := range aggs {
			if a.Filter != "" {
				if b, err := parse(a.Filter).Eval(ad).BoolValue(); err != nil || !b {
					continue
				}
			}
			x := as[i]
			x.rows++
			if a.Arg == "*" && a.Expr == "" {
				continue
			}
			src := a.Expr
			if src == "" {
				src = a.Arg
			}
			v := parse(src).Eval(ad)
			if v.IsUndefined() || v.IsError() {
				continue
			}
			x.n++
			x.distinct[GroupValueText(v)] = true
			if v.IsInteger() {
				iv, _ := v.IntValue()
				x.isum += iv
				x.fsum += float64(iv)
			} else if v.IsReal() {
				fv, _ := v.RealValue()
				x.fsum += fv
				x.anyReal = true
			} else {
				continue
			}
			nv, _ := v.NumberValue()
			if !x.have {
				x.min, x.max, x.have = v, v, true
			} else {
				if mn, _ := x.min.NumberValue(); nv < mn {
					x.min = v
				}
				if mx, _ := x.max.NumberValue(); nv > mx {
					x.max = v
				}
			}
		}
	}
	if len(groups) == 0 && len(keys) == 0 {
		as := make([]*acc, len(aggs))
		for i := range as {
			as[i] = &acc{distinct: map[string]bool{}}
		}
		out[""] = as
		keys = append(keys, "")
	}
	sort.Strings(keys)
	res := map[string][]classad.Value{}
	for _, k := range keys {
		vals := make([]classad.Value, len(aggs))
		for i, a := range aggs {
			x := out[k][i]
			switch a.Func {
			case AggCount:
				if a.Arg == "*" && a.Expr == "" {
					vals[i] = classad.NewIntValue(int64(x.rows))
				} else {
					vals[i] = classad.NewIntValue(int64(x.n))
				}
			case AggCountDistinct:
				vals[i] = classad.NewIntValue(int64(len(x.distinct)))
			case AggSum:
				switch {
				case x.n == 0:
					vals[i] = classad.NewIntValue(0) // the reference's sum() of no number
				case x.anyReal:
					vals[i] = classad.NewRealValue(x.fsum)
				default:
					vals[i] = classad.NewIntValue(x.isum)
				}
			case AggAvg:
				if x.n == 0 {
					vals[i] = classad.NewIntValue(0) // the reference's avg() of no number
				} else {
					vals[i] = classad.NewRealValue(x.fsum / float64(x.n))
				}
			case AggMin, AggMax:
				switch {
				case !x.have:
					vals[i] = classad.NewUndefinedValue()
				case a.Func == AggMin:
					vals[i] = x.min
				default:
					vals[i] = x.max
				}
			}
		}
		res[k] = vals
	}
	return res
}

// TestGroupedFromVectorsNamesAreNames: Arg and GroupCol.Attr are attribute NAMES on every rung. The
// vectorized rung must not read `Stats.A` or `Cpus*2` as an expression; it declines such a name to
// the scan, which reads it as a name.
func TestGroupedFromVectorsNamesAreNames(t *testing.T) {
	f := newVecAggFixture(t, 3000, 0)
	for _, c := range []struct {
		groups []GroupCol
		aggs   []AggSpec
	}{
		{[]GroupCol{{Attr: "Status"}}, []AggSpec{{Func: AggCountDistinct, Arg: "Stats.A"}}},
		{[]GroupCol{{Attr: "Stats.A"}}, []AggSpec{{Func: AggCount, Arg: "*"}}},
		{[]GroupCol{{Attr: "Status"}}, []AggSpec{{Func: AggCountDistinct, Arg: "Cpus*2"}}},
		{[]GroupCol{{Attr: "Status"}}, []AggSpec{{Func: AggCountDistinct, Arg: "MY.Owner"}}},
		{[]GroupCol{{Attr: "Status"}}, []AggSpec{{Func: AggSum, Arg: "true"}}},
		// A scoped reference inside an EXPRESSION: the scan does not project it (it is not among
		// the attributes the expression reports reading), so the vectorized rung must not load it.
		{[]GroupCol{{Attr: "Status"}}, []AggSpec{{Func: AggSum, Expr: "MY.Cpus + 1"}}},
		{[]GroupCol{{Expr: "MY.Owner"}}, []AggSpec{{Func: AggCount, Arg: "*"}}},
	} {
		ladder := f.arch.aggLadder(nil, nil, false)
		scan, _, err := ladder[len(ladder)-1].Answer(AggRequest{Constraint: "true", GroupCols: c.groups, Aggs: c.aggs})
		if err != nil {
			t.Fatal(err)
		}
		got, err := f.arch.AggregateColsStats("true", c.groups, c.aggs, nil)
		if err != nil {
			t.Fatal(err)
		}
		if fmt.Sprint(aggRowsByGroup(got)) != fmt.Sprint(aggRowsByGroup(scan)) {
			t.Errorf("%+v %+v: dispatcher %v, scan %v", c.groups, c.aggs, aggRowsByGroup(got), aggRowsByGroup(scan))
		}
	}
}

func aggRowsByGroup(rows []AggRow) map[string]string {
	out := map[string]string{}
	for _, r := range rows {
		out[strings.Join(r.Group, "|")] = strings.Join(r.Values, ",")
	}
	return out
}

// TestGroupedFromVectorsRefusesList: a list-valued aggregate over a table is refused, as the scan
// refuses it, never answered with an empty list.
func TestGroupedFromVectorsRefusesList(t *testing.T) {
	f := newVecAggFixture(t, 600, 0)
	aggs := []AggSpec{{Func: AggList, Arg: "Owner"}}
	if _, err := f.arch.AggregateColsStats("true", []GroupCol{{Attr: "Status"}}, aggs, nil); !errors.Is(err, ErrListAggregateNeedsBound) {
		t.Errorf("archive: err %v, want ErrListAggregateNeedsBound", err)
	}
	if _, err := f.mut.AggregateColsStats("true", []GroupCol{{Attr: "Status"}}, aggs, nil, nil); !errors.Is(err, ErrListAggregateNeedsBound) {
		t.Errorf("mutable: err %v, want ErrListAggregateNeedsBound", err)
	}
}

// TestGroupedFromVectorsDeclinesToScan: where the vectorized rung cannot serve -- here, an archive
// with no columnar state -- the ladder still reaches the scan, which answers.
func TestGroupedFromVectorsDeclinesToScan(t *testing.T) {
	registerVecAggScript(t)
	cat, err := OpenCatalogConfig(CatalogConfig{Dir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	defer cat.Close()
	a, err := cat.CreateArchiveTable("history", ArchiveConfig{SegmentSize: 1 << 15})
	if err != nil {
		t.Fatal(err)
	}
	var ads []*classad.ClassAd
	for i := 0; i < 500; i++ {
		ad, perr := classad.ParseOld(vecAggAd(i))
		if perr != nil {
			t.Fatal(perr)
		}
		if aerr := a.Append(ad); aerr != nil {
			t.Fatal(aerr)
		}
		ads = append(ads, ad)
	}
	groups := []GroupCol{{Expr: `Owner ?: "UNKNOWN"`}}
	aggs := []AggSpec{{Func: AggSum, Expr: "w1units(Wall, Cpus)"}}
	var st collections.ScanStats
	got, err := a.AggregateColsStats("true", groups, aggs, &st)
	if err != nil {
		t.Fatal(err)
	}
	if st.Tier != collections.TierScan || st.RecordsVisited == 0 {
		t.Errorf("tier %v visited %d, want the scan", st.Tier, st.RecordsVisited)
	}
	compareVecAgg(t, "scan", got, bruteAggregate(t, ads, "true", groups, aggs))
}

// TestScopedMyIsTheRow: MY.X is the row's X whether or not X is also read unscoped, on the vector
// rung, the scan and the mutable table alike, and a constraint reading MY.X is not decided against
// an empty ad (it was answered match-none, COUNT 0).
func TestScopedMyIsTheRow(t *testing.T) {
	f := newVecAggFixture(t, 3000, 200)
	sum := func(rows []AggRow) string { return strings.Join(rows[0].Values, ",") }
	alone := []AggSpec{{Func: AggSum, Expr: "MY.Cpus"}, {Func: AggCount, Arg: "*", Filter: "MY.Cpus > 2"}}
	plain := []AggSpec{{Func: AggSum, Expr: "Cpus"}, {Func: AggCount, Arg: "*", Filter: "Cpus > 2"}}
	want, err := f.arch.AggregateColsStats("true", nil, plain, nil)
	if err != nil {
		t.Fatal(err)
	}
	ladder := f.arch.aggLadder(nil, nil, false)
	scan, _, err := ladder[len(ladder)-1].Answer(AggRequest{Constraint: "true", Aggs: alone})
	if err != nil {
		t.Fatal(err)
	}
	vec, err := f.arch.AggregateColsStats("true", nil, alone, nil)
	if err != nil {
		t.Fatal(err)
	}
	mut, err := f.mut.AggregateColsStats("true", nil, alone, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	for name, got := range map[string][]AggRow{"scan": scan, "vector": vec, "mutable": mut} {
		if sum(got) != sum(want) {
			t.Errorf("%s: SUM(MY.Cpus), COUNT FILTER MY.Cpus > 2 = %s, want %s", name, sum(got), sum(want))
		}
	}
	count := []AggSpec{{Func: AggCount, Arg: "*"}}
	a, err := f.arch.AggregateColsStats("MY.Cpus > 2", nil, count, nil)
	if err != nil {
		t.Fatal(err)
	}
	b, err := f.arch.AggregateColsStats("Cpus > 2", nil, count, nil)
	if err != nil {
		t.Fatal(err)
	}
	if sum(a) != sum(b) || sum(a) == "0" {
		t.Errorf("WHERE MY.Cpus > 2 counted %s, WHERE Cpus > 2 %s", sum(a), sum(b))
	}
	g, err := f.arch.AggregateColsStats("true", []GroupCol{{Expr: "MY.Status"}}, count, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(g) != 4 {
		t.Errorf("GROUP BY MY.Status: %d groups, want the four statuses", len(g))
	}
}
