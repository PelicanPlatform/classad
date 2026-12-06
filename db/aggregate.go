package db

import (
	"errors"
	"fmt"
	"iter"
	"math"
	"strconv"
	"strings"
	"sync/atomic"

	"github.com/PelicanPlatform/classad/classad"
	"github.com/PelicanPlatform/classad/collections"
	"github.com/PelicanPlatform/classad/collections/vm"
)

// This file holds the shared server-side GROUP BY / reduce engine. Both the mutable-table
// aggregate (dbrpc's opAggregate) and the archive aggregate (ArchiveTable.Aggregate) drive
// it, so their grouping and reduction are byte-for-byte identical -- an archive COUNT/SUM/
// AVG/MIN/MAX over a history table behaves exactly like the same aggregate over a live one.
// The RPC layer aliases the public types here (AggFunc/AggSpec/AggRow/GroupCol) so its wire
// API is unchanged.

// AggFunc is a SQL aggregate function.
type AggFunc uint8

const (
	AggCount AggFunc = iota // COUNT(*) or COUNT(col)
	AggSum
	AggAvg
	AggMin
	AggMax
	// AggCountDistinct is COUNT(DISTINCT col): the number of distinct defined values of
	// the argument in the group. It is EXACT, and therefore keeps one entry per distinct
	// value per group while the scan runs -- fine for the attributes people group and
	// count by (Owner, JobStatus, a host name), but not something to point at a
	// unique-per-row attribute over a large history. There is deliberately no silent
	// switch to a sketch: a query written COUNT(DISTINCT ...) gets a true count, and the
	// approximate one is asked for by name (AggApproxCountDistinct).
	AggCountDistinct
	// AggUser is a user-defined aggregate, named by AggSpec.UserFunc and registered with
	// RegisterAggregate. It sits past AggMax on purpose: that is what routes a request
	// carrying one onto the RPC opcodes with a field for the NAME, so a server too old to
	// know them refuses rather than answering a different aggregate. A selector alone says
	// only "past MAX" -- which aggregate was meant is in UserFunc, and a frame that cannot
	// carry it cannot ask the question.
	AggUser

	// AggList collects the group's argument values into a LIST, bounded by a cap the
	// request carries.
	//
	// THE ORDER INSIDE THE CELL IS THE ORDER THE ROWS ARRIVED IN, which is the join's own
	// order and not a property of the group. A GROUP BY defines no order, the join planner
	// exchanges its sides on cost, and a parallel walk interleaves them -- so the same
	// query can return the same group's values in a different order on the next run, and a
	// caller that needs one sorts, or lists an expression that carries its own sort key.
	// That also decides WHICH values survive the cap: the first ones to arrive, which is to
	// say an arbitrary subset rather than the smallest or the earliest.
	//
	// It is the aggregate for a question that is not a reduction of the values but the
	// values themselves. An estimate over the (requested, used) PAIRS of a job's run
	// attempts cannot be rebuilt from a SUM and a COUNT of each half, so a caller asking it
	// had no choice but to take the rows -- which is the thing a join aggregate exists to
	// avoid sending.
	//
	// It keeps EVERY row's value, undefined and error included. Two lists over one group
	// are then positionally aligned -- element i of each came from the same row -- which is
	// what lets a caller ask for LIST(a) and LIST(b) and read the results as pairs.
	// Skipping undefined would misalign them, and the misalignment would be close to
	// invisible: the only symptom is two lists of different lengths, and a group where both
	// attributes go missing on the same rows does not even have that.
	//
	// A caller that would rather not depend on that can write the pair itself, where the
	// argument is an expression -- a join aggregate's is -- since LIST({a, b}) is a list of
	// pairs in one cell. It has to, if the two aggregates carry different FILTERs: a filter
	// is what decides which rows reach THIS aggregate, so two differently filtered lists are
	// two different selections of rows and nothing aligns them.
	//
	// It sits past AggUser, so a request carrying one reaches only a frame with a field for
	// its BOUND. AggregateValues refuses it outright for the same reason: an unbounded
	// list-valued aggregate turns a reduction back into the row stream it was reducing, one
	// cell at a time.
	AggList

	// AggApproxCountDistinct is COUNT(DISTINCT col) answered from a HyperLogLog built during
	// the scan: an ESTIMATE of the number of distinct defined values of the argument in the
	// group, in a fixed amount of memory per group.
	//
	// IT IS ASKED FOR BY NAME, and that is the whole reason it is a second function rather
	// than a size threshold inside the first one. A query written COUNT(DISTINCT ...) is a
	// query for a count, and answering it with a number that is close would be wrong rather
	// than fast -- wrong in a way nothing in the result says, since an estimate and a count
	// are the same digits. So AggCountDistinct is always exact, nothing routes to the sketch
	// on its own judgement, and a caller that would rather have the estimate says so here.
	//
	// WHAT IT COSTS AND WHAT IT BUYS. The exact function holds one entry per distinct value
	// per group for the duration of the scan, so its state grows with its own answer; this
	// holds approxDistinctRegisters one-byte registers per group whatever the cardinality --
	// 16 KiB at the fixed precision -- for a relative standard error of ApproxDistinctRelErr,
	// about 0.81%. That trade is worth making over a unique-per-row attribute on a large
	// history, where the exact count is a memory bound nobody can state in advance, and is
	// worth nothing at all over Owner or JobStatus, where the exact set is smaller than the
	// sketch and right.
	//
	// THE ERROR IS A STANDARD DEVIATION, not an interval: roughly a third of groups land
	// further out, and a single group can be several multiples away. A caller putting the
	// number in front of someone owes them the word "approximately"; see
	// ApproxDistinctRelErr.
	//
	// It composes with everything the exact function does -- a WHERE constraint, a GROUP BY
	// including a bucketed time series, a per-aggregate FILTER -- because the sketch is built
	// from the rows that reach the aggregate rather than read from a per-segment summary that
	// knows nothing about any of the three. The persisted per-segment sketches cover a whole
	// segment and an indexed attribute, so they could serve none of the three; the sketch
	// this builds is the one that composes.
	//
	// It sits past AggMax, which routes a request carrying it onto the extended opcodes, so a
	// server too old to know it refuses the query instead of returning "undefined" for the
	// column.
	AggApproxCountDistinct

	// The distribution aggregates. Each skips a value that is not a number (undefined, error,
	// a string, a boolean), as SUM does, and is undefined over a group with no number. They
	// sit past AggApproxCountDistinct, so a request carrying one rides only the expression
	// opcodes, which refuse a function they do not know rather than answering it undefined.
	//
	// AggMedian is the exact median, as Python's statistics.median computes it: the middle
	// value of the sorted numbers, or the mean of the middle two for an even count (a real).
	// AggPercentile is the exact value ranked floor(Param*n) in the sorted numbers, the rank
	// clamped to [0, n-1]; Param is the fraction, 0.25 for the first quartile, and a product
	// within a billionth of an integer is that integer, so a decimal fraction (0.29 of 100) lands
	// on its decimal rank (29) despite its binary spelling. Integers are ordered as integers, so
	// values past 2^53 keep their order. Both keep every number of the group, unboxed (nine
	// bytes each), until the end, bounded by MaxQuantileValues() per query: a query past it is
	// REFUSED (ErrQuantileValuesCap), never answered from a sample.
	AggMedian
	AggPercentile
	// AggApproxMedian and AggApproxPercentile answer the same ranks from a mergeable sketch
	// (see quantileSketch) in bounded memory: within ApproxQuantileRelErr, relatively, of the
	// value of that rank. AggApproxMedian ranks floor(n/2), so for an even count it is the upper
	// middle value, not the mean of the two.
	AggApproxMedian
	AggApproxPercentile
	// AggStddev is the sample standard deviation, sqrt(Σ(x-mean)² / (n-1)), accumulated as the
	// count, mean and sum of squared deviations (Welford, merged by Chan's rule): the stable
	// form of (n, Σx, Σx²), which cancels to 0 for values far from zero (timestamps).
	// Undefined for fewer than two numbers.
	AggStddev
)

