package collections

import (
	"bytes"
	"log"
	"slices"
	"sync/atomic"
	"time"

	"github.com/PelicanPlatform/classad/ast"
	"github.com/PelicanPlatform/classad/collections/wire"
)

// How compaction re-interned its records. A run that is all internViaAST is paying for the
// transcode attempt and getting the decode anyway -- which reads back perfectly correctly, so
// nothing else would notice.
var (
	internViaWire atomic.Int64
	internViaAST  atomic.Int64
)

// CompactInternPaths reports how many records compaction re-interned by transcoding the wire bytes
// versus by decoding into an ast and encoding it back.
func CompactInternPaths() (wirePath, astPath int64) {
	return internViaWire.Load(), internViaAST.Load()
}

// compactPreservedUndecodable counts records compaction copied unchanged because they do not decode,
// and compactBlockedSegments the segments whose shard it left uncompacted because a record could not
// be read at all. See preserveUndecodable in compactShard.
var compactPreservedUndecodable, compactBlockedSegments atomic.Int64

// CompactPreservedUndecodable reports how many records, since the process started, compaction copied
// forward unchanged because they would not decode. Such a record reads exactly as it did before --
// a reader that refused it still does -- and the rest of its shard compacts around it. Each record is
// counted once per process, by the pass that first meets it.
func CompactPreservedUndecodable() int64 { return compactPreservedUndecodable.Load() }

// CompactBlockedSegments reports how many segments, since the process started, held a record
// compaction could not read at all (an unusable dictionary, a damaged columnar payload, bytes that do
// not decompress). The shard holding such a segment is left uncompacted, and later passes skip it
// until the segment is gone (Repair, or every record in it superseded) or the process restarts.
func CompactBlockedSegments() int64 { return compactBlockedSegments.Load() }

// CompactUndecodable describes one record compaction could not re-encode.
type CompactUndecodable struct {
	Dir     string // the collection's directory ("" in memory)
	Shard   int    // the shard's index
	Key     string // the record's key
	Err     string // why it could not be decoded or read
	Blocked bool   // true: the record could not be read and the shard was left uncompacted; false: copied unchanged
}

// CompactUndecodableHook is called once for each record CompactPreservedUndecodable or
// CompactBlockedSegments counts. The default logs it with the standard library logger; a daemon with
// its own logger replaces it, and nil silences it. Set it before opening collections.
var CompactUndecodableHook = func(e CompactUndecodable) {
	if e.Blocked {
		log.Printf("collections: compaction left shard %d of %q uncompacted: record %q cannot be read: %s",
			e.Shard, e.Dir, e.Key, e.Err)
		return
	}
	log.Printf("collections: compaction of shard %d of %q copied record %q unchanged: it does not decode: %s",
		e.Shard, e.Dir, e.Key, e.Err)
}

// compactDictReserve is the arena space held back at the end of an interned destination
// segment for its attribute dictionary (appended at finalize). Generous: a typical dict is
// ~30-60KB (hundreds of names); this covers a few thousand distinct names. If a dict ever
// exceeds it (pathological attribute cardinality), the interned compaction round aborts and
// the shard is left uncompacted rather than publishing an unreadable segment.
const compactDictReserve = 256 * 1024

// internStream is one compaction destination stream's interning state: the InternTable the
// current destination segment is written against, the segment-local ids of the collection's hot
// attributes present in it (so the interned records carry a hot header for O(1) match lookups,
// as the inline records they replace did), and the table length at the last hot refresh (hot
// ids change only when a new name is interned).
type internStream struct {
	table   *wire.InternTable
	hot     map[uint32]struct{}
	lastLen int
}

// Compaction reclaims space consumed by superseded/deleted records.
//
// It is driven by the per-shard dead-byte ratio (never by age: ClassAds are
// rewritten by daemons every few seconds to minutes, so a long-lived ad can be
// the hottest one). When a shard's dead fraction crosses compactThreshold, its
// live (current) records are copied forward into fresh segments and the old
// segments are retired.
//
// Compaction is *concurrent*: the expensive work (walking records and
// recompressing them into new segments) runs WITHOUT the shard lock, so writers
// and scanners are not blocked while it runs. Only two brief critical sections
// take the lock — one to snapshot the source segments and seal the active
// segment, and one to finalize MVCC stamps, rebuild the directory, and swap the
// segments in.
//
// Correctness rests on the MVCC design:
//   - After sealing (sh.act=nil), concurrent writes go to fresh "post-barrier"
//     segments, never the source segments, so the lock-free copy reads immutable
//     bytes (superseded flags are read atomically).
//   - A source record superseded during the copy has its destination copy marked
//     superseded in the final critical section, so a scan never sees both the
//     stale copy and the post-barrier version (no duplicates).
//   - Scans hold their source-segment windows, so retired segments stay alive via
//     the GC until in-flight scans finish (no manual epochs).

const (
	// compactThreshold is the dead/used fraction at which a shard compacts.
	compactThreshold = 0.5
	// compactMinBytes avoids compacting tiny shards.
	compactMinBytes = 1 << 16
)

// Compact reclaims space from superseded/deleted records. For each shard it first
// unlinks any fully-dead segment cheaply (no rewrite), then, if the shard's dead-byte
// ratio still warrants it, recompresses the live records into fresh segments. It is
// safe to call concurrently with reads and writes. Returns the number of shards where
// space was reclaimed (by either mechanism).
func (c *Collection) Compact() int {
	if c.appendOnly() {
		return 0 // an append log never supersedes, so there is nothing to compact
	}
	// Collapse delta chains first: compaction may reclaim the older versions a delta is
	// merged from, and its interning re-encode would strip the delta flag from any that
	// survive -- turning a fragment into a record that claims to be whole. No-op unless delta
	// records are enabled. See Collection.collapseBeforeRewrite.
	//
	// Only when a shard is actually going to be REWRITTEN, though. The collapse is not free --
	// it writes a whole record, in its own durable transaction, for every key whose chain is
	// open -- and a background pass that finds nothing to compact used to pay all of it and
	// then return 0. Measured on a mirror of a real schedd: 6,174 fsyncs, 450 MB and 5.4M
	// objects for a pass that compacted nothing, every two minutes, because the server's sweep
	// calls this on every table unconditionally. Worse, the work is not even saved for later:
	// sealing collapses open chains anyway (collapseSealedChains), so this only pulls it
	// forward -- and converting deltas back to whole records on a timer is the write
	// amplification delta records exist to avoid.
	//
	// reclaimDeadShard needs the collapse too, which is not obvious and cost a test failure to
	// learn: it unlinks segments where every record is superseded, and the BASE of a live delta
	// is superseded (the delta superseded it). The tempting argument -- that a live delta's base
	// is always in the active segment, since chains never span a seal -- is wrong, because
	// collapseLiveChains SKIPS a key whose collapse loses a commit conflict and leaves its chain
	// open across the seal. Rare, and it destroys the key when the base is later reclaimed.
	//
	// So the gate covers both kinds of work: rewriting a shard and unlinking a dead segment.
	// What it skips is the case that motivated it -- a pass with nothing to do at all.
	if c.anyShardNeedsRewrite() {
		c.collapseBeforeRewrite()
	}
	c.maintMu.Lock()
	defer c.maintMu.Unlock()
	// The pass's wall time is folded into opm.compact by mp.finish, which is where every
	// maintenance phase's cumulative total now comes from -- one accumulator per phase rather
	// than a timing here and a progress record somewhere else that disagree.
	mp := c.beginMaint(MaintCompact, len(c.shards))
	defer mp.finish()
	target := c.currentCodec()
	n := 0
	for _, sh := range c.shards {
		// Between shards, never inside compactShard: each shard's rewrite swaps its segments in
		// one critical section, so a pass that stops here leaves every shard either fully
		// compacted or entirely untouched. The shards it did not reach keep their dead bytes
		// and are compacted by the next pass, which is what a pass that simply found them
		// under the threshold would also have done.
		if c.maintStopping() {
			break
		}
		// First drop any fully-dead segment cheaply (unlink, no rewrite). This reclaims a
		// segment whose records are all superseded without copying the shard's live data,
		// and by removing those dead bytes it can pull the shard back under the compaction
		// threshold -- so concentrated garbage (e.g. a batch of keys all deleted) costs an
		// unlink, and only genuinely fragmented garbage triggers the full rewrite below.
		reclaimed := c.reclaimDeadShard(sh) > 0
		sh.mu.RLock()
		do := sh.shouldCompact()
		sh.mu.RUnlock()
		if do {
			c.compactShard(sh, target)
			n++
		} else if reclaimed {
			n++ // space was freed by unlinking dead segments, though no rewrite was needed
		}
		mp.step()
	}
	if n > 0 {
		c.reindexAfterCompaction()
	}
	return n
}

