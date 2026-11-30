package collections

import (
	"slices"
	"sync"
	"sync/atomic"
	"time"
)

// Columnarizing a segment when it seals.
//
// A segment that seals while a schema is committed already has everything columnarizing needs: the
// schema is known, the segment is immutable, and nothing about it will change before the next
// maintenance pass. Waiting for that pass cost twice over. Every new segment was written twice (seal,
// then rewrite), and it waited behind the whole backlog -- the budgeted pass worked oldest first, so a
// time-bounded query, which reads the newest segments, landed on exactly the ones still in row form.
//
// So the segment is handed to a background worker the moment it seals. The worker is the same rewrite
// the maintenance pass runs (columnarizeSealedSegment), under the same maintMu, one segment at a time.
// It is a background step rather than part of the seal because the seal happens under the shard WRITE
// lock inside a commit, and a segment's worth of decompress-split-recompress there would stall every
// writer of the shard; even run off the lock on the committing goroutine it puts the whole rewrite on
// one unlucky write, and waits behind maintMu, which a retrain or a merge holds for minutes.
//
// Nothing about the queue is persistent, and nothing needs to be. A segment the worker did not reach --
// a crash, a Close, StopMaintenance -- is an ordinary row-form sealed segment, exactly what every
// segment was before this existed, and the budgeted backlog pass (newest first) picks it up.
//
// What the worker does NOT do is reindex the collection. columnarizeSealed calls
// reindexAfterCompaction once per pass; once per seal that would be a whole-collection Reindex on
// every seal, which is the shape of the quadratic eviction walk classad #741 removed. The rewrite
// already gives the new segment everything a reindex would: its key index and Bloom inputs
// (columnarizeSegment), the directory eviction of its keys in the swap's critical section
// (columnarizeSealedSegment's postSwap), and its sidecar with the key, attribute, zone and profile
// sections (persistColumnarizedSidecar). An in-memory collection has no sidecar, so the attribute index
// is built here directly (colSealIndexRAM).

// colSealItem is one just-sealed segment waiting for the worker.
type colSealItem struct {
	sh  *shard
	seg *segment
}

// colSealWorker is the per-collection seal-time columnarization queue and the goroutine draining it.
// The goroutine exists only while there is work: it is started by the first enqueue and exits when the
// queue is empty, so an idle collection holds no goroutine.
type colSealWorker struct {
	mu      sync.Mutex
	q       []colSealItem
	running bool
	closed  bool
	done    chan struct{} // closed when the running goroutine exits
}

// colSealModeT selects how seal-time columnarization runs (Collection.colSealMode). A test seam:
// production leaves it colSealBackground. colSealInline runs the rewrite on the committing goroutine
// (the alternative this design was measured against), and colSealOff disables it, which is how a test
// builds the reference store a differential compares against and how a benchmark measures the
// "before" arm. Per collection, so a differential can hold both arms open at once.
type colSealModeT int32

const (
	colSealBackground colSealModeT = iota
	colSealInline
	colSealOff
)

// colSealConvertHook is a test seam: called by the worker just before it rewrites seg, with maintMu
// held. A test blocks here to hold a sealed segment in the window between seal and conversion.
// Production leaves it nil.
var colSealConvertHook func(seg *segment)

// Seal-time columnarization counters.
var (
	colSealConverted atomic.Int64 // segments rewritten by the worker
	colSealFailed    atomic.Int64 // rewrites refused (the segment keeps its row form and gets a sidecar block)
	colSealSkipped   atomic.Int64 // queued segments retired, stopped or disabled before the worker reached them
)

// ColumnarizedAtSeal reports how many segments have been columnarized by the seal-time worker, how many
// it attempted and could not rewrite, and how many it was handed but did not reach (retired first,
// collection stopping, or the rewrite disabled meanwhile).
func ColumnarizedAtSeal() (converted, failed, skipped int64) {
	return colSealConverted.Load(), colSealFailed.Load(), colSealSkipped.Load()
}

