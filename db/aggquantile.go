package db

import (
	"math"
	"sort"

	"github.com/PelicanPlatform/classad/classad"
)

// The distribution aggregates: exact MEDIAN and PERCENTILE, their sketch-backed APPROX_ forms,
// and the sample STDDEV. See AggMedian.

// quantileNumber is v as a number for the distribution aggregates: an integer or a real. Every
// other value is skipped, as SUM skips it.
func quantileNumber(v classad.Value) (float64, bool) {
	switch {
	case v.IsInteger():
		i, err := v.IntValue()
		return float64(i), err == nil
	case v.IsReal():
		f, err := v.RealValue()
		return f, err == nil
	}
	return 0, false
}

// exactNums is the exact distribution aggregates' state: every number of the group, UNBOXED -- the
// integer, or a real's bits, and which it was -- so a kept value costs nine bytes rather than a
// classad.Value's, and an integer keeps its exact order and type.
type exactNums struct {
	bits []uint64 // int64, or math.Float64bits of a real
	real []bool
}

// add keeps v when it is an integer or a real, and reports whether it did.
func (e *exactNums) add(v classad.Value) bool {
	switch {
	case v.IsInteger():
		i, err := v.IntValue()
		if err != nil {
			return false
		}
		e.bits = append(e.bits, uint64(i))
		e.real = append(e.real, false)
	case v.IsReal():
		f, err := v.RealValue()
		if err != nil {
			return false
		}
		e.bits = append(e.bits, math.Float64bits(f))
		e.real = append(e.real, true)
	default:
		return false
	}
	return true
}

func (e *exactNums) Len() int { return len(e.bits) }

func (e *exactNums) Swap(i, j int) {
	e.bits[i], e.bits[j] = e.bits[j], e.bits[i]
	e.real[i], e.real[j] = e.real[j], e.real[i]
}

// Less orders numerically and exactly: two integers as integers, a real against an integer by
// value with an integral real compared as an integer, a NaN first (as sort.Float64s puts it), and
// equal values with the integer first, so ties sort the same way every time.
func (e *exactNums) Less(i, j int) bool {
	return cmpExact(e.bits[i], e.real[i], e.bits[j], e.real[j]) < 0
}

func cmpExact(a uint64, ar bool, b uint64, br bool) int {
	switch {
	case !ar && !br:
		return cmpInt(int64(a), int64(b))
	case ar && br:
		x, y := math.Float64frombits(a), math.Float64frombits(b)
		switch {
		case math.IsNaN(x) || math.IsNaN(y):
			return boolCmp(!math.IsNaN(x), !math.IsNaN(y))
		case x < y:
			return -1
		case x > y:
			return 1
		}
		return 0
	case ar:
		return -cmpExact(b, br, a, ar)
	}
	// a is an integer, b a real.
	i, f := int64(a), math.Float64frombits(b)
	switch {
	case math.IsNaN(f):
		return 1
	case float64(i) < f:
		return -1
	case float64(i) > f:
		return 1
	}
	// Equal as floats: f is integral. Compare exactly where it fits an int64.
	if f >= -9.223372036854775e18 && f < 9.223372036854775e18 {
		if c := cmpInt(i, int64(f)); c != 0 {
			return c
		}
	}
	return -1 // equal: the integer first
}

func cmpInt(a, b int64) int {
	switch {
	case a < b:
		return -1
	case a > b:
		return 1
	}
	return 0
}

func boolCmp(a, b bool) int { // false (a NaN) before true
	switch {
	case a == b:
		return 0
	case !a:
		return -1
	}
	return 1
}

func (e *exactNums) value(k int) classad.Value {
	if e.real[k] {
		return classad.NewRealValue(math.Float64frombits(e.bits[k]))
	}
	return classad.NewIntValue(int64(e.bits[k]))
}

func (e *exactNums) number(k int) float64 {
	if e.real[k] {
		return math.Float64frombits(e.bits[k])
	}
	return float64(int64(e.bits[k]))
}

