package collections

import (
	"fmt"
	"math"
	"slices"
	"testing"

	"github.com/PelicanPlatform/classad/collections/vm"
)

// refEstimateCandidates is the candidate estimate as it was computed before estimateCandidatesMany:
// a pinned snapshot, a live-fraction pass and an estimate pass per probe. The planner's estimates
// must equal it to the bit, so no plan, gate decision or EXPLAIN figure moves.
func refEstimateCandidates(c *Collection, up usableProbe) (cand float64, covered bool) {
	single := []usableProbe{up}
	for _, sh := range c.shards {
		_, wins := sh.snapshot()
		live := sh.liveFractions(wins)
		for i, w := range wins {
			if si := w.seg.readIdx(); si != nil && si.covers(single) {
				cand += si.estCandidates(up) * live[i]
				covered = true
			}
		}
		releaseWindows(wins)
	}
	return cand, covered
}

// refPlanFrac is planFrac over refEstimateCandidates, probe by probe, as it was.
func refPlanFrac(c *Collection, groups [][]usableProbe) (float64, bool) {
	total := float64(c.Len())
	if total <= 0 {
		return 0, false
	}
	prodComplement := 1.0
	for _, g := range groups {
		var sel []float64
		for _, up := range g {
			cand, covered := refEstimateCandidates(c, up)
			if !covered {
				return 0, false
			}
			sel = append(sel, math.Min(1, cand/total))
		}
		prodComplement *= 1 - conjunctSelectivity(sel)
	}
	return 1 - prodComplement, true
}

// planCostShapes are constraints over planCostAd's attributes that plan every probe kind the
// estimate prices differently: value and categorical equality (hit and miss), membership, one- and
// two-sided ranges, inequality, presence and absence, and the DNF read production's epoch issues
// query takes.
func planCostShapes(records int) []string {
	mid := planCostT0 + records/2
	return []string{
		`ClusterId == 99`,
		fmt.Sprintf(`ClusterId == %d`, 100000+records/20),
		fmt.Sprintf(`ClusterId == %d && Owner == "u3"`, 100000+records/30),
		`Owner == "u3"`,
		`Owner == "nobody"`,
		`Owner == "u1" || Owner == "u2"`,
		fmt.Sprintf(`ClusterId >= %d`, 100000+records/10-5),
		fmt.Sprintf(`ClusterId > %d && ClusterId < %d`, 100000+records/40, 100000+records/30),
		`ProcId != 3`,
		`EpochAdType =?= undefined`,
		`EpochAdType isnt undefined && ProcId == 2`,
		fmt.Sprintf(`EpochWriteDate >= %d && VacateReasonCode isnt undefined && `+
			`(EpochAdType =?= undefined || EpochAdType == "EPOCH")`, mid),
		fmt.Sprintf(`(ClusterId == %d || Owner == "u4") && ProcId < 5`, 100000+records/25),
		// MemoryUsage is indexed only on the archive's tail (see the archive test): a probe some
		// segments cover and others do not, next to one they all cover.
		`MemoryUsage == 950 && ClusterId == 99`,
		`MemoryUsage >= 1100 && Owner == "u2"`,
	}
}

// planCostUsable is every usable probe the planner would price for q: the conjunctive plan's and
// each DNF group's.
func planCostUsable(c *Collection, q *vm.Query) (all []usableProbe, groups [][]usableProbe) {
	all = append(all, c.planIndex(q.Probes())...)
	if plan := q.ProbePlan(); len(plan) > 1 {
		if gs, ok := c.planIndexGroups(plan); ok {
			groups = gs
			for _, g := range gs {
				all = append(all, g...)
			}
		}
	}
	return all, groups
}

