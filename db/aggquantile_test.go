package db

import (
	"errors"
	"fmt"
	"math"
	"math/rand"
	"reflect"
	"sort"
	"testing"

	"github.com/PelicanPlatform/classad/classad"
	"github.com/PelicanPlatform/classad/collections"
)

func qvals(xs ...any) []classad.Value {
	var out []classad.Value
	for _, x := range xs {
		switch v := x.(type) {
		case int:
			out = append(out, classad.NewIntValue(int64(v)))
		case float64:
			out = append(out, classad.NewRealValue(v))
		case string:
			out = append(out, classad.NewStringValue(v))
		case nil:
			out = append(out, classad.NewUndefinedValue())
		case bool:
			out = append(out, classad.NewBoolValue(v))
		}
	}
	return out
}

func reduceOne(t *testing.T, spec AggSpec, vals []classad.Value) classad.Value {
	t.Helper()
	rows := make([][]classad.Value, len(vals))
	for i, v := range vals {
		rows[i] = []classad.Value{v}
	}
	seq := func(yield func([]classad.Value) bool) {
		for _, r := range rows {
			if !yield(r) {
				return
			}
		}
	}
	spec.Arg = "x"
	out, err := AggregateValues(seq, []string{"x"}, nil, []AggSpec{spec}, nil, []int{0}, nil)
	if err != nil {
		t.Fatal(err)
	}
	return out[0].TypedValues[0]
}

// TestExactQuantileSemantics pins MEDIAN to statistics.median and PERCENTILE to
// sorted[floor(p*n)] clamped, skipping what is not a number.
func TestExactQuantileSemantics(t *testing.T) {
	for _, c := range []struct {
		spec AggSpec
		vals []classad.Value
		want string
	}{
		{AggSpec{Func: AggMedian}, qvals(5, 1, 3), "3"},
		{AggSpec{Func: AggMedian}, qvals(4, 1, 3, 2), "2.5"},
		{AggSpec{Func: AggMedian}, qvals(1, nil, "x", true, 7), "4"},
		{AggSpec{Func: AggMedian}, qvals(2.5), "2.5"},
		{AggSpec{Func: AggMedian}, qvals(nil, "x"), "undefined"},
		{AggSpec{Func: AggPercentile, Param: 0}, qvals(9, 3, 5, 1), "1"},
		{AggSpec{Func: AggPercentile, Param: 0.25}, qvals(9, 3, 5, 1), "3"}, // floor(1.0)=1
		{AggSpec{Func: AggPercentile, Param: 0.95}, qvals(9, 3, 5, 1), "9"}, // floor(3.8)=3
		{AggSpec{Func: AggPercentile, Param: 1}, qvals(9, 3, 5, 1), "9"},    // floor(4) clamped to 3
		{AggSpec{Func: AggPercentile, Param: 0.5}, qvals(1.5, 2, 0.5), "1.5"},
		{AggSpec{Func: AggStddev}, qvals(2, 4, 4, 4, 5, 5, 7, 9), fmt.Sprint(math.Sqrt(32.0 / 7))},
		{AggSpec{Func: AggStddev}, qvals(3), "undefined"},
	} {
		got := reduceOne(t, c.spec, c.vals)
		if s := ValueText(got); s != c.want {
			if f, err := got.NumberValue(); err != nil || fmt.Sprint(f) != c.want {
				t.Errorf("%v over %v = %s, want %s", c.spec, c.vals, s, c.want)
			}
		}
	}
	if _, err := AggregateValues(func(func([]classad.Value) bool) {}, nil, nil,
		[]AggSpec{{Func: AggPercentile, Arg: "x", Param: 1.5}}, nil, []int{-1}, nil); err == nil {
		t.Error("a fraction past 1 was accepted")
	}
}

// TestExactQuantileCapRefuses: past MaxQuantileValues the query is refused, never answered from
// the values that fit -- on the vectorized rung and on the scan alike.
func TestExactQuantileCapRefuses(t *testing.T) {
	f := newVecAggFixture(t, 600, 0)
	old := SetMaxQuantileValues(100)
	defer SetMaxQuantileValues(old)
	aggs := []AggSpec{{Func: AggMedian, Arg: "Wall"}}
	if _, err := f.arch.AggregateColsStats("true", nil, aggs, nil); !errors.Is(err, ErrQuantileValuesCap) {
		t.Errorf("archive: err %v, want ErrQuantileValuesCap", err)
	}
	ladder := f.arch.aggLadder(nil, false)
	if _, _, err := ladder[len(ladder)-1].Answer(AggRequest{Constraint: "true", Aggs: aggs}); !errors.Is(err, ErrQuantileValuesCap) {
		t.Errorf("scan: err %v, want ErrQuantileValuesCap", err)
	}
	// The approximate form answers the same question in bounded memory.
	if _, err := f.arch.AggregateColsStats("true", nil, []AggSpec{{Func: AggApproxMedian, Arg: "Wall"}}, nil); err != nil {
		t.Errorf("approx: %v", err)
	}
}