// reclaimDeadShard unlinks every sealed (non-active) segment whose records are all
// superseded (seg.dead >= seg.used), reclaiming its file/mmap/VMA/sidecar without the
// full-shard rewrite compactShard performs. Returns the number of segments reclaimed.
//
// A fully-dead segment holds no current record, so nothing in the directory or the sealed
// probe points at it as live. But its superseded records may still sit MID-CHAIN in a
// shared hash bucket -- recNext chains are per-bucket, not per-key (shard.put links a new
// record to the previous bucket head), so a colliding key's live record can live deeper in
// the chain. Each dead record is therefore spliced out of its bucket chain before the
// segment is dropped, so no surviving recNext dangles into the reaped mapping. The pageable
// probe (forEachSealedRecord) locates records by key index, never following recNext, so
// evicted buckets (absent from the directory) have no chain to repair.
//
// As with compaction, dropping superseded records raises the GC floor so an older snapshot
// that can no longer find a key conservatively conflicts (see conflictSince), and the reap
// is pin-aware so an in-flight scan keeps the mapping mapped until it unpins.
func (c *Collection) reclaimDeadShard(sh *shard) int {
	// The reclaimed records include ones crash recovery reads stamps against, so the durable
	// horizon must cover them first (see horizon.go); a segment holding anything newer than what
	// it covers is left for a later pass.
	sh.mu.RLock()
	horizonNeed := sh.commitSeq
	sh.mu.RUnlock()
	if !c.raiseHorizon(sh, horizonNeed) {
		return 0
	}
	sh.mu.Lock()
	// A paged read's lease holds back the reclaim of a delta store: a superseded record here
	// can be the base a delta the leased snapshot still reads merges from (seqlease.go).
	if sh.reclaimDeferredLocked(c.deltaRead) {
		sh.mu.Unlock()
		return 0
	}
	retain := sh.retainFloorLocked()
	watchFloor := sh.watchFloorLocked()
	var dead []*segment
	for _, seg := range sh.segs {
		if seg == nil || seg == sh.act || seg.used == 0 {
			continue
		}
		// A segment is fully reclaimable when it holds no current record and every
		// version in it was superseded at or below the retain floor (so no AS OF query
		// within the window needs it). This is marker-aware, unlike a dead>=used byte
		// check: a history segment carrying checkpoint markers still reclaims once its
		// data has aged out. With time travel off, retain == commitSeq, so any
		// all-superseded segment qualifies -- exactly the previous behavior.
		if seg.dead >= int64(seg.used) && seg.maxSup <= retain && seg.maxSeq <= horizonNeed {
			// A delete marker is not a record any reader looks for, so none of the tests
			// above keep one alive -- unlinking the segment is where a watcher's evidence
			// of a delete is lost. The walk is bounded to segments inside the window.
			if seg.maxSeq > watchFloor && seg.holdsDeleteMarkerAbove(watchFloor) {
				continue
			}
			dead = append(dead, seg)
		}
	}
	if c.deltaRead && len(dead) > 0 && !reclaimIgnoresDeltaChains {
		dead = sh.keepDeltaChainVersions(c, dead)
	}
	if len(dead) == 0 {
		sh.mu.Unlock()
		return 0
	}
	// Every marker in a dropped segment was at or below the floor -- that is what the check
	// above enforces -- so this is exactly how far the deletes in storage have been lost.
	// Recording it is what keeps a later, wider window from claiming them back.
	if watchFloor > sh.delFloor {
		sh.delFloor = watchFloor
	}
	deadSet := make(map[uint32]struct{}, len(dead))
	for _, seg := range dead {
		deadSet[seg.id] = struct{}{}
	}
	// Splice every dead-segment record out of its (shared) hash-bucket chain. Only buckets
	// present in the directory are ever walked by recNext, so repair just those, once each.
	repaired := make(map[uint64]struct{})
	for _, seg := range dead {
		for off := 0; off < seg.used; {
			o := uint32(off)
			if end, ok := seg.damaged().skip(o); ok {
				off = int(end)
				continue
			}
			total := recTotalLen(seg.data, o)
			if total == 0 {
				break
			}
			h := c.h.Hash(recKey(seg.data, o))
			if _, done := repaired[h]; !done {
				repaired[h] = struct{}{}
				if _, ok := sh.dir[h]; ok {
					sh.spliceDeadFromChain(h, deadSet, c.h)
				}
			}
			off += int(total)
		}
	}
	// Remove the dead segments from the live set and the pending-sync lists.
	var toReap, retired []*segment
	for i, seg := range sh.segs {
		if seg == nil {
			continue
		}
		if _, isDead := deadSet[seg.id]; isDead {
			if seg.retire() {
				toReap = append(toReap, seg)
			}
			retired = append(retired, seg)
			sh.segs[i] = nil
			sh.segsChanged()
		}
	}
	sh.dropDirtySegs(deadSet)
	// Superseded records at or below the retain floor were dropped: raise the GC floor
	// to it so a snapshot older than the floor conservatively conflicts rather than
	// trusting a truncated chain. With time travel off, retain == commitSeq (as before).
	if retain > sh.gcFloor {
		sh.gcFloor = retain
	}
	sh.tseq.trim(retain)
	sh.mu.Unlock()

	for _, seg := range toReap {
		_ = seg.reapAndHook() //nolint:errcheck // best effort: the segment is already out of service, so a failed munmap or unlink leaks a file rather than corrupting one
	}
	sh.noteRetired(retired) // pinned ones are unlinked at their last unpin
	return len(dead)
}

// reclaimKeptDeltaVersions counts dead segments a reclaim left in place because they held a
// version of a key that ends in a delta (see keepDeltaChainVersions).
var reclaimKeptDeltaVersions atomic.Int64

// ReclaimKeptForDeltaChains reports, process-wide, how many times a reclaim left a dead segment in
// place because a key that ends in a delta still had a version in it. Each is reclaimed by a later
// pass once that chain is collapsed; a count that climbs while the store is quiet means chains are
// not being collapsed.
func ReclaimKeptForDeltaChains() int64 { return reclaimKeptDeltaVersions.Load() }

// reclaimIgnoresDeltaChains is a test seam: set, a reclaim unlinks dead segments without
// keepDeltaChainVersions, which is how a test builds the store an earlier build left behind --
// chains whose whole record is gone. Production leaves it false.
var reclaimIgnoresDeltaChains bool

