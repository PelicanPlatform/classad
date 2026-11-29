package collections

import (
	"github.com/PelicanPlatform/classad/ast"
	"github.com/PelicanPlatform/classad/classad"
	"github.com/PelicanPlatform/classad/collections/vm"
)

// scanEmit consumes each visible record's decompressed wire bytes w and its segment dict
// (nil for an inline/global segment; non-nil resolves segment-local interned ids). The
// consumer decodes/renders w -- via dict when set -- so one scan path serves Query, QueryRaw,
// projection, and aggregates over both inline and interned segments. w aliases a reused
// buffer; the consumer must not retain it.
type scanEmit = func(w []byte, dict *segDictHandle) bool

// queryPlan bundles a compiled query with everything a scan needs to evaluate it,
// including reusable per-scan state.
//
// A plan that carries a query is built by newQueryPlan and nothing else. The zero
// value is the unfiltered plan the Scan paths use: no query, no probes, no pruning.
type queryPlan struct {
	q        *vm.Query
	plan     vm.ReadPlan
	m        *vm.Matcher
	wireOK   bool // native + partial-safe: try wire-native evaluation
	ws       *wireScope
	resolver func(name string, scope ast.AttributeScope) classad.Value
	// proj, when non-nil, is the projection the consumer will keep, so the scan can build a narrower
	// ad directly from a columnarized segment's columns instead of reassembling a whole record.
	proj *projPlan
	// probes are the query's top-level AND conjuncts, extracted once per scan. They
	// drive BOTH index planning and sealed-segment zone pruning: zoneWalk reads them
	// and asks the collection whether it has zone maps, rather than each scan path
	// deciding to pass a separate set of zone probes -- which three paths in turn
	// forgot to do, each silently turning a prunable query into a full scan.
	probes []vm.Probe
	// stats, when non-nil, accumulates per-scan work counts for EXPLAIN ANALYZE. nil on the
	// normal path (no overhead beyond nil checks).
	stats *ScanStats
	// fold is this plan for the query's CurrentTime-folded form (vm.Query.Folded), evaluated in
	// windows proven free of CurrentTime (segWindow.ctFree); nil when the query has none. It shares
	// the plan's wireScope, projection and stats. See at.
	fold *queryPlan
	// sealed is what the scan's consumer does with sealed values, which decides how a delta chain
	// is completed for it (see sealedUse). Set from the same redact flag as ws's context, so the
	// bytes a scan hands over and the evaluation of them cannot disagree about the reader. A plan
	// with no query still needs it: an unfiltered redacted scan redacts in its emit callback, and
	// the records it is handed are completed before that.
	sealed sealedUse
	// noColDecide is set for a reader not entitled to sealed values whose query reads a field with
	// computed values that are not trusted (keylessComputedHides): such a value may be a function of
	// an attribute the policy has sealed since, computed from its plaintext, so the columns must not
	// decide the query for this reader -- neither accept a record nor reject one. Each record is
	// matched as it reads with no key instead.
	noColDecide bool
}

// newQueryPlan builds the scan plan for q: the reusable match state, the projection
// the consumer will keep (nil for none), the stats sink (nil for none), and the
// query's probes. redact is the reader's entitlement: a redacted plan evaluates
// with no key (see evalCtx), so a sealed value matches as undefined. It is a
// parameter rather than a default because every caller has to say which reader it
// serves -- a plan that quietly evaluated with the key would answer questions about
// values its reader is not allowed to see.
//
// It is the only constructor of a plan that carries a query. Every filtered scan
// path goes through it, so none can be written that evaluates q but skips index
// demand, zone pruning, read demand, or the wire-native fast path -- the prologue is
// not something a path assembles for itself.
//
// Recording the constraint's read demand here, rather than in planQuery, is
// deliberate: planQuery is skipped by the paths that do not plan an index (the
// chained scan, the disjunctive index path, the point-in-time scan), and those scans
// read the constraint's attributes out of every record just the same.
func (c *Collection) newQueryPlan(q *vm.Query, proj *projPlan, stats *ScanStats, redact bool) queryPlan {
	ph := stats.phases()
	m := ph.Mark()
	defer ph.Record(PhasePlan, m)
	if redact {
		q = c.keylessQuery(q) // before anything is planned from it: see vm.Query.Hiding
	}
	plan := q.ReadPlan()
	ws := &wireScope{ctx: c.evalCtx(redact)}
	// Read demand for the attributes the constraint evaluates -- once per scan, never
	// per record. Only the FILTER half: a path with a projection records that itself,
	// because not every path has one and "no projection" means the whole ad, which is
	// not evidence that any particular attribute is worth front-loading.
	c.demand.recordReads(q.ReadAttrs())
	qp := queryPlan{
		q:        q,
		plan:     plan,
		m:        q.Matcher(), // reused across ads; the iterator runs single-threaded
		wireOK:   q.Native() && plan.PartialSafe,
		ws:       ws,
		resolver: ws.resolve, // bound once to avoid a per-ad closure allocation
		proj:     proj,
		probes:   q.Probes(),
		stats:    stats,
		sealed:   sealedUseFor(redact),
	}
	qp.noColDecide = redact && c.keylessComputedHides(q)
	if qf := c.foldFor(q); qf != nil {
		f := qp
		fplan := qf.ReadPlan()
		f.q, f.plan, f.m, f.wireOK = qf, fplan, qf.Matcher(), qf.Native() && fplan.PartialSafe
		qp.fold = &f
	}
	return qp
}