// colSealEnabled reports whether a segment sealing now should be columnarized right away: a schema
// with fields is committed and the rewrite is not disabled. With either missing, a seal behaves
// exactly as it did before seal-time columnarization existed.
func (c *Collection) colSealEnabled() bool {
	if colSealModeT(c.colSealMode.Load()) == colSealOff || c.columnarBudget() <= 0 {
		return false
	}
	st := c.schemaScan.Load()
	return st != nil && st.schema != nil && len(st.schema.fields) > 0
}

// columnarizeAtSeal is the post-commit hook: it hands every segment the commit sealed to the worker.
// One atomic load per shard for a commit that sealed nothing, which is almost all of them.
//
// It runs after collapseSealedChains on the same goroutine, so in delta mode the collapse that the seal
// scheduled has already written its whole records and the sealed segment holds no live delta -- the
// invariant every rewrite of a sealed segment rests on. A shard whose collapse has not run (another
// goroutine holds the collapse, or this commit lost the CAS) is left flagged for the next commit's
// hook rather than handed over early.
//
// An archive that interns at seal is driven from Archive.afterAppend instead, after the interning:
// columnarizing first would hand InternSealed a segment it then reseals back to row form.
func (c *Collection) columnarizeAtSeal() {
	if c.internAtSeal && c.inline && c.appendOnly() {
		return // Archive.afterAppend calls columnarizeAtSealNow once the segment is interned
	}
	c.columnarizeAtSealNow()
}

// columnarizeAtSealNow is columnarizeAtSeal without the intern-at-seal deferral.
func (c *Collection) columnarizeAtSealNow() {
	pending := false
	for _, sh := range c.shards {
		if sh.colSealPending.Load() {
			pending = true
			break
		}
	}
	if !pending {
		return
	}
	enabled := c.colSealEnabled()
	collapsing := c.deltaRead && c.collapsing.Load()
	var items []colSealItem
	for _, sh := range c.shards {
		if !sh.colSealPending.Load() {
			continue
		}
		if enabled && c.deltaRead && (collapsing || sh.sealedPending.Load()) {
			continue // collapse still owed: see the doc comment
		}
		sh.colSealPending.Store(false)
		sh.mu.Lock()
		q := sh.colSealQ
		sh.colSealQ = nil
		if enabled {
			for _, seg := range q {
				// Only a segment still in the shard: one retired since it sealed (a compaction, a
				// rotation) is gone, and its pointer is all that is left of it.
				if seg == nil || seg == sh.act || seg.used == 0 || seg.columnarized() || !slices.Contains(sh.segs, seg) {
					continue
				}
				// A segment InternSealed will still transcode (its interning failed, or has not
				// run) is left to it: interning reseals a segment without a dictionary into row
				// form, so columnarizing it first would be undone.
				if c.awaitsIntern(seg) {
					continue
				}
				// Marked under the same lock that admits it, so a Reindex sealing this segment's
				// sidecar from here on declines to build a columnar block for it (colBlobForSeg): the
				// rewrite is about to make that block redundant.
				seg.colPending.Store(true)
				items = append(items, colSealItem{sh: sh, seg: seg})
			}
		}
		sh.mu.Unlock()
	}
	if len(items) == 0 {
		return
	}
	if colSealModeT(c.colSealMode.Load()) == colSealInline {
		c.colSealConvert(items)
		return
	}
	w := &c.colSeal
	w.mu.Lock()
	if w.closed {
		w.mu.Unlock()
		for _, it := range items {
			it.seg.colPending.Store(false)
		}
		colSealSkipped.Add(int64(len(items)))
		return
	}
	w.q = append(w.q, items...)
	if !w.running {
		w.running = true
		w.done = make(chan struct{})
		go c.colSealDrain(w.done)
	}
	w.mu.Unlock()
}