// takesParam reports whether f takes AggSpec.Param.
func (f AggFunc) takesParam() bool { return f == AggPercentile || f == AggApproxPercentile }

// TakesParam reports whether f takes a second, constant argument (AggSpec.Param).
func (f AggFunc) TakesParam() bool { return f.takesParam() }

// maxQuantileValues bounds the numbers the exact distribution aggregates (AggMedian,
// AggPercentile) keep across one query; see SetMaxQuantileValues.
var maxQuantileValues atomic.Int64

func init() { maxQuantileValues.Store(DefaultMaxQuantileValues) }

// DefaultMaxQuantileValues is the default bound on the numbers one query's exact medians and
// percentiles keep: 10M values, about 90 MB unboxed.
const DefaultMaxQuantileValues = 10_000_000

// MaxQuantileValues reports the bound SetMaxQuantileValues set.
func MaxQuantileValues() int { return int(maxQuantileValues.Load()) }

// SetMaxQuantileValues sets the bound on the numbers one query's exact medians and percentiles
// keep, process-wide (a server sets it from its configuration), and returns the previous one. n
// <= 0 restores the default.
func SetMaxQuantileValues(n int) int {
	if n <= 0 {
		n = DefaultMaxQuantileValues
	}
	return int(maxQuantileValues.Swap(int64(n)))
}

// ErrQuantileValuesCap reports an exact median or percentile asked over more numbers than
// MaxQuantileValues(). The approximate forms answer the same question in bounded memory.
var ErrQuantileValuesCap = errors.New("an exact MEDIAN/PERCENTILE would keep more values than it may")

// ErrListAggregateNeedsBound reports a list-valued aggregate asked for where no bound on it
// can be stated. It is not a statement that the aggregate is unavailable -- see AggList --
// but that this path has nowhere to put the cap that makes it safe.
var ErrListAggregateNeedsBound = errors.New(
	"a list-valued aggregate needs a bound on its list, which this request has no field for")

// AggSpec is one aggregate in a query: a function over an argument attribute.
// Arg "*" (only meaningful for plain COUNT) counts every row in the group; otherwise
// Arg is an attribute name evaluated per ad.
//
// Filter, when non-empty, is a ClassAd expression restricting this aggregate -- and only
// this one -- to the rows of its group where the expression is true (SQL's
// `COUNT(*) FILTER (WHERE ...)`). It is what lets one pass over the data answer several
// differently-conditioned questions at once:
//
//	SELECT Owner, COUNT(*), COUNT(*) FILTER (WHERE JobStatus == 2) FROM jobs GROUP BY Owner
//
// Without it that is one scan per condition. The filter narrows an aggregate, never the
// group: a group whose rows all fail every filter still appears, with COUNT 0 and the other
// functions undefined, exactly as SQL has it.
type AggSpec struct {
	Func   AggFunc
	Arg    string
	Filter string

	// UserFunc names the registered aggregate when Func is AggUser, and is empty otherwise.
	// It is a separate field rather than an overload of Arg because a user-defined aggregate
	// still takes an argument attribute: p95(RequestMemory) is UserFunc "p95", Arg
	// "RequestMemory".
	UserFunc string

	// Expr, when set, is the argument as a ClassAd EXPRESSION, evaluated per row over the
	// attributes it reads: SUM(RemoteWallClockTime * RequestCpus) is Arg "" (or a label) and
	// Expr "RemoteWallClockTime * RequestCpus". Arg is then not read. An attribute argument
	// stays in Arg with Expr empty, so a request naming only attributes is exactly the request
	// it always was and keeps every fast path that reads an argument by attribute.
	//
	// Only the strategies that evaluate expressions serve it -- the vectorized columnar pass and
	// the reference scan; runAggLadder routes such a request past every rung that reads Arg by
	// attribute. A join aggregate, whose Arg is already an expression, refuses it rather than
	// read Arg. Arg itself is always an attribute NAME, never parsed as an expression.
	Expr string

	// Param is the constant second argument of a function that takes one (AggFunc.TakesParam):
	// the fraction of AggPercentile and AggApproxPercentile, in [0, 1]. Zero for every other.
	Param float64
}

// hasAggExpr reports whether any aggregate's argument is an expression.
func hasAggExpr(aggs []AggSpec) bool {
	for _, a := range aggs {
		if a.Expr != "" {
			return true
		}
	}
	return false
}

// refuseAggExpr is the error for an AggSpec.Expr reaching a path that reads an argument by
// attribute only. Refused rather than ignored, because ignoring it would aggregate Arg.
func refuseAggExpr(where string, aggs []AggSpec) error {
	for _, a := range aggs {
		if a.Expr != "" {
			return fmt.Errorf("classad-db: %s cannot take an expression argument (%s)", where, a.Expr)
		}
	}
	return nil
}

// AggRow is one group's result: the group-by column values followed by the
// aggregate values, all rendered as strings (aligned with the request's group
// columns and aggregate specs).
type AggRow struct {
	Group  []string
	Values []string

	// GroupValues is Group as VALUES, one per group column, or nil when the producer
	// did not supply them. It exists so a caller rendering a group for some other
	// medium -- a JSON type, a chart label, a number it wants to do arithmetic on --
	// does not have to parse the text back. Group remains the group's identity and
	// its label; this is the same group said in types.
	//
	// It is a CANONICAL representative, not the first value that landed in the group:
	// GroupValue maps every member of a group to one value, so a group reads the same
	// whichever row formed it and whichever shard answered. That matters because 1 and
	// 1.0 are deliberately one group (see GroupValueText), so "the value that made the
	// group" is not well defined, and a parallel fan-out would otherwise report
	// whichever arrived first.
	//
	// Every kind arrives here as the value it is, lists and nested ads included. Those two
	// are grouped by their canonical text rather than by a relation (GroupValueText reaches
	// no relation for them), but that text is a ClassAd literal, so the value survives the
	// trip over dbrpc as well and a caller never finds a list standing in as a string.
	GroupValues []classad.Value

	// TypedValues is Values as VALUES, one per aggregate, or nil when the producer did not
	// supply them -- which is every producer that read them off the wire, because dbrpc's
	// aggregate cells are rendered text (opAggregateTyped types the group cells only).
	//
	// GroupValues exists so a caller need not parse a GROUP back; this is the other half,
	// and the halves are not symmetric. A group's text is a faithful ClassAd literal that
	// ParseGroupValue inverts exactly, so GroupValues is a convenience. An aggregate's text
	// is a RENDERING with no inverse -- ValueText drops a string's quotes -- so for an
	// in-process consumer that has to write the answer back into a ClassAd, this is not a
	// convenience but the only correct source. See aggAcc.resultValue.
	TypedValues []classad.Value

	// Elided is, per aggregate, how many of this group's values a BOUNDED aggregate left
	// out of its answer. It is nil when nothing was left out, which is every row a
	// producer without a bounded aggregate returns and most rows of one that has them.
	//
	// It exists because a cut list and a complete list are otherwise the same bytes. A
	// caller that reads a truncated cell as the whole of the group has been answered
	// wrongly and has no way to find out, which is the one failure a bounded list-valued
	// aggregate can have -- so the cut is reported rather than implied, and the caller can
	// decide between raising the bound, narrowing the query and showing the answer as the
	// sample it is.
	//
	// It is per CELL and not per row because two list-valued aggregates in one request can
	// carry different FILTERs and so fill at different rates: one of them being cut says
	// nothing about the other.
	Elided []int
}

