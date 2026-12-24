// Package collections is an in-memory, sharded, memory-dense store of ClassAds
// with a compiled query engine. Ads are serialized to the compact wire form and
// packed into append-only arena segments; a per-shard directory maps a stable
// key hash to a record location. Updates are MVCC-stamped so table scans see
// every ad exactly once even while background compaction moves bytes.
package collections

import (
	"encoding/binary"
	"hash/crc32"
	"os"
	"sync"
	"sync/atomic"
	"unsafe"
)

// crcTable is CRC-32C (Castagnoli), hardware-accelerated on modern CPUs. A
// persistent record ends with a CRC over its immutable bytes so recovery can
// reject a torn/partial tail (a record whose write did not complete before the
// crash).
var crcTable = crc32.MakeTable(crc32.Castagnoli)

// Record layout in an arena segment. All multi-byte fields are little-endian and
// each record starts on an 8-byte boundary so the two 8-byte MVCC fields are
// naturally aligned for atomic access.
//
//	off+0   seq             uint64  commitSeq when this version became current (immutable)
//	off+8   supersededBySeq uint64  commitSeq when overwritten/deleted; seqMax while current (atomic)
//	off+16  nextSeg         uint32  hash-bucket chain: segment id of the next record, or noSeg
//	off+20  nextOff         uint32  hash-bucket chain: offset of the next record
//	off+24  totalLen        uint32  total record length from off (multiple of 8)
//	off+28  keyLen          uint32  length of the inline key
//	off+32  key             bytes   the full stable key (for exact match / collision resolution)
//	        adLen           uint32  length of the (possibly codec-compressed) wire ad
//	        ad              bytes   the encoded ad
//	        crc32           uint32  CRC-32C over the immutable bytes (see recCRC)
//	        padding         so totalLen is a multiple of 8
//
// The CRC is 4 bytes in the format but 0 or 8 on disk: records are 8-byte aligned, so
// it either fits in padding that would have existed anyway or pushes the record to the
// next boundary, depending on (36 + keyLen + adLen) mod 8. Across varied ad sizes that
// averages about 4 bytes a record.
const (
	recSeqOff      = 0
	recSupOff      = 8
	recNextSegOff  = 16
	recNextOffOff  = 20
	recTotalLenOff = 24
	recKeyLenOff   = 28
	recKeyOff      = 32
	recHeaderSize  = 32

	// markerFlag is the high bit of the keyLen field, set on a "time checkpoint"
	// marker entry (see timeseq.go): a non-keyed arena record whose 8-byte payload is
	// a wall-clock unixMillis and whose seq is the shard commitSeq at that instant.
	// Real keys are tiny, so the unflagged low bits (keyLenMask) always hold the true key
	// length and existing on-disk records (flags clear) read as ordinary records --
	// the discriminator is backward compatible and needs no header growth.
	markerFlag = uint32(1) << 31
	// dictFlag (the next bit down) marks the per-segment attribute DICTIONARY record of an
	// interned segment (see segdict.go / interning): a keyless record whose body is the
	// serialized segDict. It also sets markerFlag, so every marker-skipping walk skips it
	// uniformly; dictFlag lets recovery recognize it (vs a time checkpoint) and publish the
	// segment's dict. Real keys are tiny, so masking the low 30 bits still yields the true
	// key length for ordinary records.
	dictFlag = uint32(1) << 30
	// colFlag (the next bit down) marks the per-segment COLUMNAR record: a marker whose payload
	// is the segment's columnar regions, holding the values of every schema'd attribute for every
	// record in the segment. Like dictFlag it also sets markerFlag, so every marker-skipping walk
	// skips it, and it is found on recovery the same way the dictionary is.
	//
	// This is the one region of a segment that is NOT derived: a columnarized record's own bytes
	// carry only the attributes the schema does not cover, so the columnar record holds the rest.
	// Putting it inside the segment rather than beside it is deliberate -- it shares the segment's
	// framing, its per-record CRC, its fsync, and its lifetime, so there is no way to have one
	// without the other.
	colFlag = uint32(1) << 29
	// deltaFlag (the next bit down) marks a DELTA record: one holding only the attributes a
	// single write changed, rather than the whole ad (see delta.go). Unlike the three flags
	// above it does NOT set markerFlag -- a delta is an ordinary keyed record, visible to every
	// walk -- it only says that the record's bytes are a fragment.
	//
	// It lives here, in the header, rather than in the record's payload (where wire.flagDelta
	// also records it) because the header is readable WITHOUT decompressing. The payload-only
	// form forced every reader on a delta-enabled collection to decompress every record just to
	// discover it was an ordinary one, which is a cost paid per record scanned on a store whose
	// records are mostly whole. The payload flag is still written and is still what a
	// materialize reads; this is the index that lets the common case skip the work.
	deltaFlag = uint32(1) << 28
	// rawFlag (the next bit down) marks a data record whose body is stored AS IS -- the wire bytes
	// themselves -- rather than compressed with its segment's codec. A writer tries the codec and
	// keeps its output only when that is smaller (see storeBody); a body that does not shrink, and
	// one too short for the codec ever to shrink it, is stored raw. A columnarized segment's
	// remnants are the case it exists for: a few bytes each, which a zstd frame quadruples.
	//
	// Like deltaFlag it is on the header so a reader learns it without decompressing. Every
	// reader of a record body goes through recBody, which hands back the codec the body decodes
	// under, so no reader can see the bytes without also being told how to read them. Never set
	// on a marker, a dictionary or a columnar payload record.
	rawFlag    = uint32(1) << 27
	keyLenMask = rawFlag - 1

	noSeg  = ^uint32(0)
	seqMax = ^uint64(0)

	defaultSegmentSize = 8 * (1 << 20) // 8 MiB
)

// loc identifies a record: its segment id and byte offset. It is all scalars so
// the directory map stays pointer-free.
type loc struct {
	seg uint32
	off uint32
}

func (l loc) valid() bool { return l.seg != noSeg }

var noLoc = loc{seg: noSeg}

