package collections

import (
	"bytes"
	"cmp"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/PelicanPlatform/classad/classad"
	"github.com/PelicanPlatform/classad/collections/wire"
)

// conflictCheckCount counts per-key write-write conflict checks performed by
// transaction commits (observability; the single-writer fast path performs none).
var conflictCheckCount atomic.Int64

// ConflictChecks returns the cumulative number of per-key conflict checks committed
// transactions have performed -- zero while a single writer runs (the fast path).
func ConflictChecks() int64 { return conflictCheckCount.Load() }

// Multi-writer optimistic concurrency control (see docs/MVCC_TRANSACTIONS.md).
//
// A Txn runs against a snapshot and buffers its writes; Commit applies each write
// only if its key was not modified by another committer since the snapshot (a
// write-write conflict under snapshot isolation). Reads are not tracked -- table
// scans and constraint queries impose no bookkeeping. Because HTCondor
// transactions treat each ad independently, writes commit per ad: unaffected keys
// succeed even if others conflict, and the caller retries just the conflicts.
//
// Put/Delete/Update on the Collection remain the unconditional (last-write-wins)
// API; Txn is the opt-in OCC path.

// corruptChainLinks counts bucket-chain links that named a segment the shard does not have. Always zero on a
// healthy store; see findVisible for why a nonzero value is a lifetime bug and not a data bug.
var corruptChainLinks atomic.Int64

// CorruptChainLinks reports how many times a bucket-chain walk found a link naming a segment that does not
// exist, across every collection in this process.
//
// It is exported so an operator can see it without a debugger. Nonzero means some reader walked a segment
// whose mapping it did not hold alive, and the walk read whatever replaced it; the records themselves are
// not corrupt on disk.
func CorruptChainLinks() int64 { return corruptChainLinks.Load() }

// findVisible returns the record for key that was live at snapshot s0 (seq <= s0 <
// supersededBySeq), walking the bucket chain. Caller holds at least the read lock.
func (sh *shard) findVisible(head loc, key []byte, s0 uint64) (loc, bool) {
	for l := head; l.valid(); {
		// BOUNDS-CHECKED because a chain link can be garbage rather than merely stale, and the difference
		// matters: this crashed production with
		//
		//	panic: runtime error: index out of range [1765] with length 2
		//
		// A shard never held 1766 segments, so that loc was not a once-valid index into a slice that shrank --
		// it was decoded by recNext out of bytes that are no longer a record header. A mapping whose address
		// space was reused parses as whatever now lives there.
		//
		// Treating it as end-of-chain rather than panicking is deliberately NOT presented as a fix. The caller
		// falls through to the sealed index, so a lookup degrades to "not found here" instead of taking the
		// daemon down, and corruptChainLinks counts it so the anomaly is visible rather than silent. A count
		// that climbs says a reader is walking a segment whose lifetime it does not hold -- getAt takes the
		// shard read lock but no PIN, which is the next thing to look at if this fires.
		seg := sh.segForLoc(l, siteFindVisible)
		if seg == nil {
			return noLoc, false
		}
		if bytes.Equal(recKey(seg.data, l.off), key) &&
			recSeq(seg.data, l.off) <= s0 && recSuperseded(seg.data, l.off) > s0 {
			return l, true
		}
		l = recNext(seg.data, l.off)
	}
	return noLoc, false
}

// getAt returns a private copy of key's ad bytes as of snapshot s0, or (nil, nil,
// false) if the key had no version live at s0.
// The fourth result is the ad as an object, on the same terms as shard.get: non-nil only when a
// delta chain had to be merged, in which case the bytes are just that object encoded.
func (sh *shard) getAt(c *Collection, h uint64, key []byte, s0 uint64, want materializeWant) ([]byte, Codec, *segDictHandle, *classad.ClassAd, bool) {
	raw, codec, dict, obj, ok, _ := sh.getAtWhy(c, h, key, s0, want)
	return raw, codec, dict, obj, ok
}

// getAtWhy is getAt carrying the reason for a miss. getAt's bare false covers conditions with
// unrelated causes -- an MVCC miss, a reaped segment, a missing columnar payload, an
// unresolvable delta chain -- and a caller that must explain the failure needs to tell them
// apart. See readFail.
//
//nolint:gocritic // the results are a read's whole answer; bundling them in a struct would allocate on the hottest path here
func (sh *shard) getAtWhy(c *Collection, h uint64, key []byte, s0 uint64, want materializeWant) ([]byte, Codec, *segDictHandle, *classad.ClassAd, bool, readFail) {
	sh.mu.RLock()
	defer sh.mu.RUnlock()
	l, ok := sh.findVisible(sh.dirGet(h), key, s0)
	if !ok {
		if l, ok = sh.lookupSealedAt(key, h, s0); !ok {
			return nil, nil, nil, nil, false, failNotVisible
		}
	}
	// segForLoc, not segAt: l can come from the sealed KEY INDEX as well as the chain, and a sidecar
	// describing a segment that has since been rewritten names offsets that no longer hold records.
	seg := sh.segForLoc(l, siteResolve)
	if seg == nil {
		return nil, nil, nil, nil, false, failSegGone
	}
	ad, adCodec, ok2, why := segStoredOrReassembledWhy(c, seg, l.off)
	if !ok2 {
		return nil, nil, nil, nil, false, why
	}
	if raw, rc, obj, handled, ok3, why3 := sh.resolveDelta(c, key, h, s0, recIsDelta(seg.data, l.off), ad, adCodec, want); handled {
		if !ok3 {
			return nil, nil, nil, nil, false, why3
		}
		dict := seg.dict.Load()
		if dict != nil {
			dict.ensureNames()
		}
		return raw, rc, dict, obj, true, failNone
	}
	out := make([]byte, len(ad))
	copy(out, ad)
	// The record bytes are COPIED above and seg.codec's dictionary is Go-heap (TrainDict /
	// os.ReadFile), so neither outlives this lock. The dict HANDLE does not have that property: it
	// holds `data: seg.data`, the segment arena, which for a persistent segment is an mmap that
	// compaction unmaps -- and it unmaps AFTER dropping the shard write lock, while this reader holds
	// no pin. So the caller decoding with the handle after this function returns could resolve
	// attribute names out of unmapped memory: a SIGSEGV, or garbage that parses, which is what the two
	// production crashes looked like.
	//
	// Rather than hand the caller a pin to release, make the handle stop depending on the mapping:
	// building the id->name cache copies every name to the Go heap, and resolve -- the only thing a
	// decode calls -- reads only that cache once it exists. Built here, while the read lock still
	// guarantees the segment is alive. It costs one atomic load per Get after the first touch of a
	// segment, and it is exactly the cache the decode path would have built anyway.
	dict := seg.dict.Load()
	if dict != nil {
		dict.ensureNames()
	}
	return out, adCodec, dict, nil, true, failNone
}

// hasAt reports whether key had a version live at snapshot s0. It is getAt's resolution
// half with none of its payload work -- no record copy, no dictionary name cache, no
// decode -- because presence is decided entirely by finding the location.
func (sh *shard) hasAt(h uint64, key []byte, s0 uint64) bool {
	sh.mu.RLock()
	defer sh.mu.RUnlock()
	l, ok := sh.findVisible(sh.dirGet(h), key, s0)
	if !ok {
		if l, ok = sh.lookupSealedAt(key, h, s0); !ok {
			return false
		}
	}
	// Same guard getAt applies: a location from the sealed key index can name a segment
	// that has since been rewritten, in which case the key is not readable here.
	return sh.segForLoc(l, siteResolve) != nil
}