// keepDeltaChainVersions returns dead without the segments that hold a record of a live delta
// chain: the newest whole record of a key whose current record is a delta, or a delta after it.
// Every record in a dead segment is superseded, but such a record is still what a read merges;
// unlinking it leaves the key unreadable, or reading without what that version set. Collapse
// before Compact does not cover it -- a delta written after that collapse, and before this shard's
// turn, supersedes the last live record of a sealed segment and makes it dead here. A segment kept
// now is reclaimed once the key's chain is collapsed, which its seal does.
//
// Older versions of the same key are not kept: nothing reads them, and keeping them pinned every
// segment a hot key had ever been written to. Nor is anything kept for a key with no whole record
// left: its chain does not read, and only a whole write repairs it.
//
// Decided from the records alone, not from the collapse's unresolved set: a key there may since
// have been rewritten whole, and a failure other than a missing base leaves the base on disk.
//
// Caller holds the shard write lock.
func (sh *shard) keepDeltaChainVersions(c *Collection, dead []*segment) []*segment {
	type chain struct {
		floor uint64 // seq of the key's newest whole record
		live  bool   // the key ends in a delta and that record exists
	}
	open := map[string]chain{}
	kept := dead[:0]
	for _, seg := range dead {
		feeds := false
		for off := uint32(0); off < uint32(seg.used) && !feeds; {
			if end, ok := seg.damaged().skip(off); ok {
				off = end
				continue
			}
			tl := recTotalLen(seg.data, off)
			if tl == 0 || off+tl > uint32(seg.used) {
				break
			}
			if !recIsMarker(seg.data, off) {
				k := recKey(seg.data, off)
				ch, seen := open[string(k)]
				if !seen {
					h := c.h.Hash(k)
					if sh.endsInDeltaLocked(k, h) {
						ch.floor, ch.live = sh.newestWholeSeqLocked(k, h)
					}
					open[string(k)] = ch
				}
				feeds = ch.live && recSeq(seg.data, off) >= ch.floor
			}
			off += tl
		}
		if feeds {
			reclaimKeptDeltaVersions.Add(1)
			continue
		}
		kept = append(kept, seg)
	}
	return kept
}

// newestWholeSeqLocked returns the sequence of key's newest whole (non-delta) record, found along
// its bucket chain and by the sealed probe, and false when there is none. Caller holds the shard
// lock.
func (sh *shard) newestWholeSeqLocked(key []byte, h uint64) (uint64, bool) {
	var newest uint64
	found := false
	note := func(seg *segment, off uint32) bool {
		if !recIsDelta(seg.data, off) {
			if s := recSeq(seg.data, off); !found || s > newest {
				newest, found = s, true
			}
		}
		return true
	}
	for l := sh.dirGet(h); l.valid(); {
		seg := sh.segForLoc(l, siteNewestWhole)
		if seg == nil {
			break
		}
		if bytes.Equal(recKey(seg.data, l.off), key) {
			note(seg, l.off)
		}
		l = recNext(seg.data, l.off)
	}
	sh.forEachSealedRecord(key, h, note)
	return newest, found
}

// Rewrite re-encodes every live ad with the current hot set (and match closure)
// so a changed hot set takes effect on existing ads, not just future writes,
// then force-compacts every shard to reclaim the superseded pre-rewrite records.
// Returns the number of ads rewritten.
//
// It re-Puts ads on the normal write path, so it is a maintenance operation: an
// update to a key that races the rewrite may be overwritten by the pre-rewrite
// value. Run it during low write activity (or, in an HA deployment, on the sole
// writer).
func (c *Collection) Rewrite() int {
	if c.appendOnly() {
		// Append-only rewrite recompresses/re-encodes each segment in place (current
		// codec + current hot set), preserving order -- no supersession, no duplication.
		c.maintMu.Lock()
		n := c.Len()
		c.resealAppendOnly(c.currentCodec())
		c.maintMu.Unlock()
		// The resealed segments were queued for the seal-time worker; hand them over now that
		// it can take maintMu.
		c.columnarizeAtSealNow()
		return n
	}
	c.maintMu.Lock()
	defer c.maintMu.Unlock()
	n := 0
	for _, k := range c.Keys() {
		kb := []byte(k)
		ad, ok := c.Get(kb)
		if !ok {
			continue
		}
		if c.Put(kb, ad) == nil {
			n++
		}
	}
	// compactShard's interning re-encode does not preserve a delta's flag, and it drops
	// superseded bases -- so every route into it must collapse live chains first. See
	// Collection.collapseLiveChains.
	c.collapseBeforeRewrite()
	target := c.currentCodec()
	for _, sh := range c.shards {
		c.compactShard(sh, target)
	}
	c.reindexAfterCompaction()
	return n
}

// RetrainDict samples the live ads, trains a fresh ZSTD dictionary from them,
// switches new writes to a codec using that dictionary, and recompacts every
// shard so existing records are recompressed under the new dictionary. In-flight
// scans are unaffected: they decode retired segments with the codec those
// segments were written under (recorded per segment). Returns the dictionary size.
// retrainStallHook, when non-nil, is invoked once mid-retrain (after the codec swap,
// before recompaction) while holding NO collection lock. It is an unexported test seam
// (see retrain_stall_test.go) for observing how a long-running retrain affects concurrent
// transactions; production leaves it nil.
var retrainStallHook func()

func (c *Collection) RetrainDict(sampleMax int) (int, error) {
	c.maintMu.Lock()
	defer c.maintMu.Unlock()
	// Retrain reports no unit count: it is one indivisible operation (train, swap the codec,
	// recompress every shard) with no boundary an operator could act on. What the progress
	// record adds is the phase name and how long it has been running, which is the question
	// "is this daemon hung" actually needs. The cumulative total still lands in opm.retrain,
	// via mp.finish.
	mp := c.beginMaint(MaintRetrain, 0)
	defer mp.finish()
	// Recent random records, not the oldest sampleMax of them: for an append-only table
	// CollectSamples returns the first records ever stored, which is the least representative
	// sample of what is arriving next (see CollectSamplesRecent). sampleMax keeps its meaning as a
	// record count; the sampler additionally applies its own byte budget, so a table of very fat
	// ads no longer decompresses tens of megabytes to build a 112 KB dictionary.
	samples := c.CollectSamplesRecent(sampleMax, 0, 0)
	if c.SealsValues() {
		// A dictionary's content is its samples, and the sampler hands back an inline record as
		// stored: a record written before an attribute was sealed carries its value in the clear,
		// and a dictionary trained from it would keep that value in dicts/ after every record is
		// resealed. Resealed samples keep it out (see sealedSamples).
		samples = c.resealSamples(samples)
	}
	dict, err := TrainDict(samples)
	if err != nil {
		return 0, err
	}
	// Register the dictionary so segments can be tagged with its id and, for a
	// persistent collection, its bytes are written durably before any segment
	// references it (recovery reconstructs the codec from them). The codec comes back
	// from register because it has to be built from the bytes register stamped the id
	// into, not from the bytes TrainDict returned.
	_, codec, err := c.dicts.register(dict, NewZSTDCodec)
	if err != nil {
		return 0, err
	}
	c.codec.Store(&codecHolder{codec}) // new writes use the new codec
	if retrainStallHook != nil {
		retrainStallHook() // test seam: observe concurrent access during a long retrain
	}
	if c.appendOnly() {
		// An append log stops here. Every segment records the dictionary it was written
		// under and recovery reconstructs all of them, so old segments remain readable on
		// their old dictionary indefinitely -- re-encoding them is an optimization, not a
		// correctness requirement.
		//
		// Treating it as one made a retrain reseal the entire archive: at history scale
		// that is hours of I/O and a flushed page cache, for a compression gain that is
		// usually small and occasionally NEGATIVE (a dictionary trained on recent ads can
		// compress older ones worse once the distribution has moved). Re-encoding is now a
		// separate, budgeted, per-segment-measured decision -- see UpgradeCodecPass -- and
		// Rewrite is still the explicit "re-encode everything now" escape hatch.
		//
		// Interning still runs: turning a sealed segment from inline to interned form is a
		// one-way transition each segment undergoes ONCE, so it does not accumulate the way
		// re-compression would.
		c.internSealedLocked()
	} else {
		c.collapseBeforeRewrite() // see Compact: a rewrite must not meet a live delta
		for _, sh := range c.shards {
			c.compactShard(sh, codec) // recompress to the new codec
		}
		c.reindexAfterCompaction() // rebuild indexes over the recompacted segments
		c.pruneDicts()
	}
	c.lastDictBytes.Store(int64(len(dict)))
	c.lastRetrainUnix.Store(time.Now().UnixNano())
	// The previous write codec (and, for an append-only log, every earlier generation still
	// referenced by its segments) is now read-only. Drop its warmed encoder; the read path
	// only needs the decoder, and the encoder rebuilds lazily if it ever compresses again.
	c.releaseIdleEncoders()
	return len(dict), nil
}

