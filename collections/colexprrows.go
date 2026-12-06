package collections

import (
	"math"
	"strings"
	"sync/atomic"

	"github.com/RoaringBitmap/roaring/v2"

	"github.com/PelicanPlatform/classad/classad"
	"github.com/PelicanPlatform/classad/collections/vm"
	"github.com/PelicanPlatform/classad/collections/wire"
)

// EXPRESSION ROWS: every matching record's values of a list of expressions, evaluated a column
// block at a time.
//
// The grouped columnar pass (colgroupcount.go) reads its group keys and aggregate arguments
// from stored columns by attribute, and lowers a per-aggregate FILTER only when it is a numeric
// comparison on a stored column. A GROUP BY whose key, argument or filter is an expression --
// `SUM(RemoteWallClockTime * cpus(RequestCpus, CpusProvisioned))`, `GROUP BY ProjectName ?:
// "UNKNOWN"`, `COUNT(*) FILTER (WHERE isShort(...))` -- declined it, and the WHOLE query went
// to the record scan, reassembling every matching record to evaluate the expressions per row.
//
// This pass evaluates them with the vectorized executor instead, over the same blocks the
// constraint is evaluated over: the constraint becomes a mask, each expression a vector, and a
// matching record's row is its element of each. The caller reduces the rows (db's reduce
// engine, the same accumulators the reference scan feeds), so the answer is the scan's by
// construction and only the evaluation moved.
//
// DECLINING IS PER (EXPRESSION, BLOCK), never per query. An expression the executor declines for
// a block -- a call whose argument or result is a list or an ad, a subscript -- is evaluated for
// that block's matching records one record at a time, from the record reassembled exactly as the
// reference scan projects it; every other expression of the block stays vectorized. A window
// with no columnar block (the active segment) is evaluated record by record throughout.
//
// INDEX PRUNING. The read is planned as the record scan's is (exprRowsReadPlan), and where that plan
// reads through the segment indexes and is selective (exprRowsMaxIndexFrac), so does this pass: a
// segment whose index proves it holds no candidate (categorical postings, a bloom or min/max miss)
// is skipped before its columns are opened, and in the rest only the candidates -- plus the delta
// records and the unindexed tail the index cannot speak for -- are visible to the constraint. The
// columnar count and grouped passes decline a constraint an index can prune (indexCanPrune), so a
// selective indexed predicate is exactly what reaches this pass, and without the index it would
// visit every record of every segment, which the record scan it displaced never touched.
//
// SPARSE ATTRIBUTES. An attribute outside the block's schema -- on fewer records than the schema's
// presence floor, or outside its hot set -- lives in each record's cold tail, and a vector load of
// one declined the block (blockVecSource.LoadColumn). Here such a load reads the tail record by
// record into the vector: absent is UNDEFINED, a scalar literal is its value, and a record whose
// value a vector cannot hold (a list, an ad, an expression) is an EXCEPTION, evaluated alone after
// the block's vector pass. Exceptions are budgeted as the computed-value path budgets its held
// cells (heldExceptionFloor records, or 1 in heldExceptionShare of the block): past that the load
// declines and the expression takes the per-record path for the block, which is then cheaper.
//
// PROVENANCE. A per-record fallback is correct, so a pass that has quietly stopped vectorizing
// returns the same numbers, only slower. ScanStats counts which way each (expression, block) went
// -- ExprBlocksVector against ExprBlocksRecord -- plus the exception records and the records of
// windows with no block, and tests assert on those counts rather than on answers alone.

// exprRowsMinMatchDen: below one matching record in this many, a block's expressions are evaluated
// record by record for the matching records only, rather than as vectors over the whole block.
const exprRowsMinMatchDen = 16

// exprCol is one expression of an EvalExprRows pass.
type exprCol struct {
	q    *vm.Query     // the vectorized form; nil when it does not compile to one
	expr *classad.Expr // the per-record form
	cols []int         // indices into exprRows.attrs of the attributes it reads
}