// conflictSince reports whether key was modified after snapshot s0 -- the write-
// write conflict test. It walks the bucket chain (superseded versions are retained
// until compaction) and reports a conflict if any record for the key was written
// after s0 (recSeq > s0: an update or insert) or the s0-era version was superseded
// after s0 (a later update or delete; delete leaves no new record, so the
// supersede clause is what catches it). Caller holds at least the read lock.
//
// A delta-chain collapse is not a modification: its record holds the value the key
// already had. With mapCollapses, both tests therefore ask about the write a sequence
// carries, which for a collapse is the write it rewrote (see collapseseq.go). That
// write's sequence is remembered with the collapse rather than read off the record it
// replaced, so a record gone since cannot hide a write.
//
// The caller passes mapCollapses false for a write whose transaction may have read
// wrongly. A collapse supersedes the versions a reader at s0 resolves the key through --
// the record it replaced, and the whole record that record's chain merges onto -- and
// compaction, a reseal or a reclaim may then drop them, after which a read at s0 finds
// the key absent or unreadable. A read that SUCCEEDS is sound whatever was dropped: a
// chain that lost a version fails to merge rather than merging stale (see
// deltaChainGap; once that check could not be trusted, no shard maps, see
// shard.retiredInChain). So only a transaction with a suspect miss (Txn.suspectMiss), or
// that scanned and could not tell, must still count collapses as writes. See
// txnWrite.strict.
func (sh *shard) conflictSince(h uint64, key []byte, s0 uint64, mapCollapses bool) bool {
	changed, hasLive := sh.changedSince(h, key, s0, mapCollapses)
	if changed {
		return true
	}
	// A currently-absent key whose snapshot predates the last compaction: its delete
	// evidence may have been reclaimed, so we cannot prove it was not deleted after s0.
	// Conservatively conflict (the caller retries with a fresh snapshot). A key with a
	// live record is always decided exactly above, compaction notwithstanding.
	return !hasLive && s0 < sh.gcFloor
}

// changedSince is conflictSince's walk over the key's records: whether any of them shows a
// write after s0, and whether the key has a live record. Caller holds at least the read lock.
func (sh *shard) changedSince(h uint64, key []byte, s0 uint64, mapCollapses bool) (changed, hasLive bool) {
	conflict := false
	var memo collapseVer
	collapsed := false
	if mapCollapses && !sh.retiredSeen() {
		memo, collapsed = sh.collapsed.lookup(key)
	}
	logical := func(seq uint64) uint64 {
		if collapsed {
			return memo.logicalOf(seq)
		}
		return seq
	}
	// check applies the conflict test to one record; returns false to stop the scan.
	check := func(seg *segment, off uint32) bool {
		if logical(recSeq(seg.data, off)) > s0 {
			conflict = true
			return false
		}
		if sup := recSuperseded(seg.data, off); sup != seqMax && logical(sup) > s0 {
			conflict = true
			return false
		}
		if recSuperseded(seg.data, off) == seqMax {
			hasLive = true
		}
		return true
	}
	for l := sh.dirGet(h); l.valid(); {
		seg := sh.segForLoc(l, siteConflict) // same guard as findVisible: this walk follows the same links
		if seg == nil {
			break
		}
		if bytes.Equal(recKey(seg.data, l.off), key) && !check(seg, l.off) {
			return true, hasLive
		}
		l = recNext(seg.data, l.off)
	}
	// Also scan versions evicted from the directory into the sealed segments. A key's
	// versions live one per segment, so the chain walk above plus this cover them all
	// (an overlap is harmless -- check is an idempotent predicate).
	sh.forEachSealedRecord(key, h, check)
	return conflict, hasLive
}

// txnWrite is one buffered write ready to apply, with its snapshot base for the
// conflict check. ok is set when the commit applies the write.
type txnWrite struct {
	hash  uint64
	key   []byte
	ad    []byte // compressed bytes (nil for a delete)
	codec Codec
	del   bool
	// ct reports that ad names CurrentTime (see Collection.namesCurrentTime).
	ct bool
	// delta records that ad holds only what this write CHANGED, so the record's header can say
	// so and readers can tell without decompressing it (see segment.deltaFlag).
	delta bool
	// raw records that ad is the wire bytes themselves rather than codec's output (rawFlag).
	raw bool
	// collapse marks a delta-chain collapse: a whole record of the key's current value, which
	// later commits' conflict checks do not count as a write (see putCollapseLocked).
	collapse bool
	// strict makes the conflict check count a collapse as a write, because the transaction
	// may have acted on a read that versions dropped after a collapse made wrong (see
	// Txn.suspectMiss). Set for every write of such a transaction, not just the key read: a
	// read of one key can decide a write to another. See conflictSince.
	strict bool
	base   uint64 // snapshot S0: conflict if the key changed after this
	adObj  *classad.ClassAd
	// buf is the originating buffered write, so ordered-index maintenance can materialize
	// a wire-ingested ad on demand -- a collection with no ordered index never does.
	buf *txnBuf
	ok  bool // committed (true) or conflicted (false)
	// closed reports a write not applied because the collection was closed (ErrClosed).
	closed bool
	// sealGen is the collection's sealGen read before ad was encoded (see freshSealBody).
	sealGen uint64
}

// hdrFlags returns the record header flag bits for this write.
func (w *txnWrite) hdrFlags() uint32 {
	var f uint32
	if w.delta {
		f |= deltaFlag
	}
	if w.raw {
		f |= rawFlag
	}
	return f
}

// bodyCodec is the codec ad decodes under: the write's codec, or rawCodec for a body stored raw.
// codec stays the segment's, which is what chooses the segment the record is written to.
func (w *txnWrite) bodyCodec() Codec {
	if w.raw {
		return rawCodec{}
	}
	return w.codec
}

// applyTxn applies a shard's buffered writes under the write lock, advancing the shard's
// commit sequence, and sets each write's ok flag. It returns whether anything changed and
// the sequence used. The durability sync (sh.sync) and the watch-hub publish (publishTxn)
// are DELIBERATELY left to the caller so a multi-shard commit can sync its shards
// concurrently -- the msync is a commit's slow part, and distinct shards sync independently
// (disjoint locks and segments), so Txn.Commit overlaps them instead of paying them in
// series. See Txn.Commit.
func (sh *shard) applyTxn(ws []*txnWrite) (changed bool, seq uint64) {
	acq, held := sh.lockWrite()
	changed, seq = sh.applyTxnLocked(ws)
	sh.unlockWrite(acq, held)
	return changed, seq
}

