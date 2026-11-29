package collections

import (
	"fmt"
	"math"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/PelicanPlatform/classad/classad"
	"github.com/PelicanPlatform/classad/collections/vm"
)

// zpBlock is how many records the out-of-order fixture writes per block; a block spans a few
// segments.
const zpBlock = 64

// zpAd is the out-of-order fixture's record i. Most blocks are written in time order, but some hold
// late arrivals -- old times and old cluster ids, a segment whose range reaches far below its
// neighbours' -- and some carry no time attributes at all, so their segments' zone maps cannot
// answer for them.
func zpAd(tb testing.TB, i int) *classad.ClassAd {
	tb.Helper()
	block := i / zpBlock
	cluster, t := 100000+i/10, planCostT0+i
	times := true
	switch {
	case block%9 == 4:
		cluster, t = 1000+i/10, planCostT0-1000000+i // late arrivals
	case block%13 == 6:
		times = false
	}
	var b strings.Builder
	fmt.Fprintf(&b, "ClusterId = %d\nProcId = %d\nOwner = \"u%d\"\nRunInstanceID = \"r%d\"\n", cluster, i%10, i%9, i)
	if times {
		fmt.Fprintf(&b, "EpochWriteDate = %d\nEnteredHistoryTime = %d\n", t, t)
	}
	if i%5 == 0 {
		fmt.Fprintf(&b, "VacateReasonCode = %d\n", 20+i%3)
	}
	if i%7 != 0 {
		b.WriteString("EpochAdType = \"EPOCH\"\n")
	}
	if block == 2 && i%16 == 0 {
		// A record defining CurrentTime: its segment is not proven free of it, so a probe computed
		// with CurrentTime folded may not rule that segment out (zoneExcludes), and no cut may
		// pass it on one.
		b.WriteString("CurrentTime = 0\n")
	}
	fmt.Fprintf(&b, "Cmd = \"/home/u/run.sh\"\nArgs = \"--seed %d --input /data/set%d --pad %s\"\nEnvironment = \"K=%d\"", i, i%17, strings.Repeat("x", 200), i)
	ad, err := classad.ParseOld(b.String())
	if err != nil {
		tb.Fatal(err)
	}
	return ad
}

// zpArchive builds the out-of-order fixture: about 1600 records over a hundred small segments.
func zpArchive(t *testing.T, mod ...func(*ArchiveOptions)) (*Archive, int) {
	t.Helper()
	opts := planCostOpts(t.TempDir())
	opts.SegmentSize = 8 << 10
	for _, m := range mod {
		m(&opts)
	}
	a, err := CreateArchive(opts)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { a.Close() })
	const n = 1600
	for i := 0; i < n; i++ {
		if err := a.Append(zpAd(t, i)); err != nil {
			t.Fatal(err)
		}
	}
	return a, n
}

