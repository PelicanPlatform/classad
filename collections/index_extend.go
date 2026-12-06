package collections

import (
	"maps"
	"math"
	"slices"
	"sync/atomic"

	"github.com/RoaringBitmap/roaring/v2"
)

// KEEPING A WRITABLE SEGMENT'S INDEX CURRENT.
//
// An index covers its segment's records up to the point it was built, and a read walks the rest
// in full. On a mutable table that rest is never small for long: Reindex runs at open, after a
// compaction and when the index configuration changes, so every record written in between --
// the newest version of every key that has changed since -- sits in an uncovered tail of the
// shard's write target, or of a segment that has since filled and rotated. Every indexed read
// walks all of it, whatever its probes, and on a delta-record store each record it walks is a
// delta, rebuilt by merging the key's version chain. A queue mirror with a few thousand updates
// since its last compaction paid that for every lookup, including one the postings prove empty.
//
// An append log has the same tail for a different reason. Its indexes are built at a SEAL
// (Archive.afterAppend reindexes once the seal counter moves), and a seal also opens the next
// active segment, so what that reindex covers of the new segment is the one record that did not
// fit in the old one. Everything appended until the next seal -- up to a whole segment, 8 MiB by
// default -- is uncovered tail, and every indexed read decompresses and matches all of it. The
// active segment also has no zone map, so it is not prunable either: a probe whose key every
// sealed segment's zone map rules out still pays the open segment in full, and what that costs
// depends only on how long ago the last seal happened.
//
// So the indexes of the segments a read walks are brought up to their current end. That costs one
// decode of each new record -- less than the walk it replaces costs for each one -- plus a
// re-summary of the segment's postings, and is paid once rather than by every read until the next
// Reindex or seal.
//
// WHO PAYS IT. It used to be the first indexed read after the writes, inside the request: on a
// production job-queue mirror that schedd-sync updates continuously, the catch-up was 29ms of a
// 59ms read. Now it is background work scheduled by the writes themselves (index_catchup_bg.go),
// run once the collection has been quiet for a short interval, or after a bounded delay on a
// table that is never quiet. A read extends synchronously only a tail too long to be worth
// walking (readCatchUpTail): one left by a burst the background has not reached yet, or by a
// collection whose background work has stopped for shutdown.
//
// Only the covered prefix moves. An index covers [0, upto) and the tail is walked (index.go), so
// a longer prefix is more selective and never a different answer -- which is why a read that
// arrives before the background work, and walks a tail it would have extended, is still correct.

// indexCatchUpBytes is the uncovered tail a segment may carry before its index is extended at all.
// Extending re-summarizes every posting of the segment, a cost that does not shrink with the tail,
// so a short tail is left to be walked rather than paying that for a few records.
const indexCatchUpBytes = 4 << 10

// readCatchUpBytes is the uncovered tail above which a read of a MUTABLE table extends a segment's
// index itself rather than walking the tail and leaving the extension to the background: below it,
// walking costs the read less than extending would. BenchmarkTailWalkVsExtend measured the
// break-even on a production-sized queue segment (3,500 jobs, delta records) between 16 KiB and
// 64 KiB: walking a 16 KiB tail added 0.5ms to a read against a 0.8ms extension, a 64 KiB one
// 1.6-2.1ms against 1.1ms (Apple M2 Pro, load average 13). Each delta in the tail is rebuilt from its key's version chain, which is what makes the
// walk dear. The threshold sits at the top of that range because the read's extension also
// serves every later read, but so would the background's, a few tens of milliseconds later.
//
// An append log has no such threshold (readCatchUpTail): its records are whole and its open
// segment is its only target, and the walk stayed far cheaper than the extension all the way to
// 4 MiB (0.9-1.1ms against 13ms), so a read never extends one.
const readCatchUpBytes = 64 << 10

// readCatchUpTail is the uncovered tail above which a read of c extends an index itself.
func (c *Collection) readCatchUpTail() int {
	switch {
	case c.catchUp.readTail > 0:
		return c.catchUp.readTail
	case c.appendOnly():
		return math.MaxInt
	}
	return readCatchUpBytes
}

// indexCatchUps counts segment indexes extended (or built) by any catch-up, read or background;
// readIndexCatchUps and bgIndexCatchUps split it by who paid.
var indexCatchUps, readIndexCatchUps, bgIndexCatchUps atomic.Int64

// IndexCatchUps reports how many segment indexes have been brought up to their segment's end,
// by a read or by background catch-up.
func IndexCatchUps() int64 { return indexCatchUps.Load() }