// GroupCol is one GROUP BY column for a (possibly bucketed) aggregate: the
// attribute Attr, optionally floored into fixed-width buckets. BucketWidth == 0
// groups by the raw attribute value; BucketWidth > 0 (seconds) groups by the
// epoch-aligned bucket floor(number(Attr)/BucketWidth)*BucketWidth, and a row whose
// Attr is not a finite number drops out of the result. This is the shared shape a
// bucketed aggregate and a bucketed materialized view can both group by.
//
// Expr, when set, groups by the value of a ClassAd expression instead of an attribute:
// `RequestMemory + 1`, `Owner == "alice"`. It is evaluated per row over the attributes it
// reads, with the same grouping (and, with a width, the same bucketing) an attribute's value
// gets, and Attr is not read. Only the strategies that evaluate expressions serve it -- the
// vectorized columnar pass (GroupedFromVectors) and the reference scan; every attribute-reading
// columnar and index strategy is skipped for such a request, and the paths that take a GroupCol
// without scanning a table (top-k rows, joins) refuse it.
type GroupCol struct {
	Attr        string
	BucketWidth int64
	Expr        string
}

// hasGroupExpr reports whether any group column groups by an expression.
func hasGroupExpr(groupCols []GroupCol) bool {
	for _, g := range groupCols {
		if g.Expr != "" {
			return true
		}
	}
	return false
}

// refuseGroupExpr is the error for a GroupCol.Expr reaching a path that groups by attribute
// only. Refused rather than ignored, because ignoring it would group by Attr.
func refuseGroupExpr(where string, groupCols []GroupCol) error {
	for _, g := range groupCols {
		if g.Expr != "" {
			return fmt.Errorf("classad-db: %s cannot group by an expression (%s)", where, g.Expr)
		}
	}
	return nil
}

// AggProjection builds the deduplicated list of attributes the aggregation reads
// (group columns then non-"*" aggregate arguments) and the index of each group
// column / aggregate argument within that list. An aggregate whose argument is
// "*" (COUNT(*)) gets index -1, and so does a group column with an Expr, whose
// projection is the attributes the expression reads. A caller projects a scan to
// attrs and feeds the resulting value rows, groupCol, and aggCol to AggregateValues.
func AggProjection(groupCols []GroupCol, aggs []AggSpec) (attrs []string, groupCol, aggCol []int) {
	idx := map[string]int{}
	intern := func(name string) int {
		if i, ok := idx[name]; ok {
			return i
		}
		i := len(attrs)
		idx[name] = i
		attrs = append(attrs, name)
		return i
	}
	groupCol = make([]int, len(groupCols))
	for i, g := range groupCols {
		if g.Expr != "" {
			groupCol[i] = -1
			for _, ref := range filterAttrs(g.Expr) {
				intern(ref)
			}
			continue
		}
		groupCol[i] = intern(g.Attr)
	}
	aggCol = make([]int, len(aggs))
	for i, a := range aggs {
		switch {
		case a.Expr != "":
			// Evaluated per row by the reduce engine over the attributes it reads.
			aggCol[i] = -1
			for _, ref := range filterAttrs(a.Expr) {
				intern(ref)
			}
		case a.Arg == "*":
			aggCol[i] = -1
		default:
			aggCol[i] = intern(a.Arg)
		}
		// A filtered aggregate also reads whatever its filter tests, so those attributes
		// have to be projected too or the filter would see them all undefined.
		for _, ref := range filterAttrs(a.Filter) {
			intern(ref)
		}
	}
	return attrs, groupCol, aggCol
}

// AggFilterAttrs returns the attributes a per-aggregate filter reads. Callers use it to hold
// a filter to the same rules as the rest of the request -- notably the RPC layer's refusal to
// let an unprivileged reader touch a private attribute, which a filter could otherwise turn
// into an oracle (`COUNT(*) FILTER (WHERE Secret == "guess")` leaks by its count).
func AggFilterAttrs(filter string) []string { return filterAttrs(filter) }

// filterAttrs returns the attributes a per-aggregate filter reads, or nil for no filter (or
// one that does not compile -- compileFilters reports that as an error later, where it can
// be returned rather than silently dropped).
func filterAttrs(filter string) []string {
	if filter == "" {
		return nil
	}
	q, err := vm.Parse(filter)
	if err != nil {
		return nil
	}
	return collections.RowReadAttrs(q)
}

// boundExpr is an expression compiled against the projected value row -- a per-aggregate
// filter or a group expression: expr is evaluated against a scope holding just the
// attributes it reads, at the positions the projection put them.
type boundExpr struct {
	expr  *classad.Expr
	names []string // attribute names the expression reads
	cols  []int    // their indices in the projected value row, aligned with names
}

// projectedCols maps each projected attribute, case-folded, to its index in the value row.
func projectedCols(attrs []string) map[string]int {
	col := make(map[string]int, len(attrs))
	for i, a := range attrs {
		col[strings.ToLower(a)] = i
	}
	return col
}

// compileBound compiles src against the projected columns. what names it in an error.
func compileBound(col map[string]int, what, src string) (*boundExpr, error) {
	q, err := vm.Parse(src)
	if err != nil {
		return nil, fmt.Errorf("%s %q: %w", what, src, err)
	}
	ex, err := classad.ParseExpr(src)
	if err != nil {
		return nil, fmt.Errorf("%s %q: %w", what, src, err)
	}
	f := &boundExpr{expr: ex}
	for _, ref := range collections.RowReadAttrs(q) {
		if c, ok := col[strings.ToLower(ref)]; ok {
			f.names = append(f.names, ref)
			f.cols = append(f.cols, c)
		}
	}
	return f, nil
}

// compileFilters compiles each spec's filter against the projected attribute list. It
// returns one entry per spec (nil where the spec is unfiltered) and whether any spec has
// one, so the reduction can skip the whole mechanism for the common unfiltered query.
func compileFilters(attrs []string, aggs []AggSpec) ([]*boundExpr, bool, error) {
	out := make([]*boundExpr, len(aggs))
	col := projectedCols(attrs)
	hasFilter := false
	for i, a := range aggs {
		if a.Filter == "" {
			continue
		}
		f, err := compileBound(col, "aggregate filter", a.Filter)
		if err != nil {
			return nil, false, err
		}
		out[i] = f
		hasFilter = true
	}
	return out, hasFilter, nil
}

// compileArgExprs compiles each aggregate's argument Expr against the projected attribute list,
// one entry per aggregate (nil for an attribute argument), or nil when there are none.
func compileArgExprs(attrs []string, aggs []AggSpec) ([]*boundExpr, error) {
	if !hasAggExpr(aggs) {
		return nil, nil
	}
	out := make([]*boundExpr, len(aggs))
	col := projectedCols(attrs)
	for i, a := range aggs {
		if a.Expr == "" {
			continue
		}
		f, err := compileBound(col, "aggregate argument", a.Expr)
		if err != nil {
			return nil, err
		}
		out[i] = f
	}
	return out, nil
}

