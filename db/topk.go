package db

import (
	"container/heap"
	"iter"
	"math"
	"strconv"
	"strings"

	"github.com/PelicanPlatform/classad/classad"
	"github.com/PelicanPlatform/classad/collections"
	"github.com/PelicanPlatform/classad/collections/vm"
	"github.com/PelicanPlatform/classad/parser"
)

// topKMaxColumnar caps k for the columnar cutoff pass: beyond this "top k" is close to a full sort
// and the extra columnar scan would not pay for itself, so the plain row path is used instead.
const topKMaxColumnar = 1 << 16

// TopK returns the k rows matching constraint ordered by orderAttr -- the largest k when desc,
// the smallest k otherwise -- each projected to attrs, in sorted order. It is the server-side
// form of ORDER BY <orderAttr> {DESC|ASC} LIMIT k: only k rows are ever held or returned, not
// the whole match set, so a "newest few of a million" query does not ship a million rows to be
// sorted client-side.
//
// orderAttr must resolve to a number (ClusterId, QDate, CompletionDate, ...); a row whose order
// value is not numeric has no place in the ordering and is skipped. If orderAttr is not among
// attrs it is fetched for the comparison and trimmed from the returned rows.
func (t *ArchiveTable) TopK(constraint string, attrs []string, orderAttr string, desc bool, k int) ([][]classad.Value, error) {
	rows, err := t.topKRun(constraint, attrs, orderAttr, desc, k, nil)
	return rows, err
}

// TopKStats is TopK that also returns the cutoff scan's ScanStats, for EXPLAIN ANALYZE.
func (t *ArchiveTable) TopKStats(constraint string, attrs []string, orderAttr string, desc bool, k int) ([][]classad.Value, collections.ScanStats, error) {
	var stats collections.ScanStats
	rows, err := t.topKRun(constraint, attrs, orderAttr, desc, k, &stats)
	return rows, stats, err
}

// TopKWithStats is TopKStats filling the caller's stats (may be nil) rather than returning a fresh
// one, so a caller can hand in a phase sink (stats.Phases). With one, each pass the top-K runs is
// recorded as a collections.Step -- the cutoff scan, the zone-ordered walk or the full projection
// -- with the phases inside it; the counts in stats are TopKStats'.
func (t *ArchiveTable) TopKWithStats(constraint string, attrs []string, orderAttr string, desc bool, k int, stats *collections.ScanStats) ([][]classad.Value, error) {
	return t.topKRunAs(constraint, attrs, orderAttr, desc, k, stats, false)
}

// TopKWithStatsRedacted is TopKWithStats with TopKRedacted's entitlement.
func (t *ArchiveTable) TopKWithStatsRedacted(constraint string, attrs []string, orderAttr string, desc bool, k int, stats *collections.ScanStats) ([][]classad.Value, error) {
	return t.topKRunAs(constraint, attrs, orderAttr, desc, k, stats, true)
}

// TopKRedacted is TopK for a caller NOT entitled to sealed values, as DB.TopKRedacted is for a mutable
// table: the constraint is matched, the rows ordered and the projection read with no key.
func (t *ArchiveTable) TopKRedacted(constraint string, attrs []string, orderAttr string, desc bool, k int) ([][]classad.Value, error) {
	return t.topKRunAs(constraint, attrs, orderAttr, desc, k, nil, true)
}

// TopKStatsRedacted is TopKStats with TopKRedacted's entitlement.
func (t *ArchiveTable) TopKStatsRedacted(constraint string, attrs []string, orderAttr string, desc bool, k int) ([][]classad.Value, collections.ScanStats, error) {
	var stats collections.ScanStats
	rows, err := t.topKRunAs(constraint, attrs, orderAttr, desc, k, &stats, true)
	return rows, stats, err
}

// topKRun is the shared two-pass body: a columnar cutoff scan finds the k-th order value (filling
// stats when non-nil), then the projection runs with `orderAttr {>=|<=} cutoff` appended -- which
// the columns and zone maps narrow to ~k rows -- instead of projecting every matching row and
// heaping the lot. Falls back to the plain path (unaugmented) when the columnar cutoff is unavailable.
func (t *ArchiveTable) topKRun(constraint string, attrs []string, orderAttr string, desc bool, k int, stats *collections.ScanStats) ([][]classad.Value, error) {
	return t.topKRunAs(constraint, attrs, orderAttr, desc, k, stats, false)
}