// zpShapes are constraints that exercise every kind of cut: lower and upper bounds, equality hits
// and misses, membership, a two-sided band, disjunctions where both, one or neither group can be
// cut, negated orderings (never cut), a CurrentTime read (never cut), and indexed probes beside the
// zoned ones.
func zpShapes(n int) []string {
	recent := planCostT0 + n - n/10
	return []string{
		fmt.Sprintf(`EnteredHistoryTime >= %d`, recent),
		fmt.Sprintf(`EnteredHistoryTime > %d`, planCostT0+n/2),
		fmt.Sprintf(`EnteredHistoryTime < %d`, planCostT0+n/4),
		fmt.Sprintf(`EnteredHistoryTime <= %d`, planCostT0-1000000+300),
		fmt.Sprintf(`EnteredHistoryTime == %d`, planCostT0+n-3),
		fmt.Sprintf(`EnteredHistoryTime > %d && EnteredHistoryTime < %d`, planCostT0+n/3, planCostT0+n/3+40),
		`ClusterId == 99`,
		fmt.Sprintf(`ClusterId == %d`, 100000+(n-5)/10),
		fmt.Sprintf(`ClusterId >= %d`, 100000+(n-50)/10),
		fmt.Sprintf(`ClusterId == %d || ClusterId == %d`, 100000+(n-5)/10, 1000+(4*zpBlock+3)/10),
		fmt.Sprintf(`EnteredHistoryTime >= %d || ClusterId >= %d`, recent, 100000+(n-30)/10),
		fmt.Sprintf(`EnteredHistoryTime >= %d || Owner == "u1"`, recent),
		fmt.Sprintf(`EpochWriteDate >= %d && Owner == "u3"`, recent),
		fmt.Sprintf(`EpochWriteDate >= %d && VacateReasonCode isnt undefined && (EpochAdType =?= undefined || EpochAdType == "EPOCH")`, recent),
		fmt.Sprintf(`!(EnteredHistoryTime <= %d)`, recent),
		`EnteredHistoryTime >= CurrentTime - 2000000000`,
		fmt.Sprintf(`EnteredHistoryTime >= CurrentTime - %d`, time.Now().Unix()-int64(recent)),
		fmt.Sprintf(`EnteredHistoryTime >= %d`, planCostT0+10*n), // matches nothing
	}
}

// zpWindowsExcluded is, per shard, how many of the current snapshot's windows the per-segment test
// rules out for q, and how many windows there are.
func zpWindowsExcluded(c *Collection, q *vm.Query) (excluded, total int) {
	zs := c.queryScope(q, q.Probes(), q.ReadsCurrentTime())
	for _, sh := range c.shards {
		_, wins := sh.snapshot()
		for _, w := range wins {
			total++
			if c.zoneScopeExcludes(w, zs) {
				excluded++
			}
		}
		releaseWindows(wins)
	}
	return excluded, total
}

// checkZoneCutSound holds every shard's cut for q to the per-segment test: each windowable slot
// below it is one that test rules out. It returns the cut summed over shards.
func checkZoneCutSound(t *testing.T, c *Collection, q *vm.Query, label string) (cut int) {
	t.Helper()
	zs := c.queryScope(q, q.Probes(), q.ReadsCurrentTime())
	for _, sh := range c.shards {
		sh.mu.RLock()
		p := sh.zonePrefixLocked()
		k := p.cut(c, zs)
		if !slices.Equal(p.segs, sh.segs) {
			t.Errorf("%s: the zone prefix describes %d slots, the shard holds %d (or different ones)", label, len(p.segs), len(sh.segs))
		}
		perSeg := sh.ctPerSegment() || sh.ctShardProvenLocked()
		for j := 0; j < k; j++ {
			seg := sh.segs[j]
			if seg == nil || seg.used == 0 {
				continue
			}
			w := segWindow{zones: seg.zones, ctFree: perSeg && seg.ctProven(seg.used)}
			if !c.zoneScopeExcludes(w, zs) {
				t.Errorf("%s: slot %d is below the zone cut %d, but its zone map does not rule the query out (zones %v)", label, j, k, seg.zones)
			}
		}
		sh.mu.RUnlock()
		cut += k
	}
	return cut
}