// exprRows is the state of one EvalExprRows pass.
type exprRows struct {
	c      *Collection
	exprs  []exprCol
	attrs  []string // the union of the attributes the expressions read, for per-record projection
	redact bool
	stats  *ScanStats
	// tailWant is the interned ids of attrs (see blockVecSource.tailWant).
	tailWant []uint32

	// Per-record evaluation scratch.
	rs    *wireScope
	pvals []classad.Value // projected values of attrs for one record
	scope *classad.ClassAd
}

// EvalExprRows calls yield once per visible record matching q, with the values of exprs for that
// record, in order. The slice is reused across calls; yield must copy what it keeps. yield returning
// false stops the pass.
//
// Each value is what the reference scan computes for the expression: the expression evaluated in a
// scope holding the values of the attributes it reads, projected from the record as
// QueryProjectStats projects them. Values arrive in no particular record order.
//
// ok=false, before any yield, when this pass cannot serve the request: the collection has no
// columnar state, q is not native, the collection is chained (a record's parent supplies
// attributes the columns do not hold), an expression does not parse, or -- for a reader not
// entitled to sealed values -- an expression or q reads a private attribute, or an expression reads
// an attribute whose column values that reader may not see (keylessHidesGroupAggs's terms). The
// caller then scans.
//
// stats (may be nil) receives the pass's provenance counts and the tier.
func (c *Collection) EvalExprRows(q *vm.Query, exprs []string, redact bool, stats *ScanStats,
	yield func([]classad.Value) bool) bool {
	st := c.schemaScan.Load()
	if st == nil || c.intern == nil || q == nil || c.parentKeyFor != nil {
		return false
	}
	// A constraint that is not native -- `EnteredHistoryTime >= time() - 86400` reads the clock
	// through a call the compiler delegates -- is decided record by record, in each block, by the
	// ordinary matcher; the expressions are still evaluated as vectors. A CurrentTime reference
	// is native, and its folded form serves every window proven free of CurrentTime (evalSides).
	if redact {
		if readsPrivate(RowReadAttrs(q)) {
			return false
		}
		// As the grouped columnar pass does (groupAccumQuery): the constraint is rewritten for
		// this reader rather than declined, and a constraint whose columns hold values not
		// trusted for it declines.
		q = c.keylessQuery(q)
		if c.keylessComputedHides(q) {
			return false
		}
	}
	er := &exprRows{c: c, redact: redact, stats: stats, scope: classad.New()}
	at := map[string]int{}
	for _, src := range exprs {
		vq, err := vm.Parse(src)
		if err != nil {
			return false
		}
		ex, err := classad.ParseExpr(src)
		if err != nil {
			return false
		}
		col := exprCol{q: vq, expr: ex}
		reads := RowReadAttrs(vq)
		if redact && readsPrivate(reads) {
			return false
		}
		for _, a := range reads {
			k := strings.ToLower(a)
			j, ok := at[k]
			if !ok {
				j = len(er.attrs)
				at[k] = j
				er.attrs = append(er.attrs, a)
			}
			col.cols = append(col.cols, j)
		}
		// MY.X loads the row's X as a vector, and the per-record path binds X (RowReadAttrs).
		// TARGET.X and PARENT.X are not the row's: the vector load declines them, and the
		// record's scope evaluates them as undefined, as the reference engine does.
		if !vq.Native() {
			col.q = nil
		}
		er.exprs = append(er.exprs, col)
	}
	// A store that may hold a sealed attribute's values in the clear holds them in its columns
	// too, so for a reader not entitled to them an expression may not read one from the columns;
	// the keyless scan reads them as undefined (see keylessHidesGroupAggs).
	if redact && c.hidesClearSealed() {
		for _, a := range er.attrs {
			if c.shouldEncrypt(a) || c.keylessHidesAny(a) {
				return false
			}
		}
		if c.keylessComputedHides(nil, er.attrs...) {
			return false
		}
	}
	er.rs = &wireScope{ctx: c.evalCtx(redact)}
	// Every attribute the expressions read, so the cold-tail loader builds the held bitmaps a
	// segment needs in one remnant pass rather than one per attribute.
	for _, a := range er.attrs {
		if id, ok := c.intern.LookupID(a); ok {
			er.tailWant = append(er.tailWant, id)
		}
	}
	er.pvals = make([]classad.Value, len(er.attrs))
	c.demand.recordReads(er.attrs)
	stats.SetTier(TierVector)
	er.run(q, st, yield)
	return true
}