// segment is a fixed-capacity append-only arena. The backing array is allocated
// as []uint64 so its start is 8-byte aligned (required for atomic access to the
// supersededBySeq field). data is an immutable slice header over the whole
// backing (len == cap == size); it is never reassigned, so lock-free readers can
// index it without racing a concurrent writer. The write cursor `used` is guarded
// by the shard lock; a scan snapshots it under the read lock at scan start.
type segment struct {
	id   uint32
	raw  []uint64 // RAM backing (nil for mmap segments); retained so it is not collected
	data []byte   // immutable full backing; aliases raw (RAM) or the mmap region (persistent)
	// carriedDicts are the compression dictionaries this segment keeps a copy of in its
	// trailer, ascending (see segtrailer.go). Read at recovery and set when a copy is
	// written; nil for a segment carrying none, which is almost all of them.
	carriedDicts []uint32
	// fingerprinted is whether this segment's trailer records which dictionary its
	// records were written under, and what that dictionary was. Read at recovery and set
	// when one is written; false for every segment sealed before fingerprints existed.
	fingerprinted bool
	used          int   // write cursor (guarded by shard lock)
	dead          int64 // bytes belonging to superseded/dead records (updated under shard lock)

	// Time-travel scan pruning (guarded by the shard lock; recomputed on recovery).
	// A scan at snapshot S0 can skip this segment entirely when no record in it is
	// visible at S0 -- either every record was born after S0 (minSeq > S0) or every
	// record was superseded by S0 with none current (dead >= used, so no live record,
	// AND maxSup <= S0). This keeps current-time scans O(live) even when time travel
	// retains a large history in separate (history-only) segments. minSeq is the
	// smallest seq written here (0 = none yet, or a fast-reopened segment not walked --
	// which is then never skipped, conservatively); maxSeq is the largest, which lets a
	// resume-from-sequence scan skip a segment ending before its cursor (scanseq.go);
	// maxSup is the largest finite supersededBySeq stamped here. "no current record" is read from the byte counters
	// (dead >= used, markers counting as dead) rather than a separate live tally, so it
	// cannot drift out of sync with the arena.
	minSeq uint64
	maxSeq uint64
	maxSup uint64
	// droppedSup is, for a segment a reseal built, the largest supersededBySeq among the source
	// records it left out. Publishing the segment reclaims those versions, so the swap raises the
	// shard's gcFloor to it (see commitSegmentRewrite). Zero for every other segment.
	droppedSup uint64

	// zones is this sealed segment's per-attribute numeric [min,max] zone map (see
	// zonemap.go / Options.ZoneAttrs), keyed by interned attr id. Nil for the active
	// (still-appended) segment and for any collection without ZoneAttrs -- a nil map
	// is never prunable, so those segments are always scanned. Guarded by the shard
	// lock; set once when the segment is sealed, then immutable (a query reads it from
	// the frozen window snapshot).
	zones map[uint32]zoneRange

	// profile is this sealed segment's byte-weighted value profile over the retention
	// attribute (see segprofile.go), computed on the same walk as zones. Nil means
	// "nothing known", which size-driven eviction reads as "not orderable by value" and
	// falls back to position for -- never as "holds nothing below the cutoff". Guarded and
	// immutable exactly as zones is.
	profile *segProfile

	codec Codec // the codec that compressed this segment's records (immutable)

	// idx is this segment's value/categorical index, or nil if not yet built. It is
	// built by Reindex from immutable bytes and swapped in atomically; each
	// segIndex is immutable once published, so query readers load it lock-free.
	idx atomic.Pointer[segIndex]

	// msidx is a sealed segment's index in its pageable mmap form (the sidecar). When set
	// it supersedes idx (which is then cleared to free the heap copy): readIdx prefers it.
	// Its backing mapping is released via onReap when the segment's scan pins drain.
	msidx atomic.Pointer[mmapSegIndex]

	// deltas caches which records of the index's covered prefix are delta records, which every
	// index candidate set must include (index_deltas.go).
	deltas atomic.Pointer[segDeltas]

	// seqSeek tells a paged read where in this segment to start walking for a cursor's sequence
	// (scanseq.go). Built on first use from the immutable record headers, and extended rather than
	// rebuilt when the segment has grown past it.
	seqSeek atomic.Pointer[seqSeek]

	// recOffs holds this segment's per-record offsets so a newest-first scan can replay them
	// backward instead of framing the whole arena forward to find its last few records
	// (recoffs.go). Only the shard's write target carries one -- a sealed segment's offsets are
	// in its sidecar -- and it is dropped when the segment stops being the write target, so the
	// memory is one segment's worth rather than the store's. Published lock-free; recOffsMu
	// serializes the readers that extend it.
	recOffs   atomic.Pointer[recOffsSnap]
	recOffsMu sync.Mutex

	// colblk is this segment's columnar (adschema PAX) accelerator: nil unless schema-scan
	// is enabled on the collection. Built from the immutable record bytes and swapped in
	// atomically (like idx); a scan reads it lock-free and uses colSegment.offs to map a
	// block record back to its arena offset for the MVCC visibility check. Installed only
	// through Collection.installColblk (computedids.go).
	colblk colblkSlot

	// dict is this segment's per-segment attribute dictionary when the segment is INTERNED
	// (interning: records carry segment-local ids, resolved to names via this dict). nil means
	// the segment is inline-name encoded (the legacy/default form). Published once -- at the
	// compaction transcode that produced the interned segment, or at load from the segment's
	// dictFlag record -- and read lock-free to dispatch decode (segDictHandle over the mmap).
	dict atomic.Pointer[segDictHandle]
	// colNative is this segment's authoritative columnar payload when it has been columnarized
	// (see colnative.go); nil for a whole-record segment.
	colNative atomic.Pointer[colNative]
	// colDamaged is set when this segment carries a columnar record that failed verification. Its
	// records are then missing the attributes that payload held, so reads must fail rather than
	// return short ads.
	colDamaged atomic.Bool
	// convergeTried records the committed schema-scan state this segment was last brought current
	// against, set when a convergence attempt either could not rewrite it or rewrote it into a
	// payload that still differs from that state (a segment with no records a group can cover keeps
	// no group selection, for one). Without it such a segment reads stale on every maintenance pass
	// and is rewritten again each time for nothing. Process-local on purpose: a restart retries once.
	convergeTried atomic.Pointer[schemaScanState]
	// computedChecked records the computed-cell capability this segment was last checked against
	// for cells it could now carry but does not (colSegment.computedBehind). Keyed by capability
	// rather than by committed state, because WIDENING what a computed value may contain changes
	// neither the schema nor the hot tier nor the group set: keyed by state, a segment checked
	// before the widening would never be looked at again, which is the whole bug. Process-local
	// like convergeTried, so a restart sweeps once.
	computedChecked atomic.Uint64
	// dictUnusable is set when this segment holds an attribute dictionary record that cannot be
	// used: it failed its checksum, or recovery stopped at damage before reaching it. Every record
	// in the segment is keyed by that dictionary, so reads fail rather than resolve ids through
	// bytes nothing vouches for (a flipped bit in a name renames that attribute in every ad).
	dictUnusable atomic.Bool
	// internSkipCounted is set once interning has counted this segment as skipped for an unusable
	// dictionary (InternSkippedDictUnusable), so a segment counts once rather than once per pass.
	internSkipCounted atomic.Bool
	// compactBlocked is set when compaction met a record in this segment it could not read at all,
	// and so left the shard uncompacted. Later passes skip the shard while this segment is in it:
	// they would stop at the same record. Process-local, so a restart tries once more.
	compactBlocked atomic.Bool
	// mergeRefused is set when a merge that included this segment failed, so later merge passes
	// look for runs past it instead of failing on it again. Process-local, so a restart tries
	// once more.
	mergeRefused atomic.Bool
	// preservesUndecodable marks a segment compaction wrote to hold records it copied unchanged
	// because they do not decode. Set before the segment is published and never changed. A later
	// pass copies such a record again without reporting it a second time.
	preservesUndecodable bool
	// holdsRaw is set when a record stored raw (rawFlag) has been appended here by this process.
	// appendCol reads it so that a columnar payload an older build would accept is never written
	// beside records that build would misread. Guarded by whatever serializes the appends.
	holdsRaw bool
	// damage is the byte ranges of this segment's records known to be damaged (see damage.go), nil
	// when there are none. Every walk skips them. Set while the segment is opened, before anything
	// else can see it, and persisted in its sidecar.
	damage atomic.Pointer[damageSet]
	// damageUnsaved is set when Open found damage its sidecar does not record yet, so the sidecar is
	// rewritten with it. Open-only.
	damageUnsaved bool
	// stoppedAtDamage is set when recovery stopped at damage with readable records past it that it
	// could not load. Those bytes are what Repair recovers them from, so the segment is not
	// rewritten (verifyForRewrite). Set during Open; read-only after.
	stoppedAtDamage bool
	// framingLost is set when a walk of this segment did not land on its extent: a damaged totalLen
	// its damage set does not know. Close then writes no directory snapshot for its shard, so the
	// next open walks the records and reframes the segment.
	framingLost atomic.Bool

	// Persistent (mmap) segments only; nil/zero for RAM segments. See mmapseg.go.
	// The file name is independent of the logical id (id == array index, reassigned
	// at compaction install and on recovery), so no rename is needed when id changes.
	// persistent marks a file-backed (mmap) segment, independent of whether its fd is
	// currently open. It is the durable-segment predicate (flush/msync, CRC, mapped,
	// reap-unlink) so those keep working after the fd is released. Set once at
	// creation; immutable.
	persistent bool
	file       *os.File // backing fd; released (nil) right after mmap -- see mmapseg.go
	path       string   // backing file path (for unlink on retirement)
	synced     int      // bytes msync'd to disk (the durable length); guarded by shard lock

	// Reclamation of mmap segments (RAM segments are freed by the GC once scans drop
	// their windows). A scan pins the segments it reads; a segment retired by
	// compaction is munmap'd + unlinked only once its pin count drains to zero, so a
	// scan never reads through a mapping torn down under it. Guarded by reapMu.
	reapMu  sync.Mutex
	refs    int  // active scan pins
	retired bool // removed from the live set by compaction; awaiting reap
	reaped  bool // reap()/close-unmap has run (guards against a double munmap)
	closing bool // Archive.Close requested; unmap (no unlink) when pins drain
	// retireNote, when set, is the durable record naming this retired segment's file for
	// deletion (retire_note.go); the reap that unlinks the file settles it.
	retireNote *retireNote

	// onReap, if set, runs once right after reap() — used by the Archive to unmap a
	// segment's mmap'd sidecar index at the same pin-drained moment its data is
	// reaped, so a query scanning a rotating segment never reads a torn index mapping.
	onReap func()

	// staleUnmaps hold sidecar mappings displaced by an in-place re-index (the segment
	// data is untouched; only its index was rebuilt). Each is released once the pin
	// count drains, since a scan that loaded the old index may still be reading it.
	// Guarded by reapMu.
	staleUnmaps []func()

	// keyIdx is a sealed segment's pageable key-index sidecar (key-hash -> record
	// offset), or nil. Phase 1 of the pageable primary index: built at seal, mmapped
	// on reopen, torn down with the segment (onReapKey, run alongside onReap). It does
	// not yet replace the in-RAM directory -- it is populated and validated beside it.
	keyIdx    atomic.Pointer[mmapKeyIndex]
	onReapKey func() // key-sidecar unmap; run with onReap at reap/close

	// keysEvicted is the key index under which this segment's keys were last evicted from the
	// shard directory (evictSegKeys), or nil. sealAndEvictShard runs on every seal and skips a
	// segment already evicted under its current keyIdx: walking every sealed segment's keys each
	// time made each seal cost O(all sealed keys) under the shard's write lock. Cleared wherever
	// the directory can regain entries in this segment (shard.forgetEvictions,
	// spliceDeadFromChain), so the next pass walks it again.
	keysEvicted atomic.Pointer[mmapKeyIndex]

	// colPending marks a sealed segment handed to the seal-time columnarizing worker and not yet
	// rewritten. While it is set no sidecar columnar block is built for the segment
	// (colBlobForSeg, coverSealedSegments): the rewrite is about to store the same columns inside
	// the segment, and a sidecar copy would be compressed and written only to be stranded.
	// In memory only; a segment the worker never reaches is an ordinary row-form segment.
	colPending atomic.Bool

	// keyIdxMem is a PROVISIONAL key index, built on the Go heap when the segment seals and
	// consulted only while keyIdx is nil. The durable index is written by a reindex pass, not at
	// seal time, which left a window after every seal in which the sealed-segment probe had
	// nothing to look in -- measured at three million skipped probes in six hours on a
	// production mirror, and the cause of every write refused as delta-index-pending there.
	//
	// Kept separate from keyIdx rather than filling it, because sealSegmentIndex returns early
	// when keyIdx is set: publishing here would suppress the real sidecar and leave the segment
	// rebuilding its index at every open. Dropped once the sidecar lands.
	keyIdxMem atomic.Pointer[mmapKeyIndex]

	// keyBloom is a resident membership filter over this sealed segment's key-hashes
	// (phase 2), built from keyIdx at seal/load. It gates the sealed-segment probe so
	// a Get miss in the active directory only touches segments that might hold the
	// key. Nil until the segment is sealed with a key index.
	keyBloom atomic.Pointer[bloomFilter]

	// pinReap makes a RAM segment (file==nil) participate in pin/reap anyway, because it
	// carries an anonymous mmap sidecar index (in-memory sealing): the anon mapping is not
	// GC-managed, so scans must pin it and compaction/Close must unmap it via onReap, exactly
	// as for a file-backed segment. Set at creation for an in-memory sealing shard; immutable.
	pinReap bool

	// ct is the proof that no record of the segment names CurrentTime (ctproof.go).
	ct segCT
}

