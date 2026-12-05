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

// exactQuantile answers AggMedian (median=true) or AggPercentile(p) over vals, every one an
// integer or a real. The value ranked floor(p*n) keeps its own type; a median of an even count is
// the mean of the middle two, a real, as statistics.median gives it. Undefined for no values.
//
// The order is numeric, ties broken by the values' kinds so equal numbers of different kinds sort
// the same way every time; a NaN sorts first, as sort.Float64s puts it.
func exactQuantile(vals []classad.Value, p float64, median bool) classad.Value {
	n := len(vals)
	if n == 0 {
		return classad.NewUndefinedValue()
	}
	nums := make([]float64, n)
	for i, v := range vals {
		nums[i], _ = quantileNumber(v)
	}
	idx := make([]int, n)
	for i := range idx {
		idx[i] = i
	}
	sort.SliceStable(idx, func(a, b int) bool {
		x, y := nums[idx[a]], nums[idx[b]]
		switch {
		case math.IsNaN(x) || math.IsNaN(y):
			return math.IsNaN(x) && !math.IsNaN(y)
		case x != y:
			return x < y
		}
		return vals[idx[a]].IsInteger() && !vals[idx[b]].IsInteger()
	})
	if median {
		if n%2 == 1 {
			return vals[idx[n/2]]
		}
		return classad.NewRealValue((nums[idx[n/2-1]] + nums[idx[n/2]]) / 2)
	}
	return vals[idx[quantileRank(p, n)]]
}

// quantileRank is floor(p*n) clamped to [0, n-1].
func quantileRank(p float64, n int) int {
	r := int(math.Floor(p * float64(n)))
	if r < 0 {
		r = 0
	}
	if r > n-1 {
		r = n - 1
	}
	return r
}

// moments is AggStddev's state: the count, sum and sum of squares, each sum compensated
// (Neumaier) so the answer does not depend on how the values were added up beyond the last bits.
// Two states merge by adding their fields.
type moments struct {
	n             int64
	sum, sumC     float64
	sumSq, sumSqC float64
}

func (m *moments) add(x float64) {
	m.n++
	m.sum, m.sumC = neumaier(m.sum, m.sumC, x)
	m.sumSq, m.sumSqC = neumaier(m.sumSq, m.sumSqC, x*x)
}

func (m *moments) merge(o moments) {
	m.n += o.n
	m.sum, m.sumC = neumaier(m.sum, m.sumC+o.sumC, o.sum)
	m.sumSq, m.sumSqC = neumaier(m.sumSq, m.sumSqC+o.sumSqC, o.sumSq)
}

// neumaier adds x to the compensated sum (s, c).
func neumaier(s, c, x float64) (float64, float64) {
	t := s + x
	if math.Abs(s) >= math.Abs(x) {
		c += (s - t) + x
	} else {
		c += (x - t) + s
	}
	return t, c
}

func (m *moments) stddev() classad.Value {
	if m.n < 2 {
		return classad.NewUndefinedValue()
	}
	n := float64(m.n)
	sum, sq := m.sum+m.sumC, m.sumSq+m.sumSqC
	v := (sq - sum*sum/n) / (n - 1)
	if v < 0 {
		v = 0 // cancellation in a constant column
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
	quantileMinIndexable = 1e-12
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