// compileGroupExprs compiles each group column's Expr against the projected attribute list,
// one entry per column (nil for a column grouped by attribute), or nil when there are none.
func compileGroupExprs(attrs []string, groupCols []GroupCol) ([]*boundExpr, error) {
	if !hasGroupExpr(groupCols) {
		return nil, nil
	}
	out := make([]*boundExpr, len(groupCols))
	col := projectedCols(attrs)
	for i, g := range groupCols {
		if g.Expr == "" {
			continue
		}
		f, err := compileBound(col, "group expression", g.Expr)
		if err != nil {
			return nil, err
		}
		out[i] = f
	}
	return out, nil
}

// keeps reports whether a row passes this filter. The scope ad is reused across rows and
// filters, so a filtered aggregate costs one rebind plus one evaluation per row rather than
// an allocation. A filter that does not evaluate to true excludes the row, so undefined and
// error behave as they do everywhere else in ClassAd.
//
// Values bind faithfully, as for value: a list or nested ad is the list or ad, so
// `TransferInputStats isnt undefined` is true for a record carrying the ad. Binding those as
// undefined, as this once did, excluded every such record.
func (f *boundExpr) keeps(scope *classad.ClassAd, vals []classad.Value) bool {
	b, err := f.value(scope, vals).BoolValue()
	return err == nil && b
}

// value evaluates an expression over one row, binding every kind of value faithfully: a list
// or nested ad bound as undefined would put the row in the wrong group or aggregate the wrong
// value. Every attribute the expression reads is rebound on every row -- including as
// undefined -- so nothing carries over from the previous row.
func (f *boundExpr) value(scope *classad.ClassAd, vals []classad.Value) classad.Value {
	for k, c := range f.cols {
		scope.InsertValue(f.names[k], vals[c])
	}
	return f.expr.Eval(scope)
}

// AggregateValues is the shared GROUP BY core: it buckets a sequence of projected
// value rows (each aligned to the attribute list AggProjection returned) by the
// (possibly time-bucketed) group tuple and reduces each group with the COUNT/SUM/
// AVG/MIN/MAX accumulators, returning one AggRow per group in first-seen order.
// groupCol[i]/aggCol[i] index into each value row (aggCol[i] < 0 means COUNT(*)).
// With no group columns it returns a single row aggregating the whole sequence,
// still yielding one row over an empty sequence (SQL semantics: COUNT is 0, others
// undefined). If stop is non-nil it is polled per row and, when it returns true,
// the scan halts early with the groups accumulated so far -- used to abandon a
// scan whose client has gone away.
func AggregateValues(seq iter.Seq[[]classad.Value], attrs []string, groupCols []GroupCol, aggs []AggSpec, groupCol, aggCol []int, stop func() bool) (rows []AggRow, err error) {
	// A list-valued aggregate is refused HERE rather than at each caller, which makes the
	// refusal structural: every path that is not the join aggregate reduces through this
	// function, so none of them can acquire an unbounded list by being written later. The
	// join aggregate drives the same engine through aggregateValues with its cap.
	for _, a := range aggs {
		if a.Func == AggList {
			return nil, ErrListAggregateNeedsBound
		}
	}
	return aggregateValues(seq, attrs, groupCols, aggs, groupCol, aggCol, stop, 0, nil)
}

