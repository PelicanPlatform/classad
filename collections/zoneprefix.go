package collections

import (
	"math"
	"sort"

	"github.com/PelicanPlatform/classad/collections/vm"
)

// ZONE PREFIXES: RULING OUT AN ARCHIVE'S OLDEST SEGMENTS WITHOUT VISITING THEM.
//
// Zone pruning tests one segment's [min,max] at a time, so a query that reads the last hour of a
// 1000-segment archive still visits all 1000 to rule out 990 -- and before it prunes, the planner
// pins and prices every one of them for its pushdown estimate. Both scale with the archive rather
// than with what the query reads.
//
// A zone prefix keeps, per shard and per zone attribute, the running max and min of the zone
// ranges of every slot BELOW each slot. If the max over slots [0,k) is below a query's lower bound
// (or the min above its upper bound), every one of those slots fails the per-segment test, so a walk
// can start at slot k without looking at them. The cut is found by binary search, because the
// running max only grows and the running min only shrinks with k.
//
// It is a prefix EXTREME, not an ordering assumption: a segment holding out-of-order values widens
// the prefix for every slot above it and so stops the cut at it, but never makes the cut skip a slot
// the per-segment test would keep. The cut is a lower bound on the per-segment answer, and every
// slot at or above it is still tested one at a time, so the set of segments a scan reads is exactly
// what it was.
//
// A slot whose zone map cannot answer for an attribute -- the active segment, a segment with no zone
// map, one whose map lacks the attribute, or an empty slot that may yet take records -- "poisons" the
// attribute from that slot on: no cut on that attribute reaches past it. Only a nil slot is neutral.
//
// Validity. A cached prefix records the slot pointers it was built from and is rebuilt from the first
// slot that differs: rotation and merges nil out or replace slots, compaction, columnarization and
// seal migration replace them, and a seal appends one. A sealed segment's zone map is otherwise only
// ever installed where there was none (seal, sidecar adoption) or recomputed over the same immutable
// records to add a newly zoned attribute (rezoneSealed) -- neither narrows a range the prefix holds,
// so a stale prefix is at worst more conservative than the segments. To stop that lasting, the slots
// that poisoned an attribute are rechecked on each use, and the prefix is rebuilt from the first one
// that has gained a zone map or an attribute.
//
// Only an append-only shard is cut (snapshotZoned, estWindows). A mutable table's sealed segments carry
// zone maps too, and are pruned one at a time as before, but its slots hold superseded versions a
// snapshot does not window, which the prefix's counts do not track.

// zoneScope is a read's zone pruning: the query's required conjuncts, its disjunctive plan when it
// has more than one group (vm.Query.ProbePlan; nil otherwise), and whether the probes were computed
// with CurrentTime folded (queryPlan.prunesCT). A window is ruled out when its zone map rules out a
// required conjunct or every disjunct (zoneScopeExcludes) -- by every walk of the query, whichever
// access path it takes, and by the planner's estimate of that walk.
type zoneScope struct {
	probes []vm.Probe
	plan   []vm.ProbeGroup
	ct     bool
}

// readScope is the zone scope of a read of qp. nil when the collection keeps no zone maps or the read
// has no query, which leaves every estimate and walk unscoped.
func (c *Collection) readScope(qp queryPlan) *zoneScope {
	if qp.q == nil {
		return nil
	}
	return c.queryScope(qp.q, qp.probes, qp.prunesCT())
}

// queryScope is readScope from a query and its probes, for the paths (EXPLAIN) that hold no plan.
func (c *Collection) queryScope(q *vm.Query, probes []vm.Probe, ct bool) *zoneScope {
	if !c.hasZones.Load() {
		return nil
	}
	var plan []vm.ProbeGroup
	if p := q.ProbePlan(); len(p) > 1 {
		plan = p
	}
	if len(probes) == 0 && plan == nil {
		return nil
	}
	return &zoneScope{probes: probes, plan: plan, ct: ct}
}

// zoneScopeExcludes reports whether zs rules w out: zoneWalk's test, or zoneWalkGroups' when zs
// carries a disjunctive plan.
func (c *Collection) zoneScopeExcludes(w segWindow, zs *zoneScope) bool {
	if zs == nil {
		return false
	}
	return c.zoneExcludes(w, zs.probes, zs.ct) || (zs.plan != nil && c.zoneExcludesGroups(w, zs.plan, zs.ct))
}

// zonePrefix is one shard's prefix extremes, as of the slot list segs.
type zonePrefix struct {
	segs   []*segment // the slot pointers this was built from (nil slots included)
	nattrs int        // len(sh.zoneAttrs) when built
	// count[k] and bytes[k] are the number and the live bytes of the windowable slots (non-nil,
	// holding records) in [0,k): what a walk starting at k leaves out.
	count []int
	bytes []int64
	attrs map[uint32]*zonePrefixAttr
	// poisoned are the non-nil slots that poisoned some attribute, ascending, with the size of
	// their zone map then (-1 for none), so a later zone map is noticed (validFrom).
	poisoned []zonePoison
}