// readsPrivate reports whether any of attrs is a private attribute.
func readsPrivate(attrs []string) bool {
	for _, a := range attrs {
		if classad.IsPrivateAttribute(a) {
			return true
		}
	}
	return false
}

func (er *exprRows) run(q *vm.Query, st *schemaScanState, yield func([]classad.Value) bool) {
	c := er.c
	sides := c.newEvalSides(q, er.redact)
	// Where the read goes through an index (exprRowsReadPlan), a window is walked only for the
	// records that index cannot rule out, and a window it rules out entirely is skipped before its
	// columns are touched.
	rp := c.exprRowsReadPlan(queryPlan{q: q, probes: q.Probes(), stats: er.stats})
	ct := q.ReadsCurrentTime()
	cs := &colScope{bc: st.cache, c: c}
	resolver := cs.resolve
	src := &blockVecSource{c: c, bc: st.cache, tailOK: true, tailWant: er.tailWant}
	scratch := vecScratchPool.Get().(*vm.VecScratch) //nolint:errcheck // the pool's New returns exactly this type
	defer func() {
		scratch.Release()
		vecScratchPool.Put(scratch)
	}()
	nExpr := len(er.exprs)
	row := make([]classad.Value, nExpr)
	// vals[j][k] is expression j's value for record k of the current block; need marks the
	// (record, expression) cells still to be evaluated record by record.
	vals := make([][]classad.Value, nExpr)
	var need [][]uint64
	var live, match []uint64
	stopped := false

	emit := func(r []classad.Value) bool {
		er.stats.matched()
		if !yield(r) {
			stopped = true
		}
		return !stopped
	}

	for _, sh := range c.shards {
		if stopped {
			return
		}
		s0, wins := sh.snapshot()
		walk := make([]segWindow, 0, len(wins))
		for _, w := range wins {
			if sides.excludes(c, w) {
				er.stats.segments(1, 1)
				continue
			}
			walk = append(walk, w)
		}
		cands, none := c.exprRowsCandidates(sh, s0, walk, rp, ct)
		if none {
			// The plan is impossible on its face (an unsatisfiable conjunction, or every disjunct
			// one): no window can hold a match.
			er.stats.segments(len(walk), len(walk))
			walk = walk[:0]
		}
		for _, w := range walk {
			if stopped {
				break
			}
			wc := er.windowCandidates(w, cands)
			if wc.none(w.used) {
				er.stats.segments(1, 1)
				continue
			}
			er.stats.segments(1, 0)
			sd := sides.at(w)
			qq, m, fallbackM := sd.q, sd.m, sd.rm
			seg := w.seg.colblk.Load()
			if seg == nil || seg.schema() == nil {
				er.rowWindow(w, s0, wc, fallbackM, row, emit)
				continue
			}
			src.setSegment(seg, c)
			pruneIdxs, prunePreds := sd.tests(c, seg.schema())
			strEq := sd.stringEq(c, seg.schema())
			base := 0
			for bi, blk := range seg.blocks {
				if stopped {
					break
				}
				n := blk.n
				if !wc.anyIn(seg, base, n) {
					base += n
					continue
				}
				if len(prunePreds) > 0 && !blockMayMatch(blk, pruneIdxs, prunePreds) {
					base += n
					continue
				}
				if len(strEq) > 0 && blk.dictPrunes(strEq, st.cache, &src.dictBuf) {
					base += n
					continue
				}
				words := vm.MaskWords(n)
				live = fitWords(live, words)
				match = fitWords(match, words)
				nLive := 0
				for k := 0; k < n; k++ {
					gk := base + k
					if gk >= seg.offsLen() {
						break
					}
					if off := seg.offAt(gk); w.visible(off, s0) && wc.has(off) {
						live[k/64] |= 1 << uint(k%64)
						nLive++
						er.stats.visit()
					}
				}
				if nLive == 0 {
					base += n
					continue
				}
				src.blk = blk
				src.setGroups(seg, bi)
				cs.setBlock(blk)
				cs.setGroups(seg, bi)
				// The constraint: a vector where the executor takes it and a quarter of the block
				// is visible, per record otherwise.
				nMatch := 0
				var cv *vm.Vec
				ok := false
				native := qq.Native()
				if native && nLive*minLiveDen >= n*minLiveNum {
					src.resetExc()
					cv, ok = qq.VecEval(src, n, scratch)
					// An exception in the CONSTRAINT's loads is not repaired here: the block's
					// constraint is decided per record instead.
					if ok && src.nExc > 0 {
						ok = false
					}
				}
				for k := 0; k < n; k++ {
					if live[k/64]&(1<<uint(k%64)) == 0 {
						continue
					}
					var hit bool
					switch {
					case ok:
						hit = cv.IsTrue(k)
					case !native:
						er.stats.reassembled()
						hit = c.evalOneRecord(w, seg.offAt(base+k), fallbackM)
					default:
						cs.k, cs.fellBack = k, false
						v := m.EvalResolved(resolver)
						if cs.fellBack {
							er.stats.reassembled()
							hit = c.evalOneRecord(w, seg.offAt(base+k), fallbackM)
						} else {
							hit = isTrueValue(v)
						}
					}
					if hit {
						match[k/64] |= 1 << uint(k%64)
						nMatch++
					}
				}
				if nMatch == 0 {
					base += n
					continue
				}
				need = fitNeed(need, nExpr, words)
				vector := nMatch*exprRowsMinMatchDen >= n
				for j := range er.exprs {
					if cap(vals[j]) < n {
						vals[j] = make([]classad.Value, n)
					}
					vals[j] = vals[j][:n]
					if vector && er.vecExpr(j, src, n, scratch, match, vals[j], need[j]) {
						er.stats.addExprBlock(true)
						continue
					}
					er.stats.addExprBlock(false)
					copy(need[j], match)
				}
				// Record by record, for the cells the vectors could not fill: each record is
				// reassembled once for all of its outstanding expressions.
				for k := 0; k < n; k++ {
					if match[k/64]&(1<<uint(k%64)) == 0 {
						continue
					}
					var projected bool
					for j := range er.exprs {
						if need[j][k/64]&(1<<uint(k%64)) == 0 {
							continue
						}
						if !projected {
							if !er.project(w, seg.offAt(base+k), fallbackM) {
								er.errorRow(vals, k)
								break
							}
							projected = true
						}
						vals[j][k] = er.evalOne(j)
					}
					for j := range er.exprs {
						row[j] = vals[j][k]
					}
					if !emit(row) {
						break
					}
				}
				base += n
			}
		}
		releaseWindows(wins)
	}
}