// quantile answers AggMedian (median=true) or AggPercentile(p). The value ranked quantileRank
// keeps its own type; a median of an even count is the mean of the middle two, a real, as
// statistics.median gives it. Undefined for no values. It sorts the kept numbers in place.
func (e *exactNums) quantile(p float64, median bool) classad.Value {
	n := e.Len()
	if n == 0 {
		return classad.NewUndefinedValue()
	}
	sort.Stable(e)
	if median {
		if n%2 == 1 {
			return e.value(n / 2)
		}
		return classad.NewRealValue((e.number(n/2-1) + e.number(n/2)) / 2)
	}
	return e.value(quantileRank(p, n))
}

// quantileRank is floor(p*n) clamped to [0, n-1]. A product within a billionth (relatively) of an
// integer is that integer: p is a decimal fraction spelled in binary, so 0.29*100 computes as
// 28.999999999999996 and means 29.
func quantileRank(p float64, n int) int {
	x := p * float64(n)
	r := math.Floor(x)
	if near := math.Round(x); math.Abs(x-near) <= 1e-9*math.Max(1, math.Abs(x)) {
		r = near
	}
	rank := int(r)
	if rank < 0 {
		rank = 0
	}
	if rank > n-1 {
		rank = n - 1
	}
	return rank
}

// moments is AggStddev's state: the count, the mean and the sum of squared deviations from it
// (Welford). Two states merge by Chan's rule. Unlike (n, Σx, Σx²) it does not cancel for values
// far from zero: offset+{0,1,2} at offset 1.7e9 keeps its deviation.
type moments struct {
	n    int64
	mean float64
	m2   float64
}

func (m *moments) add(x float64) {
	m.n++
	d := x - m.mean
	m.mean += d / float64(m.n)
	m.m2 += d * (x - m.mean)
}

func (m *moments) merge(o moments) {
	if o.n == 0 {
		return
	}
	if m.n == 0 {
		*m = o
		return
	}
	n := m.n + o.n
	d := o.mean - m.mean
	m.mean += d * float64(o.n) / float64(n)
	m.m2 += o.m2 + d*d*float64(m.n)*float64(o.n)/float64(n)
	m.n = n
}

func (m *moments) stddev() classad.Value {
	if m.n < 2 {
		return classad.NewUndefinedValue()
	}
	v := m.m2 / float64(m.n-1)
	if v < 0 {
		v = 0
	}
	return classad.NewRealValue(math.Sqrt(v))
}

// THE SKETCH behind APPROX_MEDIAN and APPROX_PERCENTILE.
//
// A DDSketch-style relative-error histogram: a positive number x lands in bucket
// ceil(log_γ(x)), γ = (1+α)/(1-α), and is answered by the bucket's midpoint 2γ^i/(γ+1), which is
// within α of every number in the bucket. Negative numbers go to a mirrored store keyed by
// magnitude, and numbers too small to index (|x| < quantileMinIndexable) to a zero count.
//
// WHY THIS SKETCH. The columnar pass fans out across segment windows and a federation hub merges
// partials from several access points, so the merge must give the same sketch whatever order the
// partials arrive in, and grouping them differently must not change it either. Bucket counts
// merge by addition, which is commutative and associative, and the memory bound keeps that
// property: a store holds at most quantileMaxBins buckets, those within quantileMaxBins of the
// largest index it has seen, and folds anything lower into the lowest one it keeps. The fold
// target only ever rises, so folding at insertion, at merge, or both lands every count where
// folding once at the end would. A t-digest's merge, by contrast, depends on the order its
// centroids are combined in.
//
// At α = 1% and 4096 buckets a store spans a factor of about 10^35 between its smallest and
// largest distinguishable magnitudes before anything folds -- a microsecond beside a zettabyte.
// A store holds only the buckets its numbers occupy, so real data costs far less; the bound is
// two stores of 4096 counts per group.
const (
	// ApproxQuantileRelErr is α: an approximate quantile is within this fraction of the value
	// ranked floor(p*n), unless the store folded (see above).
	ApproxQuantileRelErr = 0.01
	quantileMaxBins      = 4096
	// quantileMinIndexable is the smallest positive normal float64: every magnitude at or above it
	// has a bucket, so the relative-error bound holds down to it, and only subnormals count as 0.
	quantileMinIndexable = 2.2250738585072014e-308
)

var (
	quantileGamma    = (1 + ApproxQuantileRelErr) / (1 - ApproxQuantileRelErr)
	quantileLogGamma = math.Log(quantileGamma)
)