// aggregateValues is AggregateValues with the one thing its signature cannot carry: maxList,
// the cap on how many values each list-valued aggregate keeps per group. It is unexported
// because the cap belongs to a REQUEST and the exported engine's callers have no field for
// one -- see AggList.
//
// Unlike the group cap, this one bounds the PEAK and not just the answer: a list stops
// growing at the cap and counts what it dropped, so the memory a pathological group can
// reach is the cap and not the group.
//
// filterCol, when non-nil, gives per aggregate the index in each row of its FILTER's value,
// already evaluated (-1 for an unfiltered aggregate); a row feeds the aggregate only where that
// value is boolean true. It is how a producer that evaluated the filters itself -- the
// vectorized columnar pass -- hands them over; such a producer clears Filter on the specs it
// passes, so nothing is evaluated twice.
func aggregateValues(seq iter.Seq[[]classad.Value], attrs []string, groupCols []GroupCol, aggs []AggSpec, groupCol, aggCol []int, stop func() bool, maxList int, filterCol []int) (rows []AggRow, err error) {
	nGroup := len(groupCols)
	for _, a := range aggs {
		if a.Func == AggCountDistinct && a.Arg == "*" {
			return nil, fmt.Errorf("COUNT(DISTINCT *) is not meaningful; name an attribute")
		}
		// The approximate form has the same hole in it: a row is not a value, so there is
		// nothing for the sketch to hash. Refused rather than counted as rows, which is the
		// one reading an unrefused APPROX_COUNT_DISTINCT(*) could plausibly be given and is
		// not what it says.
		if a.Func == AggApproxCountDistinct && a.Arg == "*" {
			return nil, fmt.Errorf("APPROX_COUNT_DISTINCT(*) is not meaningful; name an attribute")
		}
		if a.Func >= AggMedian && a.Func <= AggStddev && a.Arg == "*" && a.Expr == "" {
			return nil, fmt.Errorf("a distribution aggregate over * is not meaningful; name an attribute or an expression")
		}
		if a.Func.takesParam() && (math.IsNaN(a.Param) || a.Param < 0 || a.Param > 1) {
			return nil, fmt.Errorf("a percentile's fraction must be in [0, 1], not %v", a.Param)
		}
		// LIST(*) has the same problem COUNT(DISTINCT *) has: the rows of a group are
		// not a value, so there is nothing for the list to hold. Refused rather than
		// read as "the whole row", which is a thing this cannot produce.
		if a.Func == AggList && (a.Arg == "" || a.Arg == "*") {
			return nil, fmt.Errorf("LIST(*) is not meaningful; name an attribute or an expression")
		}
	}
	// Resolve user-defined aggregates once, so the reduction does no lookup per group, and
	// contain a panic from one for the whole query rather than per row (see udafPanic).
	userAggs, err := resolveAggregates(aggs)
	if err != nil {
		return nil, err
	}
	if userAggs != nil {
		defer func() {
			if r := recover(); r != nil {
				rows, err = nil, &udafPanic{name: userAggName(aggs), val: r}
			}
		}()
	}
	filters, anyFilter, err := compileFilters(attrs, aggs)
	if err != nil {
		return nil, err
	}
	// One reused scope for every filter on every row; only touched when a filter exists, so
	// an unfiltered aggregate keeps its allocation-free reduction.
	var scope *classad.ClassAd
	if anyFilter {
		scope = classad.New()
	}
	// A group column with an Expr is evaluated per row in a scope of its own, since it binds
	// values differently from a filter (see boundExpr.value).
	groupExprs, err := compileGroupExprs(attrs, groupCols)
	if err != nil {
		return nil, err
	}
	var groupScope *classad.ClassAd
	if groupExprs != nil {
		groupScope = classad.New()
	}
	// An aggregate whose argument is an Expr is evaluated per row too, in the same kind of scope.
	argExprs, err := compileArgExprs(attrs, aggs)
	if err != nil {
		return nil, err
	}
	var argScope *classad.ClassAd
	if argExprs != nil {
		argScope = classad.New()
	}

	// Hash-map aggregation: bucket by the joined group-value tuple, preserving
	// first-seen order for stable output. scratch builds each row's key without
	// allocating a slice per row; a group keeps its own copy only when created.
	groups := map[string]*groupState{}
	var order []string
	quantileKept, quantileCap := 0, MaxQuantileValues()
	scratch := make([]string, nGroup)
	rowGroup := make([]classad.Value, nGroup) // this row's value of each group column
	for vals := range seq {
		if stop != nil && stop() {
			break // client gone: stop the scan
		}
		for i := range groupCols {
			if len(groupExprs) > 0 && groupExprs[i] != nil {
				rowGroup[i] = groupExprs[i].value(groupScope, vals)
			} else {
				rowGroup[i] = vals[groupCol[i]]
			}
		}
		drop := false
		for i, g := range groupCols {
			if g.BucketWidth > 0 {
				kt, ok := bucketKeyText(rowGroup[i], g.BucketWidth)
				if !ok {
					drop = true // non-numeric bucket attribute: row leaves the series
					break
				}
				scratch[i] = kt
			} else {
				scratch[i] = GroupValueText(rowGroup[i])
			}
		}
		if drop {
			continue
		}
		key := strings.Join(scratch, "\x00")
		gs := groups[key]
		if gs == nil {
			// Only on creation: the typed key is a function of the group, so every
			// later row of it would recompute the same answer.
			gvalues := make([]classad.Value, nGroup)
			for i, g := range groupCols {
				if g.BucketWidth > 0 {
					// The row reached here, so its bucket floor exists: the text
					// form was computed from the same value above and did not drop.
					gvalues[i], _ = bucketKeyValue(rowGroup[i], g.BucketWidth)
				} else {
					gvalues[i] = GroupValue(rowGroup[i])
				}
			}
			gs = newGroupState(append([]string(nil), scratch...), gvalues, aggs, userAggs)
			groups[key] = gs
			order = append(order, key)
		}
		for i, a := range aggs {
			if filters[i] != nil && !filters[i].keeps(scope, vals) {
				continue // this row is outside THIS aggregate's filter, not the group
			}
			if len(filterCol) > i && filterCol[i] >= 0 && !isTrueValue(vals[filterCol[i]]) {
				continue
			}
			var v classad.Value
			switch {
			case len(argExprs) > i && argExprs[i] != nil:
				v = argExprs[i].value(argScope, vals)
			case aggCol[i] >= 0:
				v = vals[aggCol[i]]
			}
			if gs.accs[i].update(a, v, maxList) {
				// An exact median or percentile kept one more number: refuse past the cap
				// rather than truncate, before the memory is spent.
				quantileKept++
				if quantileKept > quantileCap {
					return nil, fmt.Errorf("%w (%d); use APPROX_MEDIAN / APPROX_PERCENTILE, "+
						"or narrow the query", ErrQuantileValuesCap, quantileCap)
				}
			}
		}
	}

	// A group-less aggregate over an empty match still yields one row.
	if nGroup == 0 && len(order) == 0 {
		gs := newGroupState(nil, nil, aggs, userAggs)
		row := AggRow{
			Values:      make([]string, len(aggs)),
			TypedValues: make([]classad.Value, len(aggs)),
		}
		for i, a := range aggs {
			// Reduced ONCE and then rendered. SUM/AVG/MIN/MAX fold the group's whole value
			// slice, so asking for the text and the value separately would fold it twice.
			v := gs.accs[i].resultValue(a)
			row.TypedValues[i] = v
			row.Values[i] = renderAggValue(a, v)
		}
		return []AggRow{row}, nil
	}

	out := make([]AggRow, 0, len(order))
	for _, key := range order {
		gs := groups[key]
		row := AggRow{
			Group: gs.gvals, GroupValues: gs.gvalues,
			Values:      make([]string, len(aggs)),
			TypedValues: make([]classad.Value, len(aggs)),
		}
		for i, a := range aggs {
			// Reduced ONCE and then rendered; see the group-less branch above.
			v := gs.accs[i].resultValue(a)
			row.TypedValues[i] = v
			row.Values[i] = renderAggValue(a, v)
			// Allocated only for a row that actually lost something, so the field
			// stays nil for every aggregate that cannot elide and for every group
			// of a list-valued one that fitted.
			if gs.accs[i].elided > 0 {
				if row.Elided == nil {
					row.Elided = make([]int, len(aggs))
				}
				row.Elided[i] = gs.accs[i].elided
			}
		}
		out = append(out, row)
	}
	return out, nil
}

// groupState holds one group's key values and per-aggregate accumulators.
type groupState struct {
	gvals []string
	// gvalues is gvals as values, filled once when the group is created. It is built
	// there and not per row because every row of a group yields the same canonical
	// value, so re-deriving it for each would buy nothing.
	gvalues []classad.Value
	accs    []aggAcc
}

// newGroupState builds a group's accumulators, giving each user-defined aggregate a fresh
// accumulator of its own. A group gets its own state the moment it exists rather than on its
// first contributing row, because a group every one of whose rows fails its aggregate's FILTER
// still appears in the output -- and its answer is then the aggregate's identity, which only an
// accumulator can say.
func newGroupState(gvals []string, gvalues []classad.Value, aggs []AggSpec, userAggs []Aggregate) *groupState {
	gs := &groupState{gvals: gvals, gvalues: gvalues, accs: make([]aggAcc, len(aggs))}
	for i := range aggs {
		if i < len(userAggs) && userAggs[i] != nil {
			gs.accs[i].user = userAggs[i].NewAccumulator()
		}
	}
	return gs
}

// userAggName names the user-defined aggregate a contained panic came from. With more than one in
// the request there is no way to tell which from the recovered value, so it names them all rather
// than guessing: a report that says "one of these" is worth more than one that may finger the
// wrong aggregate.
func userAggName(aggs []AggSpec) string {
	var names []string
	for _, a := range aggs {
		if a.Func == AggUser {
			names = append(names, a.UserFunc)
		}
	}
	return strings.Join(names, ", ")
}

// aggAcc accumulates one group's data for one aggregate. COUNT needs only
// counters; SUM/AVG/MIN/MAX collect the evaluated argument values and hand them
// to the ClassAd library's aggregate functions at the end, so type coercion
// (int64-exact sums, int+real promotion, boolean and undefined handling, error
// propagation, numeric-only min/max) matches HTCondor's sum()/avg()/min()/max()
// exactly rather than a re-implementation.
type aggAcc struct {
	rows int                 // all rows in the group (COUNT(*))
	defN int                 // rows where the argument is defined (COUNT(col))
	vals []classad.Value     // argument values for SUM/AVG/MIN/MAX
	seen map[string]struct{} // distinct defined argument values (COUNT DISTINCT)
	user Accumulator         // a user-defined aggregate's own state (AggUser)
	// approx is the HyperLogLog standing in for seen when the caller asked for the estimate
	// (AggApproxCountDistinct). It is a separate field rather than a union with seen because
	// one request can carry both forms over the same attribute -- which is how a caller
	// checks what the estimate costs it on its own data.
	approx *approxDistinctAcc
	// sketch is the approximate distribution aggregates' state, and moments AggStddev's.
	sketch  *quantileSketch
	moments moments
	// exact is the exact distribution aggregates' numbers, unboxed.
	exact exactNums
	// elided counts the values a bounded aggregate did not keep (AggList past its cap).
	// Counted rather than merely dropped, because a cut list and a short one are the same
	// bytes and the caller has to be able to tell them apart.
	elided int
}