// exprRowsMaxIndexFrac is the estimated share of the store's records above which an EvalExprRows
// pass walks every record rather than an index's candidates. It is far below the record scan's gate
// (maxPushdownFrac) because this pass's full walk is not a record scan: it decides the constraint a
// column block at a time, and a candidate filter turns that into a per-record test of membership.
// Measured on 60,000 records in 1,920 segments, candidates spread evenly over every segment (so no
// segment skipped), COUNT(*) and an expression SUM: the candidate walk won at 1/40 and 1/10 of the
// records, lost at 1/5 (13.5 ms against 11.9) and lost by half at 1/3 and 2/3 (6.0 ms against 4.0).
// Where a value clusters in a few segments, as a user's jobs do in a history, the candidate walk
// skips whole segments and wins by far more.
const exprRowsMaxIndexFrac = 1.0 / 8

// exprRowsReadPlan plans an EvalExprRows pass's read as planReadQuery plans the record scan's --
// the same index probes, a disjunction read through the union of its groups' candidates, the
// indexes caught up over the unsealed tail before an indexed read -- but gated at
// exprRowsMaxIndexFrac rather than the scan's maxPushdownFrac. An unsatisfiable plan always reads
// through the index, which then reads nothing; a plan with no estimate (no index stats) is not
// gated, as the scan's is not. The estimate walks every segment's index stats, so it is made once
// per plan rather than once for the scan's gate and again for this one.
//
// The estimate is paid on a mutable table too, where the record scan's gate (overReadGate) skips
// it, because the ungated read costs more than the estimate. On a 60,000-record table in 1,952
// segments an unselective indexed COUNT(*) (`Owner != "own1"`, 2/3 of the records) took 4.9 ms
// as a full walk with no estimate, 5.5 ms with the estimate declining the index (about 0.3 µs a
// segment), and 7.9 ms read through the index ungated. In 16 segments the estimate is not
// measurable.
func (c *Collection) exprRowsReadPlan(qp queryPlan) readPlan {
	m := qp.phases().Mark()
	zs := c.readScope(qp)
	pays := func(groups [][]usableProbe) bool {
		frac, ok := c.planFracScoped(groups, zs)
		return !ok || frac <= exprRowsMaxIndexFrac
	}
	switch ExprRowsRead(exprRowsReadPolicy.Load()) {
	case ExprRowsReadFull:
		return readPlan{}
	case ExprRowsReadIndex:
		pays = func([][]usableProbe) bool { return true }
	}
	var rp readPlan
	if plan := qp.q.ProbePlan(); len(plan) > 1 {
		for _, g := range plan {
			c.demand.record(g.Probes)
		}
		if groups, prunable := c.planIndexGroups(plan); prunable {
			if live, none := liveGroups(groups); none || pays(live) {
				rp = readPlan{plan: plan, groups: groups}
			}
		}
	}
	if !rp.disjunctive() {
		c.demand.record(qp.probes)
		if usable := c.planIndex(qp.probes); len(usable) > 0 && (unsatisfiable(usable) || pays([][]usableProbe{usable})) {
			rp = readPlan{usable: usable}
		}
	}
	qp.phases().Record(PhasePlan, m)
	if rp.disjunctive() || (len(rp.usable) > 0 && !unsatisfiable(rp.usable)) {
		m = qp.phases().Mark()
		c.catchUpIndexes()
		qp.phases().Record(PhaseIndexCatchUp, m)
	}
	return rp
}