// mapped reports whether the segment holds a non-GC mapping that scans must pin and reap
// must tear down: a file-backed data mmap, or (RAM store) an anon-mmap sealed sidecar. A
// plain RAM segment (neither) relies on the GC and skips pin/reap entirely.
func (s *segment) mapped() bool { return s.persistent || s.pinReap }

// readIdx returns the segment's queryable index behind the readIndex interface: the mmap'd
// sidecar (msidx) once the segment is sealed and converted, else the in-RAM segIndex, else
// nil. A sealed segment's msidx supersedes its (cleared) in-RAM idx; both satisfy readIndex,
// so the query planner dispatches through it without caring which representation it is.
func (s *segment) readIdx() readIndex {
	if m := s.msidx.Load(); m != nil {
		return m
	}
	if i := s.idx.Load(); i != nil {
		return i
	}
	return nil
}

// pin marks the start of a scan's use of a segment. Balanced by unpin. Skipped for a
// plain RAM segment (GC-managed); engaged for a file-backed segment or a RAM segment with
// an anon sidecar (see mapped). Called under the shard read lock.
func (s *segment) pin() {
	if !s.mapped() {
		return
	}
	s.reapMu.Lock()
	s.refs++
	s.reapMu.Unlock()
}

// unpin ends a scan's use of a segment; if the segment was retired while pinned and
// this was the last pin, it is reaped now (munmap + unlink). Called with no lock.
func (s *segment) unpin() {
	if !s.mapped() {
		return
	}
	s.reapMu.Lock()
	s.refs--
	// Last pin drop: reap (munmap + unlink) a compaction-retired segment, or unmap
	// (munmap, no unlink) a segment Archive.Close deferred because we were pinning
	// it. reap wins if both apply. Setting reaped guards against a double free.
	doReap := s.refs == 0 && s.retired && !s.reaped
	doUnmap := s.refs == 0 && s.closing && !s.retired && !s.reaped
	if doReap || doUnmap {
		s.reaped = true
	}
	s.reapMu.Unlock()
	if doReap {
		s.reapAndHook() //nolint:errcheck // best effort: the segment is already out of service, so a failed munmap or unlink leaks a file rather than corrupting one
		return
	}
	if doUnmap {
		_ = s.unmapAndHook() //nolint:errcheck // best effort: the segment is already out of service, so a failed munmap or unlink leaks a file rather than corrupting one
		return
	}
	// Not retiring: a sidecar displaced by an in-place re-index becomes unreachable as
	// soon as the last scan that could have loaded it drops its pin.
	s.releaseStale()
}

