package collections

import "testing"

// TestMergePassReachesTarget drives the policy end to end: an archive well over its segment
// target is merged down to it, and every record survives in order -- checked again after a
// reopen, since that is where a merge landing in the wrong position would surface.
func TestMergePassReachesTarget(t *testing.T) {
	t.Parallel()
	if !mmapSupported {
		t.Skip("persistence is unix-only")
	}
	dir := t.TempDir()
	a := buildMergeArchive(t, dir, 4000)
	before := allClusterIDs(t, a)
	segsBefore := a.c.Stats().Segments
	if segsBefore < 40 {
		t.Fatalf("need a lot of segments to exercise the policy, got %d", segsBefore)
	}

	opts := MergeOptions{
		TargetSegmentBytes: -1, // the count guard alone
		TargetSegments:     8,
		TriggerSegments:    16, // well below the current count, so this pass runs
		MinMergeBytes:      1,  // the corpus is tiny; let run size come from the target
		KeepRecent:         2,
	}
	n := a.MergePass(opts)
	if n == 0 {
		t.Fatal("MergePass did no merges though the archive is far over target")
	}
	after := a.c.Stats().Segments
	if after >= segsBefore {
		t.Fatalf("segments %d -> %d: no reduction", segsBefore, after)
	}
	// KeepRecent segments are exempt, so the floor is the target plus those.
	if after > opts.TargetSegments+opts.KeepRecent+1 {
		t.Errorf("segments = %d after %d merges, want <= ~%d", after, n, opts.TargetSegments+opts.KeepRecent+1)
	}
	if got := allClusterIDs(t, a); !equalIDs(got, before) {
		t.Fatalf("records changed: %d, want %d", len(got), len(before))
	}
	a.Close()

	a2, err := OpenArchive(ArchiveOptions{Dir: dir, SegmentSize: 1 << 12})
	if err != nil {
		t.Fatal(err)
	}
	defer a2.Close()
	if got := allClusterIDs(t, a2); !equalIDs(got, before) {
		t.Errorf("after reopen: %d records, want %d", len(got), len(before))
	}
	t.Logf("segments %d -> %d in %d merges, %d records preserved", segsBefore, after, n, len(before))
}

// TestMergePassRespectsLimits pins the guards that keep a pass bounded and the hot tail
// intact: nothing happens under target, the newest segments are never consumed, and no
// merged segment exceeds the size cap.
func TestMergePassRespectsLimits(t *testing.T) {
	t.Parallel()
	if !mmapSupported {
		t.Skip("persistence is unix-only")
	}
	t.Run("no-op under target", func(t *testing.T) {
		dir := t.TempDir()
		a := buildMergeArchive(t, dir, 500)
		defer a.Close()
		segs := a.c.Stats().Segments
		if n := a.MergePass(MergeOptions{TargetSegmentBytes: -1, TargetSegments: segs + 10}); n != 0 {
			t.Errorf("merged %d runs though already under target", n)
		}
	})

	t.Run("keeps the newest segments", func(t *testing.T) {
		dir := t.TempDir()
		a := buildMergeArchive(t, dir, 4000)
		defer a.Close()
		newest := newestSealedSegments(t, a, 3)
		a.MergePass(MergeOptions{TargetSegmentBytes: -1, TargetSegments: 4, TriggerSegments: 8, MinMergeBytes: 1, KeepRecent: 3})
		live := map[*segment]bool{}
		for _, s := range policySegments(t, a) {
			live[s] = true
		}
		for i, s := range newest {
			if !live[s] {
				t.Errorf("newest sealed segment %d was merged away despite KeepRecent", i)
			}
		}
	})

	t.Run("honors the size cap", func(t *testing.T) {
		dir := t.TempDir()
		a := buildMergeArchive(t, dir, 4000)
		defer a.Close()
		const capBytes = 24 << 10
		a.MergePass(MergeOptions{TargetSegmentBytes: -1, TargetSegments: 1, TriggerSegments: 2, MinMergeBytes: 1, MaxSegmentBytes: capBytes, KeepRecent: 0})
		for _, s := range policySegments(t, a) {
			if int64(s.used) > capBytes*2 {
				t.Errorf("segment holds %d bytes, well past the %d cap", s.used, capBytes)
			}
		}
	})
}

