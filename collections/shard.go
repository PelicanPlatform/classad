package collections

import (
	"bytes"
	"encoding/binary"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/PelicanPlatform/classad/classad"
)

// shard owns an independent slice of the keyspace: a directory mapping a key hash
// to the head of a bucket chain, the arena segments the records live in, and a
// monotonic commit sequence used for MVCC scan visibility. Each shard is locked
// independently to reduce contention.
type shard struct {
	mu sync.RWMutex
	// closed is set, under mu, when the collection's teardown empties the shard. A write that
	// takes the lock after it finds nothing to write into and must not try (see ErrClosed).
	closed bool
	dir    map[uint64]loc // key hash -> head of bucket chain (pointer-free value)
	segs   []*segment     // indexed by segment id (id == index)
	act    *segment       // current append target
	// zpre is the zone prefix for segs (zoneprefix.go), built on demand by the zone-scoped reads.
	zpre atomic.Pointer[zonePrefix]

	// cuCands is index catch-up's list of candidate segments, so finding them is not a walk of
	// every segment on every read (catchUpCandidates). Every store into segs -- appending,
	// replacing or clearing a slot -- is followed by segsChanged, which drops it; the next
	// catch-up rebuilds it. Dropped under the write lock (or by Open, before the shard is shared),
	// rebuilt under the read lock.
	cuCands atomic.Pointer[catchUpCands]

	// keyEvictWalks counts evictSegKeys walks over a segment's keys, under the write lock. A
	// sealed segment is walked once per eviction it needs, not once per seal (see
	// segment.keysEvicted); tests read it to hold that.
	keyEvictWalks int

	// sealSeq counts append-only segment seals (a rollover to a new active segment). An
	// archive watches it to build the just-sealed segment's sidecar index eagerly, off the
	// write lock, instead of waiting for the next periodic reindex. Bumped under the write
	// lock; read lock-free.
	sealSeq atomic.Uint64
	// sealedPending marks that this shard sealed a segment whose delta chains have not been
	// collapsed yet, and pendingSeal names those segments. The segments are needed explicitly
	// because the collapse runs AFTER the seal, by which point sh.act is the new segment and
	// the fragments to collapse are in the old one. Both are written under the write lock.
	sealedPending atomic.Bool
	pendingSeal   []*segment

	// colSealQ names the segments sealed since the last seal-time columnarization hook ran, and
	// colSealPending flags that it is non-empty. Like pendingSeal they are filled under the write
	// lock by writeRecord and drained after the commit (Collection.columnarizeAtSeal), which decides
	// whether each segment is handed to the columnarizing worker. See colseal.go.
	colSealQ       []*segment
	colSealPending atomic.Bool

	// needsSealIndex marks that this shard has a sealed segment with no key index yet. It gates
	// the post-commit index build so that a commit which sealed nothing pays one atomic load
	// rather than a walk of every segment in the shard -- that walk was on the path of EVERY
	// commit, which is not somewhere to put O(segments) work.
	needsSealIndex atomic.Bool

	// appendOnly makes this a pure append log (see Options.AppendOnly): put appends
	// without superseding or indexing by key, del is a no-op, and compaction is
	// skipped. Set once at construction; never mutated.
	appendOnly bool

	// zoneAttrs are the attributes kept as per-segment numeric [min,max] zone maps
	// (see Options.ZoneAttrs). Only meaningful with appendOnly. A sealed segment's
	// zones let a range/equality query skip it wholesale (see zonemap.go). zoneInline
	// selects name- vs id-based attribute lookup, matching the record encoding (set
	// true for a persistent/inline collection in Open). Set at construction; the
	// inline flag is finalized in Open. Never mutated after.
	zoneAttrs  []zoneAttr
	zoneInline bool
	// sealsName is the collection's sealing policy (Collection.shouldEncrypt), or nil when it has no
	// key. A zone map is never kept for an attribute it names: the map is derived from values, and a
	// record written before the attribute was sealed holds its value in the clear. Set at
	// construction; never mutated (the policy it calls is read live).
	sealsName func(string) bool
	// freshSeal is the collection's freshSealBody, or nil when it has no sealer: called under the
	// write lock on every record a commit stores, with the sealGen the record was encoded under.
	freshSeal func(body []byte, codec Codec, raw bool, gen uint64) ([]byte, bool)
	// profAttr is the attribute a sealed segment's retention profile is built over
	// (Retention.EvictByAttr, else MaxAgeAttr); empty means no profile is kept. It is an
	// atomic because SetRetention may change the eviction axis while the store is running,
	// while seal reads it under the shard lock. A segment keeps the profile it was sealed
	// with: a profile over a different attribute is rejected on read (parseProfileBlob
	// takes the wanted attribute), so changing the axis simply leaves older segments
	// unprofiled until they are rewritten, exactly as changing ZoneAttrs does.
	profAttr atomic.Pointer[string]
	// profBucket is the profile's quantile resolution in stored bytes, when configured
	// explicitly. Zero derives it from segSize. Set at construction.
	profBucket int64

	commitSeq uint64 // bumped once per committed batch; scan snapshots capture it
	count     int    // number of live keys, system-keyed ones included
	// sysCount is how many of count are system-keyed (a leading NUL; see syskey.go).
	// Maintained in step with count everywhere count is, so the client-visible row
	// count -- what Len reports and what a match-all query returns -- is count-sysCount
	// without a scan. The reserved keyspace is stored and compacted like any other
	// record, so nothing else distinguishes those records here.
	sysCount int

	// gcFloor is the retain floor of the most recent reclamation: superseded/delete
	// evidence at or below it may have been reclaimed. A transaction whose snapshot
	// predates it cannot prove a currently-absent key was not deleted after its
	// snapshot, so conflictSince conservatively treats such a write as a conflict, and a
	// paged read whose snapshot predates it is refused (seqlease.go). Open starts it at
	// the recovered commit sequence, since what an earlier process reclaimed is not
	// recorded. Guarded by mu.
	gcFloor uint64

	// collapsed remembers which of this shard's records are delta-chain collapses, so
	// conflictSince does not take one for a write (see collapseseq.go). Guarded by mu.
	collapsed collapseMemo
	// retiredInChain is set once a read merged a delta chain through a version crash recovery
	// retired at its own sequence (see chainHasRetired). Such a read can succeed stale, so from
	// then on conflictSince stops mapping collapses. It is shared by every shard of a
	// collection: a transaction's stale read of one key can decide its write to a key in
	// another shard. Read through retiredSeen and set through markRetiredSeen.
	retiredInChain *atomic.Bool

	// leases protects paged reads' snapshots from reclamation for leaseFor after they are
	// taken, read through leaseNow (seqlease.go). leaseFor <= 0 disables leasing. Set at
	// construction.
	leases   seqLeases
	leaseFor time.Duration
	leaseNow func() time.Time

	segSize int

	// Group-commit state (see commit.go), guarded by cmu.
	cmu      sync.Mutex
	queue    []*commitReq
	flushing bool
	onSync   func() // durability sync run once per committed batch; nil = no-op

	// Sync coalescing (group commit for the durability msync; see shard.syncFor).
	// syncedSeq is the highest commitSeq a COMPLETED msync pass covers; syncing marks a
	// pass in flight. A syncFor caller already covered rides free; others wait for or
	// lead a pass whose dirty capture postdates their writes. Guarded by smu/scond.
	smu       sync.Mutex
	scond     *sync.Cond
	syncing   bool
	syncedSeq uint64

	// Persistent segment allocation. alloc is nil for an in-memory shard (RAM
	// segments); for a persistent shard it creates an mmap-backed segment file.
	// writeErr is the first segment-allocation failure (sticky; guarded by mu),
	// surfaced to the caller by Put/Update.
	alloc func(id uint32, size int, codec Codec) (*segment, error)
	// allocNamed is alloc with an explicit file-name prefix, so a merge can stage its
	// output under a name recovery ignores. segDir is the shard's directory (for the
	// merge intent marker). Both nil/empty for an in-memory shard.
	allocNamed func(id uint32, size int, codec Codec, prefix string) (*segment, error)
	segDir     string
	writeErr   error
	// syncErr is the first durability-sync (msync) failure, latched sticky and surfaced by
	// writeError like writeErr -- so a commit whose data did not reach disk is not silently
	// reported as durable. A per-commit syncPass runs the msyncs lock-free, so this is an atomic
	// set-once rather than a mu-guarded field. Cleared by Truncate.
	syncErr atomic.Pointer[syncFail]
	// sealRAM, when true, makes this (in-memory) shard's RAM segments seal their sealed
	// index to an anonymous mmap sidecar rather than keep it on the Go heap. It also makes
	// those RAM segments participate in pin/reap (see segment.mapped): the anon mapping is
	// not GC-managed, so scans must pin it and compaction/Close must unmap it. Set once at
	// construction (in-memory + mmap-supported + indexes configured); never mutated.
	sealRAM bool
	dirty   []*segment // segments with unsynced writes since the last sync (persistent)
	// dirtySup lists supersededBySeq fields tombstoned by a delete since the last
	// sync; their pages must be msync'd for the delete to be durable (unlike an
	// overwrite, a delete writes no new record, so recovery's max-seq rule cannot
	// re-derive it — the tombstone itself must reach disk). Guarded by mu.
	dirtySup []supRef
	// lastAct is the most recent write target, kept after maintenance clears act so the next
	// segment allocated can make it durable first (syncOutgoingLocked). Guarded by mu.
	lastAct *segment

	// horizon is the shard's durable horizon (see horizon.go): every commit at or below it is
	// durable, and recovery believes every supersession stamp at or below it. horizonUnknown when
	// no horizon was found at Open (a store last written by an earlier build) and none has been
	// written since. hzMu serializes raising it.
	hzMu    sync.Mutex
	horizon atomic.Uint64

	// Watch support (see watch.go); nil/zero unless WatchHistory > 0. idx is the
	// shard's index (used to tag events for the cursor). hub fans committed changes
	// to live watchers; delLog retains recent deletes for resuming watchers.
	idx    int
	hub    *watchHub
	delLog *deleteLog
	// watchRetain is Options.WatchRetain as a time.Duration in nanoseconds: how far back
	// in WALL-CLOCK time delete markers are kept for a resuming watcher. 0 disables the
	// floor entirely. Atomic because SetWatchRetain reconfigures it and the floor is read
	// under either lock; stored as nanos because there is no atomic.Duration.
	watchRetain atomic.Int64
	// delFloor is the highest sequence at or below which the delete markers in storage can
	// no longer be trusted to be complete, whatever the retention window says. Truncate
	// raises it: it drops every segment, so the markers go with them. Guarded by mu.
	delFloor uint64
	pub      pubOrder // orders live cursors against out-of-order publishes (watch.go)
	// deferred holds the events of deferred appends (commitDeferred) committed while a
	// watcher was attached, in commit order, until a durability sync covers them and
	// publishDeferred hands them to the hub. dmu guards it and nests inside mu; ndeferred
	// is len(deferred) for syncFor's lock-free check. dpub serializes publishDeferred so
	// the events reach the hub in commit order.
	dmu       sync.Mutex
	dpub      sync.Mutex
	deferred  []deferredEvent
	ndeferred atomic.Int32
	// appendFloor (append-only shards; guarded by mu) is the append log's counterpart of
	// the delete journal's horizon: a watch cursor whose seq for this shard is below it
	// cannot resume incrementally, because records it may hold or never saw are gone.
	// Rotate raises it to the oldest retained record's seq, Truncate to the seq it
	// commits at, and Open initializes it from what recovery found (see
	// droppedFloorLocked).
	appendFloor uint64

	// Chained-parent child counting (see store.go). childParentHash, if set, maps a
	// key to its parent's dir-hash and reports whether the key is a chained child;
	// it is nil unless the collection is configured with ParentKeyFor. childCount
	// tracks, per parent dir-hash, how many live children chain to it, so Delete can
	// tell in O(1) when a structural parent's last child has left (auto-delete)
	// without scanning the shard. The parent is co-located in this shard, so the
	// count is complete here. Keyed by hash (pointer-free) rather than the parent
	// key: a hash collision can only mask an auto-delete (a lingering empty parent),
	// never trigger a wrong one -- childCount[h] reaching zero means every parent
	// hashing to h has zero children, so this parent does too. Guarded by mu.
	childParentHash func(key []byte) (uint64, bool)
	childCount      map[uint64]int

	// tseq is this shard's time->seq checkpoint index for point-in-time queries
	// (see timeseq.go). Empty and unused unless the collection has TimeTravel enabled.
	tseq shardTimeIndex
	// tt points at the collection's time-travel config (shared, swappable at runtime);
	// nil-config means disabled. Set once at construction.
	tt *atomic.Pointer[ttConfig]

	// metrics accumulates this shard's operational timings (write-lock wait/hold,
	// segment allocation, durability sync). See opstats.go.
	metrics shardMetrics
}