// unmapAndHook unmaps the segment's data (munmap + close file, WITHOUT unlinking
// the file) and then runs onReap once (the sidecar-index unmap). It is the
// close-time counterpart of reapAndHook: the archive files persist across Close.
func (s *segment) unmapAndHook() error {
	err := s.unmap()
	s.runReapHook()
	return err
}

// closeUnmap unmaps the segment for Archive.Close: immediately if no scan pins it,
// otherwise it defers the unmap to the last unpin (so a live watch never reads a
// mapping torn down under it -- the bug the pin count exists to prevent). Unlike
// retire/reap it does not unlink the backing file. Idempotent; caller holds the
// Archive mutex, so no new pin can be taken concurrently. No-op for a plain RAM segment;
// a RAM segment with an anon sidecar unmaps it (via the reap hook) when its pins drain.
func (s *segment) closeUnmap() error {
	if !s.mapped() {
		return nil
	}
	s.reapMu.Lock()
	if s.reaped { // already reaped by compaction or unmapped by a prior Close
		s.reapMu.Unlock()
		return nil
	}
	if s.refs > 0 {
		s.closing = true // a live scan pins it; the last unpin will unmap it
		s.reapMu.Unlock()
		return nil
	}
	s.reaped = true
	s.reapMu.Unlock()
	return s.unmapAndHook()
}

// isReaped reports whether the segment's mapping has been released -- by the reap that follows its
// retirement, or by a Close. Its data must not be read once it has.
func (s *segment) isReaped() bool {
	s.reapMu.Lock()
	defer s.reapMu.Unlock()
	return s.reaped
}

// setOnReap registers a callback run once when the segment is reaped or explicitly
// unhooked (the Archive's sidecar-index unmap). Guarded by reapMu; set while the
// segment is pinned, so it is visible to the last unpin that reaps.
func (s *segment) setOnReap(f func()) {
	s.reapMu.Lock()
	s.onReap = f
	s.reapMu.Unlock()
}

// runReapHook runs and clears onReap (if any) without touching the data mapping.
// Close uses it to unmap a segment's sidecar index without unlinking its files.
func (s *segment) runReapHook() {
	s.reapMu.Lock()
	h, hk := s.onReap, s.onReapKey
	s.onReap, s.onReapKey = nil, nil
	stale := s.staleUnmaps // sidecars displaced by an in-place re-index, not yet released
	s.staleUnmaps = nil
	s.reapMu.Unlock()
	if h != nil {
		h()
	}
	if hk != nil {
		hk()
	}
	for _, f := range stale {
		f()
	}
}

// setOnReapKey registers the key-sidecar unmap, run with onReap when the segment is
// reaped or unmapped. Independent of onReap so a segment can carry both an attribute
// sidecar and a key sidecar.
func (s *segment) setOnReapKey(f func()) {
	s.reapMu.Lock()
	s.onReapKey = f
	s.reapMu.Unlock()
}

// swapSidecarHook installs the unmap closer for a freshly published sidecar mapping and
// queues the one it displaced for release. Used by an in-place sealed-segment re-index
// (see Collection.reindexSealed*), which builds a NEW mapping beside the live one rather
// than mutating it -- a sealed sidecar is immutable, and a scan may be reading it.
//
// key selects which hook the closer belongs to: the combined attribute+key sidecar of a
// persistent segment (onReapKey) or the attribute-only anonymous mapping of a RAM one
// (onReap). The caller must have already published the new mmapSegIndex/mmapKeyIndex, so
// nothing can newly reach the displaced mapping by the time it is queued.
func (s *segment) swapSidecarHook(closer func(), key bool) {
	s.reapMu.Lock()
	var old func()
	if key {
		old, s.onReapKey = s.onReapKey, closer
	} else {
		old, s.onReap = s.onReap, closer
	}
	if old != nil {
		s.staleUnmaps = append(s.staleUnmaps, old)
	}
	s.reapMu.Unlock()
}

