package collections

import (
	"slices"
	"strings"

	"github.com/PelicanPlatform/classad/classad"
	"github.com/PelicanPlatform/classad/collections/vm"
)

// ZONE-ORDERED TOP-K.
//
// ORDER BY <attr> DESC LIMIT k over a history archive asks for the newest k records, and the newest
// records sit in a few segments the zone maps can name: a segment whose max of the order attribute is
// below the k-th value found so far holds nothing that could be in the answer. A serial scan visits
// every segment anyway. These walks visit the segments best bound first -- largest zone max for a
// descending order, smallest zone min for an ascending one -- keep the running k-th value, and stop at
// the first segment whose bound cannot beat it. Every later segment's bound is no better, so none can.
//
// A segment with no bound for the attribute -- the active segment, a segment without a zone map, one
// whose map leaves the attribute out because some record holds an expression for it -- may hold any
// value, so the walks visit those first and never skip them.
//
// The bound is sound for every value the scans read: a zone holds every number its segment stores
// for the attribute, and leaves the attribute out where it cannot (zonemap.go). A value a scan does
// not treat as a number (absent, a string, NaN) has no place in the ordering, so the zone leaving it
// out costs nothing.

// zoneWin is one window of a zone-ordered walk: the window, the snapshot sequence of its shard, the
// shard's index, the window's rank in the order a serial scan visits the collection, and its bound on
// the order attribute (bounded=false: none).
type zoneWin struct {
	w       segWindow
	s0      uint64
	shard   int
	rank    int64
	bounded bool
	bound   float64
}

// zoneBound is w's bound on the attribute id for an ordered walk: the zone max when desc, the zone
// min otherwise. ok=false when w has no zone for it.
func zoneBound(w segWindow, id uint32, desc bool) (float64, bool) {
	if w.zones == nil {
		return 0, false
	}
	z, ok := w.zones[id]
	if !ok {
		return 0, false
	}
	if desc {
		return z.Max, true
	}
	return z.Min, true
}

// zoneMayBeat reports whether a segment whose bound is b can hold a value strictly better than th:
// larger for desc, smaller otherwise.
func zoneMayBeat(b, th float64, desc bool) bool {
	if desc {
		return b > th
	}
	return b < th
}

// scanRank is a window's rank in a serial scan's order: shards in order, and within a shard its
// windows first to last, or last to first for a newest-first collection.
func (c *Collection) scanRank(shard, i, n int) int64 {
	if c.reverseScan {
		i = n - 1 - i
	}
	return int64(shard)<<32 | int64(i)
}

// sortZoneWins orders ws for a walk: the unbounded windows first, then the bounded ones best bound
// first, each group in scan order among equals.
func sortZoneWins(ws []zoneWin, desc bool) {
	slices.SortStableFunc(ws, func(a, b zoneWin) int {
		switch {
		case a.bounded != b.bounded:
			if !a.bounded {
				return -1
			}
			return 1
		case a.bounded && a.bound != b.bound:
			if zoneMayBeat(a.bound, b.bound, desc) {
				return -1
			}
			return 1
		case a.rank < b.rank:
			return -1
		case a.rank > b.rank:
			return 1
		}
		return 0
	})
}

// zoneAttrID returns the interned id of orderAttr when the collection keeps zone maps on it.
func (c *Collection) zoneAttrID(orderAttr string) (uint32, bool) {
	if !c.hasZones.Load() || c.intern == nil {
		return 0, false
	}
	id, ok := c.intern.LookupID(orderAttr)
	if !ok {
		return 0, false
	}
	for _, a := range c.ZoneAttrs() {
		if strings.EqualFold(a, orderAttr) {
			return id, true
		}
	}
	return 0, false
}

// Test hooks, false in production and never changed while a walk runs: each makes its walk stop one
// segment before its stop rule says to, so a test can show that the differential tests notice a stop
// condition that is one segment too eager.
var topKCutoffStopEarly, zoneOrderedStopEarly bool

// ScanPos is where a serial scan of the collection meets a record: Seg ranks the record's segment in
// that scan's order and Rec the record within its segment, so of two records the one Before the other
// is the one a serial projection (QueryProject) yields first.
type ScanPos struct {
	Seg, Rec int64
}

// Before reports whether p comes before o in a serial scan.
func (p ScanPos) Before(o ScanPos) bool {
	return p.Seg < o.Seg || (p.Seg == o.Seg && p.Rec < o.Rec)
}

// ZoneBound is what a zone-ordered walk knows of a segment before reading it: Bound, the best order
// value any of its records can hold (the zone max for a descending walk, the min for an ascending
// one), and First, a scan position no record of the segment comes before.
type ZoneBound struct {
	Bound float64
	First ScanPos
}