// checkEstimatesMatchReference asserts that, for every shape, each probe's estimate, the batched
// estimate of all of them together, and planFrac are bit-identical to the per-probe reference.
func checkEstimatesMatchReference(t *testing.T, c *Collection, records int) (priced int) {
	t.Helper()
	// The estimate and its reference are taken one after the other, so no segment may be swapped
	// in between: let the seal-time worker finish rewriting whatever has sealed.
	c.waitColSeal()
	for _, expr := range planCostShapes(records) {
		q, err := vm.Parse(expr)
		if err != nil {
			t.Fatal(err)
		}
		all, groups := planCostUsable(c, q)
		cands := make([]float64, len(all))
		covs := make([]bool, len(all))
		// Twice into the same slices: the second call must overwrite the first's answers, not add
		// to them.
		c.estimateCandidatesMany(all, cands, covs, nil)
		c.estimateCandidatesMany(all, cands, covs, nil)
		for j, up := range all {
			want, wantCov := refEstimateCandidates(c, up)
			got, gotCov := c.estimateCandidates(up)
			if math.Float64bits(got) != math.Float64bits(want) || gotCov != wantCov {
				t.Errorf("%s: probe %d alone estimated (%v, %v), reference (%v, %v)", expr, j, got, gotCov, want, wantCov)
			}
			if math.Float64bits(cands[j]) != math.Float64bits(want) || covs[j] != wantCov {
				t.Errorf("%s: probe %d batched estimated (%v, %v), reference (%v, %v)", expr, j, cands[j], covs[j], want, wantCov)
			}
			if wantCov {
				priced++
			}
		}
		usable := c.planIndex(q.Probes())
		for _, gs := range [][][]usableProbe{{usable}, groups} {
			if len(gs) == 0 || len(gs[0]) == 0 {
				continue
			}
			f, ok := c.planFrac(gs)
			rf, rok := refPlanFrac(c, gs)
			if math.Float64bits(f) != math.Float64bits(rf) || ok != rok {
				t.Errorf("%s: planFrac (%v, %v), reference (%v, %v)", expr, f, ok, rf, rok)
			}
		}
	}
	return priced
}

// checkNoPinsHeld asserts every segment's pin count is back to zero: the estimate pins what it
// reads and must release all of it, or a retired segment is never reaped. The seal-time worker pins
// the segment it is rewriting for the length of the rewrite, so it is settled first: that pin is the
// worker's, not one the planning leaked.
func checkNoPinsHeld(t *testing.T, c *Collection) {
	t.Helper()
	c.waitColSeal()
	for _, sh := range c.shards {
		sh.mu.RLock()
		for _, seg := range sh.segs {
			if seg == nil {
				continue
			}
			seg.reapMu.Lock()
			refs := seg.refs
			seg.reapMu.Unlock()
			if refs != 0 {
				t.Errorf("segment %d holds %d pins after planning", seg.id, refs)
			}
		}
		sh.mu.RUnlock()
	}
}

// TestPlanEstimatesMatchPerProbeReferenceArchive holds the batched estimate to the per-probe one
// on an archive shaped like production's history tables -- sealed segments with mmap'd sidecars,
// zone maps, columnar, encrypted, plus an unsealed tail -- for every probe kind.
func TestPlanEstimatesMatchPerProbeReferenceArchive(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	a, records := buildPlanCostArchive(t, dir, 40, func(o *ArchiveOptions) {
		o.IndexBackfillBytes = 1 // an index added later reaches only segments sealed after it
	})
	defer a.Close()
	// The estimates are compared against a reference computed after them, so the index state
	// must not move in between: background catch-up is held, and run by hand below.
	a.c.holdCatchUp()
	// An index added now covers only what is indexed from here on -- the unsealed tail -- so the
	// sealed segments' sidecars do not cover its probes and the tail does.
	if !a.c.AddIndex(nil, []string{"MemoryUsage"}) {
		t.Fatal("AddIndex(MemoryUsage) changed nothing")
	}
	// A tail written after the reopen: a few segments sealed under the new index, and an unsealed one.
	for i := records; i < records+400; i++ {
		if err := a.Append(planCostAd(t, i)); err != nil {
			t.Fatal(err)
		}
	}
	records += 400
	// The tail sealed segments under the committed schema; let the seal-time worker replace them
	// before the coverage census below, so it counts the segments the estimates will read.
	a.c.waitColSeal()
	runCatchUpPass(a.c) // bring the unsealed tail's index up to date, as background catch-up would
	memQ, err := vm.Parse(`MemoryUsage == 950`)
	if err != nil {
		t.Fatal(err)
	}
	memUp := a.c.planIndex(memQ.Probes())
	if len(memUp) != 1 {
		t.Fatalf("MemoryUsage == 950 planned to %d usable probes, want 1", len(memUp))
	}
	covering, notCovering := 0, 0
	for _, sh := range a.c.shards {
		_, wins := sh.snapshot()
		for _, w := range wins {
			if si := w.seg.readIdx(); si != nil && si.covers(memUp) {
				covering++
			} else if si != nil {
				notCovering++
			}
		}
		releaseWindows(wins)
	}
	if covering == 0 || notCovering == 0 {
		t.Fatalf("MemoryUsage is covered by %d segment indexes and not by %d; the mixed-coverage case needs both", covering, notCovering)
	}
	if priced := checkEstimatesMatchReference(t, a.c, records); priced == 0 {
		t.Fatal("no probe was covered by any segment index; the fixture is not exercising the estimate")
	}
	checkNoPinsHeld(t, a.c)
	checkPlanResults(t, a, records)
}