// releaseStale unmaps every sidecar mapping displaced by an in-place re-index, once no
// scan pins the segment. A scan holds its pin for its whole life (see shard.snapshot),
// and candidate bitmaps are zero-copy views into the sidecar, so a displaced mapping is
// unreachable exactly when the pin count reaches zero -- the same moment a retired
// segment's data becomes reapable. Called after each swap and at every unpin, so the
// mapping is freed at the first instant it is provably safe.
func (s *segment) releaseStale() {
	s.reapMu.Lock()
	if s.refs != 0 || len(s.staleUnmaps) == 0 {
		s.reapMu.Unlock()
		return
	}
	stale := s.staleUnmaps
	s.staleUnmaps = nil
	s.reapMu.Unlock()
	for _, f := range stale {
		f()
	}
}

// reapAndHook reaps the segment (munmap + unlink of its data) and then runs onReap
// once (the sidecar unmap). Both the deferred (unpin) and immediate (retire==true)
// reap paths route through it, so onReap fires exactly once when pins have drained.
func (s *segment) reapAndHook() error {
	err := s.reap()
	s.runReapHook()
	s.settleRetireNote()
	return err
}

// retire removes a compaction source segment from the live set. It returns true if
// the caller should reap() it now (no scan references it); otherwise the last unpin
// reaps it. For a plain RAM segment it is a no-op (the caller nils the slot; the GC frees
// it); a RAM segment with an anon sidecar retires like an mmap one so its sidecar unmaps.
// Called under the shard write lock.
func (s *segment) retire() (reapNow bool) {
	if !s.mapped() {
		return false
	}
	s.reapMu.Lock()
	if !s.retired {
		damagedRecordsDropped.Add(int64(s.damaged().len()))
	}
	s.retired = true
	reapNow = s.refs == 0 && !s.reaped
	if reapNow {
		s.reaped = true
	}
	s.reapMu.Unlock()
	return reapNow
}

func newSegment(id uint32, size int, codec Codec) *segment {
	size = recAlign(size)
	if size < recHeaderSize+8 {
		size = recAlign(recHeaderSize + 8)
	}
	raw := make([]uint64, size/8)
	data := unsafe.Slice((*byte)(unsafe.Pointer(&raw[0])), size)
	return &segment{id: id, raw: raw, data: data, codec: codec}
}

func recAlign(n int) int { return (n + 7) &^ 7 }

// recordLen returns the total on-segment length for a record with the given key
// and ad byte lengths, including the 4-byte trailing CRC.
func recordLen(keyLen, adLen int) int {
	return recAlign(recHeaderSize + keyLen + 4 + adLen + 4)
}

// recCRC computes the CRC-32C over a record's immutable bytes: the commit seq and
// the structural/payload region (totalLen, keyLen, key, adLen, ad). It excludes
// the mutable fields (supersededBySeq, the chain pointer), which are rewritten
// after the initial append. b is the record's byte slice, crcOff the offset of the
// trailing CRC within it.
func recCRC(b []byte, crcOff int) uint32 {
	c := crc32.Update(0, crcTable, b[recSeqOff:recSeqOff+8])
	return crc32.Update(c, crcTable, b[recTotalLenOff:crcOff])
}

// append writes a record for (key, ad) at the current end of the segment and
// returns its offset. next is the hash-bucket chain successor. It returns
// (off, true) on success, or (0, false) if the record does not fit. seq is the
// record's commit sequence; supersededBySeq is initialized to seqMax (current).
// The caller holds the shard lock.
func (s *segment) append(seq uint64, next loc, key, ad []byte) (uint32, bool) {
	return s.appendFlagged(seq, next, key, ad, 0)
}

// appendFlagged is append with header flag bits OR'd into the keyLen field -- deltaFlag, for a
// record holding only what one write changed. Separated from append so that the flag has to be
// passed deliberately: a COPY of a record (compaction, a dict retrain, a columnarizing rewrite)
// must carry the source's flags forward, and a plain append that forgot them would turn a
// fragment into something a reader believes is a whole ad.
func (s *segment) appendFlagged(seq uint64, next loc, key, ad []byte, hdrFlags uint32) (uint32, bool) {
	rl := recordLen(len(key), len(ad))
	off := s.used
	if off+rl > len(s.data) {
		return 0, false
	}
	b := s.data[off : off+rl]
	s.used = off + rl
	if hdrFlags&rawFlag != 0 {
		s.holdsRaw = true
	}
	// Zero the header + padding region (buffer may be reused across a segment's
	// life only via fresh allocation, so this is defensive for the pad bytes).
	binary.LittleEndian.PutUint64(b[recSeqOff:], seq)
	binary.LittleEndian.PutUint64(b[recSupOff:], seqMax)
	binary.LittleEndian.PutUint32(b[recNextSegOff:], next.seg)
	binary.LittleEndian.PutUint32(b[recNextOffOff:], next.off)
	binary.LittleEndian.PutUint32(b[recTotalLenOff:], uint32(rl))
	binary.LittleEndian.PutUint32(b[recKeyLenOff:], uint32(len(key))|hdrFlags)
	copy(b[recKeyOff:], key)
	adLenOff := recKeyOff + len(key)
	binary.LittleEndian.PutUint32(b[adLenOff:], uint32(len(ad)))
	copy(b[adLenOff+4:], ad)
	// Trailing CRC over the immutable bytes (persistent segments only; recovery
	// uses it to detect a torn tail). RAM segments never recover, so skip the cost.
	if s.persistent {
		crcOff := adLenOff + 4 + len(ad)
		binary.LittleEndian.PutUint32(b[crcOff:], recCRC(b, crcOff))
	}
	if s.minSeq == 0 || seq < s.minSeq {
		s.minSeq = seq
	}
	if seq > s.maxSeq {
		s.maxSeq = seq
	}
	return uint32(off), true
}

// appendMarker writes a time-checkpoint marker (see timeseq.go) at the current end of
// the segment: a non-keyed record whose keyLen field carries markerFlag and whose
// 8-byte payload is unixMillis. Its seq is the shard commitSeq at the checkpoint. It
// reuses the ordinary record framing (empty key, 8-byte "ad") so the linear arena
// walk, CRC, and recovery treat it uniformly; only the flag bit distinguishes it. The
// caller holds the shard lock.
func (s *segment) appendMarker(seq, millis uint64) bool {
	var ad [8]byte
	binary.LittleEndian.PutUint64(ad[:], millis)
	return s.appendMarkerBody(seq, ad[:])
}

