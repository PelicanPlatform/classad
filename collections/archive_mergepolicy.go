package collections

import "time"

// Which segments to merge.
//
// The mechanism (mergeSegments) collapses an adjacent run; this decides which runs. Two rules
// answer to two different costs, and both run in every pass.
//
// The SIZE TIER answers to per-segment cost. Opening an archive, planning a query over it and
// probing it for a key all do work per segment -- a trailer, a zone map, a Bloom filter, a page
// fault on cold storage -- so an archive of thousands of small segments pays that thousands of
// times whatever its byte size. The tier merges adjacent cold segments smaller than half of
// TargetSegmentBytes into one of about that size, on every pass, regardless of how many segments
// there are. Each byte is rewritten once to reach the tier, and a segment at or above half the
// target is left alone, so the rule settles: it never re-merges its own output.
//
// The COUNT GUARD answers to mappings -- every sealed segment is mmap'd at open and each queried
// sidecar adds a second, so a table costs about 2 mappings per segment against a process-wide
// vm.max_map_count (65530 by default, shared with every other table in the same database). It
// does nothing until the archive holds TriggerSegments and then merges down to TargetSegments,
// growing segments past the tier if it has to. With the tier running it is a backstop: an
// archive reaches it only past TargetSegments x TargetSegmentBytes (1 TiB at the defaults).
//
// Two shapes have to be respected at once, and they disagree:
//
//   - Fewer segments is better for mappings, and for open cost (recovery is O(segments)).
//   - Smaller segments are better for queries, because the OPEN segment is rescanned on
//     every index-resident query -- its size is a per-query cost, forever.
//
// Merging cold runs while leaving the newest segments alone satisfies both: the tail stays
// finely divided where queries land, and the body consolidates where only mappings care.
//
// Run size is driven by BYTES, not by a fixed fan-in. Segments are not uniformly full -- a
// seal can land early, and a resealed segment is sized exactly to its contents -- so "merge 8
// at a time" produces wildly different results depending on how full they happen to be. The
// count guard derives its run size from its goal: to land at TargetSegments, the average
// segment has to be about total/TargetSegments, so runs grow toward that (clamped).

// MergeOptions tunes a merge pass. The zero value is usable: it fills in the defaults below.
type MergeOptions struct {
	// TargetSegmentBytes is the size tier's target. Adjacent cold segments each smaller than
	// half of it are merged into one of about this size on every pass, however many segments
	// the archive holds. Default defaultTargetSegmentBytes; negative turns the size tier off,
	// leaving only the count guard below.
	//
	// It is also capped at 1/retentionGranularity of the archive's Retention.MaxBytes, so a
	// size rotation still drops a small share of the archive at a time, and the tier is off
	// when that cap leaves less than minTierSeals seals' worth to merge into.
	TargetSegmentBytes int64
	// TargetSegments is the LOW watermark: once a pass starts it merges until the archive
	// is at or below this. Default defaultTargetSegments.
	TargetSegments int
	// TriggerSegments is the HIGH watermark: a pass does nothing until the archive reaches
	// it. The gap between the two is what stops the policy from merging a run on every pass
	// forever once it is sitting on the target -- rewriting data continuously to hold a line
	// that does not need holding to the segment. Default: TargetSegments plus a quarter.
	TriggerSegments int
	// MaxSegmentBytes caps a merged segment. Segment offsets are uint32 throughout the
	// record and sidecar formats, so 4 GiB is a hard structural ceiling; the default stays
	// well under it. A run stops before exceeding this.
	MaxSegmentBytes int64
	// MinMergeBytes is the smallest output the count guard aims for. A run below it is still
	// merged if it is the best available -- reducing the count is the point -- but the policy
	// prefers to keep accumulating.
	MinMergeBytes int64
	// MaxRun bounds how many segments one merge consumes, so a single merge's work and
	// memory stay predictable however small the segments are.
	MaxRun int
	// KeepRecent leaves the newest sealed segments untouched, keeping the hot end of the
	// archive finely divided (and away from the open segment the writer is appending to).
	KeepRecent int
	// MaxMerges bounds one pass, so maintenance stays interruptible and a large backlog is
	// worked down over several passes instead of one long stall.
	MaxMerges int
	// MaxBytesPerPass bounds the SOURCE bytes one pass rewrites. MaxMerges alone does not
	// bound the work, because a merge's cost is its inputs' size, not its count -- one pass
	// of large runs can move orders of magnitude more than another of the same length.
	//
	// This exists for the catch-up case: an archive that grew while merging was off has a
	// backlog measured in the size of the archive, and without a byte bound the first pass
	// would try to rewrite all of it at once. Steady state does not need it -- the size tier
	// merges about one target's worth per target's worth sealed -- so the default is sized to
	// cap one pass at a tolerable stall rather than to throttle.
	//
	// Bytes of a merge that FAILED count too: the work was spent, and a failing merge must
	// not let one pass attempt every run in the archive.
	//
	// Sustained RATE is the scheduler's job, not this: pace passes so the long-run average
	// stays within the byte budget the deployment allows.
	MaxBytesPerPass int64
}