// quantileStore is one sign's buckets: count per index, folded to the top quantileMaxBins.
type quantileStore struct {
	counts map[int]uint64
	max    int
	any    bool
}

func (s *quantileStore) floor() int { return s.max - quantileMaxBins + 1 }

func (s *quantileStore) addN(i int, n uint64) {
	if s.counts == nil {
		s.counts = map[int]uint64{}
	}
	if !s.any || i > s.max {
		old := s.floor()
		s.max, s.any = i, true
		if f := s.floor(); f > old {
			// The fold target rose: everything under it moves up to it.
			var moved uint64
			for k, c := range s.counts {
				if k < f {
					moved += c
					delete(s.counts, k)
				}
			}
			if moved > 0 {
				s.counts[f] += moved
			}
		}
	}
	if f := s.floor(); i < f {
		i = f
	}
	s.counts[i] += n
}

func (s *quantileStore) total() uint64 {
	var t uint64
	for _, c := range s.counts {
		t += c
	}
	return t
}

// sorted returns the store's indices ascending.
func (s *quantileStore) sorted() []int {
	keys := make([]int, 0, len(s.counts))
	for k := range s.counts {
		keys = append(keys, k)
	}
	sort.Ints(keys)
	return keys
}

// quantileSketch is the state of one group's approximate distribution aggregate.
type quantileSketch struct {
	pos, neg quantileStore
	zero     uint64
}

func newQuantileSketch() *quantileSketch { return &quantileSketch{} }

func quantileIndex(mag float64) int {
	return int(math.Ceil(math.Log(mag) / quantileLogGamma))
}

func quantileValue(i int) float64 {
	return 2 * math.Pow(quantileGamma, float64(i)) / (quantileGamma + 1)
}

// add counts one number. A NaN or an infinity is in no bucket and is skipped.
func (q *quantileSketch) add(x float64) {
	switch {
	case math.IsNaN(x) || math.IsInf(x, 0):
	case math.Abs(x) < quantileMinIndexable:
		q.zero++
	case x > 0:
		q.pos.addN(quantileIndex(x), 1)
	default:
		q.neg.addN(quantileIndex(-x), 1)
	}
}

// merge folds o into q. The result does not depend on the order of merges (see THE SKETCH).
//
// NOTHING CALLS IT YET. The reduce engine is single-pass: aggregateValues folds one row sequence,
// and the vectorized columnar pass feeds it rows in sequence rather than combining per-window
// partial states. dbrpc carries rendered result cells, not accumulator states, so a federation hub
// cannot combine spokes' sketches either. merge is the combine a partial-state path will need, and
// the order-independence the sketch was chosen for is the property such a path depends on;
// TestQuantileSketchMergeIsOrderFree pins it for that caller. moments.merge is in the same state.
func (q *quantileSketch) merge(o *quantileSketch) {
	if o == nil {
		return
	}
	q.zero += o.zero
	for _, k := range o.pos.sorted() {
		q.pos.addN(k, o.pos.counts[k])
	}
	for _, k := range o.neg.sorted() {
		q.neg.addN(k, o.neg.counts[k])
	}
}

// quantile answers the value ranked floor(p*n), within ApproxQuantileRelErr. Undefined for an
// empty sketch.
func (q *quantileSketch) quantile(p float64) classad.Value {
	if q == nil {
		return classad.NewUndefinedValue()
	}
	nNeg, nPos := q.neg.total(), q.pos.total()
	n := nNeg + q.zero + nPos
	if n == 0 {
		return classad.NewUndefinedValue()
	}
	rank := uint64(quantileRank(p, int(n)))
	// Ascending: the negative store from its largest magnitude down, then zero, then the
	// positive store up.
	if rank < nNeg {
		keys := q.neg.sorted()
		var seen uint64
		for j := len(keys) - 1; j >= 0; j-- {
			seen += q.neg.counts[keys[j]]
			if rank < seen {
				return classad.NewRealValue(-quantileValue(keys[j]))
			}
		}
	}
	rank -= nNeg
	if rank < q.zero {
		return classad.NewRealValue(0)
	}
	rank -= q.zero
	var seen uint64
	for _, k := range q.pos.sorted() {
		seen += q.pos.counts[k]
		if rank < seen {
			return classad.NewRealValue(quantileValue(k))
		}
	}
	return classad.NewUndefinedValue() // unreachable: rank < n
}