// phases is the plan's phase sink: its stats block's (ScanStats.Phases), nil when the scan is not
// timed. Read through stats rather than held in a field of its own: the plan is captured by value
// in the parallel workers' closures, and a field more would push it over the size the compiler
// captures by value, moving it to the heap on every fan-out, timed or not. The phases belong to the
// query goroutine alone, and they follow from that too: a worker's plan carries the worker's own
// stats block (or none), which has no phases.
//
// A value receiver, though the plan is large: it inlines to a field load, and a pointer receiver
// would take the plan's address at every call, which is itself enough to move a plan the workers'
// closures capture to the heap.
func (qp queryPlan) phases() *QueryPhases { return qp.stats.phases() }

// prunesCT reports whether qp's probes were computed with CurrentTime folded to the pinned time
// (vm.Query.ReadsCurrentTime), so they may prune only a window proven free of CurrentTime.
func (qp *queryPlan) prunesCT() bool { return qp.q != nil && qp.q.ReadsCurrentTime() }

// constTrue reports whether qp's query reads no attribute and is TRUE, so no record can change its
// answer.
func constTrue(qp *queryPlan) bool {
	return qp.plan.PartialSafe && len(qp.plan.Seeds) == 0 && qp.q.Matches(classad.New())
}

// workerPlan clones qp with fresh per-goroutine execution state (a Matcher, a
// wireScope, a bound resolver and the projection plan's segment cache). The program,
// read plan and probes it references are immutable and shared.
//
// The stats sink is dropped: ScanStats is not safe for concurrent accumulation, and
// a worker that inherited one would corrupt an EXPLAIN ANALYZE rather than fail.
func (c *Collection) workerPlan(qp queryPlan) queryPlan {
	// The ZERO plan is legitimate here: it is "the unfiltered plan the Scan paths use" (see
	// queryPlan), and the ordered fan-out runs those scans too -- an unconstrained wire read over
	// a newest-first collection arrives with no query, and so with no matcher to clone and no
	// wireScope to take an entitlement from.
	var ctx wireCtx
	if qp.ws != nil {
		ctx = qp.ws.ctx
	}
	ws := &wireScope{ctx: ctx} // the plan's entitlement, not the collection's key
	if qp.q != nil {
		qp.m = qp.q.Matcher()
	}
	qp.ws = ws
	qp.resolver = ws.resolve
	qp.stats = nil
	// The projection plan caches one segment's resolved id space IN ITSELF (projPlan.localWanted),
	// so despite its name it is execution state and not program. Workers steal different segments,
	// so a shared one is both a data race on the cache fields and a chance to narrow a record with
	// the ids another segment's dictionary resolved -- which keeps the wrong attributes rather than
	// failing. Only the cache is reset; the resolved names and global ids are immutable and shared.
	if qp.proj != nil {
		p := *qp.proj
		p.localDict, p.local = nil, nil
		qp.proj = &p
	}
	if qp.fold != nil {
		f := *qp.fold
		f.m, f.ws, f.resolver, f.stats, f.proj = f.q.Matcher(), ws, ws.resolve, nil, qp.proj
		qp.fold = &f
	}
	return qp
}

// planQuery records the query's index demand and returns the probes an index can
// prune with (empty: no usable index, so the caller full-scans).
func (c *Collection) planQuery(qp queryPlan) []usableProbe {
	c.demand.record(qp.probes)
	return c.planRead(qp.probes, c.readScope(qp))
}