const (
	// defaultTargetSegmentBytes is the size tier's target. 16 seals of the default 8 MiB
	// segment: large enough that per-segment costs (open, planning, Bloom probes) fall by an
	// order of magnitude or more, small enough that one merge's memory (its records are staged
	// before they are written) stays a few hundred MiB and a size rotation drops a small share
	// of a typical archive at a time. The newest KeepRecent segments stay at seal size, which
	// is where newest-first reads land.
	defaultTargetSegmentBytes = 128 << 20
	// retentionGranularity caps the tier's target at this fraction of Retention.MaxBytes, so
	// rotation never drops more than ~3% of a size-capped archive in one segment.
	retentionGranularity = 32
	// minTierSeals is the smallest target, in seals, the tier will merge toward. Below it the
	// archive is small enough that its segment count is not worth rewriting for.
	minTierSeals = 4
	// defaultTargetSegments is deliberately far below the mapping ceiling. At ~2 mappings
	// per segment this is ~16k for one table, leaving room for the other tables sharing the
	// process's vm.max_map_count.
	defaultTargetSegments  = 8192
	defaultMaxSegmentBytes = 1 << 30 // 1 GiB; the uint32 offset ceiling is 4 GiB
	defaultMinMergeBytes   = 64 << 20
	defaultMaxRun          = 64
	defaultKeepRecent      = 16
	defaultMaxMerges       = 64
	defaultMaxBytesPerPass = 4 << 30 // ~25s of merging at the measured throughput
)

func (o MergeOptions) withDefaults() MergeOptions {
	if o.TargetSegmentBytes == 0 {
		o.TargetSegmentBytes = defaultTargetSegmentBytes
	}
	if o.TargetSegments <= 0 {
		o.TargetSegments = defaultTargetSegments
	}
	if o.TriggerSegments <= o.TargetSegments {
		o.TriggerSegments = o.TargetSegments + o.TargetSegments/4
	}
	if o.MaxSegmentBytes <= 0 {
		o.MaxSegmentBytes = defaultMaxSegmentBytes
	}
	if o.MinMergeBytes <= 0 {
		o.MinMergeBytes = defaultMinMergeBytes
	}
	if o.MaxRun <= 1 {
		o.MaxRun = defaultMaxRun
	}
	if o.KeepRecent < 0 {
		o.KeepRecent = defaultKeepRecent
	}
	if o.MaxMerges <= 0 {
		o.MaxMerges = defaultMaxMerges
	}
	if o.MaxBytesPerPass <= 0 {
		o.MaxBytesPerPass = defaultMaxBytesPerPass
	}
	return o
}

// MergePass merges cold segment runs: undersized adjacent segments into ones of about
// opts.TargetSegmentBytes (the size tier), and, once the archive has reached
// opts.TriggerSegments, larger runs until it is at or below opts.TargetSegments (the count
// guard). It stops when nothing eligible remains, opts.MaxMerges merges have been done, or
// opts.MaxBytesPerPass source bytes have been rewritten. It returns the number of merges
// performed.
//
// When there is nothing to merge a pass is a walk over the segment list under a read lock,
// so it is safe to call often.
//
// Safe to call on a live archive: merges take the maintenance lock (so they never overlap a
// reseal or another pass), the writer's open segment is never a candidate, and an in-flight
// scan holding a source keeps its mapping alive through the usual pin/reap path.
func (a *Archive) MergePass(opts MergeOptions) int {
	return a.c.mergePass(opts.withDefaults())
}

// mergeYield is how long a merge pass leaves maintMu free between merges. It is longer than the
// seal-time columnarizer's TryLock poll (lockMaintUnlessStopping), which would otherwise never see
// the lock free: an Unlock immediately followed by a Lock hands it back to the pass.
const mergeYield = 10 * time.Millisecond