// ReadIndexCatchUps reports how many of IndexCatchUps a read paid for synchronously: a tail longer
// than the read threshold that the background had not reached. Steadily rising, it says background
// catch-up is not keeping up with the writes (or has stopped); the read's PhaseIndexCatchUp says
// what each one cost.
func ReadIndexCatchUps() int64 { return readIndexCatchUps.Load() }

// BackgroundIndexCatchUps reports how many of IndexCatchUps background catch-up did, off any
// request's path.
func BackgroundIndexCatchUps() int64 { return bgIndexCatchUps.Load() }

// catchUpIndexes is the read path's catch-up: it extends, synchronously, the index of every
// segment whose uncovered tail exceeds readCatchUpTail, and leaves a shorter tail to be walked.
// A tail between indexCatchUpBytes and that is handed to the background (it was
// normally scheduled already, by the write that grew it; this covers the cases where it was not,
// or where the background found reindexMu busy).
func (c *Collection) catchUpIndexes() {
	n, left := c.catchUpIndexesOver(c.readCatchUpTail(), false)
	if n > 0 {
		readIndexCatchUps.Add(n)
		c.catchUp.readExtended.Add(n)
	}
	if left {
		c.kickCatchUp()
	}
}

// catchUpIndexesOver extends the index of every segment that is not sealed to an immutable
// sidecar and has more than minTail past its index (minTail is never below indexCatchUpBytes).
// It returns how many it extended, and whether it left any segment more than indexCatchUpBytes
// behind: one under minTail, one it found reindexMu busy for, or one a background pass abandoned
// for shutdown.
//
// It keeps current what a Reindex built; it does not stand in for one. A segment indexed under an
// older configuration is left alone (adding an index is followed by the caller's Reindex, on the
// caller's schedule), and a segment with no index at all is indexed only in a shard that holds an
// index under the current configuration -- the write target a rotation opened after the last
// Reindex -- so a store nobody has asked to index stays unindexed.
//
// An append-only shard is held to be indexed whatever its segments currently carry, because it
// has already asked: a collection with any index configured indexes every segment of an append
// log as it seals, without a caller scheduling anything. Waiting for a segment to seal before its
// successor becomes eligible would leave the first segment of a new archive -- the only one a
// young archive has -- walked in full by every read.
//
// Its one unsealed segment is the only target it can offer. Sealed segments carry their index in
// an immutable sidecar, which is skipped below, and an append log never supersedes a record, so
// the bytes below the snapshotted write cursor are immutable while the build reads them off-lock.
//
// reindexMu is taken per segment, and only with TryLock, so neither a read nor the background
// ever waits behind a Reindex, and a Reindex (an archive's eager one at a seal runs on the
// appending goroutine) waits at most for one segment's extension. A segment that finds it busy
// is walked by reads exactly as it was before this existed.
//
// background makes it check, between segments, for StopMaintenance and Close, so a pass in flight
// does not hold up a shutdown for more than the one extension it is in.
func (c *Collection) catchUpIndexesOver(minTail int, background bool) (extended int64, left bool) {
	spec := c.spec.Load()
	if !spec.any() {
		return 0, false
	}
	appendOnly := c.appendOnly()
	type target struct {
		seg     *segment
		used    int
		indexed bool // the shard holds an index under spec
	}
	var tgts []target
	var visits int64
	defer func() { c.catchUp.segVisits.Add(visits) }()
	for _, sh := range c.shards {
		sh.mu.RLock()
		// indexed is worked out only for a candidate with no index at all, which is rare (a
		// write target a rotation opened after the last Reindex): the walk it needs stops at the
		// first indexed segment, but is still a walk.
		indexed, known := appendOnly, appendOnly
		for _, seg := range sh.catchUpCandidates(&visits) {
			if seg.used == 0 || seg.msidx.Load() != nil || int(seg.id) >= len(sh.segs) || sh.segs[seg.id] != seg {
				continue // sealed to its sidecar, or no longer in the shard, since the list was built
			}
			cur := seg.idx.Load()
			if cur == nil && !known {
				indexed, known = sh.indexedUnder(spec), true
			}
			if !catchUpDue(cur, seg.used, spec, indexed, indexCatchUpBytes) {
				continue
			}
			if !catchUpDue(cur, seg.used, spec, indexed, minTail) {
				left = true // due, but short enough for this caller to walk
				continue
			}
			seg.pin()
			tgts = append(tgts, target{seg: seg, used: seg.used, indexed: indexed})
		}
		sh.mu.RUnlock()
	}
	if len(tgts) == 0 {
		return 0, left
	}
	defer func() {
		for _, t := range tgts {
			t.seg.unpin()
		}
	}()
	for _, t := range tgts {
		if background && (c.maintStopping() || c.gate.isClosed()) {
			return extended, true
		}
		if !c.reindexMu.TryLock() {
			return extended, true
		}
		// Re-read under reindexMu: a Reindex that finished while the targets were gathered may
		// have built this already, and the configuration may have moved under it.
		spec = c.spec.Load()
		if spec.any() && t.seg.msidx.Load() == nil { // sealed to its sidecar meanwhile: that index is final
			if cur := t.seg.idx.Load(); catchUpDue(cur, t.used, spec, t.indexed, indexCatchUpBytes) {
				t.seg.idx.Store(extendSegIndex(c, t.seg, cur, t.used, spec))
				indexCatchUps.Add(1)
				extended++
			}
		}
		c.reindexMu.Unlock()
	}
	return extended, left
}