// profileAttr is the attribute this collection's sealed segments are profiled over, or "" for
// none. Every shard is given the same value (construction and SetRetention set them together),
// so any one of them answers for the collection -- and a collection that HAS profiles is
// append-only, which is a single shard by construction.
func (c *Collection) profileAttr() string {
	if len(c.shards) == 0 {
		return ""
	}
	return c.shards[0].profileAttr()
}

// profileAttr is the attribute this shard's sealed segments are profiled over, or "" for none.
func (sh *shard) profileAttr() string {
	if p := sh.profAttr.Load(); p != nil {
		return *p
	}
	return ""
}

// profileBucketBytes is the profile's quantile resolution: the configured value, else
// defaultProfileBucketBytes, lowered only where that would leave a segment with no internal
// resolution at all.
//
// A segment holding fewer than a couple of buckets offers the cutoff search nothing -- it is
// all-or-nothing, droppable whole but never trimmable -- so a deployment running segments
// near or below the default bucket size would silently lose the trim path. The cap is a
// FLOOR-ward adjustment only: it never coarsens the default on a large segment, where finer
// buckets cost a few sidecar bytes and buy a tighter cutoff.
func (sh *shard) profileBucketBytes() int64 {
	if sh.profBucket > 0 {
		return sh.profBucket
	}
	b := int64(defaultProfileBucketBytes)
	if sh.segSize > 0 {
		if perSeg := int64(sh.segSize) / profileBucketsPerSegment; perSeg > 0 && perSeg < b {
			b = perSeg
		}
	}
	return b
}