// awaitsIntern reports whether InternSealed would still transcode seg: an intern-at-seal archive's
// segment with no dictionary that is not known to be unusable.
func (c *Collection) awaitsIntern(seg *segment) bool {
	return c.internAtSeal && c.inline && c.appendOnly() && seg.dict.Load() == nil && !seg.dictUnusable.Load()
}

// colSealDrain is the worker goroutine: it converts until the queue is empty, then exits.
func (c *Collection) colSealDrain(done chan struct{}) {
	defer close(done)
	w := &c.colSeal
	for {
		w.mu.Lock()
		if len(w.q) == 0 || w.closed {
			rest := w.q
			w.q = nil
			w.running = false
			w.mu.Unlock()
			for _, it := range rest {
				it.seg.colPending.Store(false)
			}
			colSealSkipped.Add(int64(len(rest)))
			return
		}
		items := w.q
		w.q = nil
		w.mu.Unlock()
		c.colSealConvert(items)
	}
}

// colSealStopping reports whether the worker should stop taking segments: the collection is closing
// or maintenance was asked to stop.
func (c *Collection) colSealStopping() bool {
	if c.maintStopping() {
		return true
	}
	w := &c.colSeal
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.closed
}

// colSealConvert rewrites each item's segment into columnar form. maintMu is taken per segment rather
// than across the batch, so a burst of seals does not hold off a maintenance pass for the whole burst.
func (c *Collection) colSealConvert(items []colSealItem) {
	converted := 0
	for _, it := range items {
		if c.colSealConvertOne(it) {
			converted++
		}
	}
	if converted > 0 {
		// As columnarizeSealed does: the rewrite warms the segment's own (possibly non-current)
		// dictionary encoder, which nothing reads again.
		c.releaseIdleEncoders()
	}
}

// colSealConvertOne rewrites one segment, returning whether it was replaced. On a refusal the segment
// keeps its row form and is given the sidecar columnar block its seal skipped, so it is accelerated
// the way it would have been without this.
func (c *Collection) colSealConvertOne(it colSealItem) bool {
	sh, seg := it.sh, it.seg
	defer seg.colPending.Store(false)
	if c.colSealStopping() {
		colSealSkipped.Add(1)
		return false
	}
	if !c.lockMaintUnlessStopping() {
		colSealSkipped.Add(1)
		return false
	}
	defer c.maintMu.Unlock()
	st := c.schemaScan.Load()
	if !c.colSealEnabled() || st == nil || c.colSealStopping() {
		colSealSkipped.Add(1)
		return false
	}
	// Pinned while the rewrite reads it off the shard lock. maintMu already excludes every
	// maintenance rewrite, but not Truncate or a deferred teardown, which retire segments without it;
	// the pin turns their munmap into a deferred reap.
	if !sh.pinIfLive(seg) {
		colSealSkipped.Add(1)
		return false
	}
	defer seg.unpin()
	if colSealConvertHook != nil {
		colSealConvertHook(seg)
	}
	if !c.columnarizeSealedSegment(sh, seg, st.schema, st.hot) {
		colSealFailed.Add(1)
		seg.colPending.Store(false)
		if cs := c.buildColSegment(seg, st.schema, st.hot); cs != nil {
			c.installColblk(seg, cs)
			c.persistColSeg(sh, seg)
		}
		return false
	}
	colSealConverted.Add(1)
	if c.dir == "" {
		c.colSealIndexRAM(sh, seg)
	}
	return true
}

// lockMaintUnlessStopping takes maintMu for the worker, giving up if the collection starts closing
// while it waits. A retrain or a merge holds maintMu for minutes, and teardown waits for the worker
// (stopColSeal): a worker parked in a plain Lock would make Close wait out that whole pass, though
// the segment it was waiting to rewrite is about to be abandoned anyway.
func (c *Collection) lockMaintUnlessStopping() bool {
	for !c.maintMu.TryLock() {
		if c.colSealStopping() {
			return false
		}
		time.Sleep(5 * time.Millisecond)
	}
	return true
}