// ExprRowsRead is how an EvalExprRows pass chooses between reading through the segment indexes and
// walking every record (see SetExprRowsReadForTest).
type ExprRowsRead int32

const (
	// ExprRowsReadPlanned reads through the index when the planner estimates it pays: the default.
	ExprRowsReadPlanned ExprRowsRead = iota
	// ExprRowsReadIndex reads through the index whenever the plan has a usable probe.
	ExprRowsReadIndex
	// ExprRowsReadFull never reads through the index.
	ExprRowsReadFull
)

var exprRowsReadPolicy atomic.Int32

// SetExprRowsReadForTest sets, process-wide, how every EvalExprRows pass reads, and returns a
// function restoring the previous setting. It is for tests: every setting returns the same rows,
// and a differential test drives each to compare the paths. Not for concurrent use with other
// tests that set it.
func SetExprRowsReadForTest(r ExprRowsRead) (restore func()) {
	prev := exprRowsReadPolicy.Swap(int32(r))
	return func() { exprRowsReadPolicy.Store(prev) }
}

// exprRowsCandidates is the candidate source for the windows walk of sh, visible at s0, under the
// read plan rp, as the record scan builds it (scanShardIndexed, scanShardIndexedGroups); nil when
// rp reads through no index. none reports a plan no record can satisfy.
func (c *Collection) exprRowsCandidates(sh *shard, s0 uint64, walk []segWindow, rp readPlan, ct bool) (src candidateSource, none bool) {
	switch {
	case rp.disjunctive():
		groups, none := liveGroups(rp.groups)
		if none {
			return nil, true
		}
		return c.newGroupCandidates(sh, s0, walk, groups, ct), false
	case len(rp.usable) > 0:
		if unsatisfiable(rp.usable) {
			return nil, true
		}
		return conjCandidates{usable: rp.usable, ds: c.newDeltaScope(sh, s0, walk, rp.usable, ct), ct: ct}, false
	}
	return nil, false
}