// setProfileAttr points this shard's future seals at attr ("" disables profiling).
func (sh *shard) setProfileAttr(attr string) {
	sh.profAttr.Store(&attr)
}

// lockWrite acquires the shard write lock, returning the timestamps unlockWrite needs
// to attribute time to the writeWait (blocked acquiring) and writeHold (blocking the
// world) counters. Every lockWrite must be paired with an unlockWrite.
func (sh *shard) lockWrite() (acq, held time.Time) {
	acq = time.Now()
	sh.mu.Lock()
	held = time.Now()
	return
}

// unlockWrite releases the shard write lock and records the wait/hold timings. The
// counter updates run after Unlock so they never extend the critical section.
func (sh *shard) unlockWrite(acq, held time.Time) {
	hold := time.Since(held)
	sh.mu.Unlock()
	sh.metrics.writeWait.observe(held.Sub(acq))
	sh.metrics.writeHold.observe(hold)
}

// syncFail boxes a latched durability-sync error so it can live in an atomic.Pointer.
type syncFail struct{ err error }

// supRef identifies a supersededBySeq field (a record's tombstone) that must be
// flushed to disk for a persistent shard.
type supRef struct {
	seg *segment
	off uint32
}

func newShard(segSize int, onSync func()) *shard {
	sh := &shard{
		dir:      make(map[uint64]loc),
		segSize:  segSize,
		onSync:   onSync,
		leaseFor: defaultSeqCursorLease,
		leaseNow: time.Now,

		retiredInChain: new(atomic.Bool),
	}
	sh.scond = sync.NewCond(&sh.smu)
	return sh
}

// retiredSeen reports whether any read in the collection merged a delta chain through a retired
// version (see shard.retiredInChain). A shard built without the flag answers true, which only
// stops collapse mapping.
func (sh *shard) retiredSeen() bool {
	return sh.retiredInChain == nil || sh.retiredInChain.Load()
}

// markRetiredSeen records that a read merged a delta chain through a retired version.
func (sh *shard) markRetiredSeen() {
	if sh.retiredInChain != nil {
		sh.retiredInChain.Store(true)
	}
}

// allocSeg creates a new segment via the persistent factory if configured, else a
// RAM segment. On a persistent-allocation error it records the sticky writeErr and
// returns nil; the caller must treat the write as failed. Caller holds the write
// lock.
// allocFailHook is a test seam: when non-nil and it returns a non-nil error, segment allocation
// fails with that error, simulating a disk-full (ENOSPC) or other write fault mid-operation. The
// failure takes the same path a real allocator error does (sets sh.writeErr, surfaced to Put's
// caller), so tests can exercise graceful handling deterministically. Nil in production.
var allocFailHook func() error

func (sh *shard) allocSeg(id uint32, size int, codec Codec) *segment {
	start := time.Now()
	defer func() { sh.metrics.segAlloc.observe(time.Since(start)) }()
	if allocFailHook != nil {
		if err := allocFailHook(); err != nil {
			if sh.writeErr == nil {
				sh.writeErr = err
			}
			return nil
		}
	}
	if sh.alloc == nil {
		s := newSegment(id, size, codec)
		s.pinReap = sh.sealRAM // pin/reap-eligible so its anon sidecar tears down safely
		return s
	}
	seg, err := sh.alloc(id, size, codec)
	if err != nil {
		if sh.writeErr == nil {
			sh.writeErr = err
		}
		return nil
	}
	return seg
}

// allocRewrite allocates a segment-rewrite's DESTINATION, whichever backing this shard has:
// a staged file under prefix (a name recovery ignores) for a persistent shard, a RAM arena for
// an in-memory one. The prefix is meaningless without a file and is simply unused there.
//
// It exists so a rewrite does not have to ask whether the shard is persistent. Segment rewrites
// are a storage LAYOUT decision, and an in-memory shard has segments and a layout like any
// other; what it lacks is the crash-recovery protocol around the swap, which is
// commitSegmentRewrite's business, not the allocator's. Compaction already allocates both ways
// (see newDst in compactShard); this is the same choice, named once.
//
// Returns nil if the backing allocator failed, which the caller treats as "do not rewrite".
func (sh *shard) allocRewrite(id uint32, size int, codec Codec, prefix string) *segment {
	if sh.allocNamed == nil {
		s := newSegment(id, size, codec)
		s.pinReap = sh.sealRAM // pin/reap-eligible so an anon sidecar tears down safely
		return s
	}
	seg, err := sh.allocNamed(id, size, codec, prefix)
	if err != nil {
		return nil
	}
	return seg
}

func (sh *shard) dirGet(h uint64) loc {
	if l, ok := sh.dir[h]; ok {
		return l
	}
	return noLoc
}

// oldestRecordSeqLocked returns the seq of the first record in the oldest live segment of
// an append-only shard, or 0 when the shard holds no records. Reads the record directly
// rather than trusting seg.minSeq so it is correct whether or not the time-travel pruning
// counters are maintained on the write path. Caller holds at least the read lock.
func (sh *shard) oldestRecordSeqLocked() uint64 {
	for _, seg := range sh.segs {
		if seg == nil || seg.used == 0 {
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
			if !recIsMarker(seg.data, o) {
				return recSeq(seg.data, o)
			}
			off += int(total)
		}
	}
	return 0
}

// droppedFloorLocked is the append floor implied by the records still retained, for use
// after records were dropped by means this process did not witness (recovery) or did not
// track exactly (Rotate): the oldest retained record's seq -- records of the same commit
// may have sat in a dropped segment, so a cursor just below it is not trusted -- or, with
// nothing retained, commitSeq (everything ever issued is gone). Caller holds the lock.
func (sh *shard) droppedFloorLocked() uint64 {
	if f := sh.oldestRecordSeqLocked(); f > 0 {
		return f
	}
	return sh.commitSeq
}

// appendCatchupView pins the windows a watch catch-up reads at sReg and returns them with
// the append floor, both from one read-lock hold so a Rotate or Truncate cannot fall
// between them. The caller must releaseWindows(wins).
func (sh *shard) appendCatchupView(sReg uint64) (wins []segWindow, floor uint64) {
	sh.mu.RLock()
	defer sh.mu.RUnlock()
	return sh.buildWindowsLocked(sReg), sh.appendFloor
}

// segAt returns the segment for a location's index, or nil if the index is out of range or
// that slot has been reaped. A recNext chain link should only ever reference a live segment;
// a link into a nonexistent one is corruption (e.g. a stale link left behind by a reaped
// segment). Returning nil lets a chain walk terminate defensively rather than panic on an
// out-of-range index. site names the walk, for CorruptChainLinkCounts. Caller holds at least the
// read lock.
func (sh *shard) segAt(id uint32, site chainSite) *segment {
	if int(id) >= len(sh.segs) {
		noteCorruptLink(linkSegOutOfRange, site)
		return nil
	}
	if sh.segs[id] == nil {
		noteCorruptLink(linkSegReaped, site)
	}
	return sh.segs[id]
}