// TestDistributionAggregatesVectorized: over stored columns and expression arguments, served by
// the vectorized rung, equal to the scan and to a brute force.
func TestDistributionAggregatesVectorized(t *testing.T) {
	f := newVecAggFixture(t, 3000, 200)
	groups := []GroupCol{{Expr: `Owner ?: "UNKNOWN"`}}
	aggs := []AggSpec{
		{Func: AggMedian, Arg: "Committed"},
		{Func: AggPercentile, Expr: "w1units(Wall, Cpus)", Param: 0.95},
		{Func: AggPercentile, Arg: "Ratio", Param: 0.25},
		{Func: AggMedian, Expr: "Sparse"},
		{Func: AggStddev, Expr: "Committed / 60.0"},
		{Func: AggApproxMedian, Arg: "Wall"},
		{Func: AggApproxPercentile, Expr: "Wall - 2500", Param: 0.75},
	}
	var st collections.ScanStats
	got, err := f.arch.AggregateColsStats("Status != 2", groups, aggs, &st)
	if err != nil {
		t.Fatal(err)
	}
	if st.Tier != collections.TierVector || st.ExprBlocksVector == 0 {
		t.Fatalf("not served by the vectorized rung: %+v", st)
	}
	ladder := f.arch.aggLadder(nil, false)
	scan, _, err := ladder[len(ladder)-1].Answer(AggRequest{Constraint: "Status != 2", GroupCols: groups, Aggs: aggs})
	if err != nil {
		t.Fatal(err)
	}
	want := bruteDistribution(t, f.ads, "Status != 2", groups[0].Expr, aggs)
	for name, rows := range map[string][]AggRow{"vector": got, "scan": scan} {
		if len(rows) != len(want) {
			t.Errorf("%s: %d groups, want %d", name, len(rows), len(want))
		}
		for _, r := range rows {
			w := want[r.Group[0]]
			for i, a := range aggs {
				g, _ := r.TypedValues[i].NumberValue()
				switch {
				case r.TypedValues[i].IsUndefined() || math.IsNaN(w[i]):
					if !(r.TypedValues[i].IsUndefined() && math.IsNaN(w[i])) {
						t.Errorf("%s %s agg %d = %v, want %v", name, r.Group[0], i, r.TypedValues[i], w[i])
					}
				case a.Func == AggApproxMedian || a.Func == AggApproxPercentile:
					if math.Abs(g-w[i]) > ApproxQuantileRelErr*math.Abs(w[i])+1e-9 {
						t.Errorf("%s %s agg %d = %v, exact %v: past the relative error", name, r.Group[0], i, g, w[i])
					}
				default:
					if math.Abs(g-w[i]) > 1e-9*math.Max(1, math.Abs(w[i])) {
						t.Errorf("%s %s agg %d = %v, want %v", name, r.Group[0], i, g, w[i])
					}
				}
			}
		}
	}
}

// bruteDistribution computes each aggregate per group over whole ads; NaN stands for undefined.
func bruteDistribution(t *testing.T, ads []*classad.ClassAd, constraint, groupExpr string, aggs []AggSpec) map[string][]float64 {
	t.Helper()
	parse := func(s string) *classad.Expr {
		e, err := classad.ParseExpr(s)
		if err != nil {
			t.Fatal(err)
		}
		return e
	}
	cons, gex := parse(constraint), parse(groupExpr)
	nums := map[string][][]float64{}
	for _, ad := range ads {
		if b, err := cons.Eval(ad).BoolValue(); err != nil || !b {
			continue
		}
		key := GroupValueText(gex.Eval(ad))
		if nums[key] == nil {
			nums[key] = make([][]float64, len(aggs))
		}
		for i, a := range aggs {
			src := a.Expr
			if src == "" {
				src = a.Arg
			}
			v := parse(src).Eval(ad)
			if x, ok := quantileNumber(v); ok {
				nums[key][i] = append(nums[key][i], x)
			}
		}
	}
	out := map[string][]float64{}
	for key, per := range nums {
		res := make([]float64, len(aggs))
		for i, a := range aggs {
			xs := append([]float64(nil), per[i]...)
			sort.Float64s(xs)
			n := len(xs)
			res[i] = math.NaN()
			if n == 0 {
				continue
			}
			rank := func(p float64) float64 {
				r := int(math.Floor(p * float64(n)))
				return xs[min(max(r, 0), n-1)]
			}
			switch a.Func {
			case AggMedian:
				if n%2 == 1 {
					res[i] = xs[n/2]
				} else {
					res[i] = (xs[n/2-1] + xs[n/2]) / 2
				}
			case AggPercentile, AggApproxPercentile:
				res[i] = rank(a.Param)
			case AggApproxMedian:
				res[i] = rank(0.5)
			case AggStddev:
				if n < 2 {
					continue
				}
				var m float64
				for _, x := range xs {
					m += x
				}
				m /= float64(n)
				var ss float64
				for _, x := range xs {
					ss += (x - m) * (x - m)
				}
				res[i] = math.Sqrt(ss / float64(n-1))
			}
		}
		out[key] = res
	}
	return out
}