func (c *Collection) mergePass(opts MergeOptions) int {
	if !c.appendOnly() {
		return 0
	}
	c.maintMu.Lock()
	// The pass drops the lock between merges (yieldMaint below), so the unlock on the way out
	// has to know whether it still holds it.
	locked := true
	defer func() {
		if locked {
			c.maintMu.Unlock()
		}
	}()

	tier := c.tierTarget(opts)
	overCount := c.sealedSegmentCount() >= opts.TriggerSegments
	if tier <= 0 && !overCount {
		return 0 // no size tier, and below the high watermark: leave it alone
	}
	next := func(remaining int64) ([]*segment, bool) {
		if tier > 0 {
			if run, ok := c.nextTierRun(opts, tier); ok {
				return run, true
			}
		}
		if overCount {
			return c.nextMergeRun(opts, remaining)
		}
		return nil, false
	}
	// Found before the progress record is published, so a pass with nothing to do -- the
	// common case -- leaves no trace in the maintenance phase a scrape reports.
	run, ok := next(opts.MaxBytesPerPass)
	if !ok {
		return 0
	}
	// MaxMerges is the only up-front bound a merge pass has; how many runs it actually finds is
	// discovered a run at a time, so the total is the budget and Done is what has been merged.
	mp := c.beginMaint(MaintMerge, opts.MaxMerges)
	defer mp.finish()
	merges, attempts := 0, 0
	var moved int64
	for ok {
		var runBytes int64
		for _, s := range run {
			runBytes += int64(s.used)
		}
		// A run that would carry the pass past its byte budget waits for the next pass, unless
		// it is the first: a target larger than the budget must still make progress.
		if attempts > 0 && moved+runBytes > opts.MaxBytesPerPass {
			break
		}
		attempts++
		moved += runBytes
		if c.mergeSegments(c.shards[0], run) {
			merges++
			mp.step()
		} else {
			// A failed merge leaves its sources in place. Mark them so the next run is found
			// past them rather than on them again: a segment the reseal refuses (damaged
			// framing, a value that will not seal) would otherwise be the head of the oldest
			// run on every pass and stop all merging behind it. Process-local, so a restart
			// tries once more.
			for _, s := range run {
				s.mergeRefused.Store(true)
			}
		}
		// Between merges, never inside one: mergeSegments stages its output, publishes it and
		// retires the sources in a single critical section (the same crash-safe stage/marker/
		// rename protocol finishPendingMerges completes after a crash), so a pass that stops
		// here has either done a whole merge or none of it. The runs it did not reach are
		// untouched and are still eligible on the next pass.
		if attempts >= opts.MaxMerges || moved >= opts.MaxBytesPerPass || c.maintStopping() {
			break
		}
		// Let anything waiting on maintMu in between merges. One merge of small records runs for
		// seconds and a pass is up to MaxMerges of them, so holding the lock across the pass held
		// off retention, seal-time columnarizing and every other maintenance for all of it.
		// Whatever ran meanwhile may have dropped, rewritten or added segments, so the next run
		// is found afresh. The count guard's decision stands for the whole pass (it is the
		// hysteresis), but the size tier follows the retention now in force.
		c.maintMu.Unlock()
		locked = false
		time.Sleep(mergeYield)
		c.maintMu.Lock()
		locked = true
		if c.maintStopping() {
			break
		}
		tier = c.tierTarget(opts)
		run, ok = next(opts.MaxBytesPerPass - moved)
	}
	if merges > 0 {
		// The merged segments have no sidecar yet; build them so queries do not fall back
		// to scanning what they just consolidated.
		c.Reindex()
	}
	return merges
}

// tierTarget is the size tier's target for this archive, or 0 when the tier is off: switched
// off by the options, or capped by the archive's retention below what is worth merging toward.
// Caller holds maintMu, which guards c.ret.
func (c *Collection) tierTarget(opts MergeOptions) int64 {
	t := opts.TargetSegmentBytes
	if t <= 0 {
		return 0
	}
	t = min(t, opts.MaxSegmentBytes)
	if mb := c.ret.MaxBytes; mb > 0 {
		t = min(t, mb/retentionGranularity)
	}
	if seal := int64(c.shards[0].segSize); seal > 0 && t < minTierSeals*seal {
		return 0
	}
	return t
}