// topKRunAs is topKRun for either entitlement. A redacted caller's cutoff is the redacted one, which
// declines where the archive may hold the order attribute's sealed values in the clear (see
// collections.Archive.TopKOrderThresholdRedacted), and its projection pass is keyless.
//
// The cutoff walks the segments in zone order of orderAttr and stops once no remaining segment can
// beat the k-th value (collections.Archive.TopKOrderCutoff). Where it declines -- a constraint that
// is not a conjunction of numeric comparisons, which a history page's string filters never are --
// the projection itself walks in zone order and stops the same way (topKZoneOrdered), rather than
// projecting every matching record of the archive to keep k of them.
func (t *ArchiveTable) topKRunAs(constraint string, attrs []string, orderAttr string, desc bool, k int, stats *collections.ScanStats, redact bool) ([][]classad.Value, error) {
	proj, orderIdx, added := withOrderAttr(attrs, orderAttr)
	threshold := t.a.TopKOrderCutoff
	project := t.a.QueryProjectStats
	if redact {
		threshold = t.a.TopKOrderCutoffRedacted
		project = t.a.QueryProjectStatsRedacted
	}
	c2, served, err := topKAugment(constraint, orderAttr, desc, k, stats, timedCutoff(stats, k,
		func(q *vm.Query) (float64, int, bool) { return threshold(q, orderAttr, desc, k, stats) }))
	if err != nil {
		return nil, err
	}
	if !served && k > 0 && k <= topKMaxColumnar {
		// A cutoff that declined part way counted segments it then gave up on. The stats describe
		// the walk when it answers, and stay as they were when it cannot run.
		var declined collections.ScanStats
		if stats != nil {
			declined = *stats
			*stats = collections.ScanStats{Phases: stats.Phases}
		}
		walk := func(visit func(collections.ZoneBound) bool, emit func(collections.ScanPos, []classad.Value) bool) bool {
			return t.a.QueryProjectZoneOrdered(c2, proj, orderAttr, desc, redact, stats, visit, emit)
		}
		sm := beginStep(stats)
		rows, ok := topKZoneOrdered(walk, orderIdx, desc, k, added)
		endStep(stats, sm, collections.StepTopKZoneWalk, declinedUnless(ok), len(rows))
		if ok {
			return rows, nil
		}
		if stats != nil {
			*stats = declined
		}
	}
	return projectStep(stats, func(ps *collections.ScanStats) [][]classad.Value {
		return topKResult(project(c2, proj, ps), orderIdx, desc, k, added)
	}), nil
}

// TopK is ArchiveTable.TopK for a mutable table.
func (db *DB) TopK(constraint string, attrs []string, orderAttr string, desc bool, k int) ([][]classad.Value, error) {
	rows, err := db.topKRun(constraint, attrs, orderAttr, desc, k, nil, false)
	return rows, err
}

// TopKStats is DB.TopK that also returns the cutoff scan's ScanStats, for EXPLAIN ANALYZE.
func (db *DB) TopKStats(constraint string, attrs []string, orderAttr string, desc bool, k int) ([][]classad.Value, collections.ScanStats, error) {
	var stats collections.ScanStats
	rows, err := db.topKRun(constraint, attrs, orderAttr, desc, k, &stats, false)
	return rows, stats, err
}

// TopKWithStats is ArchiveTable.TopKWithStats for a mutable table.
func (db *DB) TopKWithStats(constraint string, attrs []string, orderAttr string, desc bool, k int, stats *collections.ScanStats) ([][]classad.Value, error) {
	return db.topKRun(constraint, attrs, orderAttr, desc, k, stats, false)
}

// TopKWithStatsRedacted is TopKWithStats with TopKRedacted's entitlement.
func (db *DB) TopKWithStatsRedacted(constraint string, attrs []string, orderAttr string, desc bool, k int, stats *collections.ScanStats) ([][]classad.Value, error) {
	return db.topKRun(constraint, attrs, orderAttr, desc, k, stats, true)
}