// applyTxnLocked is applyTxn's body with the shard write lock ALREADY HELD. The lock
// acquisition was factored out so an all-or-nothing commit (Txn.SetAtomic) can hold several
// shards' locks at once across its check and apply passes; nothing else about the default
// path changed, and it still takes and drops exactly one lock for exactly this body.
func (sh *shard) applyTxnLocked(ws []*txnWrite) (changed bool, seq uint64) {
	seq = sh.commitSeq + 1
	if sh.closed {
		// Emptied by Close while this commit was on its way in: nothing is written, and every
		// write is reported unapplied with ErrClosed (see Txn.Commit).
		for _, w := range ws {
			w.ok, w.closed = false, true
		}
		return false, seq
	}
	// Single-writer fast path: all of a shard's buffered writes share one snapshot
	// (ws[0].base). If no one has committed to this shard since -- commitSeq is still
	// that snapshot -- then no key can have changed, so every write succeeds without a
	// per-key conflict check. This is the schedd's common single-writer case: zero
	// conflict-detection cost. Under contention it falls to the per-write check.
	fast := len(ws) > 0 && sh.commitSeq == ws[0].base
	for _, w := range ws {
		if !fast {
			conflictCheckCount.Add(1)
			if sh.conflictSince(w.hash, w.key, w.base, !w.strict) {
				w.ok = false
				continue
			}
		}
		w.ok = true
		if sh.applyOneLocked(w, seq) {
			changed = true
		}
	}
	if changed {
		sh.finishApplyLocked(ws, seq)
	}
	return changed, seq
}

// conflictPassLocked is the CHECK half of an all-or-nothing commit: it tests every write
// against its snapshot and returns the ones that lost a write-write race, applying nothing.
// The caller holds the shard write lock and keeps holding it through the matching apply pass,
// so no committer can slip between the two.
//
// The single-writer fast path short-circuits exactly as it does in applyTxnLocked, and for the
// same reason: commitSeq still being the writes' snapshot proves no key in this shard can have
// changed, so there is nothing to check. An atomic commit on an uncontended shard therefore
// pays no per-key conflict check either.
func (sh *shard) conflictPassLocked(ws []*txnWrite) []*txnWrite {
	if len(ws) == 0 || sh.commitSeq == ws[0].base {
		return nil
	}
	var bad []*txnWrite
	for _, w := range ws {
		conflictCheckCount.Add(1)
		if sh.conflictSince(w.hash, w.key, w.base, !w.strict) {
			bad = append(bad, w)
		}
	}
	return bad
}

// applyCheckedLocked is the APPLY half: it applies writes conflictPassLocked already cleared,
// under the same uninterrupted hold of the write lock. It performs no conflict check of its
// own -- the check pass is the only thing that decides -- so every write is marked ok.
func (sh *shard) applyCheckedLocked(ws []*txnWrite) (changed bool, seq uint64) {
	seq = sh.commitSeq + 1
	for _, w := range ws {
		w.ok = true
		if sh.applyOneLocked(w, seq) {
			changed = true
		}
	}
	if changed {
		sh.finishApplyLocked(ws, seq)
	}
	return changed, seq
}

// applyOneLocked writes one cleared write and reports whether the shard changed.
func (sh *shard) applyOneLocked(w *txnWrite, seq uint64) bool {
	if w.del {
		removed, _ := sh.del(w.hash, w.key, seq, w.codec)
		return removed
	}
	sh.freshSealWrite(w)
	if w.collapse {
		sh.putCollapseLocked(w, seq)
		return true
	}
	sh.put(w.hash, w.key, w.ad, seq, w.codec, w.hdrFlags(), w.ct)
	return true
}

// finishApplyLocked advances the commit sequence and does the bookkeeping that must happen
// under the same lock as the mutations themselves.
func (sh *shard) finishApplyLocked(ws []*txnWrite, seq uint64) {
	sh.commitSeq = seq
	// Journal the deletes under the same lock that advances commitSeq: a watcher that
	// snapshots a commitSeq covering them must find them in the journal (see watchAs).
	// They are journaled here rather than at publish, which runs after unlock and sync.
	if sh.delLog != nil {
		for _, w := range ws {
			if w.ok && w.del {
				sh.journalDeleteLocked(w.key, seq)
			}
		}
	}
	sh.trackPublishLocked(seq)
	sh.maybeCheckpoint(seq)
}

// publishTxn notifies the watch hub of a committed batch. It must run only after the batch
// is durable (sh.sync has returned), so watchers never observe an event that a crash could
// lose. The batch's deletes were already journaled by applyTxn.
func (sh *shard) publishTxn(c *Collection, ws []*txnWrite, seq uint64) {
	pub := sh.beginPublish(seq)
	defer pub.end()
	if !pub.on {
		return
	}
	for _, w := range ws {
		if !w.ok {
			continue
		}
		if w.del {
			pub.add(w.key, nil, nil, true)
		} else {
			ad, codec := w.ad, w.bodyCodec()
			// Gated on deltaRead AND on somebody actually watching. Neither guard was here, and
			// since every SetAttribute routes through PatchAttrs the effect was that EVERY write
			// -- in a store with no deltas and no watchers -- paid a full chain materialization
			// at publish time. It was 24% of the delta-mode-OFF run.
			if c.deltaRead && w.buf != nil && w.buf.patch != nil && sh.hub.watching() {
				// A delta write's stored bytes are only the attributes that changed. Publishing
				// them hands every watcher a fragment that looks like the whole ad -- a
				// changefeed exporter replacing its destination document would delete the rest
				// of the record downstream. Publish the merged form instead.
				// materializeAt reads other segments' bytes, so it needs the shard read lock;
				// publishTxn runs after the write lock is dropped and holds none of its own.
				sh.mu.RLock()
				merged, _, ok := sh.materializeAt(c, w.key, w.hash, seq, mWire, nil)
				sh.mu.RUnlock()
				if ok {
					ad, codec = merged, identityCodec{}
				}
			}
			pub.add(w.key, ad, codec, false)
		}
	}
}

// Txn is an optimistic, snapshot-isolation transaction over a Collection. Not safe
// for concurrent use by multiple goroutines; each goroutine uses its own Txn.
type Txn struct {
	c       *Collection
	snap    map[int]uint64     // shard index -> snapshot seq, captured lazily on first touch
	writes  map[string]*txnBuf // buffered writes by key (last write wins within the txn)
	durable bool               // Commit runs the durability sync (default true)
	// allOrNothing makes Commit atomic across every key it touches (Txn.SetAtomic).
	// Off by default: the default commit applies each key independently.
	allOrNothing bool
	// missed names the keys a read at the snapshot did not find, or could not read; scanned
	// records that the transaction scanned at its snapshot. See Txn.suspectMiss and
	// txnWrite.strict. Writes alone never set them.
	missed  map[string]struct{}
	scanned bool
	// redact is this transaction's entitlement to sealed values: a redacted transaction reads with no
	// key, so a sealed attribute comes back undefined (see Collection.QueryRedacted). Set once at Begin
	// and never changed, so every read through the transaction inherits it -- a per-read flag would let
	// one call site forget.
	redact bool
}

type txnBuf struct {
	key []byte
	ad  *classad.ClassAd // nil for a delete, and for a wire-encoded put until materialized
	// wire holds the uncompressed wire form of an ad ingested by PutOld, encoded from
	// old-ClassAd text at Put time with no intermediate ast.ClassAd. Commit stores these
	// bytes directly; ad stays nil unless something needs the object (see materialize).
	wire []byte
	// text is retained beside wire only so materialize can rebuild the object faithfully
	// through the reference parser rather than round-tripping the encoding.
	text string
	del  bool
	// changed names the attributes this write modified, when the caller knows (PutPatch).
	// It is what lets Commit store a delta instead of the whole ad. Empty means "unknown",
	// which forces a full record -- Put cannot tell what changed, so it says nothing.
	changed []string
	// noDelta forces a full record even when changed is populated: set when the write also
	// REMOVED an attribute, which a delta of present attributes cannot express.
	noDelta bool
	// decodeWireFn rebuilds the object from wire when there is no source text; see putWireAd.
	decodeWireFn func([]byte) (*classad.ClassAd, error)
	// patch holds ONLY the attributes this write changed, with no full ad beside it -- the
	// point being that the writer never had to read the stored ad to produce it. removed names
	// attributes the write deleted. Commit turns this into a delta record directly; when a
	// delta is not permissible it is here, once, that the stored ad is read and merged.
	patch   *classad.ClassAd
	removed []string
	// collapse marks a write buffered by putCollapse. Any other write to the key replaces the
	// buffer, and with it the mark.
	collapse bool
	// sealGen is the collection's sealGen read before wire was encoded, for a write buffered
	// already encoded (PutOld, putWireAd). See freshSealBody.
	sealGen uint64
}