// segForLoc returns the segment a chain link points into, or nil if the link cannot be a record: the
// segment is gone, OR the offset does not lie wholly inside it. Every bucket-chain walk goes through this,
// so a walk added later cannot forget half the check.
//
// The offset half was the second production crash here:
//
//	panic: runtime error: slice bounds out of range [:67269717] with capacity 148816
//
// The index check catches a loc decoded out of bytes that are no longer a record header. This catches the
// other case: a loc that was perfectly valid for a segment which has since been REWRITTEN to a different
// size. A reseal re-encodes every record and sizes its segment exactly, so old offsets move and may land
// past the end of the new file -- which is what the open-time seal migration left behind by swapping
// segments in without reconciling the directory (fixed in MigrateSealedAttrs; this is the backstop, not
// the fix). Reading a length field from outside a record yields a length, not an error, which is why the
// symptom was a wild slice bound rather than anything naming the cause.
//
// site names the caller's walk, for CorruptChainLinkCounts. Caller holds at least the read lock.
func (sh *shard) segForLoc(l loc, site chainSite) *segment {
	seg := sh.segAt(l.seg, site)
	if seg == nil {
		return nil
	}
	if !recFits(seg.data, l.off) {
		noteCorruptLink(linkOffsetOutside, site)
		return nil
	}
	return seg
}

// findCurrent walks the bucket chain from head and returns the location of the
// current (non-superseded) record whose key matches, if any. Collisions and
// superseded versions are skipped by comparing the inline key and the atomic
// supersededBySeq field. Caller holds at least the read lock.
func (sh *shard) findCurrent(head loc, key []byte) (loc, bool) {
	for l := head; l.valid(); {
		seg := sh.segForLoc(l, siteFindCurrent)
		if seg == nil {
			break // link into a nonexistent segment, or an offset that cannot be a record: end of chain
		}
		if recSuperseded(seg.data, l.off) == seqMax && bytes.Equal(recKey(seg.data, l.off), key) {
			return l, true
		}
		l = recNext(seg.data, l.off)
	}
	return noLoc, false
}

// put inserts or updates key with the given ad bytes (compressed with codec) at
// commit sequence seq. A prior current version of the key (if any) is marked
// superseded at seq; the new record is prepended as the bucket head. Caller holds
// the write lock.
func (sh *shard) put(h uint64, key, ad []byte, seq uint64, codec Codec, hdrFlags uint32, ct bool) {
	if sh.closed {
		return // emptied by Close: no segment to write into; the caller reports ErrClosed
	}
	if sh.appendOnly {
		// Append log: write a new record with no bucket-chain link and never supersede
		// or index it. Records accumulate in commit order; there is no per-key current
		// version or directory (Get/Delete-by-key are inert), and Scan/Query see them all.
		if _, ok := sh.writeRecord(seq, noLoc, key, ad, codec, hdrFlags, ct); ok {
			sh.count++
			if isSystemKeyBytes(key) {
				sh.sysCount++
			}
		}
		return
	}
	sh.collapsed.forget(key) // a collapse remembers itself again after this; see putCollapseLocked
	head := sh.dirGet(h)
	// Write the new record first: if segment allocation fails (persistent store,
	// disk full), the key is left unchanged rather than superseded-with-no-successor.
	newLoc, ok := sh.writeRecord(seq, head, key, ad, codec, hdrFlags, ct)
	if !ok {
		return // sh.writeErr is set; surfaced to the caller
	}
	if old, ok := sh.findCurrent(head, key); ok {
		sh.segs[old.seg].supersedeRec(old.off, seq)
	} else if old, ok := sh.lookupSealed(key, h); ok {
		// The key's current version lives in a sealed segment (evicted from the
		// directory). Supersede it there so it does not remain a second live record,
		// and flush the supersession (it lands in an already-synced region).
		seg := sh.segs[old.seg]
		seg.supersedeRec(old.off, seq)
		if sh.alloc != nil {
			sh.dirtySup = append(sh.dirtySup, supRef{seg, old.off})
		}
	} else {
		sh.count++
		if isSystemKeyBytes(key) {
			sh.sysCount++
		}
		// A newly-inserted chained child bumps its parent's live-child count. Re-puts
		// (updates) take the branch above and do not double-count.
		if sh.childParentHash != nil {
			if ph, isChild := sh.childParentHash(key); isChild {
				if sh.childCount == nil {
					sh.childCount = make(map[uint64]int)
				}
				sh.childCount[ph]++
			}
		}
	}
	sh.dir[h] = newLoc
}

// del marks the current version of key superseded at seq (an MVCC tombstone: no
// new record is written). It returns whether a live key was removed and, for a
// chained child, whether that removal dropped its parent's live-child count to
// zero (parentEmptied) -- the signal Delete uses to auto-delete an orphaned
// structural parent. Caller holds the write lock.
func (sh *shard) del(h uint64, key []byte, seq uint64, codec Codec) (removed, parentEmptied bool) {
	if sh.appendOnly || sh.closed {
		return false, false // an append log has no per-key delete
	}
	old, ok := sh.findCurrent(sh.dirGet(h), key)
	if !ok {
		// Not in the active directory; probe the sealed segments (evicted keys).
		old, ok = sh.lookupSealed(key, h)
		if !ok {
			return false, false
		}
	}
	// A persistent shard records the delete in the write target before stamping, as a put writes
	// its record first: recovery takes a stamp nothing in the record stream accounts for as a
	// commit that did not survive (see horizon.go). If the marker cannot be written the key is
	// left as it was.
	if sh.alloc != nil && !sh.writeDeleteMarker(seq, key, codec) {
		return false, false
	}
	sh.collapsed.forget(key)
	seg := sh.segs[old.seg]
	seg.supersedeRec(old.off, seq)
	if sh.alloc != nil {
		sh.dirtySup = append(sh.dirtySup, supRef{seg, old.off}) // flush the tombstone
	}
	sh.count--
	if isSystemKeyBytes(key) {
		sh.sysCount--
	}
	if sh.childParentHash != nil {
		if ph, isChild := sh.childParentHash(key); isChild {
			if n := sh.childCount[ph] - 1; n <= 0 {
				delete(sh.childCount, ph) // keep the map bounded by parents-with-children
				parentEmptied = true
			} else {
				sh.childCount[ph] = n
			}
		}
	}
	return true, parentEmptied
}