// checkZoneRows is the differential: every read path returns, for q, exactly the records a
// brute-force filter of the whole archive does, and the scan's segment counts are the per-segment
// test's.
func checkZoneRows(t *testing.T, a *Archive, q *vm.Query, label string) {
	t.Helper()
	everything, err := vm.Parse("true")
	if err != nil {
		t.Fatal(err)
	}
	var want []string
	for ad := range a.Query(everything) {
		if q.Matches(ad) {
			want = append(want, ad.String())
		}
	}
	slices.Sort(want)
	paths := map[string][]string{}
	for ad := range a.Query(q) {
		paths["Query"] = append(paths["Query"], ad.String())
	}
	var st ScanStats
	for ra := range a.QueryRawProjectedStats(q, []string{"ClusterId", "EnteredHistoryTime"}, false, false, &st) {
		var b strings.Builder
		for _, e := range ra.Exprs {
			b.Write(e)
			b.WriteByte(';')
		}
		paths["QueryRawProjected"] = append(paths["QueryRawProjected"], b.String())
	}
	for v := range a.QueryProject(q, []string{"RunInstanceID"}) {
		s, _ := v[0].StringValue() //nolint:errcheck // a test row
		paths["QueryProject"] = append(paths["QueryProject"], s)
	}
	for name, got := range paths {
		if len(got) != len(want) {
			t.Errorf("%s: %s returned %d rows, brute force %d", label, name, len(got), len(want))
		}
	}
	got := paths["Query"]
	slices.Sort(got)
	if !slices.Equal(got, want) {
		t.Errorf("%s: Query rows differ from brute force", label)
	}
	if excluded, total := zpWindowsExcluded(a.c, q); st.SegmentsTotal != total || st.SegmentsPruned != excluded {
		t.Errorf("%s: scan counted %d segments, %d pruned; the per-segment test over the snapshot gives %d and %d",
			label, st.SegmentsTotal, st.SegmentsPruned, total, excluded)
	}
}

// zpBoundaryShapes are bounds placed exactly on sealed segments' zone ranges -- a few segments'
// Max and Min, each with every operator -- so a cut that is off by one comparison at a range's edge
// skips a segment holding a match.
func zpBoundaryShapes(c *Collection) []string {
	var out []string
	for _, sh := range c.shards {
		sh.mu.RLock()
		first := true
		for j, seg := range sh.segs {
			if seg == nil || seg.zones == nil {
				continue
			}
			// The first zoned segment's Min is the prefix minimum, where an upper bound's cut turns.
			if !first && j%7 != 3 {
				continue
			}
			first = false
			id, ok := c.intern.LookupID("EnteredHistoryTime")
			if !ok {
				continue
			}
			z, ok := seg.zones[id]
			if !ok {
				continue
			}
			for _, v := range []float64{z.Max, z.Min} {
				for _, op := range []string{">=", ">", "<=", "<", "=="} {
					out = append(out, fmt.Sprintf("EnteredHistoryTime %s %d", op, int64(v)))
				}
			}
		}
		sh.mu.RUnlock()
	}
	return out
}

// checkZoneShapes runs the soundness and differential checks over every shape, and the soundness
// check over bounds on the segments' own range edges, and reports how many shapes the prefix cut.
func checkZoneShapes(t *testing.T, a *Archive, n int, label string) (cutShapes int) {
	t.Helper()
	for _, expr := range zpBoundaryShapes(a.c) {
		q, err := vm.Parse(expr)
		if err != nil {
			t.Fatal(err)
		}
		if checkZoneCutSound(t, a.c, q, label+": "+expr) > 0 {
			cutShapes++
		}
	}
	for _, expr := range zpShapes(n) {
		q, err := vm.Parse(expr)
		if err != nil {
			t.Fatal(err)
		}
		l := label + ": " + expr
		if checkZoneCutSound(t, a.c, q, l) > 0 {
			cutShapes++
		}
		checkZoneRows(t, a, q, l)
	}
	checkNoPinsHeld(t, a.c)
	return cutShapes
}

// TestZonePrefixCutOutOfOrder holds the zone prefix to the per-segment test, and every read to brute
// force, on an archive whose segments are not in time order and some of whose zone maps cannot
// answer for the time attributes.
func TestZonePrefixCutOutOfOrder(t *testing.T) {
	t.Parallel()
	a, n := zpArchive(t)
	if checkZoneShapes(t, a, n, "fresh") == 0 {
		t.Fatal("no shape was cut by the zone prefix; the fixture is not exercising it")
	}
	// The cut stops at the first late-arrival block for a recent window: its range reaches below
	// the bound, so nothing above it may be skipped on the prefix, though the per-segment test
	// still rules out the in-order segments above it.
	q, err := vm.Parse(fmt.Sprintf(`EnteredHistoryTime < %d`, planCostT0+n/4))
	if err != nil {
		t.Fatal(err)
	}
	if excluded, _ := zpWindowsExcluded(a.c, q); excluded == 0 {
		t.Fatal("the per-segment test rules nothing out for an early window; the fixture is not what the test assumes")
	}
}