// live reports whether this buffer holds an ad -- as an object OR as wire bytes not yet
// materialized. Anything scanning the buffered writes must ask this rather than testing
// ad != nil, which silently skips every wire-ingested write.
func (b *txnBuf) live() bool {
	return !b.del && (b.ad != nil || b.wire != nil || b.patch != nil)
}

// materialize returns the buffered ad as an object, decoding a wire-ingested one on
// first use. Only two things need it -- a read-your-writes Get and ordered-index
// maintenance -- so the common insert path never pays for it.
func (b *txnBuf) materialize() (*classad.ClassAd, bool) {
	if b.del {
		return nil, false
	}
	if b.ad == nil && b.wire != nil {
		if b.text == "" {
			// Wire bytes with no source text: a whole record the caller already had encoded
			// (see Txn.putWireAd). Decode them only if something actually needs the object --
			// which for most tables is nothing, so the common path never pays it.
			ad, err := b.decodeWire()
			if err != nil {
				return nil, false
			}
			b.ad = ad
			return b.ad, true
		}
		ad, err := classad.ParseOld(b.text)
		if err != nil {
			return nil, false
		}
		b.ad = ad
	}
	return b.ad, b.ad != nil
}

// CommitResult reports a transaction's outcome. Conflicts holds the keys whose
// write lost a write-write race and were not applied; the caller may re-read and
// retry just those. The other buffered writes committed.
//
// Under Txn.SetAtomic(true) the batch is all-or-nothing instead: Committed is either the
// whole batch or 0, and on an abort Conflicts names every key that conflicted (nothing was
// applied, so there is nothing else to report).
//
// Unapplied is the OTHER kind of not-applied, and the distinction is the point: those writes
// could not be composed at all, and re-applying the identical write cannot change that. A patch
// whose stored base is unreadable is one case -- the key is present but the record behind it will
// not come back (a delta chain that no longer materializes, a segment that went away), so there is
// nothing to merge the patch onto. A write whose value nests too deeply to store (ErrTooDeep) is
// the other: nothing of it is written, and any earlier write to the same key in this transaction is
// dropped with it, so the key keeps exactly what it held before.
//
// Reporting those as Conflicts made a caller that retries conflicts loop forever. On a production
// mirror each one rewound the tailer, re-applied, failed identically, and after three attempts
// escalated to a full 460-second replay of a 923 MB log that wrote nothing -- 285 times, which is
// why the mirror could never catch up. A caller must be able to tell "try again" from "this will
// never work"; nothing else about the commit changes.
type CommitResult struct {
	Committed int
	Conflicts [][]byte
	Unapplied [][]byte
	// UnappliedReasons is parallel to Unapplied: why each key could not be composed. A dropped
	// key reported without a reason is a bare fact with no action attached -- an operator reading
	// it had to go to the daemon ad's counters and correlate by hand.
	UnappliedReasons []string
	// UnappliedErrs is parallel to Unapplied: the error behind each key, or nil where the reason
	// alone says it. A refused write's error (ErrTooDeep, naming the attribute) is kept so a caller
	// can match it with errors.Is.
	UnappliedErrs []error
}

// Conflicted reports whether any buffered write lost a conflict.
func (r CommitResult) Conflicted() bool { return len(r.Conflicts) > 0 }

// HasUnapplied reports whether any buffered write could not be composed at all. Retrying it is
// futile; the caller should record it and make progress.
func (r CommitResult) HasUnapplied() bool { return len(r.Unapplied) > 0 }

// Begin starts an optimistic transaction. Its snapshot for a shard is captured the
// first time the transaction reads or writes a key in that shard.
func (c *Collection) Begin() *Txn {
	return &Txn{c: c, snap: map[int]uint64{}, writes: map[string]*txnBuf{}, durable: true}
}

// BeginRedacted is Begin for a caller NOT entitled to sealed values: reads through the transaction decode
// with no key, so a sealed attribute comes back undefined. It can still write: an ad it stores is sealed
// as the collection's policy says, and a patch (PatchAttrs) changes only the attributes it names -- a
// sealed value it does not name is kept as stored. One that sits in an interned record and has to move
// into the new whole record is re-sealed by the store in the form that record needs, without the
// transaction ever holding its plaintext; see redactwrite.go.
//
// The entitlement lives on the transaction rather than on each read, so a new read method inherits it
// instead of having to remember it.
func (c *Collection) BeginRedacted() *Txn {
	t := c.Begin()
	t.redact = true
	return t
}

// SetDurable controls whether Commit runs the durability sync (default true). A
// nondurable commit is visible immediately (readers and watchers see it) but its
// disk flush is deferred to a later durable commit or flush -- the classad_log.h
// CommitNondurableTransaction batching. No effect on an in-memory collection, whose
// sync is already a no-op.
func (tx *Txn) SetDurable(d bool) { tx.durable = d }

// SetAtomic makes this transaction commit all-or-nothing (default false).
//
// OFF (the default, and what every existing caller gets) Commit applies each buffered write
// independently: the writes whose keys are unchanged since the snapshot commit, and the ones
// that lost a write-write race are reported in CommitResult.Conflicts and simply not applied.
// Callers depend on that -- a mirror's retry loop re-reads just the conflicting keys, and a
// bulk loader wants the progress -- so it is deliberately unchanged.
//
// ON Commit is atomic over every key it touches, across shards: either every buffered write is
// applied or none is. It acquires the write locks of all touched shards in ascending shard order
// (which is what keeps two concurrent atomic commits from deadlocking against each other),
// checks every key for a write-write conflict while holding them all, and only then applies --
// so no committer can interleave between the check and the apply. On an abort nothing is
// written: no record, no delete, no watch event, no ordered-index change, and the shards'
// commit sequences do not move.
//
// An aborted commit reports Committed == 0 and names in Conflicts EVERY key that conflicted,
// not just the first one found -- the check pass runs to the end across all shards so a caller
// can refresh its whole working set in one go rather than rediscovering the conflicts one
// commit at a time. (A shard on the single-writer fast path hides nothing: its commit sequence
// still being the transaction's snapshot is proof that none of its keys changed.)
//
// An UNAPPLIED write -- one that can never succeed, such as a patch whose stored base is
// unreadable or a value too deeply nested to store -- also aborts an atomic commit, and is
// reported in Unapplied, never in Conflicts. Applying the rest of the batch while quietly
// dropping that one write is precisely the partial application atomic mode exists to prevent,
// so the whole commit is refused. Keeping it out of Conflicts matters just as much: a caller
// that retries conflicts would otherwise loop on a write that cannot ever be applied. With an
// empty Conflicts and a populated Unapplied, a retry loop can tell "try again" from "this will
// never work" and make progress.
//
// Durability is unchanged: the sync runs after the apply, exactly as it does for a default
// commit, so a crash part-way through the apply phase needs no new recovery story -- unsynced
// records are the case existing recovery already handles (see horizon.go).
//
// Which also bounds the guarantee. It is atomicity of APPLICATION: nothing is applied until
// every key has been checked, and the touched shards' commit sequences move together while
// this commit holds all their locks, so no watcher or ordered index ever sees part of a batch
// and a reader within ONE shard cannot see one either -- a shard's snapshot is a single
// sequence. A reader spanning two shards is a separate matter: Txn captures its snapshot
// lazily, per shard, on first touch (snapOf), so such a reader takes its snapshots at two
// different instants and can straddle any commit at all. That predates this mode and is not
// something an atomic commit can fix from the write side; nothing here makes cross-shard reads
// consistent.
//
// It is also NOT crash atomicity across keys. A commit that has not yet synced is recovered per
// key -- horizon.go says so in as many words -- and even once the sync starts, a
// multi-shard commit syncs its shards in parallel, so a crash during that phase can leave one
// shard's half durable and another's not. Only a commit whose Commit has RETURNED is durable
// as a whole. Anyone who needs all-or-nothing across a crash needs a different mechanism than
// this one; what this gives is all-or-nothing against concurrent writers.
//
// The cost is that the commit holds several shard write locks at once for the length of the
// check and apply passes, which blocks writers to those shards for longer than the default
// path's one-lock-at-a-time. That is the price of the guarantee; leave it off when you do not
// need it.
func (tx *Txn) SetAtomic(a bool) { tx.allOrNothing = a }