// TestMergePassHysteresis pins the two watermarks: a pass between the target and the trigger
// does nothing, and once the trigger is reached it merges all the way down to the target.
// Without the gap the policy would merge a run on every pass forever while sitting just over
// the target, rewriting data continuously to hold a line that does not need holding.
func TestMergePassHysteresis(t *testing.T) {
	if !mmapSupported {
		t.Skip("persistence is unix-only")
	}
	dir := t.TempDir()
	a := buildMergeArchive(t, dir, 4000)
	defer a.Close()
	segs := a.c.Stats().Segments

	// Between the watermarks: over target, under trigger -> nothing happens.
	if n := a.MergePass(MergeOptions{
		TargetSegmentBytes: -1, TargetSegments: segs - 10, TriggerSegments: segs + 50, MinMergeBytes: 1, KeepRecent: 0,
	}); n != 0 {
		t.Errorf("merged %d runs while below the trigger", n)
	}
	if got := a.c.Stats().Segments; got != segs {
		t.Errorf("segments changed to %d while below the trigger", got)
	}

	// Past the trigger: merge down to the target, not merely under the trigger. (The
	// trigger counts SEALED segments; the open one is not mergeable, hence a value clearly
	// below the total rather than exactly it.)
	target := 8
	if n := a.MergePass(MergeOptions{
		TargetSegmentBytes: -1, TargetSegments: target, TriggerSegments: 20, MinMergeBytes: 1, KeepRecent: 0,
	}); n == 0 {
		t.Fatal("no merges though the trigger was reached")
	}
	if got := a.c.Stats().Segments; got > target+1 {
		t.Errorf("segments = %d, want <= %d: a pass must run to the LOW watermark", got, target+1)
	}
}

func policySegments(t *testing.T, a *Archive) []*segment {
	t.Helper()
	sh := a.c.shards[0]
	sh.mu.RLock()
	defer sh.mu.RUnlock()
	var out []*segment
	for _, s := range sh.segs {
		if s != nil && s.used > 0 {
			out = append(out, s)
		}
	}
	return out
}

func newestSealedSegments(t *testing.T, a *Archive, k int) []*segment {
	t.Helper()
	sh := a.c.shards[0]
	sh.mu.RLock()
	defer sh.mu.RUnlock()
	var sealed []*segment
	for _, s := range sh.segs {
		if s != nil && s != sh.act && s.used > 0 {
			sealed = append(sealed, s)
		}
	}
	if len(sealed) <= k {
		t.Fatalf("need >%d sealed segments, got %d", k, len(sealed))
	}
	return sealed[len(sealed)-k:]
}

// TestMergePassByteBudget pins that a pass stops on bytes rewritten, not just on merge count.
// A merge costs its inputs' size, so bounding the count alone lets one pass of large runs
// move arbitrarily more than another of the same length -- which is exactly the catch-up case
// this guards, where the backlog is the size of the archive.
func TestMergePassByteBudget(t *testing.T) {
	if !mmapSupported {
		t.Skip("persistence is unix-only")
	}
	dir := t.TempDir()
	a := buildMergeArchive(t, dir, 4000)
	defer a.Close()

	before := MergedBytes()
	const budget = 40 << 10
	a.MergePass(MergeOptions{
		TargetSegmentBytes: -1, TargetSegments: 1, TriggerSegments: 2, MinMergeBytes: 1,
		KeepRecent: 0, MaxBytesPerPass: budget,
	})
	moved := MergedBytes() - before
	if moved == 0 {
		t.Fatal("no merges ran")
	}
	// The bound is checked between merges, so one run may overshoot it; what must not happen
	// is the pass ignoring it and running to the target.
	if moved > budget*4 {
		t.Errorf("pass rewrote %d bytes against a %d budget -- the byte bound is not stopping it",
			moved, budget)
	}
	if a.c.Stats().Segments <= 2 {
		t.Error("pass reached the target despite the byte budget")
	}
}

// tierOpts is a size-tier-only pass over a buildMergeArchive corpus (4 KiB segments): the count
// guard's trigger is far out of reach, so every merge these tests see is the tier's.
func tierOpts(target int64) MergeOptions {
	return MergeOptions{TargetSegmentBytes: target, TargetSegments: 1 << 19, TriggerSegments: 1 << 20, KeepRecent: 2}
}

// mergeUntilSettled runs passes until one merges nothing, returning the total merged.
func mergeUntilSettled(t *testing.T, a *Archive, opts MergeOptions) int {
	t.Helper()
	total := 0
	for i := 0; i < 100; i++ {
		n := a.MergePass(opts)
		if n == 0 {
			return total
		}
		total += n
	}
	t.Fatal("merge passes never settled")
	return total
}