// update folds one row's already-resolved argument value v into the accumulator.
// For COUNT(*) (spec.Arg == "*") v is ignored. It reports whether an exact distribution
// aggregate kept the value, which the caller counts against MaxQuantileValues.
func (a *aggAcc) update(spec AggSpec, v classad.Value, maxList int) bool {
	a.rows++
	if spec.Arg == "*" && spec.Expr == "" {
		return false
	}
	defined := !v.IsUndefined() && !v.IsError()
	if defined {
		a.defN++
	}
	switch spec.Func {
	case AggCount:
	case AggUser:
		// Every row is offered, undefined included: whether to skip one is the aggregate's
		// decision, exactly as it is for the built-ins, which drop undefined inside the
		// reference implementation rather than before it.
		a.user.Add(v)
	case AggList:
		// Undefined is kept, not skipped -- see AggList: two lists over one group stay
		// positionally aligned only if every row contributes to both.
		if len(a.vals) < maxList {
			a.vals = append(a.vals, v)
		} else {
			a.elided++
		}
	case AggCountDistinct:
		// Keyed on the same rendering the group tuple uses, so two rows count as one
		// value exactly when they would group together.
		if defined {
			if a.seen == nil {
				a.seen = map[string]struct{}{}
			}
			a.seen[GroupValueText(v)] = struct{}{}
		}
	case AggApproxCountDistinct:
		// Hashed on that same rendering, so the estimate is an estimate OF the exact count
		// and not of some neighbouring partition of the values.
		if defined {
			if a.approx == nil {
				a.approx = newApproxDistinctAcc()
			}
			a.approx.addText(GroupValueText(v))
		}
	case AggMedian, AggPercentile:
		if a.exact.add(v) {
			return true
		}
	case AggApproxMedian, AggApproxPercentile:
		if f, ok := quantileNumber(v); ok {
			if a.sketch == nil {
				a.sketch = newQuantileSketch()
			}
			a.sketch.add(f)
		}
	case AggStddev:
		if f, ok := quantileNumber(v); ok {
			a.moments.add(f)
		}
	default:
		a.vals = append(a.vals, v) // the library aggregates skip undefined / coerce
	}
	return false
}

// renderAggValue spells an aggregate's answer the way its own output cell is spelled.
//
// A LIST goes through the GROUP renderer, not ValueText, because this cell has to be read
// back as a value and ValueText's output cannot be: it drops a string's quotes, so a list
// of owners would come back as a list of bare identifiers that evaluate to undefined, and
// it would send a list through the unparser, which keeps a literal's unevaluated source.
// GroupValueText is already the renderer whose text is a literal every kind inverts through
// ParseGroupValue, so a list aggregate is read back exactly.
//
// The cost of borrowing it, stated because it surprises: a string element arrives QUOTED
// and an integral real reads as the integer it equals, which is the group renderer's
// canonicalisation and not this aggregate's choice.
//
// Every other aggregate renders through ValueText, which is the spelling its cell has
// always had. TestAggResultValueMatchesResultText pins that, per aggregate.
func renderAggValue(spec AggSpec, v classad.Value) string {
	if spec.Func == AggList {
		return GroupValueText(v)
	}
	return ValueText(v)
}

// resultValue is result as a VALUE: the same answer before it is rendered.
//
// Every aggregate already computes a value and renders it on the way out -- classad.Sum,
// Avg, Min and Max each return one, and a count is a number by construction -- so this
// reaches one step back rather than computing anything new. It exists because a consumer
// INSIDE the process (INSERT ... SELECT writing an aggregate's output into a table) would
// otherwise have to read the text back and guess, which cannot tell the string "4" from
// the number 4.
//
// The guess is narrow but it is not empty, and it is worth being exact about which
// aggregates can fall into it. COUNT, SUM and AVG yield a number; MIN and MAX yield a
// number, undefined or error, because classad.Min/Max do not order strings -- a string
// column gives error, not the string. So the only aggregates whose answer can BE a string
// are a user-defined one and the elements of a list, and those are exactly where reading
// the text back goes wrong: ValueText drops a string's quotes, as the AggList case below
// already notes. Taking the value instead of the text removes the question rather than
// narrowing it, and costs nothing, which is why this is not gated on the aggregate kind.
//
// It is NOT sent over dbrpc. The wire's aggregate cells are rendered text and stay that
// way (opAggregateTyped types the GROUP cells only), so AggRow.TypedValues is filled by
// this in-process producer and left nil by the client. A caller that has it should use
// it; one that does not must keep reading the text, which is why result stays.
//
// This is now the ONLY place an aggregate's answer is decided. The output cell is
// renderAggValue of what this returns, so the text and the value cannot disagree and the
// group's values are folded once rather than once per form.
// TestAggResultValueMatchesResultText pins the rendering, per aggregate.
func (a *aggAcc) resultValue(spec AggSpec) classad.Value {
	switch spec.Func {
	case AggCount:
		if spec.Arg == "*" {
			return classad.NewIntValue(int64(a.rows))
		}
		return classad.NewIntValue(int64(a.defN))
	case AggCountDistinct:
		return classad.NewIntValue(int64(len(a.seen)))
	case AggApproxCountDistinct:
		if a.approx == nil {
			return classad.NewIntValue(0)
		}
		return classad.NewIntValue(int64(a.approx.estimate()))
	case AggSum:
		return classad.Sum(a.vals)
	case AggAvg:
		return classad.Avg(a.vals)
	case AggMin:
		return classad.Min(a.vals)
	case AggMax:
		return classad.Max(a.vals)
	case AggUser:
		return a.user.Result()
	case AggMedian:
		return a.exact.quantile(0, true)
	case AggPercentile:
		return a.exact.quantile(spec.Param, false)
	case AggApproxMedian:
		return a.sketch.quantile(0.5)
	case AggApproxPercentile:
		return a.sketch.quantile(spec.Param)
	case AggStddev:
		return a.moments.stddev()
	case AggList:
		// The list itself, not its rendering. result borrows the group renderer to make
		// the text invertible; a caller holding the value needs no inversion.
		return classad.NewListValue(a.vals)
	}
	return classad.NewUndefinedValue()
}

// --- small value helpers (server-side, string-rendering) ---

// bucketKeyText floors a numeric value into an epoch-aligned bucket of the given
// width (seconds) and returns its integer-seconds text. ok is false when v is not a
// finite number -- undefined, error, a non-numeric string, a boolean, or a real that is
// a NaN or an infinity -- so the row drops out of the series, matching the client-side
// time_bucket semantics.
func bucketKeyText(v classad.Value, width int64) (string, bool) {
	f, ok := numberOf(v)
	if !ok {
		return "", false
	}
	// numberOf accepts a NaN or an infinity -- they ARE reals -- so the finiteness test lives in
	// bucketFloorInt, one floor shared with the view engine. A value in no bucket drops here just
	// as a string does.
	b, ok := bucketFloorInt(f, width)
	if !ok {
		return "", false
	}
	return strconv.FormatInt(b, 10), true
}

// bucketKeyValue is bucketKeyText's typed twin, for AggRow.GroupValues: the bucket floor as
// the integer its text spells. A bucketed group is a number whatever the attribute held, so
// unlike GroupValue there is nothing to canonicalize -- the floor IS the group.
func bucketKeyValue(v classad.Value, width int64) (classad.Value, bool) {
	f, ok := numberOf(v)
	if !ok {
		return classad.Value{}, false
	}
	b, ok := bucketFloorInt(f, width)
	if !ok {
		return classad.Value{}, false
	}
	return classad.NewIntValue(b), true
}