// writeRecord appends a record to the active segment and returns its location. A
// new segment is allocated when the active one is full, over-small for the
// record, or was written with a different codec (a segment's records all share
// one codec so reads can decode by segment).
//
// ct reports that the ad names CurrentTime (Collection.namesCurrentTime), for the segment's proof.
func (sh *shard) writeRecord(seq uint64, next loc, key, ad []byte, codec Codec, hdrFlags uint32, ct bool) (loc, bool) {
	rl := recordLen(len(key), len(ad))
	if sh.act == nil || sh.act.codec != codec || sh.act.used+rl > len(sh.act.data) {
		// The segment we're leaving is now sealed (an append log never rewrites it):
		// compute its zone map so later range queries can prune it. No-op unless
		// append-only with ZoneAttrs configured.
		sh.sealZones(sh.act)
		if sh.appendOnly && sh.act != nil {
			sh.sealSeq.Add(1) // a segment just sealed: signal eager sidecar indexing
		}
		if sh.act != nil {
			// Nothing will be appended to it again, so its record-offset table will not grow
			// and no newest-first scan will start there: keeping one per sealed segment is
			// what would make that memory a function of the store (recoffs.go).
			sh.act.dropRecOffs()
			// A segment just sealed. With delta records on, that is the moment every open
			// chain has to be collapsed -- see Collection.collapseSealedChains. The work
			// cannot happen here (this runs under the shard WRITE lock, inside a commit, and
			// collapsing means reading and writing keys), so it is only flagged; the commit
			// runs it on the way out.
			sh.sealedPending.Store(true)
			sh.pendingSeal = append(sh.pendingSeal, sh.act)
			// And it may be columnarized right away, which is likewise decided after the commit,
			// off this lock (colseal.go).
			sh.colSealQ = append(sh.colSealQ, sh.act)
			sh.colSealPending.Store(true)
			// And it needs a key index, which the durable reindex pass will not get to for a
			// while. Flagged rather than built here: this runs under the shard WRITE lock, on
			// the path every commit takes.
			sh.needsSealIndex.Store(true)
		}
		// The write target is changing: make the outgoing one durable before anything is written
		// to the new one, so a crash can only take records off the end of the last write target
		// and never leave a hole that later records survive (see horizon.go).
		if out := sh.act; out != nil {
			sh.syncOutgoingLocked(out)
		} else if sh.lastAct != nil {
			sh.syncOutgoingLocked(sh.lastAct)
		}
		size := sh.segSize
		if rl > size {
			size = rl
		}
		seg := sh.allocSeg(uint32(len(sh.segs)), size, codec)
		if seg == nil {
			return noLoc, false // allocation failed (sticky writeErr set)
		}
		sh.segs = append(sh.segs, seg)
		sh.segsChanged()
		sh.act = seg
		sh.lastAct = seg
	}
	sh.act.ctNoteWrite(ct)
	off, _ := sh.act.appendFlagged(seq, next, key, ad, hdrFlags)
	if sh.alloc != nil && (len(sh.dirty) == 0 || sh.dirty[len(sh.dirty)-1] != sh.act) {
		sh.dirty = append(sh.dirty, sh.act) // track for msync (persistent)
	}
	return loc{seg: sh.act.id, off: off}, true
}

// writeDeleteMarker appends the delete marker for key at seq to the write target: a keyless marker
// record whose body is the current time in milliseconds followed by the key. Read as a time
// checkpoint -- by a build that does not know delete markers, and by the time index -- it is a
// valid one. Its bytes count as dead, as every marker's do. Caller holds the shard write lock.
func (sh *shard) writeDeleteMarker(seq uint64, key []byte, codec Codec) bool {
	if sh.act != nil {
		codec = sh.act.codec // the body is not compressed: never roll a segment over the codec
	}
	body := make([]byte, 8+len(key))
	binary.LittleEndian.PutUint64(body, nowMillis())
	copy(body[8:], key)
	l, ok := sh.writeRecord(seq, noLoc, nil, body, codec, markerFlag, false)
	if !ok {
		return false
	}
	seg := sh.segs[l.seg]
	seg.dead += int64(recTotalLen(seg.data, l.off))
	return true
}

// syncOutgoingLocked msyncs a write target a mutable shard is leaving, over its whole written extent.
// A segment retired since it was the write target is skipped: whatever retired it copied its
// records somewhere durable first, and its mapping may already be gone. Persistent shards only;
// once per segment roll, so it is not on the per-commit path. Caller holds the shard write lock.
func (sh *shard) syncOutgoingLocked(seg *segment) {
	sh.lastAct = nil
	// An append log keeps no supersession stamps, so it has nothing for recovery to account for;
	// its deferred appends already sync a segment before rolling out of it (commitDeferred).
	if sh.alloc == nil || sh.appendOnly || seg == nil || !seg.persistent || seg.used == 0 {
		return
	}
	seg.reapMu.Lock()
	gone := seg.retired || seg.reaped
	if !gone {
		seg.refs++ // keep the mapping for the msync; unpin below reaps if it was retired meanwhile
	}
	seg.reapMu.Unlock()
	if gone {
		return
	}
	if err := seg.msyncRange(0, seg.used); err != nil && isDurabilityFailure(err) {
		sh.syncErr.CompareAndSwap(nil, &syncFail{err})
	}
	seg.synced = seg.used
	seg.unpin()
}

// maybeCheckpoint records a time->seq checkpoint (see timeseq.go) if this shard writes them
// at all and the checkpoint interval has elapsed. Caller holds the write lock and calls this
// after the batch's records are written and sh.commitSeq is bumped, so the marker lands in
// the active segment and rides the batch's msync.
func (sh *shard) maybeCheckpoint(seq uint64) {
	iv, ok := sh.checkpointInterval()
	if !ok {
		return
	}
	nowMs := nowMillis()
	if !sh.tseq.due(nowMs, iv) {
		return
	}
	if sh.writeMarker(seq, nowMs) {
		sh.tseq.record(seq, nowMs)
	}
}

// checkpointInterval reports how often this shard writes a time->seq checkpoint, and whether
// it writes them at all. Time travel and a watch retention window are separate features that
// both resolve a wall-clock instant to a commit sequence through the same index, so either one
// turns checkpointing on and the finer interval wins. With neither, the mechanism stays inert
// and the write path pays nothing, exactly as before.
//
// A retention window shorter than the checkpoint interval would still resolve -- seqAt returns
// the newest checkpoint at or before the cutoff -- but only to a checkpoint far older than the
// window, so the shard would retain much more than it was asked to. Clamping the interval to
// the window keeps the resolved floor within about two windows of the one configured.
func (sh *shard) checkpointInterval() (time.Duration, bool) {
	var iv time.Duration
	if sh.tt != nil {
		if cfg := sh.tt.Load(); cfg != nil {
			iv = cfg.interval
		}
	}
	if d := time.Duration(sh.watchRetain.Load()); d > 0 && sh.delLog != nil {
		wiv := min(defaultCheckpointInterval, d)
		if iv == 0 || wiv < iv {
			iv = wiv
		}
	}
	return iv, iv > 0
}

// writeMarker appends a time-checkpoint marker to the active segment if there is room,
// tracking it for msync like a record. It returns false (checkpoint skipped, retried
// next commit) when the active segment is absent or full -- rather than allocating a
// whole segment just for a 48-byte marker. Caller holds the write lock.
func (sh *shard) writeMarker(seq, millis uint64) bool {
	if sh.act == nil {
		return false
	}
	if !sh.act.appendMarker(seq, millis) {
		return false
	}
	if sh.alloc != nil && (len(sh.dirty) == 0 || sh.dirty[len(sh.dirty)-1] != sh.act) {
		sh.dirty = append(sh.dirty, sh.act)
	}
	return true
}