// zonePrefixAttr is one attribute's extremes: max[k] and min[k] over the zone ranges of slots
// [0,k) (max[0] = -Inf, min[0] = +Inf), and poison, the first slot whose zone map cannot answer
// for the attribute (len(segs) for none).
type zonePrefixAttr struct {
	max, min []float64
	poison   int
}

type zonePoison struct {
	slot  int
	nzone int
}

// zonePrefixLocked returns sh's prefix for the current slot list, building or extending it as
// needed. Caller holds the shard lock (read or write); the result is immutable.
func (sh *shard) zonePrefixLocked() *zonePrefix {
	p := sh.zpre.Load()
	from := p.validFrom(sh)
	if p != nil && from == len(sh.segs) && from == len(p.segs) {
		return p
	}
	np := buildZonePrefix(sh, p, from)
	sh.zpre.Store(np)
	return np
}

// validFrom is the number of leading slots p still describes exactly (0 for nil p): slots whose
// pointer is unchanged, below the first poisoned slot that has since gained a zone map or an
// attribute, and below the last slot p saw -- the write target when p was built, whose zone map a
// seal installs in place.
func (p *zonePrefix) validFrom(sh *shard) int {
	if p == nil || p.nattrs != len(sh.zoneAttrs) {
		return 0
	}
	n := min(len(p.segs), len(sh.segs))
	for i := 0; i < n; i++ {
		if p.segs[i] != sh.segs[i] {
			n = i
			break
		}
	}
	for _, ps := range p.poisoned {
		if ps.slot >= n {
			break
		}
		if z := sh.segs[ps.slot].zones; (z == nil && ps.nzone != -1) || (z != nil && len(z) != ps.nzone) {
			n = ps.slot
			break
		}
	}
	if n == len(p.segs) && n == len(sh.segs) {
		return n
	}
	// The last slot p saw may have been the write target, and a seal installs its zone map in
	// place; rebuild it along with whatever follows.
	return max(0, min(n, len(p.segs)-1))
}

// buildZonePrefix builds sh's prefix, reusing old's first `from` slots. Caller holds the shard lock.
func buildZonePrefix(sh *shard, old *zonePrefix, from int) *zonePrefix {
	n := len(sh.segs)
	p := &zonePrefix{
		segs:   append([]*segment(nil), sh.segs...),
		nattrs: len(sh.zoneAttrs),
		count:  make([]int, n+1),
		bytes:  make([]int64, n+1),
		attrs:  make(map[uint32]*zonePrefixAttr, len(sh.zoneAttrs)),
	}
	if old == nil {
		from = 0
	}
	from = min(from, n)
	if from > 0 {
		copy(p.count, old.count[:from+1])
		copy(p.bytes, old.bytes[:from+1])
		for _, ps := range old.poisoned {
			if ps.slot < from {
				p.poisoned = append(p.poisoned, ps)
			}
		}
	}
	for _, za := range sh.zoneAttrs {
		pa := &zonePrefixAttr{max: make([]float64, n+1), min: make([]float64, n+1), poison: n}
		start := 0
		if oa := old.attr(za.id); from > 0 && oa != nil {
			copy(pa.max, oa.max[:from+1])
			copy(pa.min, oa.min[:from+1])
			if oa.poison < from {
				pa.poison = oa.poison
			}
			start = from
		} else {
			pa.max[0], pa.min[0] = math.Inf(-1), math.Inf(1)
		}
		for i := start; i < n; i++ {
			pa.max[i+1], pa.min[i+1] = pa.max[i], pa.min[i]
			seg := sh.segs[i]
			if seg == nil {
				continue // never windowed
			}
			z, ok := seg.zones[za.id]
			if !ok || seg.used == 0 {
				// An empty slot is the write target or about to be: it may take records, with
				// no zone map, before the slot list changes.
				pa.poison = min(pa.poison, i)
				continue
			}
			pa.max[i+1] = math.Max(pa.max[i], z.Max)
			pa.min[i+1] = math.Min(pa.min[i], z.Min)
		}
		p.attrs[za.id] = pa
	}
	for i := from; i < n; i++ {
		p.count[i+1], p.bytes[i+1] = p.count[i], p.bytes[i]
		seg := sh.segs[i]
		if seg == nil {
			continue
		}
		if seg.used > 0 {
			p.count[i+1]++
			p.bytes[i+1] += segLiveBytes(seg)
		}
		poisoned := seg.zones == nil || seg.used == 0
		for _, za := range sh.zoneAttrs {
			if _, ok := seg.zones[za.id]; !ok {
				poisoned = true
			}
		}
		if poisoned && len(sh.zoneAttrs) > 0 {
			nz := -1
			if seg.zones != nil {
				nz = len(seg.zones)
			}
			p.poisoned = append(p.poisoned, zonePoison{slot: i, nzone: nz})
		}
	}
	return p
}