// readPlan is how a filtered read narrows its walk with the segment indexes: through the
// candidates of one conjunction of probes (usable), through the union of a disjunctive plan's
// groups (groups, planned from the query's DNF plan), or not at all (both empty: a full walk).
type readPlan struct {
	usable []usableProbe
	plan   []vm.ProbeGroup // the DNF groups was planned from; nil for a conjunctive read
	groups [][]usableProbe
}

// disjunctive reports a read through the union of a DNF plan's groups.
func (rp readPlan) disjunctive() bool { return rp.groups != nil }

// planReadQuery records the query's index demand and plans its read. A query whose top-level OR
// spine (after distributing nested ORs, vm.Query.ProbePlan) yields more than one group, every one
// of them index-usable, reads the union of the groups' candidates, unless the estimated union is
// nearly the whole collection (overSelectivityGate); anything else is planned as a conjunction
// (planQuery). Every filtered read plans here -- Query, the raw and projected reads, the paged
// read -- so they all take the same access path, and ExplainQuery reports it (dnfReadPlan).
//
// A read that will walk index candidates first brings the segment indexes up to date
// (catchUpIndexes), so it does not walk every record written since the last Reindex.
//
// Planning is PhasePlan and the catch-up PhaseIndexCatchUp, recorded as separate intervals so a
// trace can draw both: the catch-up builds index entries for records written since the last
// seal, which is work of a different kind and can dwarf the planning itself.
func (c *Collection) planReadQuery(qp queryPlan) readPlan {
	m := qp.phases().Mark()
	rp := c.planReadShape(qp)
	qp.phases().Record(PhasePlan, m)
	if rp.disjunctive() || (len(rp.usable) > 0 && !unsatisfiable(rp.usable)) {
		m = qp.phases().Mark()
		c.catchUpIndexes()
		qp.phases().Record(PhaseIndexCatchUp, m)
	}
	return rp
}

// planReadShape is planReadQuery's choice of access path.
func (c *Collection) planReadShape(qp queryPlan) readPlan {
	if qp.q != nil {
		if plan := qp.q.ProbePlan(); len(plan) > 1 {
			for _, g := range plan {
				c.demand.record(g.Probes)
			}
			if groups, ok := c.dnfReadPlan(plan, c.readScope(qp)); ok {
				return readPlan{plan: plan, groups: groups}
			}
		}
	}
	return readPlan{usable: c.planQuery(qp)}
}

// dnfReadPlan returns the index groups a read of the multi-group DNF plan uses, or false when
// some disjunct has no index-usable probe (the union covers everything) or the estimated union is
// nearly every record.
func (c *Collection) dnfReadPlan(plan []vm.ProbeGroup, zs *zoneScope) ([][]usableProbe, bool) {
	groups, prunable := c.planIndexGroups(plan)
	if !prunable || overSelectivityGate(c, groups, zs) {
		return nil, false
	}
	if live, none := liveGroups(groups); !none {
		groups = live // a disjunct proved impossible contributes nothing to the union
	}
	return groups, true
}

// runQuery drives the per-shard scan for a planned query: a shard whose index can
// narrow the candidates is visited through it, the rest are walked in full, and both
// re-verify the whole predicate before emit sees a record. It stops early when the
// consumer stops iterating, which is the consumer's own business: no caller here has
// anything to do with the difference.
func (c *Collection) runQuery(qp queryPlan, rp readPlan, emit scanEmit) {
	for _, sh := range c.shards {
		var cont bool
		switch {
		case rp.disjunctive():
			cont = c.scanShardIndexedGroups(sh, rp.groups, rp.plan, qp, emit)
		case len(rp.usable) > 0:
			cont = c.scanShardIndexed(sh, rp.usable, qp, emit)
		default:
			cont = c.scanShard(sh, qp, emit)
		}
		if !cont {
			return
		}
	}
}

// scanQuery is the whole filtered scan: plan the read, then run it. The scan paths
// that have no special case of their own -- the projected, raw-projected and
// wire-subset scans -- are this call plus their own emitter. It returns nothing: the
// only thing runQuery reports is whether the emitter asked to stop early, which is the
// emitter's own business and never the caller's here.
func (c *Collection) scanQuery(qp queryPlan, emit scanEmit) {
	c.runQuery(qp, c.planReadQuery(qp), emit)
}