// TestQuantileSketchMergeIsOrderFree: partials merged in any order and any grouping give the
// sketch a single pass gives -- including when the store folds.
func TestQuantileSketchMergeIsOrderFree(t *testing.T) {
	rng := rand.New(rand.NewSource(7))
	var xs []float64
	for i := 0; i < 20000; i++ {
		switch i % 5 {
		case 0:
			xs = append(xs, -rng.ExpFloat64()*1e3)
		case 1:
			xs = append(xs, 0)
		case 2:
			// A dynamic range far past what 2048 buckets hold, so the store folds.
			xs = append(xs, math.Pow(10, rng.Float64()*100-50))
		default:
			xs = append(xs, rng.ExpFloat64()*3600)
		}
	}
	whole := newQuantileSketch()
	for _, x := range xs {
		whole.add(x)
	}
	if len(whole.pos.counts) > quantileMaxBins || len(whole.neg.counts) > quantileMaxBins {
		t.Fatalf("store past its bound: %d/%d buckets", len(whole.pos.counts), len(whole.neg.counts))
	}
	if whole.pos.floor() <= minKey(whole.pos.counts)-1 {
		t.Fatal("the fixture did not make the store fold; the test proves less than it says")
	}
	for trial := 0; trial < 20; trial++ {
		k := 2 + rng.Intn(9)
		parts := make([]*quantileSketch, k)
		for i := range parts {
			parts[i] = newQuantileSketch()
		}
		for _, x := range xs {
			parts[rng.Intn(k)].add(x)
		}
		// Merge in a random order, as a random binary tree.
		for len(parts) > 1 {
			i, j := rng.Intn(len(parts)), rng.Intn(len(parts)-1)
			if j >= i {
				j++
			}
			parts[i].merge(parts[j])
			parts = append(parts[:j], parts[j+1:]...)
		}
		got := parts[0]
		if got.zero != whole.zero || !reflect.DeepEqual(got.pos.counts, whole.pos.counts) ||
			!reflect.DeepEqual(got.neg.counts, whole.neg.counts) {
			t.Fatalf("trial %d: merged sketch differs from the single pass", trial)
		}
	}
	// And on a sample whose range the store holds without folding, it answers within the
	// relative error.
	var ys []float64
	acc := newQuantileSketch()
	for i := 0; i < 20000; i++ {
		y := rng.ExpFloat64() * 3600
		if i%7 == 0 {
			y = -y / 10
		}
		if i%11 == 0 {
			y = 0
		}
		ys = append(ys, y)
		acc.add(y)
	}
	sort.Float64s(ys)
	for _, p := range []float64{0, 0.05, 0.3, 0.5, 0.9, 0.99, 1} {
		exact := ys[quantileRank(p, len(ys))]
		got, _ := acc.quantile(p).NumberValue()
		if math.Abs(got-exact) > ApproxQuantileRelErr*math.Abs(exact) {
			t.Errorf("p=%v: sketch %v, exact %v", p, got, exact)
		}
	}
}

func minKey(m map[int]uint64) int {
	first := true
	lo := 0
	for k := range m {
		if first || k < lo {
			lo, first = k, false
		}
	}
	return lo
}

func TestMomentsMerge(t *testing.T) {
	var a, b, whole moments
	for i := 0; i < 1000; i++ {
		x := float64(i*37%1001) + 0.5
		whole.add(x)
		if i%3 == 0 {
			a.add(x)
		} else {
			b.add(x)
		}
	}
	a.merge(b)
	x, _ := a.stddev().NumberValue()
	y, _ := whole.stddev().NumberValue()
	if math.Abs(x-y) > 1e-9*y {
		t.Errorf("merged stddev %v, single pass %v", x, y)
	}
}