// TestZonePrefixAcrossSegmentListChanges re-checks the prefix and every read after each change to the
// slot list: more appends (seals), retention, a merge pass, a rewrite, columnarization and a reopen.
func TestZonePrefixAcrossSegmentListChanges(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	opts := planCostOpts(dir)
	opts.SegmentSize = 8 << 10
	opts.Retention = Retention{MaxAgeAttr: "EnteredHistoryTime", MaxAge: 1}
	a, err := CreateArchive(opts)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { a.Close() }()
	n := 0
	appendN := func(k int) {
		for end := n + k; n < end; n++ {
			if aerr := a.Append(zpAd(t, n)); aerr != nil {
				t.Fatal(aerr)
			}
		}
	}
	appendN(1200)
	checkZoneShapes(t, a, n, "initial")
	appendN(300)
	checkZoneShapes(t, a, n, "after more seals")
	if dropped, rerr := a.Rotate(float64(planCostT0 + 300)); rerr != nil || dropped == 0 {
		t.Fatalf("Rotate dropped %d segments (err %v)", dropped, rerr)
	}
	checkZoneShapes(t, a, n, "after rotate")
	if merged := a.MergePass(MergeOptions{TargetSegments: 20, TriggerSegments: 21, MaxRun: 4, KeepRecent: 2, MaxMerges: 50}); merged == 0 {
		t.Fatal("MergePass merged nothing; the fixture cannot exercise a merge")
	}
	checkZoneShapes(t, a, n, "after merge")
	if a.Rewrite() == 0 {
		t.Fatal("Rewrite replaced no segment")
	}
	checkZoneShapes(t, a, n, "after rewrite")
	if !a.BuildAndEnableSchemaScan(5000, 32) {
		t.Fatal("no columnar schema")
	}
	checkZoneShapes(t, a, n, "after columnarize")
	a.Close()
	if a, err = OpenArchive(opts); err != nil {
		t.Fatal(err)
	}
	checkZoneShapes(t, a, n, "after reopen")
	appendN(100)
	checkZoneShapes(t, a, n, "after reopen and seals")
}