// pruneDicts retires registered dictionaries that nothing references (keeping the current
// write codec), moving their .zst files to dicts/attic/. Called after a retrain's
// recompaction (which retires old-codec segments en masse) and at Open (loadDicts loads
// the full on-disk history; recovery then references only the ids live segments carry).
//
// "Nothing references it" is asked of the segment FILES as well as of the mapped segments.
// A segment's dictionary id is recorded only in its file name, so a file this process did
// not map -- recovery declined it, a rewrite left it staged, a reap is deferred behind a
// pin -- is invisible to the in-memory answer, and retiring its dictionary is what makes
// the store unopenable: the id is unregistered at the next start and recovery fails with
// "references unknown dictionary N".
//
// The directory read is cheap beside the passes this follows, and erring toward keeping a
// dictionary costs tens of KB while erring the other way costs every record in every
// segment that names it.
func (c *Collection) pruneDicts() {
	live := map[Codec]bool{c.currentCodec(): true}
	onDisk := map[uint32]bool{}
	for _, sh := range c.shards {
		sh.mu.RLock()
		for _, seg := range sh.segs {
			if seg != nil {
				live[seg.codec] = true
			}
		}
		segDir := sh.segDir // immutable after Open; the readdir runs off the lock
		sh.mu.RUnlock()
		if segDir != "" {
			collectSegmentDictIDs(segDir, onDisk)
		}
	}
	c.dicts.prune(func(id uint32, cd Codec) bool { return live[cd] || onDisk[id] })
}

// reindexAfterCompaction rebuilds the segment indexes after compaction replaced the
// segments (their fresh copies carry no index), so queries stay pruned and estimates
// stay populated instead of silently falling back to a full scan until the next Reindex.
func (c *Collection) reindexAfterCompaction() {
	// Reindex rebuilds the attribute indexes and, for a persistent collection, seals each
	// compacted segment's key sidecar and evicts its keys from the directory (phase 3), so
	// compaction re-bounds the resident directory to O(active-segment) instead of leaving
	// the full directory it just rebuilt. Run it whenever either applies.
	if c.spec.Load().any() || c.dir != "" {
		c.Reindex()
	}
}

// shouldCompact reports whether the shard's garbage ratio warrants compaction.
// Caller holds at least the read lock.
func (sh *shard) shouldCompact() bool {
	var used, dead int64
	for _, seg := range sh.segs {
		if seg == nil {
			continue
		}
		// Exclude pure-history segments (no current record) from the trigger: their
		// dead bytes are retained time-travel history, not reclaimable garbage, so they
		// must not drive compaction of the live working set (which would recopy history
		// every pass). With time travel off there are none (reclaimDeadShard drops them
		// first), so this is a no-op and the ratio is over the whole shard, as before.
		if seg.dead >= int64(seg.used) {
			continue
		}
		used += int64(seg.used)
		dead += seg.dead
	}
	return used >= compactMinBytes && float64(dead) >= compactThreshold*float64(used)
}

// anyShardNeedsRewrite reports whether a compaction pass has anything to do: a shard over the
// compaction threshold, or a fully-dead segment to unlink. It exists so a pass with neither can
// skip the pre-rewrite delta collapse, which is the expensive part of a pass that does nothing.
// It takes each shard's read lock briefly and decodes nothing.
//
// Deliberately covers reclaiming as well as compacting: unlinking a dead segment can drop the
// base of a live delta, so it is not safe to do without the collapse either. See Compact.
//
// The answer can change once the collapse has run -- collapsing supersedes a chain's deltas,
// which ADDS dead bytes and can push a shard over the threshold, and adds live bytes, which can
// pull it under. The per-shard checks inside the pass are what decide; this is only the cheap
// "is any of this worth doing" question, asked first.
func (c *Collection) anyShardNeedsRewrite() bool {
	for _, sh := range c.shards {
		sh.mu.RLock()
		need := sh.shouldCompact() || sh.hasReclaimableSegment()
		sh.mu.RUnlock()
		if need {
			return true
		}
	}
	return false
}

// hasReclaimableSegment reports whether the shard holds a segment reclaimDeadShard would unlink:
// sealed, non-empty, every record superseded at or below the retain floor. Caller holds at least
// the read lock. Kept beside shouldCompact so the two conditions the gate asks about stay next to
// the loop that acts on them.
func (sh *shard) hasReclaimableSegment() bool {
	retain := sh.retainFloorLocked()
	watchFloor := sh.watchFloorLocked()
	for _, seg := range sh.segs {
		if seg == nil || seg == sh.act || seg.used == 0 {
			continue
		}
		if seg.dead >= int64(seg.used) && seg.maxSup <= retain {
			if seg.maxSeq > watchFloor && seg.holdsDeleteMarkerAbove(watchFloor) {
				continue // reclaimDeadShard will not take it either
			}
			return true
		}
	}
	return false
}

// movedRec records a live source record copied to a destination segment during
// the lock-free phase, so the final critical section can finalize its superseded
// stamp and place it in the rebuilt directory.
type movedRec struct {
	srcSeg *segment
	srcOff uint32
	dstSeg *segment
	dstOff uint32
	key    []byte
	hash   uint64
}

// compactShard performs concurrent compaction of one shard (see the package
// comment). target is the codec destination records are (re)compressed into.
//
// With time travel enabled, compaction is retention- and segregation-aware. It only
// rewrites the working-set segments (those with a current record); pure-history
// segments (all versions superseded, none current) are left untouched so they are not
// recopied on every pass (they are dropped by reclaimDeadShard once they age past the
// retain floor). From each working-set segment it splits records into two destination
// streams: CURRENT versions go to fresh live segments (rebuilt into the directory), and
// superseded versions still newer than the retain floor go to separate HISTORY segments
// (no current record, so scans skip them at the current time but read them for an AS OF
// query). Versions superseded at or below the retain floor -- and checkpoint markers
// that old -- are dropped. With time travel off the retain floor is the current commit
// sequence, so no version is retained and this behaves exactly as before.
// compactPhase2Hook runs once per shard between capturing the sources and reading them, so a test can assert
// they are PINNED at the moment it matters. Nil in production.
//
// It exists because the obvious test -- that no pin is held after Compact returns -- passes whether or not
// the pin was ever taken, so it guards a leak and says nothing about the bug this fixes.
var compactPhase2Hook func(sources []*segment)

// compactTranscode is the wire-level re-intern compaction uses (wire.AppendInternedFromInline). It is a
// variable so a test can stand in the transcode of an earlier build, which copied sealed values unopened
// and so wrote interned records whose sealed plaintext is in the inline-names form; the read and
// compaction paths still have to recover those.
var compactTranscode = wire.AppendInternedFromInline