// Atomic reports whether this transaction commits all-or-nothing.
func (tx *Txn) Atomic() bool { return tx.allOrNothing }

// snapOf returns the transaction's snapshot sequence for the shard holding a key,
// capturing it (the shard's current commit sequence) on first touch.
func (tx *Txn) snapOf(idx int) uint64 {
	if s, ok := tx.snap[idx]; ok {
		return s
	}
	sh := tx.c.shards[idx]
	sh.mu.RLock()
	s := sh.commitSeq
	sh.mu.RUnlock()
	tx.snap[idx] = s
	return s
}

// Get returns the ad for key as the transaction sees it: its own buffered write if
// any (read-your-writes), else the version live at the transaction's snapshot. On a
// chained (parent/child) collection it resolves inherited attributes by merging the
// parent as of the same snapshot -- mirroring Collection.Get, transactionally.
func (tx *Txn) Get(key []byte) (*classad.ClassAd, bool) {
	ad, ok := tx.getOwn(key)
	if !ok {
		return nil, false
	}
	if tx.c.parentKeyFor != nil {
		if pk := tx.c.parentKeyFor(key); pk != nil {
			if parent, ok := tx.getOwn(pk); ok {
				tx.c.mergeParent(ad, parent)
			}
		}
	}
	return ad, true
}

// getOwn reads one key as the transaction sees it (its buffered write, else the
// snapshot version), without parent chaining. Returns a fresh ad the caller may
// mutate (buffered writes are returned as-is -- the caller owns the buffered ad).
func (tx *Txn) getOwn(key []byte) (*classad.ClassAd, bool) {
	if b, ok := tx.writes[string(key)]; ok {
		if b.patch != nil && b.ad == nil && b.wire == nil {
			// A patch-only buffer holds no whole ad, so read-your-writes composes one here:
			// the stored view with this transaction's changes applied over it. Only an actual
			// READ pays this; the write that buffered the patch did not.
			ad, sok := tx.readStored(key)
			if !sok {
				ad = classad.New()
			}
			mergeDelta(ad, b.patch)
			for _, n := range b.removed {
				ad.Delete(n)
			}
			return ad, true
		}
		return b.materialize()
	}
	return tx.readStored(key)
}

// readStored reads key as of the transaction's snapshot, ignoring its own buffered writes.
// readStoredMissHook, when non-nil and returning true for a key, makes readStored report a miss
// for it. Test-only (nil in production): a resolve miss on a key the store HOLDS is the condition
// that produced identity-less fragment rows in production, and it is not reachable on demand --
// it needs a key index and directory that disagree with the records. The behaviour it guards
// (refuse and report a conflict, never store the patch against an empty ad) is worth a test that
// does not depend on reproducing the miss.
var readStoredMissHook func(key []byte) bool

func (tx *Txn) readStored(key []byte) (*classad.ClassAd, bool) {
	ad, ok, _ := tx.readStoredWhy(key)
	return ad, ok
}

// readStoredWhy is readStored carrying the reason for a miss. See readFail.
func (tx *Txn) readStoredWhy(key []byte) (*classad.ClassAd, bool, readFail) {
	if readStoredMissHook != nil && readStoredMissHook(key) {
		tx.noteMiss(key)
		return nil, false, failNotVisible // test-only: see readStoredMissHook
	}
	h := tx.c.h.Hash(key)
	idx := tx.c.shardOf(key, h)
	s0 := tx.snapOf(idx)
	stored, codec, dict, obj, ok, why := tx.c.shards[idx].getAtWhy(tx.c, h, key, s0, readWant(tx.redact))
	if !ok {
		tx.noteMiss(key)
		return nil, false, why
	}
	// A merged delta chain arrives as the object it was encoded from; decoding the bytes back
	// would rebuild what we are holding. Not for a redacting read -- redaction is applied by the
	// decode, and the object has every sealed value open.
	if obj != nil && !tx.redact {
		return obj, true, failNone
	}
	ad, err := tx.c.decodeAdDictAs(dict, stored, codec, tx.redact)
	if err != nil {
		tx.noteMiss(key)
		return nil, false, failDecode
	}
	return ad, true, failNone
}

// Has reports whether key exists as the transaction sees it, without reading the stored
// record: it resolves the key to a live record location and stops there. Get is the wrong
// tool for a presence question -- it copies the record bytes out from under the shard lock
// and decodes them, and for a wide job ad that decode is the most expensive thing in an
// ingest -- so a caller that only needs presence (a diagnostic counter, an upsert-vs-insert
// branch) should ask here.
func (tx *Txn) Has(key []byte) bool {
	if b, ok := tx.writes[string(key)]; ok {
		return b.live()
	}
	h := tx.c.h.Hash(key)
	idx := tx.c.shardOf(key, h)
	if !tx.c.shards[idx].hasAt(h, key, tx.snapOf(idx)) {
		tx.noteMiss(key)
		return false
	}
	return true
}

// noteMiss records that a read of key at the snapshot came back empty. See Txn.missed.
func (tx *Txn) noteMiss(key []byte) {
	if tx.missed == nil {
		tx.missed = make(map[string]struct{})
	}
	tx.missed[string(key)] = struct{}{}
}

// suspectMiss reports whether a read this transaction missed may have been wrong. A key absent
// at the snapshot, or unreadable there for a reason of its own, has nothing written after it. A
// miss caused by versions dropped since the snapshot does: only a superseded version is dropped,
// and what superseded it came after the snapshot -- a record, still there because the key's newest
// record is never dropped, or a delete, whose stamp can go with the record but which leaves the key
// absent now too, so the read was not wrong about the present. Each missed key's records are
// therefore checked with collapses counted as writes (and without conflictSince's gcFloor clause,
// which is about absent keys), and any one with something after the snapshot makes every write of
// the transaction strict. A partial read of a chained child counts as well: the parent's miss is
// recorded here.
func (tx *Txn) suspectMiss() bool {
	for k := range tx.missed {
		key := []byte(k)
		h := tx.c.h.Hash(key)
		idx := tx.c.shardOf(key, h)
		s0, ok := tx.snap[idx]
		if !ok {
			return true
		}
		sh := tx.c.shards[idx]
		sh.mu.RLock()
		changed, _ := sh.changedSince(h, key, s0, false)
		sh.mu.RUnlock()
		if changed {
			return true
		}
	}
	return false
}