// numberOf returns the numeric value of v (integer or real) and whether it is one.
func numberOf(v classad.Value) (float64, bool) {
	switch {
	case v.IsInteger():
		i, _ := v.IntValue() //nolint:errcheck // the case above established the type
		return float64(i), true
	case v.IsReal():
		r, _ := v.RealValue() //nolint:errcheck // the case above established the type
		return r, true
	}
	return 0, false
}

func trimFloat(f float64) string { return strconv.FormatFloat(f, 'g', -1, 64) }

// GroupValueText renders a value as its GROUP: the text that both names the group and decides
// which values share one.
//
// GROUPING IS AN EQUIVALENCE RELATION, AND `==` IS NOT ONE. Two values belong in one group
// exactly when they are the same value, which neither ClassAd operator quite says:
//
//	a          b              a == b       a =?= b     one group?
//	undefined  undefined      undefined    true        yes
//	error      error          error        true        yes
//	4          "4"            error        false       no
//	true       "true"         error        false       no
//	"alice"    "Alice"        true         false       no
//	1          1.0            true         false       YES
//	true       1              true         false       no
//
// `==` disqualifies itself twice over: under it an undefined value is not equal to ITSELF, so
// there is no group to put it in, and a cross-type pair answers `error` rather than
// "different". A relation that is neither reflexive nor total cannot partition rows. That is
// the same corner SQL turns, and it turns it the same way -- GROUP BY is defined on "is not
// distinct from", not on `=`, which is why NULL groups with NULL.
//
// `=?=` IS total and reflexive, and for strings, bools and undefined it is exactly right. It
// is wrong in one place: it separates 1 from 1.0. Those are one quantity written two ways,
// and HTCondor ads genuinely carry both spellings of the same attribute, so splitting them
// gives two rows for one number -- a surprise with nothing behind it. The storage layer keys
// by (bits, type) and separates them; this is the layer that decides they are one group.
//
// So the relation is: a number equals a number when they are numerically equal, a string
// equals a string when it is byte-identical, every other kind equals only its own kind and
// value, and undefined and error each form one group. Within numbers that is `==`; within
// strings it is `=?=`; across kinds it is neither, because neither answers.
//
// WHY ONE FUNCTION AND NOT TWO. The key and the label are the same channel: AggRow.Group is
// what a caller reads AND what it keys on. A key finer than its label yields two output rows
// with one name -- which is what a tagged key over ValueText's labels produced, and
// TestArchiveGroupedStringColumn says it plainly: "group "undefined" appears twice". The
// rendering is made FAITHFUL instead, so distinct groups always read differently: a string
// arrives quoted, which is what keeps it from reading as the number or the bool it spells.
//
// That faithfulness is also what lets 1 and 1.0 be one group WITHOUT hiding anything. They
// render alike because they ARE alike here; 4 and "4" render differently because they are not.
//
// AND WHY THIS MUST NOT SHARE A RENDERER WITH joinPlan.key, which looks like the same job.
// The two have OPPOSITE requirements. A group key has to be exact: it partitions rows, so
// merging two values that are not the same value is a wrong row. A join's hash key has to be
// COARSE: it only narrows candidates, and the condition re-checks every surviving pair, so
// putting two unequal rows in one bucket costs a comparison -- while separating two rows the
// condition WOULD match loses them. A join's condition is usually `==`, so its key folds case
// on purpose, which is exactly what this must not do.
//
// A NaN groups with other NaNs, though `NaN == NaN` is false, and an infinity with its own
// sign. Both are the same choice undefined and error get: a relation has no answer, and one
// group for all of them says more than one group per row. A bucketed series drops them
// before they reach here anyway.
//
// A LIST OR A NESTED AD is reached by no operator at all: `{1,2} =?= {1,2}` is error, so even
// reflexivity fails there. They group by canonical text, which collects identical ones
// together -- the most that can be said about values no relation reaches, and more useful than
// one group per row. That text is a ClassAd literal like every other group's: a list reads
// "{ 1,2 }" and a nested ad "[a = 1]", so there is no kind whose group text has to be read
// differently from the rest, and ParseGroupValue inverts all of them.
func GroupValueText(v classad.Value) string {
	switch {
	case v.IsString():
		// Quoted, which is the whole of what keeps "4" out of the integer 4's group and
		// "undefined" out of undefined's. Value.String() quotes and escapes it.
		return v.String()
	case v.IsInteger():
		if n, err := v.IntValue(); err == nil {
			return strconv.FormatInt(n, 10)
		}
	case v.IsReal():
		if f, err := v.RealValue(); err == nil {
			return numberGroupText(f)
		}
	case v.IsList():
		if elems, err := v.ListValue(); err == nil {
			return groupListText(elems)
		}
	}
	return v.String()
}

// AppendGroupValueText appends exactly what GroupValueText returns, without building the string.
//
// It is for a caller assembling a group KEY in a buffer it reuses -- a scan folding a record per
// iteration, where GroupValueText's return is allocated, hashed and dropped. The numeric kinds
// append in place; anything else falls back to GroupValueText, because those kinds are rare in a
// group column and an append form of each would be a second rendering to keep in step with this
// one.
//
// The two MUST agree: a key assembled here and a key assembled there name the same group, and a
// scan that used both would otherwise split one group in two. TestAppendGroupValueTextMatches
// holds them together.
func AppendGroupValueText(dst []byte, v classad.Value) []byte {
	switch {
	case v.IsInteger():
		if n, err := v.IntValue(); err == nil {
			return strconv.AppendInt(dst, n, 10)
		}
	case v.IsReal():
		if f, err := v.RealValue(); err == nil {
			return appendNumberGroupText(dst, f)
		}
	}
	return append(dst, GroupValueText(v)...)
}

// appendNumberGroupText is numberGroupText appending in place. Same two branches, same bounds:
// an integral float in int64's range reads as the integer, so 2.0 and 2 are one group.
func appendNumberGroupText(dst []byte, f float64) []byte {
	const twoPow63 = float64(1 << 63) // the first float64 above MaxInt64
	if f == math.Trunc(f) && f >= -twoPow63 && f < twoPow63 {
		return strconv.AppendInt(dst, int64(f), 10)
	}
	return strconv.AppendFloat(dst, f, 'g', -1, 64)
}

// groupListText renders a list's group as a ClassAd list literal -- "{ 1,2 }", and "{  }" when
// empty -- with every element rendered by GroupValueText in turn.
//
// THE ELEMENTS GO THROUGH GroupValueText AND NOT THE UNPARSER so a list is grouped by the same
// relation its elements are grouped by on their own: {1} and {1.0} are one group exactly as 1
// and 1.0 are. Value.Unparse cannot serve here on either count. It keeps a list literal's
// UNEVALUATED source, so {1,1+1} unparses as "{ 1,1 + 1 }" against {1,2}'s "{ 1,2 }" -- two
// names for one value -- and it renders a real in the reference sink form, so {1.5} would read
// "{ 1.500000000000000E+00 }" where the same number alone reads "1.5".
//
// Literal syntax rather than Go's "[1 2]" is what makes the text of EVERY group a ClassAd
// literal, which is what lets ParseGroupValue invert all of them. It also stops one collision:
// an empty list and an empty nested ad both printed "[]" and so shared a group, though they are
// values of different kinds.
func groupListText(elems []classad.Value) string {
	if len(elems) == 0 {
		return "{  }"
	}
	var b strings.Builder
	b.WriteString("{ ")
	for i, e := range elems {
		if i > 0 {
			b.WriteByte(',')
		}
		b.WriteString(GroupValueText(e))
	}
	b.WriteString(" }")
	return b.String()
}