// get returns a private copy of the current ad bytes for key and the codec they were compressed
// with, or (nil, nil, nil, nil, false).
//
// The fourth result is the ad as an OBJECT, non-nil only when satisfying the read meant building
// one anyway -- which is the case for a delta chain, where the bytes returned are what the merged
// object was just encoded into. A caller that wants an object should use it rather than decode the
// bytes back; see Collection.getAs and Txn.readStored, where that decode was 25% of a real queue
// replay's allocation. It is a fresh object per call, so a caller may keep or mutate it.
//
// want says which form to produce; see shard.materializeAt. A redacting caller must ask for mWire
// and decode: the object is built by opening every sealed value, and redaction is applied by the
// decode.
func (sh *shard) get(c *Collection, h uint64, key []byte, want materializeWant) ([]byte, Codec, *segDictHandle, *classad.ClassAd, bool) {
	sh.mu.RLock()
	defer sh.mu.RUnlock()
	l, ok := sh.findCurrent(sh.dirGet(h), key)
	if !ok {
		if l, ok = sh.lookupSealed(key, h); !ok {
			return nil, nil, nil, nil, false
		}
	}
	// segForLoc, not segAt: l can come from the sealed KEY INDEX as well as the chain, and a sidecar
	// describing a segment that has since been rewritten names offsets that no longer hold records.
	seg := sh.segForLoc(l, siteResolve)
	if seg == nil {
		return nil, nil, nil, nil, false
	}
	ad, adCodec, ok2 := segStoredOrReassembled(c, seg, l.off)
	if !ok2 {
		return nil, nil, nil, nil, false
	}
	// A current read is a snapshot read at the newest sequence, so replay uses seqMax.
	if raw, rc, obj, handled, ok3, _ := sh.resolveDelta(c, key, h, seqMax, recIsDelta(seg.data, l.off), ad, adCodec, want); handled {
		if !ok3 {
			return nil, nil, nil, nil, false
		}
		dict := seg.dict.Load()
		if dict != nil {
			dict.ensureNames()
		}
		return raw, rc, dict, obj, true
	}
	out := make([]byte, len(ad))
	copy(out, ad)
	// The dict handle must not outlive the mapping it points into: it holds seg.data, and the caller
	// decodes with it after this lock is gone, by which time compaction may have unmapped the segment.
	// Building the name cache here severs that dependency -- see shard.getAt, which does the same for
	// the snapshot-reading path, for why this rather than a pin.
	dict := seg.dict.Load()
	if dict != nil {
		dict.ensureNames()
	}
	return out, adCodec, dict, nil, true
}

// forEachSealedRecord calls fn for every record in this shard's SEALED, indexed
// segments whose key-hash is h and whose inline key equals key (Bloom-gated). It
// stops early if fn returns false. This is the shared access path the by-key MVCC
// operations use for keys that have been evicted from the directory: a key's versions
// live one per segment, so dir-chain walking plus this cover every version (some
// possibly twice, which is harmless -- every consumer here is find-first or an
// idempotent predicate). Caller holds at least the shard read lock.
func (sh *shard) forEachSealedRecord(key []byte, h uint64, fn func(seg *segment, off uint32) bool) {
	sh.forEachSealedRecordCounting(key, h, nil, fn)
}

// forEachSealedRecordCounting is forEachSealedRecord, reporting through skipped how many sealed
// segments it could not probe because their key index is not built yet.
func (sh *shard) forEachSealedRecordCounting(key []byte, h uint64, skipped *int, fn func(seg *segment, off uint32) bool) {
	for _, seg := range sh.segs {
		if seg == nil || seg == sh.act {
			continue
		}
		ki := seg.keyIdx.Load()
		bf := seg.bloom()
		if ki == nil {
			// The provisional index built at seal time, while the durable sidecar is still
			// pending. It has no bloom filter, so the probe goes straight to the lookup.
			if mem := seg.keyIdxMem.Load(); mem != nil {
				for _, off := range mem.lookup(h) {
					if seg.damaged().covers(off) {
						continue // a damaged record answers for no key
					}
					if bytes.Equal(recKey(seg.data, off), key) {
						if !fn(seg, off) {
							return
						}
					}
				}
				continue
			}
		}
		if bf == nil || ki == nil {
			// A sealed segment's key index is built by a reindex pass, not at seal time, so
			// there is a window after every seal in which there is no index to probe. Skipping
			// the segment made this probe silently BLIND for that window: a chain whose base
			// lived there could not be found, the write was refused as delta-index-pending, and
			// because a refusal is terminal the update was dropped -- when a retry moments later
			// would have succeeded. Production ran at 14 of these in 98 minutes once the real
			// stranding was fixed, which is 14 updates lost to a transient condition.
			//
			// Walk the segment instead. It costs a linear pass over a segment that has no index,
			// which is rare and self-limiting (the next reindex ends it), and it is the
			// difference between a correct answer and a confidently wrong one.
			sealedSkippedNoIndex.Add(1)
			if skipped != nil {
				*skipped++
			}
			for off := uint32(0); off < uint32(seg.used); {
				if end, ok := seg.damaged().skip(off); ok {
					off = end
					continue
				}
				tl := recTotalLen(seg.data, off)
				if tl == 0 || off+tl > uint32(seg.used) {
					break
				}
				if !recIsMarker(seg.data, off) && bytes.Equal(recKey(seg.data, off), key) {
					if !fn(seg, off) {
						return
					}
				}
				off += tl
			}
			continue
		}
		if !bf.mayContain(h) {
			continue
		}
		for _, off := range ki.lookup(h) {
			// A key index written before the damage was known still names the damaged record.
			if seg.damaged().covers(off) {
				continue
			}
			if bytes.Equal(recKey(seg.data, off), key) {
				if !fn(seg, off) {
					return
				}
			}
		}
	}
}

// lookupSealed returns the location of key's current (non-superseded) record among
// this shard's sealed segments, or (noLoc, false). Currency is a local property
// (supersededBySeq == seqMax), so no cross-segment version ordering is needed.
func (sh *shard) lookupSealed(key []byte, h uint64) (loc, bool) {
	var found loc
	ok := false
	sh.forEachSealedRecord(key, h, func(seg *segment, off uint32) bool {
		if recSuperseded(seg.data, off) == seqMax {
			found, ok = loc{seg: seg.id, off: off}, true
			return false
		}
		return true
	})
	return found, ok
}

// lookupSealedAt returns the location of key's record live at snapshot s0
// (seq <= s0 < supersededBySeq) among this shard's sealed segments, or (noLoc, false).
func (sh *shard) lookupSealedAt(key []byte, h, s0 uint64) (loc, bool) {
	var found loc
	ok := false
	sh.forEachSealedRecord(key, h, func(seg *segment, off uint32) bool {
		if recSeq(seg.data, off) <= s0 && recSuperseded(seg.data, off) > s0 {
			found, ok = loc{seg: seg.id, off: off}, true
			return false
		}
		return true
	})
	return found, ok
}