// appendMarkerBody writes a marker whose body is given rather than built from a millis
// value, so a rewrite can carry a marker across without having to know what kind it is. A
// delete marker's body is the millis followed by the key (see shard.writeDeleteMarker), and
// re-emitting it as a bare 8-byte checkpoint would keep its sequence and lose the key it
// names. The caller holds the shard lock.
func (s *segment) appendMarkerBody(seq uint64, ad []byte) bool {
	rl := recordLen(0, len(ad))
	off := s.used
	if off+rl > len(s.data) {
		return false
	}
	b := s.data[off : off+rl]
	s.used = off + rl
	binary.LittleEndian.PutUint64(b[recSeqOff:], seq)
	binary.LittleEndian.PutUint64(b[recSupOff:], seqMax)
	binary.LittleEndian.PutUint32(b[recNextSegOff:], noSeg)
	binary.LittleEndian.PutUint32(b[recNextOffOff:], 0)
	binary.LittleEndian.PutUint32(b[recTotalLenOff:], uint32(rl))
	binary.LittleEndian.PutUint32(b[recKeyLenOff:], markerFlag) // flag set, key length 0
	adLenOff := recKeyOff
	binary.LittleEndian.PutUint32(b[adLenOff:], uint32(len(ad)))
	copy(b[adLenOff+4:], ad)
	if s.persistent {
		crcOff := adLenOff + 4 + len(ad)
		binary.LittleEndian.PutUint32(b[crcOff:], recCRC(b, crcOff))
	}
	if s.minSeq == 0 || seq < s.minSeq {
		s.minSeq = seq
	}
	if seq > s.maxSeq {
		s.maxSeq = seq
	}
	// A marker is not live data: count its bytes as dead so a history-only segment that
	// carries only superseded records plus checkpoints still reaches dead >= used (and
	// is thus recognized as fully dead / skippable / reclaimable once aged out).
	s.dead += int64(rl)
	return true
}

// appendDict writes an interned segment's dictionary record: a keyless record whose body is
// the serialized segDict `dict`. Its keyLen field carries markerFlag|dictFlag so every
// marker-skipping walk ignores it while recovery (recIsDict) can find it and publish the
// segment's dict. seq is irrelevant to reads (a marker is never visible) -- 0 is used. The
// caller holds the shard lock; returns the record offset (where the dict body's probe base is
// recPayload(off)) and false if it does not fit.
func (s *segment) appendDict(dict []byte) (uint32, bool) {
	rl := recordLen(0, len(dict))
	off := s.used
	if off+rl > len(s.data) {
		return 0, false
	}
	b := s.data[off : off+rl]
	s.used = off + rl
	binary.LittleEndian.PutUint64(b[recSeqOff:], 0)
	binary.LittleEndian.PutUint64(b[recSupOff:], seqMax)
	binary.LittleEndian.PutUint32(b[recNextSegOff:], noSeg)
	binary.LittleEndian.PutUint32(b[recNextOffOff:], 0)
	binary.LittleEndian.PutUint32(b[recTotalLenOff:], uint32(rl))
	binary.LittleEndian.PutUint32(b[recKeyLenOff:], markerFlag|dictFlag) // keyless; skipped like a marker
	adLenOff := recKeyOff
	binary.LittleEndian.PutUint32(b[adLenOff:], uint32(len(dict)))
	copy(b[adLenOff+4:], dict)
	if s.persistent {
		crcOff := adLenOff + 4 + len(dict)
		binary.LittleEndian.PutUint32(b[crcOff:], recCRC(b, crcOff))
	}
	// Not live data: count as dead so dead>=used accounting is unaffected by the dict.
	s.dead += int64(rl)
	return uint32(off), true
}

// appendCol writes the segment's COLUMNAR record: a keyless marker whose payload holds the values
// of every schema'd attribute for every record in the segment. Same framing as appendDict, and for
// the same reason -- it rides the segment's own CRC, fsync and lifetime, so a segment can never be
// present without the data its records had removed.
//
// Caller holds the shard lock; reports whether the record was written.
func (s *segment) appendCol(blob []byte) bool {
	if s.holdsRaw && !colPayloadAdmitsRaw(blob) {
		// The payload is what makes an older build refuse this segment rather than read its raw
		// records as damaged ones; a writer that forgot to mark it gets no payload at all.
		return false
	}
	rl := recordLen(0, len(blob))
	off := s.used
	if off+rl > len(s.data) {
		return false
	}
	b := s.data[off : off+rl]
	s.used = off + rl
	binary.LittleEndian.PutUint64(b[recSeqOff:], 0)
	binary.LittleEndian.PutUint64(b[recSupOff:], seqMax)
	binary.LittleEndian.PutUint32(b[recNextSegOff:], noSeg)
	binary.LittleEndian.PutUint32(b[recNextOffOff:], 0)
	binary.LittleEndian.PutUint32(b[recTotalLenOff:], uint32(rl))
	binary.LittleEndian.PutUint32(b[recKeyLenOff:], markerFlag|colFlag) // keyless; skipped like a marker
	adLenOff := recKeyOff
	binary.LittleEndian.PutUint32(b[adLenOff:], uint32(len(blob)))
	copy(b[adLenOff+4:], blob)
	if s.persistent {
		crcOff := adLenOff + 4 + len(blob)
		binary.LittleEndian.PutUint32(b[crcOff:], recCRC(b, crcOff))
	}
	// Not live data: count as dead so dead>=used accounting is unaffected by the dict.
	s.dead += int64(rl)
	return true
}

// supersedeRec marks the record at off superseded at seq: it stamps the field, adds
// its bytes to the dead total, and advances maxSup. Caller holds the shard write lock.
// This is the one place a record leaves the "current" set, so the scan-pruning
// metadata stays consistent with the arena.
func (s *segment) supersedeRec(off uint32, seq uint64) {
	setRecSuperseded(s.data, off, seq)
	s.dead += int64(recTotalLen(s.data, off))
	if seq > s.maxSup {
		s.maxSup = seq
	}
}

// visibleAt reports whether any record in the segment MIGHT be visible at snapshot s0
// (some record with seq <= s0 < sup). It is a conservative skip test for scans: false
// means definitely nothing visible; true means scan the segment. It reads only the
// byte counters, so it cannot drift out of sync with the arena, and a fast-reopened
// segment whose counters were not rebuilt (minSeq == 0, dead == 0) is never skipped.
//
//   - minSeq > s0: every record here was born after s0 -> nothing visible.
//   - dead >= used (no current record, markers counted as dead) AND maxSup <= s0:
//     every record was superseded at or before s0 -> nothing visible.
func (s *segment) visibleAt(s0 uint64) bool {
	if s.minSeq > s0 {
		return false
	}
	if s.dead >= int64(s.used) && s.maxSup <= s0 {
		return false
	}
	return true
}