// nextTierRun picks the oldest adjacent run of undersized cold segments for the size tier, or
// ok=false when there is none ready.
//
// A segment is undersized below half the target. A run is a maximal stretch of adjacent
// undersized segments, cut where it reaches the target, MaxRun or MaxSegmentBytes, and it is
// merged when it is CLOSED: it reached the target, or it ended at a segment that is not
// undersized (so it cannot grow). A run that reaches the KeepRecent boundary below the target
// is OPEN and waits for more segments to age into it. Merging it now would produce an
// undersized segment that the next pass merges again, rewriting the same bytes once per seal.
//
// Members all being under half the target means the output lands between the target and one
// and a half times it, at or above half -- so the tier never picks its own output up again.
func (c *Collection) nextTierRun(opts MergeOptions, target int64) ([]*segment, bool) {
	sh := c.shards[0]
	sh.mu.RLock()
	defer sh.mu.RUnlock()

	var sealed []*segment
	for _, s := range sh.segs {
		if s != nil && s != sh.act && s.used > 0 {
			sealed = append(sealed, s)
		}
	}
	if len(sealed) <= opts.KeepRecent {
		return nil, false
	}
	eligible := sealed[:len(sealed)-opts.KeepRecent]
	small := target / 2

	var run []*segment
	var bytes int64
	for _, s := range eligible {
		sz := int64(s.used)
		if sz >= small || s.mergeRefused.Load() {
			// Not a candidate, so the run in front of it is closed.
			if len(run) >= 2 {
				return run, true
			}
			run, bytes = run[:0], 0
			continue
		}
		if len(run) > 0 && (bytes+sz > opts.MaxSegmentBytes || len(run) >= opts.MaxRun) {
			if len(run) >= 2 {
				return run, true // as large as it may get
			}
			run, bytes = run[:0], 0
		}
		run = append(run, s)
		bytes += sz
		if bytes >= target && len(run) >= 2 {
			return run, true
		}
	}
	return nil, false // nothing closed: an open run at the boundary waits for more to seal
}

// nextMergeRun picks the oldest adjacent run worth merging, or ok=false when the archive is
// already at or below target, or nothing eligible remains.
//
// Oldest-first is deliberate: the oldest data is the coldest, so merging it disturbs the
// fewest queries and the page cache least, and it produces the size gradient the two
// competing constraints want -- large at the tail of the archive, small at its head.
// remaining is what is left of the pass's byte budget; a run is capped by it as well as by
// MaxSegmentBytes, so a pass overshoots its budget by at most the last segment it adds rather
// than by a whole run -- which, with a large target, can be the entire archive.
func (c *Collection) nextMergeRun(opts MergeOptions, remaining int64) ([]*segment, bool) {
	sh := c.shards[0]
	sh.mu.RLock()
	defer sh.mu.RUnlock()

	// Sealed segments in append order (id order), excluding the open segment.
	var sealed []*segment
	var total int64
	for _, s := range sh.segs {
		if s == nil || s == sh.act || s.used == 0 {
			continue
		}
		sealed = append(sealed, s)
		total += int64(s.used)
	}
	if len(sealed) <= opts.TargetSegments {
		return nil, false
	}
	// Leave the newest KeepRecent alone: that is where queries land, and where the size of
	// a segment is a per-query cost rather than just a mapping.
	eligible := sealed
	if opts.KeepRecent < len(eligible) {
		eligible = eligible[:len(eligible)-opts.KeepRecent]
	} else {
		return nil, false
	}
	if len(eligible) < 2 {
		return nil, false
	}

	// Size runs from the goal: landing at TargetSegments means an average segment of about
	// total/TargetSegments, so grow toward that rather than toward a configured constant.
	want := total / int64(opts.TargetSegments)
	if want < opts.MinMergeBytes {
		want = opts.MinMergeBytes
	}
	if want > opts.MaxSegmentBytes {
		want = opts.MaxSegmentBytes
	}

	sizeCap := opts.MaxSegmentBytes
	if remaining > 0 && remaining < sizeCap {
		sizeCap = remaining
	}
	if want > sizeCap {
		want = sizeCap
	}

	var run []*segment
	var bytes int64
	for _, s := range eligible {
		sz := int64(s.used)
		// Skip past segments that are already at the target size. Without this the run
		// always restarts on the segment the previous pass just produced, growing it by one
		// small neighbour at a time: a merge per segment, and the big segment rewritten
		// every time -- quadratic in bytes moved, for a result the first merge nearly had.
		if len(run) == 0 && sz >= want {
			continue
		}
		if s.mergeRefused.Load() {
			if len(run) >= 2 {
				break
			}
			run, bytes = run[:0], 0
			continue
		}
		if len(run) > 0 && (bytes+sz > sizeCap || len(run) >= opts.MaxRun) {
			break // this run is as large as it may get
		}
		run = append(run, s)
		bytes += sz
		if bytes >= want && len(run) >= 2 {
			break
		}
	}
	if len(run) < 2 {
		return nil, false // a single segment already at the size cap: nothing to do here
	}
	return run, true
}

// sealedSegmentCount counts the segments a merge pass could act on: sealed, non-empty, and
// not the open append target.
func (c *Collection) sealedSegmentCount() int {
	sh := c.shards[0]
	sh.mu.RLock()
	defer sh.mu.RUnlock()
	n := 0
	for _, s := range sh.segs {
		if s != nil && s != sh.act && s.used > 0 {
			n++
		}
	}
	return n
}