// TopKRedacted is TopK for a caller NOT entitled to sealed values: the constraint is matched, the rows
// ordered and the projection read with no key, so a sealed value is undefined throughout -- it neither
// comes back nor decides which rows do or in what order.
func (db *DB) TopKRedacted(constraint string, attrs []string, orderAttr string, desc bool, k int) ([][]classad.Value, error) {
	return db.topKRun(constraint, attrs, orderAttr, desc, k, nil, true)
}

// TopKStatsRedacted is TopKStats with TopKRedacted's entitlement.
func (db *DB) TopKStatsRedacted(constraint string, attrs []string, orderAttr string, desc bool, k int) ([][]classad.Value, collections.ScanStats, error) {
	var stats collections.ScanStats
	rows, err := db.topKRun(constraint, attrs, orderAttr, desc, k, &stats, true)
	return rows, stats, err
}

// topKRun serves both entitlements. The columnar cutoff takes no key either way: it reads only columns
// and declines on any record whose order or predicate value it cannot read as a literal, a sealed one
// included. A column can still hold an attribute's values from before the policy sealed it, so a
// redacted caller's cutoff is the redacted one, which declines an order attribute the policy seals and
// plans the constraint as that caller evaluates it (see collections.TopKOrderThresholdRedacted). The
// projection pass decides the rows, so it is keyless too.
func (db *DB) topKRun(constraint string, attrs []string, orderAttr string, desc bool, k int, stats *collections.ScanStats, redact bool) ([][]classad.Value, error) {
	proj, orderIdx, added := withOrderAttr(attrs, orderAttr)
	// A mutable table keeps the exact cutoff scan. Its zone maps can be too narrow on a store written
	// before delta records stopped zoning inherited attributes (they stay until the segment is
	// rewritten), and an ordered early stop would trust them; range pruning already does, but TopK
	// would then depend on them for every query.
	threshold := db.c.TopKOrderThreshold
	project := db.c.QueryProjectStats
	if redact {
		threshold = db.c.TopKOrderThresholdRedacted
		project = db.c.QueryProjectStatsRedacted
	}
	c2, _, err := topKAugment(constraint, orderAttr, desc, k, stats, timedCutoff(stats, k,
		func(q *vm.Query) (float64, int, bool) { return threshold(q, orderAttr, desc, k, stats) }))
	if err != nil {
		return nil, err
	}
	return projectStep(stats, func(ps *collections.ScanStats) [][]classad.Value {
		return topKResult(project(c2, proj, ps), orderIdx, desc, k, added)
	}), nil
}

// timedCutoff wraps a top-K's cutoff scan so it is recorded as collections.StepTopKCutoff when
// the caller asked for phases, and its time, net of any phase recorded inside it, as
// collections.PhaseColumnar: the scan reads only columns. Without a phase sink it is threshold
// itself.
func timedCutoff(stats *collections.ScanStats, k int, threshold func(*vm.Query) (float64, int, bool)) func(*vm.Query) (float64, int, bool) {
	ph := phasesOf(stats)
	if ph == nil {
		return threshold
	}
	return func(q *vm.Query) (float64, int, bool) {
		sm := beginStep(stats)
		m := ph.Mark()
		cut, seen, ok := threshold(q)
		ph.Record(collections.PhaseColumnar, m)
		outcome := collections.OutcomeNarrowed
		switch {
		case !ok:
			outcome = collections.OutcomeDeclined
		case seen <= k:
			outcome = collections.OutcomeFew
		}
		endStep(stats, sm, collections.StepTopKCutoff, outcome, seen)
		return cut, seen, ok
	}
}

// projectStep runs a top-K's full projection pass, recorded as collections.StepTopKProject when
// the caller asked for phases. The pass reports its phases and its own segment counts to the step
// only: stats' counts describe the cutoff scan (or the zone-ordered walk), as TopKStats documents.
// Without a phase sink the projection runs with no stats at all, as it always has.
func projectStep(stats *collections.ScanStats, run func(*collections.ScanStats) [][]classad.Value) [][]classad.Value {
	ph := phasesOf(stats)
	if ph == nil {
		return run(nil)
	}
	ps := &collections.ScanStats{Phases: ph}
	sm := beginStep(ps)
	rows := run(ps)
	endStep(ps, sm, collections.StepTopKProject, collections.OutcomeNone, len(rows))
	return rows
}