// TestPlanEstimatesMatchPerProbeReferenceMutable is the same on a mutable table, where superseded
// versions make a segment's live fraction less than one and every segment is in two shards.
func TestPlanEstimatesMatchPerProbeReferenceMutable(t *testing.T) {
	t.Parallel()
	c, err := Open(Options{Dir: t.TempDir(), Shards: 2, SegmentSize: 1 << 13,
		ValueAttrs: []string{"ClusterId", "ProcId", "RunInstanceID"}, CategoricalAttrs: []string{"Owner", "EpochAdType"}})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	const n = 3000
	for i := 0; i < n; i++ {
		if err := c.Put([]byte(fmt.Sprintf("k%05d", i%1200)), planCostAd(t, i)); err != nil {
			t.Fatal(err)
		}
	}
	c.Reindex()
	partial := false
	for _, sh := range c.shards {
		_, wins := sh.snapshot()
		for _, f := range sh.liveFractions(wins) {
			partial = partial || (f > 0 && f < 1)
		}
		releaseWindows(wins)
	}
	if !partial {
		t.Fatal("no segment is partly superseded; the live-fraction weighting is not exercised")
	}
	if priced := checkEstimatesMatchReference(t, c, n); priced == 0 {
		t.Fatal("no probe was covered by any segment index")
	}
	checkNoPinsHeld(t, c)
}

// checkPlanResults is the differential half: each shape's rows through the planned read equal a
// brute-force filter of every record.
func checkPlanResults(t *testing.T, a *Archive, records int) {
	t.Helper()
	everything, err := vm.Parse("true")
	if err != nil {
		t.Fatal(err)
	}
	for _, expr := range planCostShapes(records) {
		q, err := vm.Parse(expr)
		if err != nil {
			t.Fatal(err)
		}
		var want, got []string
		for ad := range a.Query(everything) {
			if q.Matches(ad) {
				want = append(want, ad.String())
			}
		}
		for ad := range a.Query(q) {
			got = append(got, ad.String())
		}
		slices.Sort(want)
		slices.Sort(got)
		if !slices.Equal(want, got) {
			t.Errorf("%s: planned read returned %d rows, brute force %d", expr, len(got), len(want))
		}
	}
}

// TestRecordCountCacheMatchesSidecar holds the cached record count to the bitmap it summarizes, on
// every sidecar, read twice (the second from the cache) -- and holds it to a REBUILT sidecar after
// retention drops segments and a rewrite replaces the rest, so a count cached on a displaced
// sidecar cannot answer for its replacement.
func TestRecordCountCacheMatchesSidecar(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	a, records := buildPlanCostArchive(t, dir, 30, func(o *ArchiveOptions) {
		o.Retention = Retention{MaxAgeAttr: "EnteredHistoryTime", MaxAge: 1}
	})
	defer a.Close()
	check := func(stage string) (sidecars int) {
		t.Helper()
		for _, sh := range a.c.shards {
			_, wins := sh.snapshot()
			for _, w := range wins {
				mm := w.seg.msidx.Load()
				if mm == nil {
					continue
				}
				sidecars++
				want := mm.allBitmap().GetCardinality()
				for range 2 {
					if got := mm.recordCount(); got != want {
						t.Errorf("%s: segment %d recordCount %d, its all-records bitmap holds %d", stage, w.seg.id, got, want)
					}
				}
			}
			releaseWindows(wins)
		}
		return sidecars
	}
	if check("fresh") == 0 {
		t.Fatal("no sealed segment has a sidecar index; the cache is not exercised")
	}
	// Price a presence probe so every sidecar's count is cached before the segments change.
	absent, err := vm.Parse(`EpochAdType =?= undefined`)
	if err != nil {
		t.Fatal(err)
	}
	planOnly(a.c, absent, false)
	before := map[*segment]*mmapSegIndex{}
	for _, sh := range a.c.shards {
		sh.mu.RLock()
		for _, seg := range sh.segs {
			if seg != nil {
				before[seg] = seg.msidx.Load()
			}
		}
		sh.mu.RUnlock()
	}

	// Retention: drop the oldest third of the records' segments.
	now := float64(planCostT0 + records/3 + 1) // MaxAge 1: drops a segment whose newest record is older than a third in
	if dropped, rerr := a.Rotate(now); rerr != nil || dropped == 0 {
		t.Fatalf("Rotate(%v) dropped %d segments (err %v); the fixture cannot exercise segment removal", now, dropped, rerr)
	}
	check("after rotate")
	if priced := checkEstimatesMatchReference(t, a.c, records); priced == 0 {
		t.Fatal("after rotate, no probe was covered")
	}
	checkNoPinsHeld(t, a.c)

	// Rewrite replaces every sealed segment and its sidecar.
	if a.Rewrite() == 0 {
		t.Fatal("Rewrite replaced no segment; the fixture cannot exercise sidecar replacement")
	}
	// An append-only Rewrite hands its resealed segments to the seal-time worker, which
	// columnarizes them after Rewrite returns and pins each one while it does. Settle it, so the
	// checks below see the segments and sidecars the rewrite ends with and the pin check is not
	// racing the worker's pin on the segment it is converting.
	a.c.waitColSeal()
	replaced := 0
	for _, sh := range a.c.shards {
		sh.mu.RLock()
		for _, seg := range sh.segs {
			if seg == nil {
				continue
			}
			if old, ok := before[seg]; !ok || old != seg.msidx.Load() {
				replaced++
			}
		}
		sh.mu.RUnlock()
	}
	if replaced == 0 {
		t.Fatal("no segment's sidecar changed across Rewrite")
	}
	check("after rewrite")
	if priced := checkEstimatesMatchReference(t, a.c, records); priced == 0 {
		t.Fatal("after rewrite, no probe was covered")
	}
	checkNoPinsHeld(t, a.c)
	checkPlanResults(t, a, records)
}