// windowCands is one window's index verdict for an EvalExprRows pass: every record (all), or the
// candidates of the index's covered prefix (set; nil for none) plus every record at or past upto,
// which the index does not cover. A candidate is a superset of the matches: the constraint is still
// evaluated for each.
type windowCands struct {
	all  bool
	set  *roaring.Bitmap
	upto uint32
}

// windowCandidates asks src for w's candidates (forEachCandidateRef's per-window step), recording
// the segment's index verdict in the pass's stats.
func (er *exprRows) windowCandidates(w segWindow, src candidateSource) windowCands {
	if src == nil {
		return windowCands{all: true}
	}
	si := src.index(w)
	if si == nil {
		er.stats.indexSegment(0, false, true)
		return windowCands{all: true}
	}
	ph := er.stats.phases()
	m := ph.Mark()
	set := src.prefix(w, si, er.stats)
	ph.Record(PhaseIndexProbe, m)
	if set != nil && set.IsEmpty() {
		set = nil
	}
	return windowCands{set: set, upto: si.coveredUpto()}
}

// none reports that the window, of used bytes, holds no candidate.
func (wc windowCands) none(used int) bool {
	return !wc.all && wc.set == nil && int(wc.upto) >= used
}

// has reports whether the record at off is a candidate.
func (wc windowCands) has(off uint32) bool {
	return wc.all || off >= wc.upto || (wc.set != nil && wc.set.Contains(off))
}

// anyIn reports whether any of the n records of seg from index base is a candidate, so a block
// holding none is passed over before its columns are read.
func (wc windowCands) anyIn(seg *colSegment, base, n int) bool {
	if wc.all {
		return true
	}
	for k := base; k < base+n && k < seg.offsLen(); k++ {
		if wc.has(seg.offAt(k)) {
			return true
		}
	}
	return false
}

// vecExpr evaluates expression j over the block as a vector and boxes the matching records'
// elements into out. Records whose value a vector could not hold are marked in need, and come back
// to the per-record path. ok=false when the executor declined the expression for this block.
func (er *exprRows) vecExpr(j int, src *blockVecSource, n int, scratch *vm.VecScratch, match []uint64,
	out []classad.Value, need []uint64) bool {
	col := er.exprs[j]
	if col.q == nil {
		return false
	}
	src.resetExc()
	v, ok := col.q.VecEval(src, n, scratch)
	if !ok {
		return false
	}
	for w := range need {
		need[w] = 0
	}
	for k := 0; k < n; k++ {
		if match[k/64]&(1<<uint(k%64)) == 0 {
			continue
		}
		if src.nExc > 0 && src.exc[k/64]&(1<<uint(k%64)) != 0 {
			need[k/64] |= 1 << uint(k%64)
			er.stats.addExprException()
			continue
		}
		out[k] = cellValue(v, k)
	}
	return true
}