// spliceDeadFromChain removes every record that lives in a reclaimed (dead) segment from
// hash bucket h's recNext chain, so no surviving link dangles into the reaped mapping. The
// bucket head is a current record and a fully-dead segment holds none, so the head is
// normally not dead; the leading loop still advances (or clears) it defensively, since after
// the reap the directory must not reference a removed segment. Caller holds the write lock.
//
// It WRITES links, so it follows only links that name a record of bucket h (dirEntryValid:
// framed, inside its segment's extent, key hashing to h). A directory head or a link can name an
// offset that no longer holds that record -- a segment rewrite (columnarizing, resealing) moves
// every offset in its segment without evicting a deleted key's head -- and the old walk wrote a
// link into whatever bytes sat 16 bytes past it: in one case the middle of a columnarized
// segment's payload, which then failed its checksum and took every attribute it held with it.
// A head that is not its bucket's record is dropped, and a link that is not one ends the walk:
// every record of the bucket still current lives in a sealed segment, which the sealed probe
// reaches without the chain (the head was the newest record of the bucket, and its segment was
// sealed before it was rewritten).
func (sh *shard) spliceDeadFromChain(h uint64, deadSet map[uint32]struct{}, hasher Hasher) {
	isDead := func(l loc) bool { _, d := deadSet[l.seg]; return l.valid() && d }
	// record returns the segment holding a link's record, or nil when the link does not name a
	// record of this bucket: it dangles into a nonexistent segment (the corruption findCurrent
	// guards against) or names bytes that are not such a record.
	record := func(l loc) *segment {
		if !l.valid() {
			return nil
		}
		s := sh.segForLoc(l, siteDirRebuild)
		if s == nil || !dirEntryValid(s, l.off, h, hasher) {
			return nil
		}
		return s
	}
	segNext := func(l loc) loc {
		if s := record(l); s != nil {
			return recNext(s.data, l.off)
		}
		return noLoc
	}
	head := sh.dir[h]
	for isDead(head) {
		head = segNext(head)
	}
	if record(head) == nil {
		head = noLoc
	}
	if head != sh.dir[h] {
		if head.valid() {
			sh.dir[h] = head
			// The head may now be a record in a sealed segment whose keys were evicted; walk
			// that segment again at the next eviction pass.
			if s := record(head); s != nil {
				s.keysEvicted.Store(nil)
			}
		} else {
			delete(sh.dir, h)
		}
	}
	for l := head; l.valid(); {
		seg := record(l)
		if seg == nil {
			break
		}
		nxt := recNext(seg.data, l.off)
		orig := nxt
		for isDead(nxt) {
			nxt = segNext(nxt)
		}
		if nxt != orig {
			setRecNext(seg.data, l.off, nxt)
		}
		l = nxt
	}
}

// dropDirtySegs removes the given segments from the pending-sync lists: their bytes are
// being unlinked, so a later sync must not msync one. Mirrors compaction's list pruning.
// Caller holds the write lock.
func (sh *shard) dropDirtySegs(deadSet map[uint32]struct{}) {
	if len(sh.dirty) > 0 {
		kept := sh.dirty[:0]
		for _, s := range sh.dirty {
			if _, d := deadSet[s.id]; !d {
				kept = append(kept, s)
			}
		}
		sh.dirty = kept
	}
	if len(sh.dirtySup) > 0 {
		kept := sh.dirtySup[:0]
		for _, s := range sh.dirtySup {
			if _, d := deadSet[s.seg.id]; !d {
				kept = append(kept, s)
			}
		}
		sh.dirtySup = kept
	}
}

// dropDirtySeg removes one segment from the pending-sync lists by identity: a single-segment rewrite
// is replacing it, and its mapping goes once its pins drain. Caller holds the write lock.
func (sh *shard) dropDirtySeg(seg *segment) {
	if len(sh.dirty) > 0 {
		sh.dirty = slices.DeleteFunc(sh.dirty, func(s *segment) bool { return s == seg })
	}
	if len(sh.dirtySup) > 0 {
		sh.dirtySup = slices.DeleteFunc(sh.dirtySup, func(s supRef) bool { return s.seg == seg })
	}
}

// evictSegKeys removes from the directory the entries whose current record lives in
// seg (a just-indexed sealed segment): those keys are now reachable through the
// sealed probe, so dropping them from the directory is the RAM win. Caller holds the
// write lock. Safe only once seg carries a key index (the probe can find the keys).
// It records the key index it evicted under in seg.keysEvicted.
func (sh *shard) evictSegKeys(seg *segment) {
	ki := seg.keyIdx.Load()
	if ki == nil {
		return
	}
	sh.keyEvictWalks++
	for i := uint32(0); i < ki.count; i++ {
		h := ki.hashAt(i)
		if l, ok := sh.dir[h]; ok && l.seg == seg.id {
			delete(sh.dir, h)
		}
	}
	seg.keysEvicted.Store(ki)
}

// forgetEvictions clears every segment's keysEvicted after the directory was replaced
// wholesale: the new directory may hold entries in any of them, so the next
// sealAndEvictShard walks each once. Caller holds the write lock or owns the shard.
func (sh *shard) forgetEvictions() {
	for _, seg := range sh.segs {
		if seg != nil {
			seg.keysEvicted.Store(nil)
		}
	}
}

// segWindow is a frozen view of one segment at scan start: its immutable backing,
// the write watermark captured under the read lock, and the codec its records
// were compressed with.
type segWindow struct {
	data []byte
	used int
	// segCodec is the segment's codec. A record body is read with recBody (recRef.body), which
	// substitutes rawCodec for a record stored raw; this is only what it substitutes for.
	segCodec Codec
	seg      *segment             // for reindex-on-demand and the per-segment index (idx)
	zones    map[uint32]zoneRange // sealed segment's zone map (nil ⇒ never prunable)
	dmg      *damageSet           // the segment's damaged records, which every walk skips (nil: none)
	// ctFree reports that no record visible through this window, nor anything its ad inherits,
	// names CurrentTime, so a query's CurrentTime-folded form is exact here (ctproof.go). Captured
	// under the shard lock with used, so a write that adds such a record is either beyond used or
	// already reflected.
	ctFree bool
	// active reports that this window's segment was the shard's write target when the window
	// was captured. It is what decides which segment keeps a record-offset table for
	// newest-first scans (recoffs.go); it shares ctFree's padding, so the window does not grow.
	active bool
	// idx is the segment's index as of the snapshot (nil: none), which every step of one indexed
	// read consults rather than the segment's current one. An index is replaced while reads run
	// (Reindex, catchUpIndexes), and a read that asked twice could plan its delta candidates over
	// one covered prefix and walk the postings of a longer one: the deltas in between, which post
	// nothing for what they inherit, would be in neither. Loaded with used, under the shard lock,
	// so it never covers more than the window holds.
	idx readIndex
}

// visible reports whether the record at o is visible at snapshot s0. A damaged record never is: its
// seq and supersededBySeq are not to be believed.
//
// It runs once per row of every columnar count and aggregate, so it must stay inlinable (see
// TestSegWindowVisibleInlinable): out of line, the call and the copy of w cost those scans 10-37%.
func (w segWindow) visible(o uint32, s0 uint64) bool {
	if w.dmg != nil && w.dmg.holds(o) {
		return false
	}
	return recSeq(w.data, o) <= s0 && recSuperseded(w.data, o) > s0
}

// dict is the window's segment attribute dictionary when the segment is interned, else nil
// (inline/global -- decode via the legacy path). Loaded lock-free; callers pass it to the
// dict-aware decode/eval touchpoints. Nil-safe for a window with no backing segment.
func (w segWindow) dict() *segDictHandle {
	if w.seg == nil {
		return nil
	}
	return w.seg.dict.Load()
}