// recVerifyCRC reports whether the record at off has a valid trailing CRC (i.e. it
// was fully written). Used by recovery to stop at a torn tail. b is the segment's
// data; the caller has already bounds-checked the record's totalLen.
func recVerifyCRC(b []byte, off uint32) bool {
	kl := recKeyLen(b, off)
	adLenOff := off + recKeyOff + kl
	if int(adLenOff)+4 > len(b) {
		return false
	}
	adLen := binary.LittleEndian.Uint32(b[adLenOff:])
	crcOff := int(adLenOff) + 4 + int(adLen)
	if crcOff+4 > len(b) {
		return false
	}
	rec := b[off : crcOff+4]
	want := binary.LittleEndian.Uint32(b[crcOff:])
	return recCRC(rec, crcOff-int(off)) == want
}

// --- record field accessors (operate on a segment's buf and an offset) ---

func recSeq(b []byte, off uint32) uint64 {
	return binary.LittleEndian.Uint64(b[off+recSeqOff:])
}

// recSuperseded reads the supersededBySeq field atomically (it may be written
// concurrently by an update while a scan reads it lock-free).
func recSuperseded(b []byte, off uint32) uint64 {
	return atomic.LoadUint64((*uint64)(unsafe.Pointer(&b[off+recSupOff])))
}

func setRecSuperseded(b []byte, off uint32, v uint64) {
	atomic.StoreUint64((*uint64)(unsafe.Pointer(&b[off+recSupOff])), v)
}

func recNext(b []byte, off uint32) loc {
	return loc{
		seg: binary.LittleEndian.Uint32(b[off+recNextSegOff:]),
		off: binary.LittleEndian.Uint32(b[off+recNextOffOff:]),
	}
}

// setRecNext rewrites a record's hash-bucket chain successor. Only called while
// the shard write lock is held (compaction rebuilding chains), so no atomicity is
// needed: no concurrent reader walks a chain that is being rebuilt.
func setRecNext(b []byte, off uint32, next loc) {
	binary.LittleEndian.PutUint32(b[off+recNextSegOff:], next.seg)
	binary.LittleEndian.PutUint32(b[off+recNextOffOff:], next.off)
}

func recTotalLen(b []byte, off uint32) uint32 {
	return binary.LittleEndian.Uint32(b[off+recTotalLenOff:])
}

// recKeyLen is the true key length: the keyLen field with its five flag bits masked off, so
// a marker (flag set, key length 0) reads as keyless and a delta or raw record as its real key.
func recKeyLen(b []byte, off uint32) uint32 {
	return binary.LittleEndian.Uint32(b[off+recKeyLenOff:]) & keyLenMask
}

// recIsMarker reports whether the record at off is a time-checkpoint marker (see
// timeseq.go) rather than a keyed data record.
func recIsMarker(b []byte, off uint32) bool {
	return binary.LittleEndian.Uint32(b[off+recKeyLenOff:])&markerFlag != 0
}

// recIsTimeMarker reports whether the record at off is a time checkpoint: a marker that is neither
// a segment's dictionary record nor its columnar payload, which set markerFlag too and carry their
// own bodies rather than a millis value.
func recIsTimeMarker(b []byte, off uint32) bool {
	f := binary.LittleEndian.Uint32(b[off+recKeyLenOff:])
	return f&markerFlag != 0 && f&(dictFlag|colFlag) == 0
}

// recDeleteMarkerKey returns the key a delete marker records (see shard.writeDeleteMarker), and
// false for any other record. A delete marker is a keyless marker that is neither a dictionary nor
// a columnar record and whose body is longer than a time checkpoint's: the millis, then the key.
func recDeleteMarkerKey(b []byte, off uint32) ([]byte, bool) {
	if !recIsMarker(b, off) || recIsDict(b, off) || recIsCol(b, off) {
		return nil, false
	}
	body := recPayload(b, off)
	if len(body) <= 8 {
		return nil, false
	}
	return body[8:], true
}

// holdsDeleteMarkerAbove reports whether seg holds a delete marker committed after floor --
// a delete a watcher resuming from floor still has to be told about, and which exists nowhere
// else once the segment is gone.
func (s *segment) holdsDeleteMarkerAbove(floor uint64) bool {
	found := false
	forEachCarriedMarker(s, func(seq uint64, body []byte) {
		if !found && seq > floor && len(body) > 8 {
			found = true
		}
	})
	return found
}

// forEachCarriedMarker calls fn for every marker in seg that a segment rewrite must carry
// across: a time checkpoint, which includes a delete marker (whose body continues past the
// millis with the key it deletes). A dictionary or columnar record also sets markerFlag but
// is rebuilt by whatever writes the destination, so it is never copied.
//
// body aliases seg's arena and is only valid for the duration of the call.
func forEachCarriedMarker(seg *segment, fn func(seq uint64, body []byte)) {
	dm := seg.damaged()
	for off := 0; off < seg.used; {
		o := uint32(off)
		if end, ok := dm.skip(o); ok {
			off = int(end)
			continue
		}
		total := recTotalLen(seg.data, o)
		if total == 0 {
			break
		}
		if recIsTimeMarker(seg.data, o) {
			fn(recSeq(seg.data, o), recPayload(seg.data, o))
		}
		off += int(total)
	}
}

// recMarkerMillis reads a marker's wall-clock payload (unixMillis). Only valid when
// recIsTimeMarker(b, off): a dictionary or columnar record also sets markerFlag but carries its
// own body, not a millis payload.
func recMarkerMillis(b []byte, off uint32) uint64 {
	return binary.LittleEndian.Uint64(recPayload(b, off))
}

// recIsDict reports whether the record at off is an interned segment's dictionary record
// (its body is the serialized segDict). Such a record also sets markerFlag, so ordinary
// record walks skip it; recovery uses recIsDict to publish the segment's dict instead.
func recIsDict(b []byte, off uint32) bool {
	return binary.LittleEndian.Uint32(b[off+recKeyLenOff:])&dictFlag != 0
}

// recMayBeDict reports whether a record that failed its checksum may be the segment's dictionary
// record. Its flags field is suspect, so this asks for dictFlag and one corroborating header field: a
// dictionary record also carries markerFlag and is written with sequence 0, which a keyed record
// never is. A dictionary with one damaged bit still passes; a keyed record whose dictFlag bit flipped
// does not.
func recMayBeDict(b []byte, off uint32) bool {
	return recIsDict(b, off) && (recIsMarker(b, off) || recSeq(b, off) == 0)
}