// catchUpCands is a shard's list of index catch-up candidates: every segment of segs that had no
// sealed sidecar (msidx) when the list was built, which is all catch-up ever extends.
type catchUpCands struct {
	segs []*segment
}

// catchUpCandidates returns the segments of the shard that may lack a sealed sidecar, so catch-up
// examines those and not every segment. Caller holds the shard lock (read is enough).
//
// It is a superset, never a subset, of what catch-up needs, which is what makes a cache of it
// safe. A segment gains a sealed sidecar but never loses one (msidx is only ever stored non-nil),
// so the list's members can only drop out of the set it stands for, and the caller re-checks
// msidx on each. Anything that ADDS to the set -- a segment appended or put in a slot -- is a
// store into segs, and every such store is followed by segsChanged, which drops the list so the
// next call rebuilds it; segs is only stored to under the write lock, so no rebuild under the read
// lock can straddle one. So do removals: a segment taken out of segs may be retired and unmapped, and
// must not be pinned from a stale list (the caller also checks it still holds its slot).
//
// On an append log the list is the active segment, plus a just-sealed one until its sidecar is
// written; on a mutable table, the write target plus any rotated segment awaiting Reindex. The
// rebuild walks every segment, but only once per change to segs -- a rotation, compaction, merge
// or rewrite -- not once per read.
//
// visits, when not nil, is credited with every segment the call examines: the list's length, plus
// every segment of the shard when it rebuilds.
func (sh *shard) catchUpCandidates(visits *int64) []*segment {
	if cc := sh.cuCands.Load(); cc != nil {
		if visits != nil {
			*visits += int64(len(cc.segs))
		}
		return cc.segs
	}
	if visits != nil {
		*visits += int64(len(sh.segs))
	}
	var segs []*segment
	for _, seg := range sh.segs {
		if seg != nil && seg.msidx.Load() == nil {
			segs = append(segs, seg)
		}
	}
	// Two readers may both rebuild under the read lock; both lists are right, since segs cannot
	// change while either holds it.
	sh.cuCands.Store(&catchUpCands{segs: segs})
	return segs
}

// segsChanged records a store into segs, dropping the catch-up candidate list. Every store must
// call it: see catchUpCandidates. Caller holds the write lock, or owns the shard (Open, before it
// is shared). Dropping it at once, rather than at the next read, also keeps a stale list from
// holding retired segments reachable.
func (sh *shard) segsChanged() { sh.cuCands.Store(nil) }

// indexedUnder reports whether any segment of the shard carries an index (sealed or not) under
// spec. Caller holds the shard lock. It stops at the first one, which in an indexed shard is
// almost always the first segment.
func (sh *shard) indexedUnder(spec *indexSpec) bool {
	for _, seg := range sh.segs {
		if seg == nil {
			continue
		}
		if mm := seg.msidx.Load(); mm != nil && mm.specGen == spec.gen {
			return true
		}
		if si := seg.idx.Load(); si != nil && si.specGen == spec.gen {
			return true
		}
	}
	return false
}

// catchUpDue reports whether a segment with used bytes and index cur (nil: none) is more than
// minTail past cur. A segment with no index qualifies only in a shard that is indexed under spec
// (indexed); one indexed under another configuration never does.
func catchUpDue(cur *segIndex, used int, spec *indexSpec, indexed bool, minTail int) bool {
	switch {
	case cur == nil:
		return indexed && used > minTail
	case cur.specGen != spec.gen:
		return false
	}
	return used-int(cur.upto) > minTail
}