// TestExactQuantileRankAndOrder: a decimal fraction lands on its decimal rank, and integers past
// 2^53 keep their order and type.
func TestExactQuantileRankAndOrder(t *testing.T) {
	var hundred []any
	for i := 0; i < 100; i++ {
		hundred = append(hundred, i)
	}
	for p, want := range map[float64]string{0.29: "29", 0.57: "57", 0.5: "50", 0.999: "99", 0.01: "1"} {
		if got := ValueText(reduceOne(t, AggSpec{Func: AggPercentile, Param: p}, qvals(hundred...))); got != want {
			t.Errorf("PERCENTILE(0..99, %v) = %s, want %s", p, got, want)
		}
	}
	big := []classad.Value{classad.NewIntValue(1<<53 + 1), classad.NewIntValue(1 << 53)}
	if got := reduceOne(t, AggSpec{Func: AggPercentile, Param: 0}, big); ValueText(got) != fmt.Sprint(int64(1<<53)) {
		t.Errorf("PERCENTILE(x, 0) of {2^53+1, 2^53} = %v", got)
	}
	ns := []classad.Value{classad.NewIntValue(1733400000000000001), classad.NewIntValue(1733400000000000000),
		classad.NewIntValue(1733400000000000002)}
	if got := reduceOne(t, AggSpec{Func: AggMedian}, ns); !got.IsInteger() || ValueText(got) != "1733400000000000001" {
		t.Errorf("MEDIAN of three nanosecond timestamps = %v", got)
	}
	// An integral real beside an integer it equals as a float but not exactly.
	mixed := []classad.Value{classad.NewIntValue(1<<53 + 1), classad.NewRealValue(1 << 53)}
	if got := reduceOne(t, AggSpec{Func: AggPercentile, Param: 0}, mixed); !got.IsReal() {
		t.Errorf("PERCENTILE(x, 0) of {2^53+1, 2.0^53} = %v, want the real", got)
	}
}

// TestStddevLargeOffset: values far from zero keep their deviation (timestamps).
func TestStddevLargeOffset(t *testing.T) {
	for _, off := range []float64{0, 1e6, 1e8, 1e9, 1.7e9, 1.7e18} {
		var vals []classad.Value
		for i := 0; i < 999; i++ {
			vals = append(vals, classad.NewRealValue(off+float64(i%3)*1000))
		}
		f, _ := reduceOne(t, AggSpec{Func: AggStddev}, vals).RealValue()
		want := 1000 * math.Sqrt(666.0/998)
		if off >= 1e18 {
			continue // past float64's integer precision the offsets themselves round
		}
		if math.Abs(f-want) > 1e-6*want {
			t.Errorf("STDDEV of %g + {0,1000,2000}: %v, want %v", off, f, want)
		}
	}
	var c []classad.Value
	for i := 0; i < 1000; i++ {
		c = append(c, classad.NewRealValue(1.7e9+0.1))
	}
	if f, _ := reduceOne(t, AggSpec{Func: AggStddev}, c).RealValue(); f != 0 {
		t.Errorf("STDDEV of a constant column = %v, want 0", f)
	}
}

// TestApproxQuantileTinyValues: the relative error holds for magnitudes far below 1.
func TestApproxQuantileTinyValues(t *testing.T) {
	for _, scale := range []float64{1e-13, 1e-100, 1e-300} {
		var vals []classad.Value
		for i := 1; i <= 101; i++ {
			vals = append(vals, classad.NewRealValue(float64(i)*scale))
		}
		got, _ := reduceOne(t, AggSpec{Func: AggApproxMedian}, vals).RealValue()
		if want := 51 * scale; math.Abs(got-want) > ApproxQuantileRelErr*want {
			t.Errorf("APPROX_MEDIAN of k*%g = %v, want %v within 1%%", scale, got, want)
		}
	}
}

// TestDistributionNamesReserved: a registered aggregate cannot take a built-in distribution
// aggregate's name, which a query would resolve to the built-in.
func TestDistributionNamesReserved(t *testing.T) {
	for _, name := range []string{"median", "PERCENTILE", "Approx_Median", "approx_percentile", "stddev"} {
		if err := RegisterAggregate(name, ladderSumScanAgg{}); !errors.Is(err, ErrBadAggregate) {
			t.Errorf("RegisterAggregate(%q): %v, want ErrBadAggregate", name, err)
		}
		if err := ReplaceAggregate(name, ladderSumScanAgg{}); !errors.Is(err, ErrBadAggregate) {
			t.Errorf("ReplaceAggregate(%q): %v, want ErrBadAggregate", name, err)
		}
	}
}