// cellValue boxes element k of v. A string is copied: a vector's string aliases the block's
// decompressed region, which a value kept past the block -- a group key, a MIN -- must not.
func cellValue(v *vm.Vec, k int) classad.Value {
	st, num, s := v.Cell(k)
	switch st {
	case vm.VsInt:
		return classad.NewIntValue(num)
	case vm.VsReal:
		return classad.NewRealValue(math.Float64frombits(uint64(num)))
	case vm.VsBool:
		return classad.NewBoolValue(num != 0)
	case vm.VsString:
		return classad.NewStringValue(strings.Clone(s))
	case vm.VsUndef:
		return classad.NewUndefinedValue()
	}
	return classad.NewErrorValue()
}

// rowWindow evaluates a window with no columnar block record by record: the constraint the
// ordinary way, then every expression over the record's projection.
func (er *exprRows) rowWindow(w segWindow, s0 uint64, wc windowCands, m *rowMatch, row []classad.Value,
	emit func([]classad.Value) bool) {
	for off := 0; off < w.used; {
		o := uint32(off)
		if end, ok := w.dmg.skip(o); ok {
			off = int(end)
			continue
		}
		total := recTotalLen(w.data, o)
		if total == 0 {
			break
		}
		if !recIsMarker(w.data, o) && w.visible(o, s0) && wc.has(o) {
			er.stats.visit()
			er.stats.reassembled()
			if ww, matched := m.match(w, o); matched {
				er.stats.addExprRowRecord()
				er.projectWire(w, ww)
				for j := range er.exprs {
					row[j] = er.evalOne(j)
				}
				if !emit(row) {
					return
				}
			}
		}
		off += int(total)
	}
}

// project reads the attributes the expressions read out of the record at off, reassembled under the
// pass's entitlement. ok=false when the record cannot be read.
func (er *exprRows) project(w segWindow, off uint32, m *rowMatch) bool {
	er.stats.reassembled()
	ww, ok := m.adAt(w, off)
	if !ok {
		return false
	}
	er.projectWire(w, ww)
	return true
}

// projectWire projects the record's wire form into pvals and binds them into the evaluation scope,
// exactly as the projected scan does (projectionScan), private attributes withheld from a redacted
// reader.
func (er *exprRows) projectWire(w segWindow, ww []byte) {
	er.rs.dict = w.dict()
	er.c.projectInto(er.rs, ww, er.attrs, er.pvals)
	for i, a := range er.attrs {
		v := er.pvals[i]
		if er.redact && classad.IsPrivateAttribute(a) {
			v = classad.NewUndefinedValue()
		}
		er.scope.InsertValue(a, v)
	}
}

// evalOne evaluates expression j in the scope projectWire bound.
func (er *exprRows) evalOne(j int) classad.Value {
	return er.exprs[j].expr.Eval(er.scope)
}

// errorRow marks record k's outstanding cells ERROR, for a record that cannot be read -- the value the
// projected scan reports for one (projectInto).
func (er *exprRows) errorRow(vals [][]classad.Value, k int) {
	for j := range vals {
		vals[j][k] = classad.NewErrorValue()
	}
}

func fitWords(b []uint64, words int) []uint64 {
	if cap(b) < words {
		b = make([]uint64, words)
	}
	b = b[:words]
	for i := range b {
		b[i] = 0
	}
	return b
}

func fitNeed(need [][]uint64, nExpr, words int) [][]uint64 {
	if len(need) < nExpr {
		need = append(need, make([][]uint64, nExpr-len(need))...)
	}
	for j := 0; j < nExpr; j++ {
		need[j] = fitWords(need[j], words)
	}
	return need
}

// --- the cold-tail loader ---------------------------------------------------------------------

// setSegment binds the per-segment facts the cold-tail loader needs, as colScope.setGroups does for
// the per-record path.
func (s *blockVecSource) setSegment(seg *colSegment, c *Collection) {
	s.schemaOnly = seg != nil && seg.schemaOnly
	s.remnants, s.namesInterned = nil, true
	if s.schemaOnly {
		s.remnants = seg.remnants
		s.namesInterned = seg.remnants != nil ||
			(seg.arena != nil && seg.arena.dict.Load() != nil && c.appendOnly())
	}
}