// TestMergeTierRunsBelowCountTrigger is the case the count-only policy could not reach: an
// archive of many small segments, nowhere near the mapping trigger, is merged into segments of
// about the tier's target, every record survives in order (and after a reopen), and the result
// is stable -- a further pass finds nothing, because the tier never re-merges its own output.
func TestMergeTierRunsBelowCountTrigger(t *testing.T) {
	t.Parallel()
	if !mmapSupported {
		t.Skip("persistence is unix-only")
	}
	dir := t.TempDir()
	a := buildMergeArchive(t, dir, 4000)
	before := allClusterIDs(t, a)
	segsBefore := a.c.Stats().Segments

	const target = 32 << 10
	opts := tierOpts(target)
	n := mergeUntilSettled(t, a, opts)
	if n == 0 {
		t.Fatal("the size tier merged nothing below the count trigger")
	}
	after := a.c.Stats().Segments
	if after*3 > segsBefore {
		t.Fatalf("segments %d -> %d: want at least a 3x reduction", segsBefore, after)
	}
	sealed := policySegments(t, a)
	newest := newestSealedSegments(t, a, opts.KeepRecent)
	keep := map[*segment]bool{}
	for _, s := range newest {
		keep[s] = true
	}
	small := 0
	for _, s := range sealed {
		if int64(s.used) > target+target/2+(8<<10) {
			t.Errorf("merged segment holds %d bytes, past 1.5x the %d target", s.used, target)
		}
		if int64(s.used) < target/2 && !keep[s] {
			small++
		}
	}
	// What stays undersized outside KeepRecent is the open run at the boundary (under one
	// target's worth) plus the open segment.
	if small*4<<10 > target+(8<<10) {
		t.Errorf("%d undersized segments left outside KeepRecent: more than one open run", small)
	}
	if a.MergePass(opts) != 0 {
		t.Error("a settled archive merged again: the tier is re-merging its own output")
	}
	if got := allClusterIDs(t, a); !equalIDs(got, before) {
		t.Fatalf("records changed: %d, want %d", len(got), len(before))
	}
	a.Close()

	a2, err := OpenArchive(ArchiveOptions{Dir: dir, SegmentSize: 1 << 12})
	if err != nil {
		t.Fatal(err)
	}
	defer a2.Close()
	if got := allClusterIDs(t, a2); !equalIDs(got, before) {
		t.Errorf("after reopen: %d records, want %d", len(got), len(before))
	}
	t.Logf("segments %d -> %d in %d merges", segsBefore, after, n)
}

// TestMergeTierLeavesTheTailAlone pins the tier's two waits: the newest KeepRecent segments are
// never consumed, and a run that reaches the KeepRecent boundary below the target is not merged
// -- doing so would produce an undersized segment the next pass merges again, rewriting the same
// bytes once per seal.
func TestMergeTierLeavesTheTailAlone(t *testing.T) {
	t.Parallel()
	if !mmapSupported {
		t.Skip("persistence is unix-only")
	}
	t.Run("open run waits", func(t *testing.T) {
		a := buildMergeArchive(t, t.TempDir(), 500)
		defer a.Close()
		// The whole archive is a few tens of KiB, under one target's worth.
		if n := a.MergePass(tierOpts(1 << 20)); n != 0 {
			t.Errorf("merged %d runs though no run can reach the target", n)
		}
	})
	t.Run("keeps the newest segments", func(t *testing.T) {
		a := buildMergeArchive(t, t.TempDir(), 4000)
		defer a.Close()
		opts := tierOpts(16 << 10)
		opts.KeepRecent = 5
		newest := newestSealedSegments(t, a, opts.KeepRecent)
		if mergeUntilSettled(t, a, opts) == 0 {
			t.Fatal("no merges ran")
		}
		live := map[*segment]bool{}
		for _, s := range policySegments(t, a) {
			live[s] = true
		}
		for i, s := range newest {
			if !live[s] {
				t.Errorf("newest sealed segment %d was merged away despite KeepRecent", i)
			}
		}
	})
	t.Run("off when negative", func(t *testing.T) {
		a := buildMergeArchive(t, t.TempDir(), 4000)
		defer a.Close()
		if n := a.MergePass(tierOpts(-1)); n != 0 {
			t.Errorf("merged %d runs with the size tier off and the count trigger unreached", n)
		}
	})
}

// TestMergeTierSkipsRefusedSegments pins that a segment a merge failed on does not stop merging
// behind it. The tier works oldest first, so without the mark the failed segment heads the oldest
// run on every pass and nothing after it is ever merged.
func TestMergeTierSkipsRefusedSegments(t *testing.T) {
	t.Parallel()
	if !mmapSupported {
		t.Skip("persistence is unix-only")
	}
	a := buildMergeArchive(t, t.TempDir(), 4000)
	defer a.Close()
	before := allClusterIDs(t, a)
	oldest := sealedRun(t, a, 1)[0]
	oldest.mergeRefused.Store(true)
	if mergeUntilSettled(t, a, tierOpts(32<<10)) == 0 {
		t.Fatal("no merges ran past the refused segment")
	}
	found := false
	for _, s := range policySegments(t, a) {
		if s == oldest {
			found = true
		}
	}
	if !found {
		t.Error("the refused segment was merged")
	}
	if got := allClusterIDs(t, a); !equalIDs(got, before) {
		t.Fatalf("records changed: %d, want %d", len(got), len(before))
	}
}