// TestZonePrefixRebuildsWhenAZoneMapArrives checks the prefix's validity rules directly: a slot that
// poisoned an attribute (no zone map) and then gains one is rebuilt from, an appended slot extends
// the prefix, and a replaced slot pointer rebuilds from it.
func TestZonePrefixRebuildsWhenAZoneMapArrives(t *testing.T) {
	t.Parallel()
	a, n := zpArchive(t)
	sh := a.c.shards[0]
	q, err := vm.Parse(fmt.Sprintf(`EnteredHistoryTime >= %d`, planCostT0+n-n/10))
	if err != nil {
		t.Fatal(err)
	}
	cutNow := func() int {
		t.Helper()
		return checkZoneCutSound(t, a.c, q, "rebuild")
	}
	full := cutNow()
	if full == 0 {
		t.Fatal("no cut for a recent window")
	}
	// Strip a sealed segment's zone map below the cut, as a segment sealed without one would be.
	victim := -1
	sh.mu.Lock()
	for j := full / 2; j < full; j++ {
		if s := sh.segs[j]; s != nil && s.used > 0 && s.zones != nil {
			victim = j
			break
		}
	}
	if victim < 0 {
		sh.mu.Unlock()
		t.Fatal("no zoned segment below the cut")
	}
	saved := sh.segs[victim].zones
	sh.segs[victim].zones = nil
	sh.mu.Unlock()
	// The prefix built before the strip still holds the old range for the slot, which the strip
	// did not widen in fact (the records are the same), so the rule for in-place changes is only
	// that a map ARRIVING is noticed. Force a rebuild to see the poisoned state.
	sh.zpre.Store(nil)
	if got := cutNow(); got > victim {
		t.Fatalf("cut %d passes slot %d, which has no zone map", got, victim)
	}
	sh.mu.Lock()
	sh.segs[victim].zones = saved // the zone map arrives (seal, sidecar adoption, rezone)
	sh.mu.Unlock()
	if got := cutNow(); got != full {
		t.Fatalf("after slot %d regained its zone map the cut is %d, want %d: the prefix did not notice", victim, got, full)
	}
	// Appending past the write target extends the prefix rather than leaving it stale.
	before := len(sh.zpre.Load().segs)
	for i := n; ; i++ {
		if err := a.Append(zpAd(t, i)); err != nil {
			t.Fatal(err)
		}
		sh.mu.RLock()
		grew := len(sh.segs) > before
		sh.mu.RUnlock()
		if grew {
			break
		}
	}
	cutNow()
	if got := len(sh.zpre.Load().segs); got <= before {
		t.Fatalf("the prefix still describes %d slots after a seal", got)
	}
}

// TestScopedEstimateMatchesSurvivingSegments holds the zone-scoped estimate to a reference that
// prices exactly the windows the per-segment test keeps, bit for bit; the scoped gate to planFrac's
// arithmetic over those estimates; and an unpruned read's gate to the unscoped one, exactly.
func TestScopedEstimateMatchesSurvivingSegments(t *testing.T) {
	t.Parallel()
	a, n := zpArchive(t)
	c := a.c
	pruned := 0
	for _, expr := range zpShapes(n) {
		q, err := vm.Parse(expr)
		if err != nil {
			t.Fatal(err)
		}
		zs := c.queryScope(q, q.Probes(), q.ReadsCurrentTime())
		all, _ := planCostUsable(c, q)
		if len(all) == 0 {
			continue
		}
		cands := make([]float64, len(all))
		covs := make([]bool, len(all))
		c.estimateCandidatesMany(all, cands, covs, zs)
		for j, up := range all {
			var want float64
			var wantCov bool
			for _, sh := range c.shards {
				_, wins := sh.snapshot()
				live := sh.liveFractions(wins)
				for i, w := range wins {
					if c.zoneScopeExcludes(w, zs) {
						continue
					}
					if si := w.seg.readIdx(); si != nil && si.covers([]usableProbe{up}) {
						want += si.estCandidates(up) * live[i]
						wantCov = true
					}
				}
				releaseWindows(wins)
			}
			if math.Float64bits(cands[j]) != math.Float64bits(want) || covs[j] != wantCov {
				t.Errorf("%s: probe %d scoped estimate (%v, %v), reference over surviving windows (%v, %v)", expr, j, cands[j], covs[j], want, wantCov)
			}
		}
		gs := [][]usableProbe{c.planIndex(q.Probes())}
		if len(gs[0]) == 0 {
			continue
		}
		f, ok := c.planFracScoped(gs, zs)
		if excluded, _ := zpWindowsExcluded(c, q); excluded > 0 {
			pruned++
			cs := make([]float64, len(gs[0]))
			cv := make([]bool, len(gs[0]))
			c.estimateCandidatesMany(gs[0], cs, cv, zs)
			total := float64(c.Len())
			var sel []float64
			wok := true
			for j := range cs {
				wok = wok && cv[j]
				sel = append(sel, math.Min(1, cs[j]/total))
			}
			want := 0.0
			if wok {
				want = 1 - (1 - conjunctSelectivity(sel))
			}
			if ok != wok || (ok && math.Float64bits(f) != math.Float64bits(want)) {
				t.Errorf("%s: scoped gate (%v, %v), want (%v, %v): surviving candidates over the store's count", expr, f, ok, want, wok)
			}
		} else {
			rf, rok := c.planFrac(gs)
			if math.Float64bits(f) != math.Float64bits(rf) || ok != rok {
				t.Errorf("%s: nothing pruned, yet the scoped gate (%v, %v) differs from the unscoped (%v, %v)", expr, f, ok, rf, rok)
			}
		}
	}
	if pruned == 0 {
		t.Fatal("no shape pruned any segment; the scoped estimate is not exercised")
	}
	checkNoPinsHeld(t, c)
}