// declinedUnless is OutcomeDeclined for a pass that could not run, OutcomeNone for one that did.
func declinedUnless(ok bool) collections.StepOutcome {
	if ok {
		return collections.OutcomeNone
	}
	return collections.OutcomeDeclined
}

// topKAugment returns the query the projection pass should use: the original with
// `orderAttr {>=|<=} cutoff` appended when a columnar cutoff scan (threshold) yields a usable one
// (available, and more than k matching rows so the cutoff is the true k-th value). Otherwise it
// returns the original unchanged -- the plain full-scan path -- so behavior is never worse than
// before. A blank constraint is treated as `true`. served reports whether the cutoff scan ran at
// all (whatever it found); when it did not, the caller may serve the query another way.
//
// The cutoff is appended to the compiled query (vm.Query.And) rather than to the text, so a
// CurrentTime in the constraint means the same instant in both passes. Recompiling the text would
// pin a later time, and a record that left the window in between would leave fewer than k rows
// above a cutoff computed with it.
//
// The parse is timed into stats' phase sink, when it has one (stats may be nil).
func topKAugment(constraint, orderAttr string, desc bool, k int, stats *collections.ScanStats,
	threshold func(*vm.Query) (float64, int, bool)) (q *vm.Query, served bool, err error) {
	base := constraint
	if strings.TrimSpace(base) == "" {
		base = "true"
	}
	q, err = parseTimed(base, stats)
	if err != nil {
		return nil, false, err
	}
	if k <= 0 || k > topKMaxColumnar {
		return q, false, nil
	}
	// A constraint that filters nothing is asked as no constraint at all. The cutoff scan serves a
	// conjunction of numeric comparisons, and a bare `true` is not one -- it has no comparison to be
	// exact about -- so an unfiltered ORDER BY ... LIMIT k fell to projecting every record.
	tq := q
	if IsMatchAll(base) {
		tq = nil
	}
	cut, seen, ok := threshold(tq)
	if !ok || seen <= k {
		return q, ok, nil // columnar cutoff unavailable, or <=k rows: nothing to narrow
	}
	op := ">="
	if !desc {
		op = "<="
	}
	bound, err := parser.ParseExpr(orderAttr + " " + op + " " + fmtNum(cut))
	if err != nil {
		return nil, false, err
	}
	return q.And(bound), true, nil
}

func fmtNum(v float64) string {
	if v == math.Trunc(v) && v >= -9.007199254740992e15 && v <= 9.007199254740992e15 {
		return strconv.FormatInt(int64(v), 10)
	}
	return strconv.FormatFloat(v, 'g', -1, 64)
}

// withOrderAttr returns the projection to fetch (attrs, plus orderAttr if it was not already
// requested), the index of orderAttr within it, and whether it was appended (so the caller trims
// it from the results).
func withOrderAttr(attrs []string, orderAttr string) (proj []string, orderIdx int, added bool) {
	for i, a := range attrs {
		if strings.EqualFold(a, orderAttr) {
			return attrs, i, false
		}
	}
	return append(append([]string(nil), attrs...), orderAttr), len(attrs), true
}

// topKResult drains seq into a bounded top-K by column orderIdx and returns the rows in sorted
// order (best first: largest for desc, smallest for asc), trimming the appended order column when
// trimOrder is set.
//
// Rows with equal order values keep the order seq yields them in, and where they tie for the k-th
// place the first ones yielded are kept -- what a client that stable-sorts the match set and takes
// the first k returns. Ties are thereby decided by the scan order alone, never by the heap's shape:
// the columnar cutoff's projection (which never sees the rows below the cutoff), the full
// projection and the zone-ordered walk (topKZoneOrdered) all return the same rows in the same order.
func topKResult(seq iter.Seq[[]classad.Value], orderIdx int, desc bool, k int, trimOrder bool) [][]classad.Value {
	if k <= 0 {
		return nil
	}
	h := &valHeap{desc: desc}
	var n int64
	for row := range seq {
		// Each row comes after every row before it, which is the position the tie order is by.
		h.offer(row, orderIdx, collections.ScanPos{Rec: n}, k)
		n++
	}
	return h.drain(trimOrder)
}