// colSealIndexRAM gives an in-memory collection's freshly columnarized segment its attribute index.
// A persistent segment gets one from persistColumnarizedSidecar; a RAM segment has no sidecar, and the
// maintenance pass relies on its trailing Reindex for this, which the seal-time path deliberately does
// not run. Finds the replacement by id, under the read lock, since commitSegmentRewrite put it there.
func (c *Collection) colSealIndexRAM(sh *shard, src *segment) {
	spec := c.spec.Load()
	if !spec.any() {
		return
	}
	sh.mu.RLock()
	var dst *segment
	if int(src.id) < len(sh.segs) {
		if s := sh.segs[src.id]; s != nil && s != src && s.columnarized() {
			dst = s
			dst.pin()
		}
	}
	sealRAM := sh.sealRAM
	sh.mu.RUnlock()
	if dst == nil {
		return
	}
	defer dst.unpin()
	c.reindexMu.Lock()
	defer c.reindexMu.Unlock()
	if dst.idx.Load() != nil || dst.msidx.Load() != nil {
		return // a concurrent Reindex got there first
	}
	si := buildSegIndex(c, dst, dst.used, spec)
	dst.idx.Store(si)
	if sealRAM {
		c.sealSegmentIndexAnon(dst, si)
	}
}

// stopColSeal stops the worker and waits for it: no segment is mid-rewrite when it returns. Called by
// teardown before anything is unmapped. A segment still queued keeps its row form.
//
// Waiting here cannot deadlock on a deferred Discard, whose teardown runs on the goroutine of the last
// reader out (closeGate.release): the worker never enters the close gate, so it is never that reader
// and never runs a teardown itself. What the wait can be held by is the one rewrite in progress, which
// is bounded, or maintMu -- which the worker gives up on once closing starts (lockMaintUnlessStopping).
func (c *Collection) stopColSeal() {
	w := &c.colSeal
	w.mu.Lock()
	w.closed = true
	done := w.done
	running := w.running
	w.mu.Unlock()
	if running {
		<-done
	}
}

// waitColSeal hands any pending seal to the worker and waits until it has nothing left to do. For
// tests and benchmarks, which need the store in a settled shape before they measure it.
func (c *Collection) waitColSeal() {
	c.columnarizeAtSealNow()
	w := &c.colSeal
	for {
		w.mu.Lock()
		running, done := w.running, w.done
		w.mu.Unlock()
		if !running {
			return
		}
		<-done
	}
}

// pinIfLive pins seg if it is still a sealed member of the shard, and reports whether it did. The
// membership check and the pin share one read-locked section, so a segment retired between the two
// cannot be pinned after its reap.
func (sh *shard) pinIfLive(seg *segment) bool {
	sh.mu.RLock()
	defer sh.mu.RUnlock()
	if seg == nil || seg == sh.act || seg.used == 0 || seg.columnarized() ||
		int(seg.id) >= len(sh.segs) || sh.segs[seg.id] != seg {
		return false
	}
	seg.pin()
	return true
}

// pinIfColumnarized pins seg if it is still a sealed, columnarized member of the shard: pinIfLive for
// the re-columnarizing pass, whose candidates are the columnarized segments.
func (sh *shard) pinIfColumnarized(seg *segment) bool {
	sh.mu.RLock()
	defer sh.mu.RUnlock()
	if seg == nil || seg == sh.act || seg.used == 0 || !seg.columnarized() ||
		int(seg.id) >= len(sh.segs) || sh.segs[seg.id] != seg {
		return false
	}
	seg.pin()
	return true
}

// replaceQueuedSealLocked points a seal-time queue entry for src at dst, for a rewrite that replaces
// one sealed segment with another holding the same records (InternSealed). Without it the entry would
// name a retired segment and the replacement would never be columnarized at seal. Caller holds the
// shard write lock.
func (sh *shard) replaceQueuedSealLocked(src, dst *segment) {
	for i, s := range sh.colSealQ {
		if s == src {
			sh.colSealQ[i] = dst
		}
	}
}