// recIsCol reports whether the record is the segment's columnar payload.
// recIsStripped reports whether a record's ad was written WITHOUT the attributes its segment's
// columnar payload holds -- a remnant, readable only by splicing that payload back in.
//
// colFlag on a record that is NOT a marker means exactly this, and nothing else did before: the
// flag's only other use is the payload record itself, which is a marker (markerFlag|colFlag, see
// appendCol). Marking the remnants is what lets a reader tell "this segment was never
// columnarized" from "this segment was columnarized and its payload is missing" -- two states that
// were previously indistinguishable, so the second silently served ads missing half their
// attributes. On a production mirror that was 2,687 job rows with no ClusterId, JobStatus or
// Owner, and a compaction pass would have copied those remnants into fresh segments as whole
// records, making the loss permanent.
func recIsStripped(b []byte, off uint32) bool {
	f := binary.LittleEndian.Uint32(b[off+recKeyLenOff:])
	return f&colFlag != 0 && f&markerFlag == 0
}

func recIsCol(b []byte, off uint32) bool {
	return binary.LittleEndian.Uint32(b[off+recKeyLenOff:])&colFlag != 0
}

// srcHdrFlags returns the header flag bits a COPY of this record must carry forward. Only
// deltaFlag is copyable: the marker/dict/columnar flags describe records that are rebuilt from
// scratch by whatever is doing the copying, never copied through it.
func srcHdrFlags(b []byte, off uint32) uint32 {
	return binary.LittleEndian.Uint32(b[off+recKeyLenOff:]) & deltaFlag
}

// recIsDelta reports whether a record holds only the attributes one write changed (deltaFlag)
// rather than a whole ad. It reads the header only -- no decompression, no decode -- which is
// the entire reason the flag is here and not just in the payload.
func recIsDelta(b []byte, off uint32) bool {
	return binary.LittleEndian.Uint32(b[off+recKeyLenOff:])&deltaFlag != 0
}

// recFits reports whether a record at off lies wholly within b: its fixed header, its key, and the ad
// payload its own length field claims. It is the guard a reader needs before trusting any of those length
// fields, because a length read from outside the record is not a length.
//
// Every arithmetic step is in int, not uint32, so a garbage length that would wrap cannot come back inside
// the slice and pass.
func recFits(b []byte, off uint32) bool {
	base := int(off)
	if base < 0 || base+recKeyOff > len(b) {
		return false // not even the fixed header, so recKeyLen itself would panic
	}
	adLenAt := base + recKeyOff + int(recKeyLen(b, off))
	if adLenAt+4 > len(b) {
		return false
	}
	return adLenAt+4+int(binary.LittleEndian.Uint32(b[adLenAt:])) <= len(b)
}

// recKey returns the record's key, aliasing b. A key length that runs past b -- a damaged header,
// read by a walk that has not checked the record's CRC -- yields nil rather than a panic; such a
// record fails its CRC wherever it is read.
func recKey(b []byte, off uint32) []byte {
	start := uint64(off) + recKeyOff
	end := start + uint64(recKeyLen(b, off))
	if end > uint64(len(b)) {
		return nil
	}
	return b[start:end]
}

// recPayload returns the record's stored payload, aliasing b; nil when a damaged length runs past b,
// as recKey. It is for the records whose payload is never compressed per record: a marker, a
// segment's dictionary, its columnar payload. A DATA record's body is read with recBody, which also
// says what the bytes have to be decoded with.
func recPayload(b []byte, off uint32) []byte {
	adLenOff := uint64(off) + recKeyOff + uint64(recKeyLen(b, off))
	if adLenOff+4 > uint64(len(b)) {
		return nil
	}
	start := adLenOff + 4
	end := start + uint64(binary.LittleEndian.Uint32(b[adLenOff:]))
	if end > uint64(len(b)) {
		return nil
	}
	return b[start:end]
}

// recIsRaw reports whether a data record's body was stored as is rather than compressed (rawFlag).
func recIsRaw(b []byte, off uint32) bool {
	return binary.LittleEndian.Uint32(b[off+recKeyLenOff:])&rawFlag != 0
}

// recBody returns a data record's stored body, aliasing b, and the codec that decodes it: segCodec,
// the codec of the segment the record is in, or rawCodec for a record stored raw.
//
// It is the only accessor for a record body, and that is the point of returning the codec from it:
// a reader cannot get the bytes without being told how they are stored, so a raw record is never
// handed to the segment's decompressor. A body that is carried across verbatim carries its flag
// with it through bodyFlags.
func recBody(b []byte, off uint32, segCodec Codec) ([]byte, Codec) {
	body := recPayload(b, off)
	if recIsRaw(b, off) {
		return body, rawCodec{}
	}
	return body, segCodec
}

// appendRawRecordFlags copies a record's identity from src -- its commit seq, its supersession
// seq, its key -- while replacing the ad payload and giving the destination's header flags
// explicitly. Used by the columnarizing rewrite, where a record keeps everything that decides
// visibility and ordering and loses only the attributes a column now holds.
//
// Preserving the supersession seq matters as much as the commit seq: a record superseded before
// the rewrite must stay superseded after it, or a scan would resurrect an old version. The flags
// are explicit because a rewrite can change what the record IS rather than only how it is stored:
// columnarization MATERIALIZING a delta writes a record holding the whole ad, so it must not
// carry deltaFlag forward or every reader would go looking for a chain to merge.
func (s *segment) appendRawRecordFlags(srcData []byte, srcOff uint32, ad []byte, hdrFlags uint32) (uint32, bool) {
	key := recKey(srcData, srcOff)
	off, ok := s.appendFlagged(recSeq(srcData, srcOff), loc{seg: noSeg}, key, ad, hdrFlags)
	if !ok {
		return 0, false
	}
	sup := recSuperseded(srcData, srcOff)
	binary.LittleEndian.PutUint64(s.data[off+recSupOff:], sup)
	if s.persistent {
		// The supersession seq is inside the CRC's range, so it has to be recomputed after the
		// overwrite or recovery would reject every rewritten record as torn.
		adLenOff := int(off) + recKeyOff + len(key)
		crcOff := adLenOff + 4 + len(ad)
		binary.LittleEndian.PutUint32(s.data[crcOff:], recCRC(s.data[off:], crcOff-int(off)))
	}
	// A record copied already superseded is dead here as it was in the source: count it as
	// supersedeRec would. Left out, the copy's garbage is invisible to the compaction trigger and
	// to dead-segment reclaim for as long as this process runs, and for every later process that
	// resumes from its counters rather than walking the records.
	if sup != seqMax {
		s.dead += int64(recTotalLen(s.data, off))
		if sup > s.maxSup {
			s.maxSup = sup
		}
	}
	return off, true
}

// syncAll flushes the whole written extent, so a columnarized segment is durable before anything
// points at it.
func (s *segment) syncAll() error { return s.msyncRange(0, s.used) }