// topKZoneOrdered is topKResult over a projection that visits the segments in zone order (walk, a
// collections QueryProjectZoneOrdered bound to its query): each row carries its position in a
// serial scan, so the rows kept, and their order, are topKResult's over that serial scan. Before a
// segment it asks whether the segment can hold a row that beats the worst of the k in hand -- a
// better value, or the same value at an earlier position -- and ends the walk at the first that
// cannot: the walk hands segments over best bound first, so no later one can either.
//
// ok=false when the walk cannot run (see QueryProjectZoneOrdered); the caller projects serially.
func topKZoneOrdered(walk func(visit func(collections.ZoneBound) bool, emit func(collections.ScanPos, []classad.Value) bool) bool,
	orderIdx int, desc bool, k int, trimOrder bool) ([][]classad.Value, bool) {
	if k <= 0 {
		return nil, false
	}
	h := &valHeap{desc: desc}
	visit := func(b collections.ZoneBound) bool {
		if h.Len() < k {
			return true
		}
		root := h.rows[0]
		return h.better(b.Bound, root.v) || (b.Bound == root.v && b.First.Before(root.pos))
	}
	emit := func(pos collections.ScanPos, row []classad.Value) bool {
		h.offer(row, orderIdx, pos, k)
		return true
	}
	if !walk(visit, emit) {
		return nil, false
	}
	return h.drain(trimOrder), true
}

type krow struct {
	v   float64
	pos collections.ScanPos
	row []classad.Value
}

// valHeap keeps the current best k rows with its ROOT being the worst of them, so a new row is
// compared against the root and, if better, replaces it. Rows are ordered by value -- larger is
// better for desc, smaller for asc -- and then by position, earlier being better.
type valHeap struct {
	rows []krow
	desc bool
}

// worse reports whether a ranks below b.
func (h *valHeap) worse(a, b krow) bool {
	if a.v != b.v {
		return h.better(b.v, a.v)
	}
	return b.pos.Before(a.pos)
}

// offer considers row (whose order value is row[orderIdx]) at position pos for the best k.
func (h *valHeap) offer(row []classad.Value, orderIdx int, pos collections.ScanPos, k int) {
	v, err := row[orderIdx].NumberValue()
	if err != nil || v != v {
		return // not a number, or NaN: nothing to order it by
	}
	if h.Len() >= k && !h.worse(h.rows[0], krow{v: v, pos: pos}) {
		return // cannot beat the worst of the kept best; skip before copying
	}
	// QueryProject reuses the yielded slice across iterations, so snapshot it before
	// retaining. classad.Value is self-contained (scalar/string payloads), so a shallow
	// copy of the slice is a full copy of the row.
	kept := krow{v, pos, append([]classad.Value(nil), row...)}
	if h.Len() < k {
		heap.Push(h, kept)
	} else {
		h.rows[0] = kept
		heap.Fix(h, 0)
	}
}

// drain empties the heap into the ORDER BY order, best first, trimming the appended order column
// when trimOrder is set. The root is the worst of the kept set, so Pop yields worst-first; the
// result is filled back-to-front.
func (h *valHeap) drain(trimOrder bool) [][]classad.Value {
	out := make([][]classad.Value, h.Len())
	for i := len(out) - 1; i >= 0; i-- {
		row := heap.Pop(h).(krow).row //nolint:errcheck // container/heap hands back what Push gave it
		if trimOrder {
			row = row[:len(row)-1]
		}
		out[i] = row
	}
	return out
}

func (h *valHeap) Len() int           { return len(h.rows) }
func (h *valHeap) Less(i, j int) bool { return h.worse(h.rows[i], h.rows[j]) } // worst at root
func (h *valHeap) Swap(i, j int)      { h.rows[i], h.rows[j] = h.rows[j], h.rows[i] }
func (h *valHeap) Push(x any)         { h.rows = append(h.rows, x.(krow)) } //nolint:errcheck // only this file pushes, and only krow
func (h *valHeap) Pop() any           { n := len(h.rows); x := h.rows[n-1]; h.rows = h.rows[:n-1]; return x }
func (h *valHeap) better(v, worst float64) bool {
	if h.desc {
		return v > worst
	}
	return v < worst
}