func (c *Collection) compactShard(sh *shard, target Codec) {
	// Phase 1 (lock): choose the working-set sources (segments with a current record),
	// capture the retain floor, and seal the active segment so concurrent writes land
	// in fresh post-barrier segments. Pure-history segments are not sources.
	// The collapse that is supposed to guarantee "no live delta in a sealed segment" ran back in
	// Compact, outside any lock a committer respects, and shards are processed one at a time with
	// a lock-free phase 2 in between -- so by the time this shard's turn comes, seconds may have
	// passed and new deltas may sit in sh.act. Sealing it at the `sh.act = nil` below bypasses the
	// sealedPending/pendingSeal protocol entirely (writeRecord is its only producer), so such a
	// fragment becomes invisible to every later collapse while THIS pass reclaims its base.
	//
	// Re-check under the lock, which is the only place the answer cannot change under us, and
	// collapse once before giving up on the shard for this pass. Deferring costs a pass; sealing
	// costs the row.
	for attempt := 0; ; attempt++ {
		sh.mu.Lock()
		if sh.act == nil || !segHasLiveDelta(sh.act) {
			break // proceed with the lock held
		}
		sh.mu.Unlock()
		if attempt > 0 {
			compactDeferredLiveDelta.Add(1)
			return // still dirty after a collapse: leave the shard alone rather than strand it
		}
		c.collapseLiveChains(false) // active segments only; this is exactly what is dirty
	}
	// A paged read's lease holds back the rewrite of a delta store: this pass would drop the
	// bases of deltas the leased snapshot still reads, and its interning path drops in-window
	// superseded deltas outright (seqlease.go).
	if sh.reclaimDeferredLocked(c.deltaRead) {
		sh.mu.Unlock()
		return
	}
	// A segment an earlier pass could not read a record of is still there: this pass would stop at
	// the same record. Leave the shard as it is until that segment goes (see compactBlocked).
	for _, seg := range sh.segs {
		if seg != nil && seg.compactBlocked.Load() {
			sh.mu.Unlock()
			return
		}
	}
	retain := sh.retainFloorLocked()
	watchFloor := sh.watchFloorLocked()
	horizonNeed := sh.commitSeq // every source record is at or below it
	origLen := len(sh.segs)
	sources := make([]*segment, 0, origLen)
	sourceSet := make(map[*segment]struct{}, origLen)
	for _, seg := range sh.segs {
		if seg == nil || seg.used == 0 {
			continue
		}
		if seg.dead >= int64(seg.used) && seg.maxSup > retain {
			continue // in-window history segment: leave it in place, don't recopy
		}
		sources = append(sources, seg)
		sourceSet[seg] = struct{}{}
		seg.pin() // documented as "called under the shard read lock"; this is the write lock, which is stronger
	}
	sh.act = nil
	sh.mu.Unlock()
	// PINNED for the rest of the function. Phase 2 reads these segments' bytes off the shard lock, and
	// compaction itself retires them at the end, so without a pin a concurrent reap -- or its own -- can
	// munmap a mapping this function is still reading. retire defers the reap while a pin is held, and
	// unpin is what performs it, so releasing here is also what makes the retirement take effect.
	//
	// This was a live SIGSEGV: zstd faulting at an mmap address 0x27e bytes INSIDE a source slice whose
	// bounds were perfectly valid, from decodeSrc below. The pin work that fixed three other readers did not
	// reach this one, because the comment beneath said the reads were already safe -- and the bytes ARE
	// immutable, which is true and beside the point. Immutability is about content; a munmap is about
	// lifetime.
	defer unpinAll(sources)
	// Compaction drops records -- superseded versions, markers -- that crash recovery reads
	// stamps against, so the shard's durable horizon must cover the sources before any of them is
	// retired (see horizon.go). If it cannot be raised the shard is left uncompacted.
	if !c.raiseHorizon(sh, horizonNeed) {
		return
	}
	// No record is copied before its checksum is checked: a copy carries a fresh one. Damaged records
	// join their segment's damage set and are left out; a segment whose framing is damaged leaves the
	// shard uncompacted, as a failed copy does below.
	for _, seg := range sources {
		if !verifyForRewrite(seg) {
			return
		}
	}

	if compactPhase2Hook != nil {
		compactPhase2Hook(sources)
	}
	// Phase 2 (lock-free): copy into private destination segments -- current versions to
	// the live stream, retained superseded versions to the history stream. Reads of source records are safe
	// because the sources are PINNED above: their bytes are immutable, their superseded flag is atomic, and
	// the pin is what keeps the mapping alive to be read at all.
	var dstSegs, histSegs []*segment
	var cur, hcur *segment
	newDst := func(streamSegs *[]*segment, minSize int, codec Codec) *segment {
		size := sh.segSize
		if minSize > size {
			size = minSize
		}
		if sh.alloc != nil {
			if seg, err := sh.alloc(0, size, codec); err == nil {
				*streamSegs = append(*streamSegs, seg)
				return seg
			}
			// On allocation error, fall back to a RAM segment (best-effort).
		}
		s := newSegment(0, size, codec)
		s.pinReap = sh.sealRAM
		*streamSegs = append(*streamSegs, s)
		return s
	}
	var moved []movedRec
	// Scratch buffers reused across every record's decompress/recompress.
	var decBuf, encBuf []byte
	// recompress returns a source record's stored bytes under the target codec, and reports false
	// if the record could not be read at all (the caller aborts the round rather than write a
	// segment missing records).
	//
	// It takes an OFFSET rather than the bytes because a columnarized record's stored bytes are only
	// part of its ad: the rest is in the segment's columnar payload, which the output does not carry.
	// Such a record is reassembled and written whole, so compaction de-columnarizes -- a later
	// maintenance pass can columnarize the output again.
	//
	// The flags it returns are the ones the body needs (rawFlag or nothing); the record's own flags
	// come from srcHdrFlags. A body copied verbatim keeps the flag it was stored with, unless raw
	// records are no longer allowed, when it is compressed instead.
	recompress := func(seg *segment, o uint32) ([]byte, Codec, uint32, error) {
		if seg.columnarized() || seg.colDamaged.Load() || recIsStripped(seg.data, o) {
			full, err := c.recordWireIn(seg, seg.data, o, decBuf[:0])
			if err != nil {
				return nil, nil, 0, err
			}
			decBuf = full
			out, f := storeBody(target, encBuf[:0], full, c.rawWhole())
			encBuf = out
			return out, target, f, nil
		}
		ad, codec := recBody(seg.data, o, seg.codec)
		if seg.codec == target && (bodyFlags(codec) == 0 || c.rawWhole()) {
			return ad, seg.codec, bodyFlags(codec), nil
		}
		if w, err := codec.Decompress(decBuf[:0], ad); err == nil {
			decBuf = w
			out, f := storeBody(target, encBuf[:0], w, c.rawWhole())
			encBuf = out
			return out, target, f, nil
		}
		return ad, seg.codec, bodyFlags(codec), nil
	}

	// Interning: on a persistent, plaintext collection each destination segment is written
	// INTERNED -- its records carry segment-local attribute ids and it carries a per-segment
	// dictionary appended at finalize (see segdict.go / the interning design). In-memory
	// (already global-interned) and encrypted (only inline has a sealing encoder) collections
	// keep the recompress-only path. A destination becomes uniformly interned; a source may be
	// inline or already-interned (re-compaction) -- each record is decoded via its own segment
	// mode. abort stops the round on a decode failure or dict-reserve overflow so a shard is
	// never left with an unreadable segment.
	intern := c.inline && !sh.appendOnly
	// reserve is the arena held back for the dict, capped to a quarter of the segment so a
	// segment always fits many records plus its dict (compactDictReserve alone could exceed a
	// small SegmentSize and force one record per segment). A dict larger than the reserve
	// aborts the round (see finalizeInterned).
	reserve := compactDictReserve
	if q := sh.segSize / 4; q < reserve {
		reserve = q
	}
	var curStream, hcurStream internStream // zero value: table nil until first use
	var wireBuf []byte
	abort := false
	newStream := func() internStream {
		return internStream{table: wire.NewInternTable(), hot: map[uint32]struct{}{}}
	}
	// refreshHot adds the local ids of the collection's hot attribute names that are now present
	// in st.table (canonical casing preserved -- records intern their own attrs). Cheap: a no-op
	// unless the table grew since the last refresh. The first record to introduce a hot attr name
	// misses its own hot header; every later record with it gets it.
	refreshHot := func(st *internStream) {
		if st.table.Len() == st.lastLen {
			return
		}
		for name := range c.currentHotNames() { // folded; LookupID folds again to find the id
			if id, ok := st.table.LookupID(name); ok {
				st.hot[id] = struct{}{}
			}
		}
		st.lastLen = st.table.Len()
	}
	// finalizeInterned appends seg's dictionary (from st.table) and publishes seg.dict, sealing it
	// as a readable interned segment. Called on roll and at the end of the copy.
	finalizeInterned := func(seg *segment, st *internStream) {
		if seg == nil || st.table == nil {
			return
		}
		off, ok := seg.appendDict(appendSegDict(nil, st.table.Names()))
		if !ok {
			abort = true // dict outgrew the reserve; do not publish an unresolvable segment
			return
		}
		// A keyless dict record's body (the serialized dict) starts after the 32-byte header
		// and the adLen u32 -- the base a segDictHandle probes.
		seg.dict.Store(&segDictHandle{data: seg.data, base: off + recKeyOff + 4, rec: off})
	}
	// decodeSrc decodes a source record to an ast, honoring the source segment's own encoding
	// (inline or interned). When the record does not decode it returns a nil ad with the error and,
	// if the record's whole wire could be read, that wire (decBuf, valid until the next read), which
	// preserveUndecodable copies. A nil wire means the record could not be read at all.
	decodeSrc := func(seg *segment, o uint32) (*ast.ClassAd, []byte, error) {
		// The FULL ad: a columnarized source stores only what its schema does not cover.
		w, err := c.recordWireIn(seg, seg.data, o, decBuf[:0])
		if err != nil {
			return nil, nil, err
		}
		decBuf = w
		ad, err := c.decodeWireDict(seg.dict.Load(), w)
		if err != nil {
			return nil, w, err
		}
		return ad, nil, nil
	}
	// A record the interning path cannot re-encode -- one that does not decode -- is not a reason
	// to leave the whole shard uncompacted, which used to happen on every pass for as long as the
	// record existed. It is copied unchanged instead, into a segment of the same key form as the
	// one it came from, so every reader treats it exactly as before: a reader that refused it still
	// refuses it, and nothing reads it as different values.
	//
	// It cannot go into an interned destination. Those records are keyed by the destination's own
	// dictionary, and a reader resolves every record of the segment through it; the copied bytes
	// are keyed by names (an inline source) or by the SOURCE segment's ids (an interned one). So
	// each source key form gets a destination of its own: one with no dictionary for records from
	// inline segments, and for records from an interned segment one carrying an exact copy of that
	// segment's dictionary, so every id names what it named before. The whole wire is copied --
	// for a columnarized source that includes the columns, as the ordinary copy does -- under the
	// target codec, with the source's header flags.
	//
	// A record whose wire cannot be read at all (an unusable dictionary, a damaged columnar
	// payload, bytes that do not decompress) is a different matter: the source segment holds what
	// Fsck and Repair work from, and a copy would not carry it. That shard is left uncompacted and
	// the segment marked (compactBlocked) so later passes do not repeat the attempt.
	type preserveStream struct {
		cur  *segment
		dict []byte // the source's serialized dictionary; nil for inline sources
	}
	preserveStreams := map[*segDictHandle]*preserveStream{}
	var preserveSegs []*segment
	finalizePreserve := func(ps *preserveStream) {
		if ps.cur == nil || ps.dict == nil {
			return
		}
		off, ok := ps.cur.appendDict(ps.dict)
		if !ok {
			abort = true // sized for it below, so this does not happen; never publish ids without names
			return
		}
		ps.cur.dict.Store(&segDictHandle{data: ps.cur.data, base: off + recKeyOff + 4, rec: off})
	}
	shardIdx := -1
	preserveUndecodable := func(src *segment, o uint32, seq uint64, key, w []byte, cause error) (*segment, uint32) {
		h := src.dict.Load()
		ps := preserveStreams[h]
		if ps == nil {
			ps = &preserveStream{}
			if h != nil {
				names := make([]string, h.count())
				for i := range names {
					names[i] = string(h.name(uint32(i)))
				}
				ps.dict = appendSegDict(nil, names)
			}
			preserveStreams[h] = ps
		}
		body, bodyFlag := storeBody(target, nil, w, c.rawWhole())
		rl := recordLen(len(key), len(body))
		need := rl
		if ps.dict != nil {
			need += recordLen(0, len(ps.dict))
		}
		if ps.cur == nil || ps.cur.used+need > len(ps.cur.data) {
			finalizePreserve(ps)
			ps.cur = newDst(&preserveSegs, need, target)
			ps.cur.preservesUndecodable = true
		}
		off, ok := ps.cur.appendFlagged(seq, noLoc, key, body, srcHdrFlags(src.data, o)|bodyFlag)
		if !ok {
			abort = true
			return nil, 0
		}
		// Counted once per process: a record already preserved by an earlier pass is copied again
		// by every later one, and reporting it each time would bury a new one.
		if !src.preservesUndecodable {
			if shardIdx < 0 {
				shardIdx = slices.Index(c.shards, sh)
			}
			compactPreservedUndecodable.Add(1)
			if hook := CompactUndecodableHook; hook != nil {
				hook(CompactUndecodable{Dir: c.dir, Shard: shardIdx, Key: string(key), Err: cause.Error()})
			}
		}
		return ps.cur, off
	}
	// blockShard marks src, whose record at key could not be read at all, so no later pass
	// rewrites the shard while src is in it.
	blockShard := func(src *segment, key []byte, cause error) {
		abort = true
		if !src.compactBlocked.CompareAndSwap(false, true) {
			return
		}
		if shardIdx < 0 {
			shardIdx = slices.Index(c.shards, sh)
		}
		compactBlockedSegments.Add(1)
		if hook := CompactUndecodableHook; hook != nil {
			hook(CompactUndecodable{Dir: c.dir, Shard: shardIdx, Key: string(key), Err: cause.Error(), Blocked: true})
		}
	}
	// appendInterned encodes ad interned (with a hot header) against st and appends it to stream
	// *curp, rolling to a fresh segment+stream (finalizing the old one's dict) when it would not
	// fit with the dict reserve. Returns the destination segment and record offset.
	// srcWire returns a source record's DECOMPRESSED bytes without decoding them. It is what the
	// wire-level re-intern below consumes; decodeSrc, which builds an ast, is the fallback.
	srcWire := func(seg *segment, o uint32) ([]byte, bool) {
		w, err := c.recordWireIn(seg, seg.data, o, decBuf[:0])
		if err != nil {
			return nil, false
		}
		decBuf = w
		return w, true
	}
	// appendInternedWire is appendInterned without the ast. Re-interning a record means rewriting
	// how its attribute NAMES are keyed, which is a byte-level rewrite (see
	// wire.AppendInternedFromInline) -- decoding the record into an ast and encoding the ast back
	// was 71% of a real compaction pass's allocation, 35% of it in readString copying every string
	// value into a fresh Go string for the encoder to write straight out again.
	//
	// It reports false for a record the transcode will not take (already interned, standalone,
	// carrying a sealed value, or malformed), and the caller falls back to the ast path, which opens
	// sealed values with the key and re-seals them in the interned form. While the store is not
	// certified clean it also refuses a record holding a value the policy seals stored unsealed (see
	// sealCopyPending): the transcode would copy it as it is, and the ast path's encode seals it.
	appendInternedWire := func(streamSegs *[]*segment, curp **segment, st *internStream, seq uint64, key, w []byte, dict *segDictHandle) (*segment, uint32, bool) {
		if c.sealCopyPending() && c.recordHasUnsealedValue(dict, w) {
			sealedOnCopy.Add(1)
			internViaAST.Add(1)
			return nil, 0, false
		}
		if *curp == nil {
			*curp = newDst(streamSegs, 0, target)
			*st = newStream()
		}
		out, ok := compactTranscode(wireBuf[:0], wire.Ad(w), st.table, st.hot)
		if !ok {
			internViaAST.Add(1)
			return nil, 0, false
		}
		wireBuf = out
		refreshHot(st)
		body, bodyFlag := storeBody(target, encBuf[:0], out, c.rawWhole())
		encBuf = body
		rl := recordLen(len(key), len(body))
		if (*curp).used+rl+reserve > len((*curp).data) {
			finalizeInterned(*curp, st)
			*st = newStream()
			// A fresh stream means a fresh table, so the ids have to be reassigned against it,
			// and the re-encoded record is not the same size as the one rl was measured from.
			// So re-encode FIRST and size the destination from what came out. Sizing it from
			// the old encoding was only safe while the new one happened to be no larger -- and
			// when the record is bigger than a segment of its own, that slack is all there is.
			out, ok = compactTranscode(wireBuf[:0], wire.Ad(w), st.table, st.hot)
			if !ok {
				internViaAST.Add(1)
				return nil, 0, false
			}
			wireBuf = out
			refreshHot(st)
			body, bodyFlag = storeBody(target, encBuf[:0], out, c.rawWhole())
			encBuf = body
			rl = recordLen(len(key), len(body))
			*curp = newDst(streamSegs, rl+reserve, target)
		}
		off, ok := (*curp).appendFlagged(seq, noLoc, key, body, bodyFlag)
		if !ok {
			// Nowhere to put it. Offset 0 is a real record's offset, so handing it back would
			// point the directory at whatever else is there; refuse and let the ast path take it.
			internViaAST.Add(1)
			return nil, 0, false
		}
		// Counted here, not at the transcode above: the rollover path can still refuse and hand
		// the record to the ast fallback, and a counter used to check "no silent fallbacks" has
		// to report the route the record actually went out by.
		internViaWire.Add(1)
		return *curp, off, true
	}
	appendInterned := func(streamSegs *[]*segment, curp **segment, st *internStream, seq uint64, key []byte, ad *ast.ClassAd) (*segment, uint32) {
		if *curp == nil {
			*curp = newDst(streamSegs, 0, target)
			*st = newStream()
		}
		// A value that will not seal aborts the round, as a dictionary overflow does: the record
		// cannot be written sealed, and writing it any other way is writing the secret in the clear.
		// The shard stays uncompacted, its sources in place.
		var err error
		if wireBuf, err = c.encodeInterned(wireBuf[:0], ad, st.table, st.hot); err != nil {
			abort = true
			return nil, 0
		}
		refreshHot(st) // pick up any hot names this ad interned, for later records
		body, bodyFlag := storeBody(target, encBuf[:0], wireBuf, c.rawWhole())
		encBuf = body
		rl := recordLen(len(key), len(body))
		if (*curp).used+rl+reserve > len((*curp).data) {
			finalizeInterned(*curp, st)
			*st = newStream()
			// Re-encoded against a fresh table the record is not the size rl was measured from,
			// so size the destination from the new encoding, not the one it replaces.
			if wireBuf, err = c.encodeInterned(wireBuf[:0], ad, st.table, st.hot); err != nil {
				abort = true
				return nil, 0
			}
			refreshHot(st)
			body, bodyFlag = storeBody(target, encBuf[:0], wireBuf, c.rawWhole())
			encBuf = body
			rl = recordLen(len(key), len(body))
			*curp = newDst(streamSegs, rl+reserve, target)
		}
		off, ok := (*curp).appendFlagged(seq, noLoc, key, body, bodyFlag)
		if !ok {
			// Offset 0 is a real record's offset; returning it for a record that was not
			// written would point the directory somewhere else entirely. Leave the shard alone.
			abort = true
			return nil, 0
		}
		return *curp, off
	}

	for _, seg := range sources {
		for off := 0; off < seg.used; {
			o := uint32(off)
			if end, ok := seg.damaged().skip(o); ok {
				off = int(end)
				continue
			}
			total := recTotalLen(seg.data, o)
			if total == 0 {
				break
			}
			seq := recSeq(seg.data, o)
			if recIsMarker(seg.data, o) {
				// Carry an in-window checkpoint forward (to history). A dictionary or columnar
				// record is rebuilt by whatever writes the destination, never copied.
				//
				// The body comes across verbatim. A delete marker is a time checkpoint whose
				// body continues past the millis with the key it deletes, and that key is the
				// only durable evidence the delete happened -- rebuilding the marker from its
				// millis alone would keep the sequence and silently drop the key.
				body := recPayload(seg.data, o)
				_, isDelete := recDeleteMarkerKey(seg.data, o)
				keep := seq > retain || (isDelete && seq > watchFloor)
				if keep && recIsTimeMarker(seg.data, o) {
					markerReserve := 0
					if intern {
						markerReserve = reserve
					}
					need := recordLen(0, len(body)) + markerReserve
					if hcur == nil || hcur.used+need > len(hcur.data) {
						finalizeInterned(hcur, &hcurStream) // no-op unless interning
						hcur = newDst(&histSegs, need, target)
						if intern {
							hcurStream = newStream()
						}
					}
					hcur.appendMarkerBody(seq, body)
				}
				off += int(total)
				continue
			}
			sup := recSuperseded(seg.data, o)
			// A DELTA holds only what one write changed, and the INTERNING path below decodes
			// each record and encodes it afresh -- which turns a fragment into something every
			// later reader believes is a whole ad. The recompress-only path copies the stored
			// bytes and carries the flag with them (see the appendFlagged calls), so it is safe
			// and is not guarded here; only the re-encoding path is.
			//
			// collapseBeforeRewrite is supposed to leave no LIVE delta, so one here is an
			// invariant violation: abort, which leaves the shard uncompacted rather than
			// rewritten wrongly, and lets the next attempt collapse again. A SUPERSEDED delta
			// still inside the travel window IS reachable -- in the window after time travel is
			// switched on over a delta store -- and is dropped rather than carried: losing a
			// historical version is recoverable, serving a fragment as a whole ad is not.
			if intern && recIsDelta(seg.data, o) {
				if sup == seqMax {
					compactLiveDeltas.Add(1)
					abort = true
					break
				}
				compactDroppedDeltas.Add(1)
				off += int(total)
				continue
			}
			if sup == seqMax {
				// Current version -> live stream (rebuilt into the directory).
				key := recKey(seg.data, o)
				var dstSeg *segment
				var dstOff uint32
				if intern {
					placed := false
					if w, ok := srcWire(seg, o); ok {
						if ds, doff, ok2 := appendInternedWire(&dstSegs, &cur, &curStream, seq, key, w, seg.dict.Load()); ok2 {
							dstSeg, dstOff, placed = ds, doff, true
						}
					}
					if !placed {
						ad, w, derr := decodeSrc(seg, o)
						switch {
						case ad != nil:
							dstSeg, dstOff = appendInterned(&dstSegs, &cur, &curStream, seq, key, ad)
						case w != nil:
							dstSeg, dstOff = preserveUndecodable(seg, o, seq, key, w, derr)
						default:
							blockShard(seg, key, derr)
						}
						if abort {
							break
						}
					}
				} else {
					outAd, outCodec, outFlags, rerr := recompress(seg, o)
					if rerr != nil {
						blockShard(seg, key, rerr)
						break
					}
					rl := recordLen(len(key), len(outAd))
					if cur == nil || cur.codec != outCodec || cur.used+rl > len(cur.data) {
						cur = newDst(&dstSegs, rl, outCodec)
					}
					dstOff, _ = cur.appendFlagged(seq, noLoc, key, outAd, srcHdrFlags(seg.data, o)|outFlags)
					dstSeg = cur
				}
				moved = append(moved, movedRec{
					srcSeg: seg, srcOff: o,
					dstSeg: dstSeg, dstOff: dstOff,
					key:  append([]byte(nil), key...),
					hash: c.h.Hash(key),
				})
			} else if sup > retain {
				// Superseded but still within the travel window -> history stream,
				// preserving its original supersededBySeq (supersedeRec keeps the
				// segment's live/dead counters right: appended live, then retired).
				key := recKey(seg.data, o)
				if intern {
					if w, ok := srcWire(seg, o); ok {
						if hs, hoff, ok2 := appendInternedWire(&histSegs, &hcur, &hcurStream, seq, key, w, seg.dict.Load()); ok2 {
							hs.supersedeRec(hoff, sup)
							off += int(total)
							continue
						}
					}
					var hseg *segment
					var hoff uint32
					ad, w, derr := decodeSrc(seg, o)
					switch {
					case ad != nil:
						hseg, hoff = appendInterned(&histSegs, &hcur, &hcurStream, seq, key, ad)
					case w != nil:
						hseg, hoff = preserveUndecodable(seg, o, seq, key, w, derr)
					default:
						blockShard(seg, key, derr)
					}
					if abort {
						break
					}
					hseg.supersedeRec(hoff, sup)
				} else {
					outAd, outCodec, outFlags, rerr := recompress(seg, o)
					if rerr != nil {
						blockShard(seg, key, rerr)
						break
					}
					rl := recordLen(len(key), len(outAd))
					if hcur == nil || hcur.codec != outCodec || hcur.used+rl > len(hcur.data) {
						hcur = newDst(&histSegs, rl, outCodec)
					}
					dstOff, _ := hcur.appendFlagged(seq, noLoc, key, outAd, srcHdrFlags(seg.data, o)|outFlags)
					hcur.supersedeRec(dstOff, sup)
				}
			}
			// else: superseded at or below the retain floor -> reclaimed (dropped).
			off += int(total)
		}
		if abort {
			break
		}
	}
	if intern && !abort {
		finalizeInterned(cur, &curStream)
		finalizeInterned(hcur, &hcurStream)
	}
	if !abort {
		for _, ps := range preserveStreams {
			finalizePreserve(ps)
		}
	}
	if abort {
		// Unpublished destinations: unmap + unlink them and leave the shard uncompacted (its
		// sources remain in place; sh.act stays as Phase 1 / concurrent writes left it).
		for _, s := range dstSegs {
			_ = s.reap() //nolint:errcheck // best effort: the segment is already out of service, so a failed munmap or unlink leaks a file rather than corrupting one
		}
		for _, s := range histSegs {
			_ = s.reap() //nolint:errcheck // best effort: the segment is already out of service, so a failed munmap or unlink leaks a file rather than corrupting one
		}
		for _, s := range preserveSegs {
			_ = s.reap() //nolint:errcheck // best-effort, as for the destinations above
		}
		return
	}

	// Make destination records durable BEFORE any source is retired (crash safety).
	for _, seg := range dstSegs {
		_ = seg.flush()
	}
	for _, seg := range histSegs {
		_ = seg.flush()
	}
	for _, seg := range preserveSegs {
		_ = seg.flush()
	}

	// Phase 3 (lock): finalize, rebuild the directory, and install.
	sh.mu.Lock()
	allDst := append(append(append([]*segment{}, dstSegs...), histSegs...), preserveSegs...)
	baseID := uint32(len(sh.segs))
	for i, s := range allDst {
		s.id = baseID + uint32(i)
	}
	// Transfer any supersession that happened during Phase 2 onto the destination live
	// copies, so a stale copy is not seen as current (supersedeRec keeps counters right).
	for i := range moved {
		if sup := recSuperseded(moved[i].srcSeg.data, moved[i].srcOff); sup != seqMax {
			moved[i].dstSeg.supersedeRec(moved[i].dstOff, sup)
		}
	}
	// Rebuild the directory from every current record: destination live copies still
	// current, plus the records in post-barrier segments (written during the copy).
	newDir := make(map[uint64]loc, sh.count)
	count, sysCount := 0, 0
	for i := range moved {
		m := &moved[i]
		if recSuperseded(m.dstSeg.data, m.dstOff) != seqMax {
			continue // stale copy of a key updated during Phase 2
		}
		setRecNext(m.dstSeg.data, m.dstOff, dirGetOr(newDir, m.hash))
		newDir[m.hash] = loc{seg: m.dstSeg.id, off: m.dstOff}
		count++
		if isSystemKeyBytes(recKey(m.dstSeg.data, m.dstOff)) {
			sysCount++
		}
	}
	for id := origLen; id < int(baseID); id++ { // post-barrier segments
		seg := sh.segs[id]
		if seg == nil {
			continue
		}
		for off := 0; off < seg.used; {
			o := uint32(off)
			if end, ok := seg.damaged().skip(o); ok {
				off = int(end)
				continue
			}
			total := recTotalLen(seg.data, o)
			if total == 0 {
				break
			}
			// Every record, not only the current ones. A key written during the copy can have
			// several versions here -- a whole record and the deltas over it -- and the bucket
			// chain is the only route to them while this is the write target: the sealed probe
			// skips the active segment. Linking just the current record to the directory cut it
			// off from the versions behind it, so every read of the key, and its collapse at the
			// next seal, fell back to reading the whole segment. In offset order each record
			// links to the bucket's previous one, which ends the chain at the moved copies, as
			// relinkActiveChains lays out the write target at open.
			if !recIsMarker(seg.data, o) {
				key := recKey(seg.data, o)
				h := c.h.Hash(key)
				setRecNext(seg.data, o, dirGetOr(newDir, h))
				newDir[h] = loc{seg: seg.id, off: o}
				if recSuperseded(seg.data, o) == seqMax {
					count++
					if isSystemKeyBytes(key) {
						sysCount++
					}
				}
			}
			off += int(total)
		}
	}

	sh.segs = append(sh.segs, allDst...)
	sh.segsChanged()
	// Retire only the source (working-set) segments; pure-history segments left in
	// place above are kept. RAM segments are dropped (GC frees them once scans release
	// their windows); mmap segments munmap+unlink once unpinned.
	var toReap, retiredSegs []*segment
	retired := make(map[*segment]struct{})
	for i := 0; i < origLen; i++ {
		seg := sh.segs[i]
		if seg == nil {
			continue
		}
		if _, isSrc := sourceSet[seg]; !isSrc {
			continue // pure-history segment kept in place
		}
		retired[seg] = struct{}{}
		retiredSegs = append(retiredSegs, seg)
		if seg.retire() {
			toReap = append(toReap, seg)
		}
		sh.segs[i] = nil
		sh.segsChanged()
	}
	// Drop retired segments from the pending-sync lists: their live records were copied
	// forward and the segments are being unlinked, so a later sync must not msync one (a
	// segment concurrently being reaped). An in-flight sync that already captured one pins
	// it (see shard.sync), which deferred that reap above.
	if len(retired) > 0 {
		if kept := sh.dirty[:0]; len(sh.dirty) > 0 {
			for _, s := range sh.dirty {
				if _, gone := retired[s]; !gone {
					kept = append(kept, s)
				}
			}
			sh.dirty = kept
		}
		if kept := sh.dirtySup[:0]; len(sh.dirtySup) > 0 {
			for _, s := range sh.dirtySup {
				if _, gone := retired[s.seg]; !gone {
					kept = append(kept, s)
				}
			}
			sh.dirtySup = kept
		}
	}
	sh.dir = newDir
	sh.forgetEvictions()
	sh.count = count
	sh.sysCount = sysCount
	// Reuse the last live destination as the new append target -- but NOT when interning: an
	// interned destination is sealed with a dictionary and cannot take new inline writes.
	// Leaving sh.act nil makes the next write allocate a fresh inline active segment.
	if !intern && len(dstSegs) > 0 {
		sh.act = dstSegs[len(dstSegs)-1]
	}
	// Superseded/delete evidence at or below the retain floor was just dropped; raise
	// the transaction GC floor to it so a snapshot older than the floor can no longer
	// trust a bucket-chain walk for a currently-absent key (see conflictSince). With
	// time travel off the floor is the current commit sequence, exactly as before.
	if retain > sh.gcFloor {
		sh.gcFloor = retain
	}
	// Checkpoints for versions that just aged out of the window are no longer needed.
	sh.tseq.trim(retain)
	sh.mu.Unlock()

	for _, seg := range toReap {
		// reapAndHook (not bare reap) so a sealed segment's mmap sidecar index is unmapped
		// with its data (onReap); a no-op for segments without a sidecar. toReap holds only
		// unpinned segments, so unmapping now is safe.
		_ = seg.reapAndHook() //nolint:errcheck // best effort: the segment is already out of service, so a failed munmap or unlink leaks a file rather than corrupting one
	}
	sh.noteRetired(retiredSegs) // pinned ones are unlinked at their last unpin
}

// dirGetOr returns the directory head for hash h, or noLoc.
func dirGetOr(dir map[uint64]loc, h uint64) loc {
	if l, ok := dir[h]; ok {
		return l
	}
	return noLoc
}