// TestComplementaryRangesSumToOne: the selectivities of `X > c` and `X <= c` partition the store,
// so they sum to about one whether or not zone maps prune either read -- a scoped estimate counts
// the candidates of the segments a read keeps, and a pruned segment holds none of them. Checked on
// EXPLAIN's selectivities and on the gate's fractions, over a zone-mapped table (each read prunes
// the other side's segments) and the same data with no zone map.
func TestComplementaryRangesSumToOne(t *testing.T) {
	t.Parallel()
	for _, zoned := range []bool{true, false} {
		opts := Options{Dir: t.TempDir(), ValueAttrs: []string{"Memory"}, SegmentSize: 1 << 12}
		c, err := Open(opts)
		if err != nil {
			t.Fatal(err)
		}
		putSkewedMemory(c, 4000, 3000, 8)
		c.Reindex()
		if !zoned {
			c.hasZones.Store(false) // the same segments and indexes, priced with no zone scope
		}
		for _, cut := range []int{1000, 4096, 20000} {
			hi, lo := fmt.Sprintf("Memory > %d", cut), fmt.Sprintf("Memory <= %d", cut)
			qhi, qlo := mustQuery(t, hi), mustQuery(t, lo)
			if zoned && cut == 4096 {
				ehi, _ := zpWindowsExcluded(c, qhi)
				elo, _ := zpWindowsExcluded(c, qlo)
				if ehi == 0 || elo == 0 {
					t.Fatalf("zone maps prune %d segments for %s and %d for %s; the pruned case is not exercised", ehi, hi, elo, lo)
				}
			}
			if s := selForOp(t, c, hi) + selForOp(t, c, lo); math.Abs(s-1) > 0.1 {
				t.Errorf("zoned=%v: EXPLAIN selectivity of %s and %s sums to %.3f, want ~1", zoned, hi, lo, s)
			}
			fhi, okhi := c.planFracScoped([][]usableProbe{c.planIndex(qhi.Probes())}, c.queryScope(qhi, qhi.Probes(), false))
			flo, oklo := c.planFracScoped([][]usableProbe{c.planIndex(qlo.Probes())}, c.queryScope(qlo, qlo.Probes(), false))
			if okhi && oklo && math.Abs(fhi+flo-1) > 0.1 {
				t.Errorf("zoned=%v: gate fractions of %s and %s sum to %.3f, want ~1", zoned, hi, lo, fhi+flo)
			}
		}
		if cerr := c.Close(); cerr != nil {
			t.Fatal(cerr)
		}
	}
}

// TestZonePrefixCutsAnInOrderArchive is the case the prefix is for: an archive written in time
// order, read for its newest records, has nearly all of its segments cut without being visited --
// and a point lookup on a cluster id older than any record has all of them cut.
func TestZonePrefixCutsAnInOrderArchive(t *testing.T) {
	t.Parallel()
	a, records := buildPlanCostArchive(t, t.TempDir(), 60)
	defer a.Close()
	segs := planCostSegments(a)
	for _, tc := range []struct {
		expr    string
		minFrac float64
	}{
		{fmt.Sprintf(`EnteredHistoryTime >= %d`, planCostT0+records-records/20), 0.9},
		{`ClusterId == 99`, 0.95},
		{fmt.Sprintf(`EpochWriteDate >= %d && VacateReasonCode isnt undefined && (EpochAdType =?= undefined || EpochAdType == "EPOCH")`,
			planCostT0+records-records/20), 0.9},
	} {
		q, err := vm.Parse(tc.expr)
		if err != nil {
			t.Fatal(err)
		}
		cut := checkZoneCutSound(t, a.c, q, tc.expr)
		if float64(cut) < tc.minFrac*float64(segs) {
			t.Errorf("%s: the prefix cut %d of %d segments, want at least %.0f%%", tc.expr, cut, segs, 100*tc.minFrac)
		}
		checkZoneRows(t, a, q, tc.expr)
	}
	checkNoPinsHeld(t, a.c)
}