// attr is p's extremes for an attribute id, nil for none (or a nil p).
func (p *zonePrefix) attr(id uint32) *zonePrefixAttr {
	if p == nil {
		return nil
	}
	return p.attrs[id]
}

// segLiveBytes is the share of seg's bytes no later write superseded, the quantity liveFractions
// weights by. Caller holds the shard lock.
func segLiveBytes(seg *segment) int64 {
	if l := int64(seg.used) - seg.dead; l > 0 {
		return l
	}
	return 0
}

// cut returns the number of leading slots zs rules out whole: every windowable slot below the
// result fails zoneScopeExcludes. 0 when zs is nil, prunes on CurrentTime (a window is ruled out
// on folded probes only when proven free of it, which a prefix does not track), or has nothing a
// prefix can answer.
func (p *zonePrefix) cut(c *Collection, zs *zoneScope) int {
	if p == nil || zs == nil || zs.ct {
		return 0
	}
	k := p.conjCut(c, zs.probes)
	if len(zs.plan) > 0 {
		// A slot fails zoneExcludesGroups only when every disjunct rules it out.
		g := len(p.segs)
		for _, grp := range zs.plan {
			g = min(g, p.conjCut(c, grp.Probes))
		}
		k = max(k, g)
	}
	return k
}

// conjCut is the cut a conjunction's probes make: a slot fails zonePrune when any probe rules it
// out, so the conjunction rules out the longest prefix any one probe does.
func (p *zonePrefix) conjCut(c *Collection, probes []vm.Probe) int {
	k := 0
	for _, pr := range probes {
		k = max(k, p.probeCut(c, pr))
	}
	return k
}

// probeCut is the longest prefix [0,k) whose every slot has a zone range ruling pr out
// (zoneMayMatch false), found by binary search over the prefix extremes and capped at the
// attribute's first poisoned slot.
func (p *zonePrefix) probeCut(c *Collection, pr vm.Probe) int {
	id, op, vals, ok := zoneProbe(pr, c.intern)
	if !ok {
		return 0
	}
	pa := p.attrs[id]
	if pa == nil {
		return 0
	}
	for _, v := range vals {
		if math.IsNaN(v) {
			return 0 // no ordering against a NaN is a statement about a range
		}
	}
	// excluded(k) reports whether the union of the ranges in [0,k) rules pr out, which rules it
	// out for each of them. It is true at k=0 and, once false, stays false as k grows.
	var excluded func(k int) bool
	switch op {
	case ">":
		excluded = func(k int) bool { return pa.max[k] <= vals[0] }
	case ">=":
		excluded = func(k int) bool { return pa.max[k] < vals[0] }
	case "<":
		excluded = func(k int) bool { return pa.min[k] >= vals[0] }
	case "<=":
		excluded = func(k int) bool { return pa.min[k] > vals[0] }
	case "==", "in":
		excluded = func(k int) bool {
			for _, v := range vals {
				if v >= pa.min[k] && v <= pa.max[k] {
					return false
				}
			}
			return true
		}
	default:
		return 0 // negated orderings need a Full range per segment; != never prunes
	}
	k := sort.Search(pa.poison+1, func(k int) bool { return !excluded(k) }) - 1
	return max(k, 0)
}

// snapshotZoned is snapshot narrowed by zs's zone prefix: the windows of the slots from the cut on,
// and how many windowable slots the cut left out, which the caller counts as zone-pruned. The cut
// is computed under the same read lock as the windows, so both describe one slot list. With a nil
// zs it is exactly snapshot.
func (sh *shard) snapshotZoned(c *Collection, zs *zoneScope) (s0 uint64, wins []segWindow, skipped int) {
	sh.mu.RLock()
	defer sh.mu.RUnlock()
	s0 = sh.commitSeq
	from := 0
	if zs != nil && sh.appendOnly {
		p := sh.zonePrefixLocked()
		from = p.cut(c, zs)
		skipped = p.count[from]
	}
	return s0, sh.buildWindowsFromLocked(s0, from), skipped
}

// snapshotZonedFor is snapshotZoned timed as PhaseSnapshot into ph (nil: untimed).
func (sh *shard) snapshotZonedFor(ph *QueryPhases, c *Collection, zs *zoneScope) (s0 uint64, wins []segWindow, skipped int) {
	m := ph.Mark()
	s0, wins, skipped = sh.snapshotZoned(c, zs)
	ph.Record(PhaseSnapshot, m)
	return s0, wins, skipped
}