// snapshot captures the shard's scan state under the read lock: the commit
// sequence S0 and a frozen window over each live segment. The windows hold the
// segments' immutable backing arrays directly. A RAM segment retired by a later
// compaction stays alive (via the garbage collector) for as long as this scan
// references it; an mmap segment is pinned here (see segment.pin) so a compaction
// that retires it defers the munmap+unlink until releaseWindows drops the pin.
// Retired segment slots are nil and skipped. The caller MUST releaseWindows(wins)
// when the scan is done.
func (sh *shard) snapshot() (s0 uint64, wins []segWindow) {
	sh.mu.RLock()
	defer sh.mu.RUnlock()
	s0 = sh.commitSeq
	return s0, sh.buildWindowsLocked(s0)
}

// snapshotAt is snapshot for a historical snapshot sequence s0 (point-in-time / AS OF
// queries): it freezes the same window set but for an arbitrary caller-supplied s0
// instead of the current commit sequence. The caller MUST releaseWindows(wins).
func (sh *shard) snapshotAt(s0 uint64) []segWindow {
	sh.mu.RLock()
	defer sh.mu.RUnlock()
	return sh.buildWindowsLocked(s0)
}

// buildWindowsLocked pins and returns a frozen window over each segment that holds at
// least one record visible at s0, skipping segments with nothing visible (all records
// born after s0, or all superseded by s0 -- e.g. history-only segments a current-time
// scan never needs). This keeps a scan's cost proportional to the versions actually
// visible at s0, so retained time-travel history does not slow current-time scans.
// Caller holds the read lock.
func (sh *shard) buildWindowsLocked(s0 uint64) []segWindow { return sh.buildWindowsFromLocked(s0, 0) }

// buildWindowsFromLocked is buildWindowsLocked over the slots from `from` on: the slots below it are
// neither pinned nor windowed. A zone-scoped snapshot (snapshotZoned) passes the prefix its zone maps
// rule out whole.
func (sh *shard) buildWindowsFromLocked(s0 uint64, from int) []segWindow {
	from = min(from, len(sh.segs))
	wins := make([]segWindow, 0, len(sh.segs)-from)
	// A delta's base and a child's parent live in other segments of the same shard, so outside an
	// append-only, unchained shard a window is proven only with the whole shard (see ctproof.go).
	perSeg := sh.ctPerSegment()
	shardFree := perSeg || sh.ctShardProvenLocked()
	for _, seg := range sh.segs[from:] {
		if seg == nil || seg.used == 0 || !seg.visibleAt(s0) {
			continue
		}
		seg.pin() // no-op for RAM segments
		wins = append(wins, segWindow{data: seg.data, used: seg.used, segCodec: seg.codec, seg: seg, zones: seg.zones, dmg: seg.damaged(),
			ctFree: shardFree && seg.ctProven(seg.used), active: seg == sh.act, idx: seg.readIdx()})
	}
	return wins
}

// releaseWindows drops the pins snapshot took, allowing any mmap segment retired
// during the scan to be reaped. Balances snapshot; call it exactly once per
// snapshot (typically deferred). No-op for RAM segments.
// pinSealed snapshots sh's sealed segments -- every segment except the active append target --
// that keep accepts, PINNED, and the caller must unpinAll the result.
//
// It exists because "sealed" guarantees the CONTENT will not change; it says nothing about how long
// the MAPPING lives. Compact, a merge, a rotation and a reseal all retire a sealed segment and reap
// it (munmap + unlink) as soon as its pin count reaches zero, and they hold maintMu rather than the
// shard lock, so nothing stops them from doing it to a segment a reader captured and then released
// the shard lock over.
//
// The failure mode is why this helper is worth having rather than open-coding the loop: reading a
// reaped segment faults at an address INSIDE a slice whose bounds are still perfectly valid, so it
// looks nothing like an out-of-range bug, and the code that does it reads as obviously correct --
// three separate call sites had a comment asserting that sealed segments are safe to read off-lock.
// A pin makes it true, by deferring the reap to unpin.
func (sh *shard) pinSealed(keep func(seg *segment) bool) []*segment {
	sh.mu.RLock()
	defer sh.mu.RUnlock()
	act := sh.act
	var out []*segment
	for _, seg := range sh.segs {
		if seg == nil || seg == act || seg.used == 0 {
			continue
		}
		if keep != nil && !keep(seg) {
			continue
		}
		seg.pin() // documented as "called under the shard read lock"
		out = append(out, seg)
	}
	return out
}

// unpinAll releases pins taken by pinSealed. Must be called with no shard lock held: the last pin
// drop is what performs a deferred reap.
func unpinAll(segs []*segment) {
	for _, seg := range segs {
		seg.unpin()
	}
}

func releaseWindows(wins []segWindow) {
	for i := range wins {
		wins[i].seg.unpin()
	}
}

// releaseWindowsFor is releaseWindows timed as PhaseSnapshot into ph: dropping the last pin on a
// segment a compaction retired is what unmaps and unlinks it, on the scan's own goroutine.
func releaseWindowsFor(wins []segWindow, ph *QueryPhases) {
	m := ph.Mark()
	releaseWindows(wins)
	ph.Record(PhaseSnapshot, m)
}

// forEachVisible walks the frozen windows and calls fn with the ad bytes (and the
// codec they were compressed with) of each record visible at S0
// (seq <= S0 < supersededBySeq) — exactly one version per key that existed at S0.
// fn returns false to stop early.
// The byte-passing iterators below hand a callback the record's ad bytes and the codec to decode
// them with. That is the older shape, and it is kept because most callers genuinely want a whole ad
// and nothing else. It is safe over a COLUMNARIZED segment (colnative.go), whose records store only
// the attributes the schema does not cover, because these wrappers reassemble the full ad first and
// then hand it over with an identity codec -- so a callback decodes plain wire bytes and sees a
// complete ad without knowing which shape the segment used.
//
// The reassembly happens only for a columnarized segment, and the scratch buffer is reused across
// records, so an ordinary segment pays nothing. A caller on a hot path that wants to read single
// attributes rather than whole ads should use the recRef forms directly and ask the columns.

// forEachVisible walks the frozen windows and calls fn with each visible record's full ad bytes and
// the codec to decode them with, for a reader that may open their sealed values (see sealedUse): its
// callers sample records for what the store builds and keeps from them. The iterators below take the
// reader's use as a parameter instead, so each of their callers says which reader it serves.
func (c *Collection) forEachVisible(s0 uint64, wins []segWindow, fn func(ad []byte, codec Codec, dict *segDictHandle) bool) {
	var rbuf []byte
	forEachVisibleRef(s0, wins, func(r recRef) bool {
		ad, codec, ok := c.adBytes(r, s0, &rbuf, sealedOpened)
		if !ok {
			return true
		}
		return fn(ad, codec, r.dict)
	})
}

// forEachVisibleKeyed is forEachVisible that also passes each record's key (a view into the frozen
// window; the callback must not retain it). Used by the chained scan, which needs a record's key to
// find its parent.
func (c *Collection) forEachVisibleKeyed(s0 uint64, wins []segWindow, use sealedUse, fn func(key, ad []byte, codec Codec, dict *segDictHandle) bool) {
	var rbuf []byte
	forEachVisibleRef(s0, wins, func(r recRef) bool {
		ad, codec, ok := c.adBytes(r, s0, &rbuf, use)
		if !ok {
			return true
		}
		return fn(r.key(), ad, codec, r.dict)
	})
}