// QueryProjectZoneOrdered is QueryProjectStats with the segments visited in zone order of orderAttr:
// the segments with no zone bound for it first, then the rest best bound first -- the largest zone max
// when desc, the smallest zone min otherwise -- with equal bounds in scan order. Within a segment the
// records come in the order a serial scan yields them, each with its ScanPos, and each is projected,
// matched and counted in stats exactly as QueryProjectStats would.
//
// Before each bounded segment the walk asks visit; false ends the walk, leaving that segment and every
// one after it unread and counted in stats.SegmentsOrderSkipped. Since every later segment's bound is
// no better, a visit that answers from the bound alone ends the walk exactly when no remaining segment
// can matter to it. emit returning false also ends the walk. The yielded row is reused for the next
// record.
//
// ok=false, with nothing visited, when the walk cannot run: the collection keeps no zone map on
// orderAttr (every segment would be unbounded, which is the serial scan), or it is chained (its
// projection merges parent attributes, which the serial path reads through Query). The caller then
// uses QueryProjectStats.
func (c *Collection) QueryProjectZoneOrdered(q *vm.Query, attrs []string, orderAttr string, desc, redact bool, stats *ScanStats,
	visit func(ZoneBound) bool, emit func(ScanPos, []classad.Value) bool) bool {
	if q == nil || c.parentKeyFor != nil {
		return false
	}
	oid, ok := c.zoneAttrID(orderAttr)
	if !ok {
		return false
	}
	c.demand.recordReads(attrs)
	var pos ScanPos
	cont := true
	qp, onRec := c.projectionScan(q, attrs, stats, redact, func(row []classad.Value) bool {
		p := pos
		pos.Rec++
		if !emit(p, row) {
			cont = false
		}
		return cont
	})
	rp := c.planReadQuery(qp)
	if rp.disjunctive() {
		if _, none := liveGroups(rp.groups); none {
			return true // every disjunct is impossible: the union is empty
		}
	} else if len(rp.usable) > 0 && unsatisfiable(rp.usable) {
		return true // impossible on its face, as scanShardIndexed decides
	}
	ph := qp.phases()
	zs := c.readScope(qp)

	// One snapshot per shard, the windows its zone maps rule out dropped (as zoneWalk drops them), and
	// per shard the visitor and candidate source the serial read would use.
	type shardRead struct {
		visit func(recRef) bool
		src   candidateSource // nil: walk each window in full
	}
	reads := make([]shardRead, len(c.shards))
	var ws []zoneWin
	var pins [][]segWindow
	defer func() {
		for _, p := range pins {
			releaseWindowsFor(p, ph)
		}
	}()
	total, pruned := 0, 0
	ct := qp.prunesCT()
	for si, sh := range c.shards {
		s0, wins, skipped := sh.snapshotZonedFor(ph, c, zs)
		pins = append(pins, wins)
		total += skipped + len(wins)
		pruned += skipped
		walk := make([]segWindow, 0, len(wins))
		for i, w := range wins {
			if c.zoneScopeExcludes(w, zs) {
				pruned++
				continue
			}
			walk = append(walk, w)
			b, bounded := zoneBound(w, oid, desc)
			ws = append(ws, zoneWin{w: w, s0: s0, shard: si, rank: c.scanRank(si, i, len(wins)), bounded: bounded, bound: b})
		}
		v, _ := c.refVisitor(s0, qp, onRec)
		r := shardRead{visit: v}
		switch {
		case rp.disjunctive():
			groups, _ := liveGroups(rp.groups)
			r.src = c.newGroupCandidates(sh, s0, walk, groups, ct)
		case len(rp.usable) > 0:
			r.src = conjCandidates{usable: rp.usable, ds: c.newDeltaScope(sh, s0, walk, rp.usable, ct), ct: ct}
		}
		reads[si] = r
	}
	sortZoneWins(ws, desc)

	m := ph.Mark()
	skipped := 0
	for i := range ws {
		zw := &ws[i]
		if zw.bounded {
			stop := !visit(ZoneBound{Bound: zw.bound, First: ScanPos{Seg: zw.rank}})
			if !stop && zoneOrderedStopEarly && i+1 < len(ws) && ws[i+1].bounded {
				stop = !visit(ZoneBound{Bound: ws[i+1].bound, First: ScanPos{Seg: ws[i+1].rank}})
			}
			if stop {
				skipped = len(ws) - i
				break
			}
		}
		pos = ScanPos{Seg: zw.rank}
		r := reads[zw.shard]
		one := []segWindow{zw.w}
		switch {
		case r.src != nil:
			c.forEachCandidateRef(zw.s0, one, r.src, c.reverseScan, qp.stats, r.visit)
		case c.reverseScan:
			forEachVisibleRefReverse(zw.s0, one, r.visit)
		default:
			forEachVisibleRef(zw.s0, one, r.visit)
		}
		if !cont {
			break
		}
	}
	ph.Record(PhaseRecords, m)
	qp.stats.segments(total-skipped, pruned)
	qp.stats.orderSkipped(skipped)
	return true
}