// extendSegIndex returns seg's index over [0, upto), built from base -- its index over a prefix --
// plus the records base does not cover. The result is exactly what buildSegIndex(c, seg, upto,
// spec) returns; only the work differs. A base that is nil, built under another configuration, or
// longer than upto is no help, and the index is built afresh.
//
// base is published and may be in use by a concurrent read, so nothing of it is modified: a
// posting the new records extend is replaced by a union, and one they do not touch is shared.
func extendSegIndex(c *Collection, seg *segment, base *segIndex, upto int, spec *indexSpec) *segIndex {
	if base == nil || base.specGen != spec.gen || int(base.upto) > upto {
		return buildSegIndex(c, seg, upto, spec)
	}
	if int(base.upto) == upto {
		return base
	}
	si := indexSegRange(c, seg, int(base.upto), upto, spec)
	si.all = roaring.Or(base.all, si.all)
	vals := make(map[uint32][]float64, len(si.val))
	for id, np := range si.cat {
		bp := base.cat[id]
		if bp == nil {
			return buildSegIndex(c, seg, upto, spec) // cannot happen under one spec gen; never guess
		}
		// finalizeExact folded each case-uniform bucket's spelling into exactCase and dropped its
		// bitmap. Undo that for base, so the merged index finalizes over every spelling exactly as
		// a fresh build does: a bucket the new records give a second spelling becomes mixed.
		exact := maps.Clone(bp.exact)
		if exact == nil {
			exact = map[string]*roaring.Bitmap{}
		}
		for f, ec := range bp.exactCase {
			if ec == "" {
				ec = f
			}
			exact[ec] = bp.post[f]
		}
		np.post = mergePostings(bp.post, np.post)
		np.exact = mergePostings(exact, np.exact)
		np.exc = roaring.Or(bp.exc, np.exc)
		np.posted = roaring.Or(bp.posted, np.posted)
	}
	for id, np := range si.val {
		bp := base.val[id]
		if bp == nil {
			return buildSegIndex(c, seg, upto, spec)
		}
		var added []float64 // values the new records introduce, which base's order lacks
		for k := range np.post {
			if bp.post[k] == nil {
				added = append(added, k)
			}
		}
		np.post = mergePostings(bp.post, np.post)
		np.exc = roaring.Or(bp.exc, np.exc)
		np.posted = roaring.Or(bp.posted, np.posted)
		vals[id] = mergeSorted(bp.sortedKeys, added)
	}
	for key, np := range si.comp {
		bp := base.comp[key]
		if bp == nil {
			return buildSegIndex(c, seg, upto, spec)
		}
		np.post = mergePostings(bp.post, np.post)
		np.exc = roaring.Or(bp.exc, np.exc)
	}
	for key, np := range si.text {
		bp := base.text[key]
		if bp == nil {
			return buildSegIndex(c, seg, upto, spec)
		}
		np.post = mergePostings(bp.post, np.post)
		np.exc = roaring.Or(bp.exc, np.exc)
	}
	for _, cp := range si.cat {
		cp.finalizeExact()
		cp.finishStats()
	}
	for _, cp := range si.comp {
		cp.finishStats()
	}
	for _, tp := range si.text {
		tp.finish()
	}
	for id, vp := range si.val {
		vp.finishStatsSorted(vals[id])
	}
	return si
}

// mergePostings returns base with add's postings merged in, as a new map: a key in both gets a new
// bitmap holding the union, a key in only one keeps that bitmap. Neither input is modified (add's
// bitmaps are carried over, so add must not be used afterwards).
//
// A key in both keeps base's spelling of it, as a build that met base's records first would have:
// for a value index -0 and +0 are one key, and assigning through add's spelling would replace it.
func mergePostings[K comparable](base, add map[K]*roaring.Bitmap) map[K]*roaring.Bitmap {
	out := make(map[K]*roaring.Bitmap, len(base)+len(add))
	for k, bm := range base {
		if a := add[k]; a != nil {
			bm = roaring.Or(bm, a)
		}
		out[k] = bm
	}
	for k, bm := range add {
		if base[k] == nil {
			out[k] = bm
		}
	}
	return out
}

// mergeSorted returns the ascending union of sorted, which is ascending, and added, which holds
// values sorted does not, in any order. Neither input is modified.
func mergeSorted(sorted, added []float64) []float64 {
	slices.Sort(added)
	out := make([]float64, 0, len(sorted)+len(added))
	i, j := 0, 0
	for i < len(sorted) && j < len(added) {
		if added[j] < sorted[i] {
			out = append(out, added[j])
			j++
		} else {
			out = append(out, sorted[i])
			i++
		}
	}
	out = append(out, sorted[i:]...)
	return append(out, added[j:]...)
}