// putWireAd buffers a whole record the caller already holds in encoded form, skipping the
// decode-and-re-encode round trip a Put would make of it, together with the ad those bytes
// encode. It exists for the seal collapse, whose whole job is to turn a resolved chain into one
// whole record: materializeAt hands back exactly those bytes, and routing them through a ClassAd
// and back was 57% of the ingest run. The bytes must be a complete record in this collection's
// encoding -- nothing validates that, which is why this is unexported.
//
// The object is buffered beside the bytes, so anything in Commit that wants it (ordered-index
// maintenance, watch publication) gets it for free instead of decoding the bytes back into the
// object they were just encoded from. decode is still required: ad may be nil, and a later
// caller may need to materialize from bytes alone.
//
// gen is the collection's sealGen read before enc was produced (see freshSealBody).
func (tx *Txn) putWireAd(key, enc []byte, ad *classad.ClassAd, decode func([]byte) (*classad.ClassAd, error), gen uint64) {
	tx.snapOf(tx.c.shardOf(key, tx.c.h.Hash(key)))
	tx.writes[string(key)] = &txnBuf{
		key: append([]byte(nil), key...), wire: enc, ad: ad, decodeWireFn: decode, sealGen: gen,
	}
}

// putCollapse is putWireAd for a delta-chain collapse: enc is key's current value, read at this
// transaction's snapshot and encoded whole. It commits only if the key is unchanged since, like
// any write, and once committed it is not a change to the key for anyone else's commit.
func (tx *Txn) putCollapse(key, enc []byte, ad *classad.ClassAd, decode func([]byte) (*classad.ClassAd, error), gen uint64) {
	tx.putWireAd(key, enc, ad, decode, gen)
	tx.writes[string(key)].collapse = true
}

// PatchAttrs buffers a change to key expressed ONLY as the attributes it changes -- the whole
// ad is never read, built, or buffered. That is the point: a mirror applying a schedd's
// attribute updates spends most of its time reading an ad back just to hand a copy of it to
// the encoder, and the update itself does not need it.
//
// Commit stores this as a delta record. When it cannot -- the key has no full record yet, the
// chain has reached its bound, or the write removed an attribute -- Commit reads the stored ad
// and merges there, so the read happens once per re-materialization instead of once per write.
//
// removed names attributes the write deletes. Reads through this transaction still see the
// merged view (Get applies the patch over the stored ad), so read-your-writes is unaffected.
func (tx *Txn) PatchAttrs(key []byte, patch *classad.ClassAd, removed []string) {
	if patch == nil {
		// A write that only removes has nothing to set, and nil is the natural way to say so. Commit
		// tells a patch buffer from a whole-ad one by a non-nil patch, so a nil one was taken for a
		// Put of a nil ad and stored the key as an EMPTY ad -- every attribute gone, not just the
		// removed ones.
		patch = classad.New()
	}
	tx.snapOf(tx.c.shardOf(key, tx.c.h.Hash(key)))
	// Reuse an existing patch buffer for this key instead of replacing it. A caller applying a
	// schedd transaction calls this once per attribute it changed, accumulating into one patch
	// object, so a fresh buffer and a fresh copy of the key per call was N-1 of each thrown away
	// per transaction. A buffer holding anything else -- a whole ad, wire bytes, a delete -- is
	// still REPLACED, which is what it meant before: the last write in a transaction wins.
	if b, ok := tx.writes[string(key)]; ok && b.patch != nil && b.ad == nil && b.wire == nil && !b.del {
		b.patch, b.removed = patch, removed
		return
	}
	tx.writes[string(key)] = &txnBuf{
		key: append([]byte(nil), key...), patch: patch, removed: removed,
	}
}

// PutPatch is Put for a caller that knows which attributes it changed. The full ad is still
// buffered -- read-your-writes and the value lookup both need it -- but Commit may store only
// the named attributes as a delta record, which for a wide ad is the difference between
// encoding and compressing ~7.3 KB and ~150 B. removed reports that the write also deleted an
// attribute, which a delta cannot express, so the whole ad is stored instead.
//
// It is always safe to call Put instead; a caller that does loses only the optimization.
func (tx *Txn) PutPatch(key []byte, ad *classad.ClassAd, changed []string, removed bool) {
	tx.snapOf(tx.c.shardOf(key, tx.c.h.Hash(key)))
	tx.writes[string(key)] = &txnBuf{
		key: append([]byte(nil), key...), ad: ad, changed: changed, noDelta: removed,
	}
}

// Put buffers an insert or update of key. Nothing is written until Commit.
//
// The ad is stored whole, without reading the key's stored record, so Put also repairs a key whose
// delta chain cannot be read (a patch to it is refused as unreadable).
func (tx *Txn) Put(key []byte, ad *classad.ClassAd) {
	tx.snapOf(tx.c.shardOf(key, tx.c.h.Hash(key)))
	tx.writes[string(key)] = &txnBuf{key: append([]byte(nil), key...), ad: ad}
}

// PutOld buffers an insert or update of key whose ad arrives as old-ClassAd text,
// encoding it straight to the stored wire form here rather than building an
// ast.ClassAd for Commit to encode. Every transactional guarantee is unchanged --
// the write is buffered, conflict-checked against the same snapshot, and committed
// identically; only the encoding path differs.
//
// It reports whether the fast path was taken. False means the caller should parse the text and use Put.
//
// An encrypted collection no longer refuses this path wholesale. The streaming encoder cannot seal, so
// encodeOld defers to the sealing path for an ad that HAS something to seal, and streams the rest -- which
// for job and history ads is nearly all of them. Refusing wholesale made encryption cost every ingest.
func (tx *Txn) PutOld(key []byte, text string) bool {
	enc := tx.c.newStreamEncoder()
	seen := make(map[uint32]struct{}, 64)
	var unesc []byte
	gen := tx.c.sealGen.Load() // before the encode reads the policy: see freshSealBody
	w, err := tx.c.encodeOld(text, enc, seen, &unesc)
	if err != nil {
		return false // malformed, or a shape the streaming encoder defers: let the caller parse
	}
	tx.snapOf(tx.c.shardOf(key, tx.c.h.Hash(key)))
	tx.writes[string(key)] = &txnBuf{key: append([]byte(nil), key...), wire: w, text: text, sealGen: gen}
	return true
}

// Delete buffers a delete of key. Nothing is written until Commit.
func (tx *Txn) Delete(key []byte) {
	tx.snapOf(tx.c.shardOf(key, tx.c.h.Hash(key)))
	tx.writes[string(key)] = &txnBuf{key: append([]byte(nil), key...), del: true}
}

// refusedSealedWrite is the bookkeeping for a write refused because a value it would seal could
// not be sealed (see wire.ErrSealFailed); the write is reported in CommitResult.Unapplied with
// reason "seal-failed". Encoding it already advanced the key's chain in the delta tracker, for a
// record that will not exist, so the key's next write is made whole rather than chained on that
// count.
func (tx *Txn) refusedSealedWrite(h uint64) {
	if tx.c.deltas != nil {
		tx.c.deltas.mustCompose(h)
	}
}