// TestZonePrefixNotCutOnMutableShards: a mutable table's sealed segments carry zone maps and are
// pruned one by one, but its shards are never cut, because a slot of superseded versions is not
// windowed and the prefix's counts would report it pruned. The scan's counts stay the per-segment
// test's over the snapshot.
func TestZonePrefixNotCutOnMutableShards(t *testing.T) {
	t.Parallel()
	c, err := Open(Options{Dir: t.TempDir(), Shards: 1, SegmentSize: 1 << 13,
		ValueAttrs: []string{"ClusterId"}, ZoneAttrs: []string{"EnteredHistoryTime"}})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	// Early keys rewritten later, so the first segments end up holding only superseded versions.
	for i := 0; i < 1200; i++ {
		key := i
		if i >= 600 && i < 700 {
			key = i - 600
		}
		if perr := c.Put([]byte(fmt.Sprintf("k%05d", key)), zpAd(t, i)); perr != nil {
			t.Fatal(perr)
		}
	}
	c.Reindex()
	q, err := vm.Parse(fmt.Sprintf(`EnteredHistoryTime >= %d`, planCostT0+1100))
	if err != nil {
		t.Fatal(err)
	}
	var st ScanStats
	n := 0
	for range c.QueryRawProjectedStats(q, []string{"ClusterId"}, false, false, &st) {
		n++
	}
	excluded, total := zpWindowsExcluded(c, q)
	if excluded == 0 {
		t.Fatal("no segment of the mutable table is zone-pruned; the test is not exercising its zone maps")
	}
	if st.SegmentsTotal != total || st.SegmentsPruned != excluded {
		t.Errorf("scan counted %d segments, %d pruned; the per-segment test over the snapshot gives %d and %d",
			st.SegmentsTotal, st.SegmentsPruned, total, excluded)
	}
	if n == 0 {
		t.Error("the recent window returned nothing")
	}
}

// TestZonePrefixPicksUpANewZoneAttribute: a value index added at runtime zones its attribute
// (addZoneAttrs), and once the sealed segments are rezoned the prefix cuts on it -- the prefix built
// before the attribute existed does not go on answering for it.
func TestZonePrefixPicksUpANewZoneAttribute(t *testing.T) {
	t.Parallel()
	a, _ := buildPlanCostArchive(t, t.TempDir(), 30)
	defer a.Close()
	q, err := vm.Parse(`MemoryUsage > 5000`) // planCostAd's MemoryUsage stays below 1200
	if err != nil {
		t.Fatal(err)
	}
	if cut := checkZoneCutSound(t, a.c, q, "before AddIndex"); cut != 0 {
		t.Fatalf("cut %d on an attribute that is not zoned", cut)
	}
	if !a.c.AddIndex(nil, []string{"MemoryUsage"}) {
		t.Fatal("AddIndex(MemoryUsage) changed nothing")
	}
	a.Reindex()
	if cut := checkZoneCutSound(t, a.c, q, "after AddIndex"); cut == 0 {
		t.Fatal("after the new attribute was zoned and the segments rezoned, the prefix still cuts nothing on it")
	}
	checkZoneRows(t, a, q, "after AddIndex")
}