// resetExc clears the exception set before an evaluation.
func (s *blockVecSource) resetExc() {
	if s.nExc == 0 {
		return
	}
	for i := range s.exc {
		s.exc[i] = 0
	}
	s.nExc = 0
}

// markExc records record k as an exception of the current evaluation. ok=false past the budget.
func (s *blockVecSource) markExc(k, n int) bool {
	words := vm.MaskWords(n)
	if len(s.exc) < words {
		s.exc = append(s.exc, make([]uint64, words-len(s.exc))...)
	}
	if s.exc[k/64]&(1<<uint(k%64)) == 0 {
		s.exc[k/64] |= 1 << uint(k%64)
		s.nExc++
	}
	return s.nExc <= heldExceptionFloor || s.nExc*heldExceptionShare <= n
}

// loadUnknown fills dst for an attribute no record of the table has ever carried (its name is not
// interned): UNDEFINED throughout, where the segment's names are all known to be interned.
func (s *blockVecSource) loadUnknown(dst *vm.Vec) bool {
	if s.c.inline && !s.namesInterned {
		return false
	}
	dst.Mask = false
	for k := 0; k < s.blk.n; k++ {
		dst.St[k] = vm.VsUndef
	}
	return true
}

// loadTail loads a non-schema attribute from each record's cold tail (see SPARSE ATTRIBUTES above).
func (s *blockVecSource) loadTail(id uint32, dst *vm.Vec) bool {
	b := s.blk
	dst.Mask = false
	// Which records keep the attribute in their remnant, fetched once for the block. Only a
	// columnarized segment whose remnants may hold it needs asking.
	var held []uint64
	heldOK := true
	if s.schemaOnly && (s.remnants == nil || s.remnants.has(id)) {
		held, heldOK = b.native.heldAttrBits(id, s.tailWant)
	}
	for k := 0; k < b.n; k++ {
		node, found, err := b.escapedNode(k, id, s.bc)
		if err != nil {
			return false
		}
		if !found {
			dst.St[k] = vm.VsUndef
			// Absent from the block is not absent from a columnarized record, whose remnant keeps
			// what the columns could not take; the remnant-name list settles it where there is one.
			// The segment's held bitmap for the attribute says which records those are.
			if s.schemaOnly && (s.remnants == nil || s.remnants.has(id)) && (!heldOK || bitSet(held, b.segBase+k)) {
				if !s.markExc(k, b.n) {
					return false
				}
			}
			continue
		}
		lit, ok := scalarValue(node)
		if !ok {
			dst.St[k] = vm.VsUndef
			if !s.markExc(k, b.n) {
				return false
			}
			continue
		}
		setLit(dst, k, lit)
	}
	return true
}

// setLit writes a scalar literal into element k.
func setLit(dst *vm.Vec, k int, lit wire.Literal) {
	switch lit.Kind {
	case wire.LitInt:
		dst.SetInt(k, lit.Int)
	case wire.LitReal:
		dst.SetReal(k, lit.Real)
	case wire.LitBool:
		dst.SetBool(k, lit.Bool)
	case wire.LitString:
		dst.SetString(k, lit.Str)
	case wire.LitUndef:
		dst.St[k] = vm.VsUndef
	default:
		dst.St[k] = vm.VsError
	}
}

// EvalExprRows is Collection.EvalExprRows over the archive's records.
func (a *Archive) EvalExprRows(q *vm.Query, exprs []string, redact bool, stats *ScanStats,
	yield func([]classad.Value) bool) bool {
	return a.c.EvalExprRows(q, exprs, redact, stats, yield)
}

func bitSet(bits []uint64, i int) bool { return i/64 < len(bits) && bits[i/64]&(1<<uint(i%64)) != 0 }