// shardCommit is one shard's slice of a transaction: the writes bound for it and, once
// applied, the sequence they committed at and whether the shard actually changed.
type shardCommit struct {
	idx     int
	ws      []*txnWrite
	seq     uint64
	changed bool
}

// applyAtomic is the all-or-nothing phase 1 (Txn.SetAtomic). commits MUST already be sorted by
// ascending shard index: that is the lock order, and it is the only thing standing between two
// concurrent atomic commits over the same pair of shards and a deadlock.
//
// It takes every touched shard's write lock, runs the conflict check across ALL of them, and
// then either applies every write or none. Holding all the locks across both passes is the
// whole point -- with the locks taken one at a time, as the default path takes them, a
// committer could land between this commit's check of shard 3 and its apply of shard 7.
//
// It returns the conflicting keys (every one of them, across every shard), or nil when the
// commit applied. On a conflict no write is marked ok, so nothing downstream -- publish,
// ordered index, delete journal -- sees the batch at all.
func (tx *Txn) applyAtomic(commits []shardCommit) [][]byte {
	type heldLock struct{ acq, held time.Time }
	locks := make([]heldLock, len(commits))
	for i := range commits {
		acq, held := tx.c.shards[commits[i].idx].lockWrite()
		locks[i] = heldLock{acq, held}
	}
	// Unlock in reverse acquisition order. Release order does not affect correctness here --
	// no deadlock can form while releasing -- but it keeps the nesting obvious.
	defer func() {
		for i := len(commits) - 1; i >= 0; i-- {
			tx.c.shards[commits[i].idx].unlockWrite(locks[i].acq, locks[i].held)
		}
	}()

	// A shard emptied by Close, which teardown does one shard at a time, takes nothing: the
	// batch is all or nothing, so it is applied to none of them and every write is reported
	// unapplied with ErrClosed (see Txn.Commit). Applying the shards still open would leave
	// part of an all-or-nothing batch on disk.
	for i := range commits {
		if tx.c.shards[commits[i].idx].closed {
			for j := range commits {
				for _, w := range commits[j].ws {
					w.ok, w.closed = false, true
				}
			}
			return nil
		}
	}

	// Check pass. It runs to the end even after the first conflict, so Conflicts names the
	// caller's whole conflicting working set rather than one key per attempt.
	var conflicts [][]byte
	for i := range commits {
		for _, w := range tx.c.shards[commits[i].idx].conflictPassLocked(commits[i].ws) {
			conflicts = append(conflicts, w.key)
		}
	}
	if len(conflicts) > 0 {
		// Mark everything not-ok explicitly rather than relying on the zero value, so a write
		// is never left ambiguous for a reader of this slice.
		for i := range commits {
			for _, w := range commits[i].ws {
				w.ok = false
			}
		}
		return conflicts
	}

	// Apply pass, same uninterrupted hold of the same locks.
	for i := range commits {
		commits[i].changed, commits[i].seq = tx.c.shards[commits[i].idx].applyCheckedLocked(commits[i].ws)
	}
	return nil
}