// TestMergeTierTargetFollowsRetention pins the retention cap: a size-capped archive's target is
// at most 1/retentionGranularity of its byte cap, so rotation drops a small share at a time, and
// the tier is off when that leaves less than minTierSeals seals to merge toward.
func TestMergeTierTargetFollowsRetention(t *testing.T) {
	t.Parallel()
	if !mmapSupported {
		t.Skip("persistence is unix-only")
	}
	t.Run("capped", func(t *testing.T) {
		a := buildMergeArchive(t, t.TempDir(), 4000)
		defer a.Close()
		const maxBytes = 32 * (24 << 10) // a 24 KiB target, under the 1 MiB asked for
		a.SetRetention(Retention{MaxBytes: maxBytes})
		if mergeUntilSettled(t, a, tierOpts(1<<20)) == 0 {
			t.Fatal("no merges ran under the retention-capped target")
		}
		for _, s := range policySegments(t, a) {
			if s.used > 24<<10+12<<10+4<<10 {
				t.Errorf("segment holds %d bytes, past 1.5x the retention-capped 24 KiB target", s.used)
			}
		}
	})
	t.Run("off below minTierSeals", func(t *testing.T) {
		a := buildMergeArchive(t, t.TempDir(), 4000)
		defer a.Close()
		// MaxBytes/32 is three 4 KiB seals: too little to be worth merging toward.
		a.SetRetention(Retention{MaxBytes: 32 * (3 << 12)})
		if n := a.MergePass(tierOpts(1 << 20)); n != 0 {
			t.Errorf("merged %d runs though the retention cap leaves the tier under %d seals", n, minTierSeals)
		}
	})
}

// TestMergeTierByteBudget pins that the tier stops on bytes, as the count guard does: a
// catch-up over a large backlog is worked down over several passes rather than in one stall.
func TestMergeTierByteBudget(t *testing.T) {
	t.Parallel()
	if !mmapSupported {
		t.Skip("persistence is unix-only")
	}
	a := buildMergeArchive(t, t.TempDir(), 4000)
	defer a.Close()
	opts := tierOpts(16 << 10)
	opts.MaxBytesPerPass = 48 << 10
	n := a.MergePass(opts)
	if n == 0 {
		t.Fatal("no merges ran")
	}
	// MergedBytes is process-wide and other tests merge in parallel, so bound the merge count
	// rather than the byte delta: three 16 KiB runs fit the budget, a fourth does not.
	if n > 3 {
		t.Errorf("pass did %d merges of ~16 KiB against a 48 KiB budget", n)
	}
	if a.MergePass(opts) == 0 {
		t.Error("the next pass found nothing: the budget stopped the backlog for good")
	}
}

// TestColumnarizePassByteBound pins the byte bound beside the columnarize pass's segment budget.
// Merged segments are many seals' worth each, so 64 of them is no longer a short pass; the bound
// stops it on bytes, always admitting at least one segment.
func TestColumnarizePassByteBound(t *testing.T) {
	t.Parallel()
	if !mmapSupported {
		t.Skip("persistence is unix-only")
	}
	a, err := CreateArchive(ArchiveOptions{Dir: t.TempDir(), SegmentSize: 1 << 14, GroupSchemaCount: -1})
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	a.c.colSealMode.Store(int32(colSealOff)) // leave every segment for the backlog pass
	for i := range 3000 {
		if err = a.Append(colsealAd(t, i)); err != nil {
			t.Fatal(err)
		}
	}
	installFixtureSchema(t, a.c)
	sealed, col := colsealCensus(a.c)
	if sealed < 8 || col != 0 {
		t.Fatalf("setup: %d sealed, %d already columnar", sealed, col)
	}
	a.c.colPassBytes = 1
	if n := a.c.ColumnarizeSealed(); n != 1 {
		t.Errorf("a 1-byte bound converted %d segments, want exactly 1", n)
	}
	a.c.colPassBytes = 3 << 14 // three seals' worth: the pass stops once it has read that much
	if n := a.c.ColumnarizeSealed(); n < 1 || n > 4 {
		t.Errorf("a three-seal bound converted %d segments", n)
	}
	a.c.colPassBytes = 0
	a.c.ColumnarizeSealed()
	if s, c := colsealCensus(a.c); c != s {
		t.Errorf("the default bound left %d of %d segments row-form", s-c, s)
	}
}