// GroupValue is GroupValueText's typed twin: the canonical VALUE of the group v belongs to.
// It is what AggRow.GroupValues carries.
//
// THE INVARIANT, which is the whole point: GroupValueText(GroupValue(v)) == GroupValueText(v).
// The value names the same group the text does, so the two cannot drift -- a caller that keys
// on one and labels with the other is keying and labelling the same thing.
//
// It is canonical rather than "the value that formed the group" because a group may hold
// values that are not identical. GroupValueText puts the integer 1 and the real 1.0 in one
// group, on purpose: they ARE one number. So "the first value seen" is not a property of the
// group at all -- it is a property of the scan order, and under a parallel fan-out it is not
// even stable between runs of the same query. Mapping every member to one value makes the
// answer a function of the group.
//
// Only the integral real needs moving: its text is the integer's text, so the integer is the
// representative. Every other kind already renders uniquely for its group, so it is its own.
//
// A LIST IS REBUILT from its elements mapped through this same function, because a list's
// group is decided element-wise (see groupListText) and so {1} and {1.0} are one group with
// one representative, {1}. Rebuilding also drops the unevaluated source expressions a list
// parsed from a literal carries, which are a property of how the value was written and not of
// the group -- {1,1+1} and {1,2} are one group and now one value.
func GroupValue(v classad.Value) classad.Value {
	if v.IsReal() {
		if f, err := v.RealValue(); err == nil {
			const twoPow63 = float64(1 << 63) // the first float64 above MaxInt64; see numberGroupText
			if f == math.Trunc(f) && f >= -twoPow63 && f < twoPow63 {
				return classad.NewIntValue(int64(f))
			}
		}
	}
	if v.IsList() {
		if elems, err := v.ListValue(); err == nil {
			canon := make([]classad.Value, len(elems))
			for i, e := range elems {
				canon[i] = GroupValue(e)
			}
			return classad.NewListValue(canon)
		}
	}
	return v
}

// ParseGroupValue reads a group's TEXT back as its value: GroupValueText's inverse, for a
// producer that has only the rendered form. The dbrpc client uses it against a server too old
// to send AggRow.GroupValues, so a caller gets values from every server and needs one path
// rather than two.
//
// It inverts EVERY group exactly, with no kind excepted: GroupValueText renders a group as
// ClassAd literal syntax and nothing else, so a string arrives quoted and escaped, undefined
// and error as their keywords, a number as itself, a list as "{ 1,2 }" and a nested ad as
// "[a = 1]". Parsing that text is the exact reverse of writing it -- the reason the rendering
// had to be faithful, and why the two must change together.
//
// The invariant it rests on, which TestParseGroupValueInvertsEveryGroup pins: for any value v,
// GroupValueText(ParseGroupValue(GroupValueText(v))) == GroupValueText(v). Round-tripping a
// group through its text lands in the same group, which is what lets a caller treat a label
// from an old server and a value from a new one as the same thing.
//
// A text that does not parse comes back as the string it is, not an error value. This is the
// fallback path, and text that reached here came out of some server's renderer; reporting the
// group as "error" would be inventing a value the group never had, while the text always at
// least names the group it came from.
func ParseGroupValue(text string) classad.Value {
	if v, ok := parseGroupValueFast(text); ok {
		return v
	}
	e, err := classad.ParseExpr(text)
	if err != nil {
		return classad.NewStringValue(text)
	}
	return GroupValue(e.Eval(classad.New()))
}

// parseGroupValueFast reads the group texts that need no parser: a plain integer and a string
// holding nothing the quoting had to escape. Between them they are very nearly every group
// anything groups by -- an owner, a status, a hold code, a bucket floor -- and this runs once
// per group cell of every row a server without FeatTypedGroups returns, which is the whole of
// the fallback path's cost. ParseExpr allocates a lexer, an AST and an evaluation to answer
// `42`, and said no to doing that per cell.
//
// It declines anything it is not certain of, including a string with a backslash in it, and
// that goes to the real parser. A fast path that is wrong is worth nothing.
func parseGroupValueFast(text string) (classad.Value, bool) {
	if n := len(text); n >= 2 && text[0] == '"' && text[n-1] == '"' {
		body := text[1 : n-1]
		if !strings.ContainsAny(body, "\\\"") {
			return classad.NewStringValue(body), true
		}
		return classad.Value{}, false
	}
	if n, err := strconv.ParseInt(text, 10, 64); err == nil {
		// ParseInt accepts a leading "+" and Go's underscores, neither of which this
		// renderer emits, so the text has to render back to itself to be sure the group
		// is the integer it reads as.
		if strconv.FormatInt(n, 10) == text {
			return classad.NewIntValue(n), true
		}
	}
	return classad.Value{}, false
}

// numberGroupText renders a real so that an integral one reads as the integer it equals, and
// nothing else changes.
//
// FormatInt and not 'g', because the integer it has to match is rendered by FormatInt: 'g'
// would give a large integral real an exponent (9.007199254740992e+15) where the integer of
// the same value spells itself out, and the two would miss each other though they are one
// number. Integers are never routed through a float at all -- 9007199254740993 and
// 9007199254740992 are different numbers and one float64, so rounding them together would
// merge two groups that are not the same value.
//
// The range test is strict at the top on purpose. math.MaxInt64 converted to a float64 is
// 9223372036854775808, one MORE than MaxInt64, so `f <= math.MaxInt64` admits a value that
// int64() cannot represent -- and in Go that conversion is implementation-defined, which is
// the same trap bucketFloorInt documents. The bound here is that float, excluded.
func numberGroupText(f float64) string {
	const twoPow63 = float64(1 << 63) // the first float64 above MaxInt64
	if f == math.Trunc(f) && f >= -twoPow63 && f < twoPow63 {
		return strconv.FormatInt(int64(f), 10)
	}
	return strconv.FormatFloat(f, 'g', -1, 64)
}

// ValueText renders a value as a plain display string, for an aggregate's RESULT. It is not a
// group rendering and must not be used as one: it drops the quoting and the decimal point that
// tell two groups apart. See GroupValueText.
func ValueText(v classad.Value) string {
	switch {
	case v.IsUndefined():
		return "undefined"
	case v.IsError():
		return "error"
	case v.IsBool():
		b, _ := v.BoolValue() //nolint:errcheck // the case above established the type
		return strconv.FormatBool(b)
	case v.IsString():
		s, _ := v.StringValue() //nolint:errcheck // the case above established the type
		return s
	case v.IsInteger():
		i, _ := v.IntValue() //nolint:errcheck // the case above established the type
		return strconv.FormatInt(i, 10)
	case v.IsReal():
		r, _ := v.RealValue() //nolint:errcheck // the case above established the type
		return trimFloat(r)
	default:
		return v.String()
	}
}

// isTrueValue reports whether v is boolean true, which is what a FILTER requires of a row.
func isTrueValue(v classad.Value) bool {
	b, err := v.BoolValue()
	return err == nil && b
}