// Commit applies the buffered writes, each independently: a write whose key is
// unchanged since the transaction's snapshot commits; one whose key was modified by
// another committer is reported in CommitResult.Conflicts and not applied (the
// successful writes are not rolled back). The transaction must not be used after
// Commit.
//
// Txn.SetAtomic(true) makes the batch all-or-nothing instead -- every buffered write or none,
// across every shard it touches. See SetAtomic for the guarantee and what it reports.
func (tx *Txn) Commit() CommitResult {
	// Collapsing sealed delta chains happens on the way OUT of a commit: the seal that
	// triggers it occurs under a shard write lock deep inside this call, and collapsing means
	// ordinary reads and writes. No-op unless a segment actually sealed.
	// Defers run last-first: a segment this commit sealed is handed to the columnarizing worker
	// after the collapse, so it holds no live delta when it is rewritten (colseal.go).
	defer tx.c.columnarizeAtSeal()
	defer tx.c.collapseSealedChains()
	// Give any segment this commit sealed a key index now, rather than leaving it unprobeable
	// until the next reindex. See indexSealedSegments.
	defer tx.c.indexSealedSegments()
	// And schedule the index catch-up for the tail this commit grows (index_catchup_bg.go).
	defer tx.c.noteWritten()
	// One scratch buffer for every encode in this commit: each write's uncompressed wire bytes
	// are alive only until the line that compresses them, so the next write can have the same
	// buffer. It grows once to the widest ad in the batch instead of being reallocated per write.
	var encScratch []byte
	byShard := make(map[int][]*txnWrite)
	// Keys whose patch could not be composed because the store holds the key but could not read
	// its current record. They are reported as UNAPPLIED, not as conflicts: storing them against
	// an empty ad is what turned a resolve miss into a fragment row, but calling them conflicts
	// made every caller that retries conflicts retry something that cannot succeed. See
	// CommitResult.Unapplied.
	var unreadable [][]byte
	var unreadableWhy []string
	var unreadableErr []error
	// The policy generation every write encoded below is encoded under, read before any of them
	// reads the policy. A write buffered already encoded carries its own (see freshSealBody).
	encGen := tx.c.sealGen.Load()
	for _, b := range tx.writes {
		if b.del && tx.c.deltas != nil {
			// The key's records are going away, so the tracker must stop believing a full
			// record exists for it -- otherwise a later re-creation could be stored as a
			// delta chained to a base that was deleted.
			tx.c.deltas.forget(tx.c.h.Hash(b.key))
		}
		h := tx.c.h.Hash(b.key)
		idx := tx.c.shardOf(b.key, h)
		w := &txnWrite{hash: h, key: b.key, del: b.del, base: tx.snap[idx], adObj: b.ad, buf: b, collapse: b.collapse, sealGen: encGen}
		if b.wire != nil {
			w.sealGen = b.sealGen
		}
		w.codec = tx.c.currentCodec() // a delete's marker allocates a segment with it if it must
		if !b.del {
			// Refused before anything below runs: encoding a delta advances the key's chain in the
			// tracker, so a write that is then not stored would leave it counting a record that
			// does not exist.
			if err := b.checkDepth(); err != nil {
				unreadable = append(unreadable, b.key)
				unreadableWhy = append(unreadableWhy, "too-deep: "+err.Error())
				unreadableErr = append(unreadableErr, err)
				continue
			}
			// A wire-ingested put is already encoded; only an object put encodes here.
			raw := b.wire
			switch {
			case raw != nil:
				// Bytes the caller buffered (Txn.putWireAd); they are not ours to reuse.
			case b.patch != nil && b.ad == nil:
				var ok bool
				var why readFail
				raw, w.delta, ok, why = tx.encodePatchOnly(encScratch[:0], b, h)
				if !ok {
					var err error
					if why == failSeal {
						err = wire.ErrSealFailed
						tx.refusedSealedWrite(h)
					}
					unreadable = append(unreadable, b.key)
					unreadableWhy = append(unreadableWhy, why.String())
					unreadableErr = append(unreadableErr, err)
					continue
				}
				encScratch = raw
			default:
				var err error
				raw, w.delta, err = tx.c.encodeDelta(encScratch[:0], b.key, h, b.ad, b.changed, b.noDelta)
				if err != nil {
					tx.refusedSealedWrite(h)
					unreadable = append(unreadable, b.key)
					unreadableWhy = append(unreadableWhy, failSeal.String())
					unreadableErr = append(unreadableErr, err)
					continue
				}
				encScratch = raw
			}
			w.ct = tx.c.namesCurrentTime(raw)
			var f uint32
			w.ad, f = storeBody(w.codec, nil, raw, tx.c.rawWhole())
			w.raw = f != 0
		}
		byShard[idx] = append(byShard[idx], w)
	}
	// After every write is encoded, because composing a patch reads at the snapshot too.
	if tx.scanned || tx.suspectMiss() {
		for _, ws := range byShard {
			for _, w := range ws {
				w.strict = true
			}
		}
	}
	// Phase 1: apply each touched shard's writes under its own lock (fast; disjoint locks).
	commits := make([]shardCommit, 0, len(byShard))
	// aborted/atomicConflicts are set only by the all-or-nothing path; see SetAtomic.
	var aborted bool
	var atomicConflicts [][]byte
	if !tx.allOrNothing {
		for idx, ws := range byShard {
			changed, seq := tx.c.shards[idx].applyTxn(ws)
			commits = append(commits, shardCommit{idx, ws, seq, changed})
		}
	} else {
		for idx, ws := range byShard {
			commits = append(commits, shardCommit{idx: idx, ws: ws})
		}
		// Ascending shard index, always. Two concurrent atomic commits that both need shards
		// 3 and 7 therefore queue behind each other on 3 rather than each holding one and
		// waiting on the other; the order has to be total and the same for everyone, and the
		// shard index is the only such order available here.
		slices.SortFunc(commits, func(a, b shardCommit) int { return cmp.Compare(a.idx, b.idx) })
		if len(unreadable) > 0 {
			// A write that can never be applied aborts the whole batch: see SetAtomic. Nothing
			// is locked and nothing is written. The buffered writes other than the unapplied
			// ones are not reported -- Committed is 0 and they simply did not happen.
			aborted = true
		} else {
			atomicConflicts = tx.applyAtomic(commits)
			aborted = len(atomicConflicts) > 0
		}
	}

	// Phase 2: sync the changed shards CONCURRENTLY. The durability msync is a commit's
	// slow part; distinct shards sync independently, so a commit touching N shards pays
	// ~one msync latency instead of N in series. The parallelism is inherently sized to
	// the commit -- a small commit touches one shard and syncs inline with no goroutines;
	// only a large, many-shard commit fans out.
	if tx.durable {
		var toSync []shardCommit
		for _, c := range commits {
			if c.changed {
				toSync = append(toSync, c)
			}
		}
		if len(toSync) > 0 {
			// Time the whole durability phase as ONE observation: with the shard syncs
			// running in parallel this is the commit's critical path (≈ the slowest shard),
			// the true commit durability latency. The per-shard Sync counter still records
			// each msync, but its total is now fsync WORK, not this latency -- so measure
			// the wall time here explicitly (commitSync).
			//
			// syncFor(seq) group-commits: concurrent transactions hitting the same shard
			// share msync passes (and none returns before the pass covering ITS writes
			// completes), so under commit fan-out N transactions pay ~2 passes, not N.
			syncStart := time.Now()
			if len(toSync) == 1 {
				tx.c.shards[toSync[0].idx].syncFor(toSync[0].seq)
			} else {
				var wg sync.WaitGroup
				wg.Add(len(toSync))
				for _, c := range toSync {
					go func(sh *shard, seq uint64) { defer wg.Done(); sh.syncFor(seq) }(tx.c.shards[c.idx], c.seq)
				}
				wg.Wait()
			}
			tx.c.opm.commitSync.observe(time.Since(syncStart))
		}
	}

	// Phase 3: publish (now durable) and aggregate the result + ordered-index maintenance.
	// Kept sequential: publishing and the ordered index touch collection-shared state.
	var res CommitResult
	res.Unapplied = append(res.Unapplied, unreadable...)
	res.UnappliedReasons = append(res.UnappliedReasons, unreadableWhy...)
	res.UnappliedErrs = append(res.UnappliedErrs, unreadableErr...)
	if aborted {
		// Nothing was applied, so there is nothing to publish and no ordered index to
		// maintain -- both are driven off the per-write ok flag and the per-shard changed
		// flag, and neither is set. Conflicts names only the keys that actually conflicted,
		// not every key the aborted batch happened to buffer.
		res.Conflicts = append(res.Conflicts, atomicConflicts...)
		return res
	}
	// Keys this commit wrote whole or deleted: nothing of theirs is left for a collapse.
	var whole [][]byte
	defer func() { tx.c.forgetParked(whole) }()
	for _, c := range commits {
		if c.changed {
			tx.c.shards[c.idx].publishTxn(tx.c, c.ws, c.seq)
		}
		for _, w := range c.ws {
			if w.closed {
				res.Unapplied = append(res.Unapplied, w.key)
				res.UnappliedReasons = append(res.UnappliedReasons, "collection closed")
				res.UnappliedErrs = append(res.UnappliedErrs, ErrClosed)
				continue
			}
			if !w.ok {
				res.Conflicts = append(res.Conflicts, w.key)
				continue
			}
			res.Committed++
			if w.del || !w.delta {
				whole = append(whole, w.key)
			}
			if w.del {
				tx.c.removeOrdered(w.key)
			} else if tx.c.hasOrdered() {
				// The WHOLE block is gated on the collection having an ordered index, because
				// maintainOrdered is the only thing that consumes the ad and it returns
				// immediately without one. The gate used to sit on the inner Get alone, which
				// left materialize() below running unconditionally -- and for a write buffered as
				// wire bytes with no object (every spliced delta collapse) that is a full decode
				// of the bytes the collapse had just produced, thrown away. On a real queue
				// replay it was 142 MB, 14% of the tail's allocation, feeding a consumer that did
				// not exist. Same mistake as the one the comment below describes, one line up.
				ad := w.adObj
				if ad == nil && w.buf != nil {
					ad, _ = w.buf.materialize()
				}
				if ad == nil && w.buf != nil && w.buf.patch != nil {
					// A delta write buffers only the changed attributes, so materialize() has
					// no object to return. Handing nil to maintainOrdered evaluated the index
					// predicate against nothing, which is never a member -- so every delta
					// write EVICTED its key from every ordered index while the stored ad stayed
					// correct. (On a chained collection it is worse: ordered.go dereferences
					// the nil to read its parent.) Read the merged ad back instead.
					if merged, ok := tx.c.Get(w.key); ok {
						ad = merged
					}
				}
				if ad != nil {
					tx.c.maintainOrdered(w.key, ad)
				}
			}
		}
	}
	return res
}

// checkDepth refuses a buffered write holding a value deeper than wire.MaxDepth. Wire bytes are not
// checked here: PutOld's encoder refused such a value as it encoded (encodeOld), and putWireAd's bytes
// are a record the store already holds.
func (b *txnBuf) checkDepth() error {
	switch {
	case b.wire != nil:
		return nil
	case b.ad != nil:
		return wire.CheckDepth(b.ad.AST())
	case b.patch != nil:
		return wire.CheckDepth(b.patch.AST())
	}
	return nil
}

// decodeWire rebuilds this buffer's ad from its wire bytes.
func (b *txnBuf) decodeWire() (*classad.ClassAd, error) {
	if b.decodeWireFn == nil {
		return nil, errNoWireDecoder
	}
	return b.decodeWireFn(b.wire)
}