// TestEstimateSkipsSegmentsWithNothingVisible holds the estimate to the snapshot's visibility rule:
// a segment every record of which a later write superseded contributes nothing, and in particular
// does not make a probe "covered" -- which would tell the pushdown gate it has stats to price with
// when the only records a read can see are in a segment no index covers yet.
func TestEstimateSkipsSegmentsWithNothingVisible(t *testing.T) {
	t.Parallel()
	c, err := Open(Options{Dir: t.TempDir(), Shards: 1, SegmentSize: 1 << 13,
		ValueAttrs: []string{"ClusterId"}, CategoricalAttrs: []string{"Owner"}})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	const keys = 4
	put := func(from, to int) {
		for i := from; i < to; i++ {
			if perr := c.Put([]byte(fmt.Sprintf("k%d", i%keys)), planCostAd(t, i)); perr != nil {
				t.Fatal(perr)
			}
		}
	}
	put(0, 200)
	c.Reindex()
	// Overwrite until the segment the reindex left active seals and a fresh one holds every
	// current version, then a few more so the fresh one holds exactly the last version of each key.
	first := c.shards[0].act
	n := 200
	for c.shards[0].act == first {
		put(n, n+1)
		n++
	}
	put(n, n+keys)
	sh := c.shards[0]
	sh.mu.RLock()
	invisibleIndexed, visibleIndexed := 0, 0
	for _, seg := range sh.segs {
		if seg == nil || seg.used == 0 || seg.readIdx() == nil {
			continue
		}
		if seg.visibleAt(sh.commitSeq) {
			visibleIndexed++
		} else {
			invisibleIndexed++
		}
	}
	sh.mu.RUnlock()
	if invisibleIndexed == 0 || visibleIndexed != 0 {
		t.Fatalf("fixture has %d indexed segments with nothing visible and %d visible indexed ones; "+
			"the test needs some of the first and none of the second", invisibleIndexed, visibleIndexed)
	}
	q, err := vm.Parse(`Owner == "u3"`)
	if err != nil {
		t.Fatal(err)
	}
	up := c.planIndex(q.Probes())
	if len(up) != 1 {
		t.Fatalf("planned %d usable probes, want 1", len(up))
	}
	wantCand, wantCov := refEstimateCandidates(c, up[0])
	gotCand, gotCov := c.estimateCandidates(up[0])
	if wantCov {
		t.Fatal("the reference found a covering visible segment; the fixture is not what the test assumes")
	}
	if gotCov != wantCov || math.Float64bits(gotCand) != math.Float64bits(wantCand) {
		t.Errorf("estimate (%v, %v) over segments with nothing visible, reference (%v, %v)", gotCand, gotCov, wantCand, wantCov)
	}
	checkNoPinsHeld(t, c)
}
