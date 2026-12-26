package collections

import (
	"bytes"
	"errors"
	"math"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/PelicanPlatform/classad/ast"
	"github.com/PelicanPlatform/classad/classad"
	"github.com/PelicanPlatform/classad/collections/wire"
)

// Delta records store only the attributes one write CHANGED, instead of the whole ad.
//
// The motivating measurement: replaying a real OSPool AP job_queue.log, 117,796 ad-touches
// in 20 MB of log each rewrote a ~7.3 KB ad, handing the encoder and compressor 861 MB --
// a 43x amplification of the log they came from. The attributes one schedd transaction
// actually changes average ~150 bytes (median 70). Storing just those is ~49x less work per
// write.
//
// The cost is read amplification: a point read must walk back along the key's version chain
// collecting deltas until it reaches a full record, then merge them oldest-first. That is
// bounded by writing a fresh full record once a key has accumulated DeltaMax deltas. The
// bound is ADVISORY -- correctness needs only that walking back eventually reaches a full
// record, never that the chain be short -- so an approximate depth counter is sound, and a
// racing second writer can only make a chain longer than intended, never break it.
//
// The hard invariant is elsewhere: anything that can DROP an older version must first
// materialize the deltas that depend on it. Compaction retains superseded versions only
// above a retain floor, so delta records and time travel are refused together (see Open).
//
// COLUMNARIZATION is where this is still unfinished, and the constraint is a DENSITY one rather
// than the correctness one it looks like. Reads are fine: the seal-collapse invariant leaves only
// SUPERSEDED deltas in a sealed segment, nothing reads those, and TestDeltaVsColumnarization
// confirms every attribute survives the rewrite. But the columnar builder filters markers and
// nothing else, so each dead fragment still takes a row whose schema fields are almost entirely
// absent. Measured over a delta-shaped workload (TestColumnarDensityWithDeltas): 77% of the rows
// in a columnarized segment were dead delta records, and the sealed arena grew 13%.
//
// So a sealed segment should ideally hold NO delta records at all. Getting there means dropping
// them when the segment seals -- they are garbage by then, superseded by the whole records the
// collapse just wrote -- which is a seal-time rewrite that does not exist yet.
//
// (An earlier version of this comment said the two were simply not enabled together. A later one
// said they were compatible, citing the correctness test. Both were too strong.)

// deltaTracker counts, per key, how many delta records have been written since that key's
// last full record. Absence of a key means "no full record has been written by this process",
// which forces a full record -- the conservative direction, and what makes a fresh start or a
// reopen self-healing without reading anything.
type deltaTracker struct {
	mu sync.Mutex
	// depth is keyed by the key's 64-bit hash, not the key itself, for two reasons that both
	// matter at this write rate. A map with string keys holds pointers, so the GC scans every
	// entry on every cycle; a map[uint64]int holds none and is skipped entirely. And passing a
	// key as a string forces an allocation per write -- Go elides the []byte->string copy only
	// for a direct map index, not for a function argument or a map STORE.
	//
	// Collisions are tolerated rather than resolved, which is safe here in a way it would not
	// be in the store: two keys sharing a counter can only make a chain longer or shorter than
	// DeltaMax intended. The bound is advisory -- correctness needs a chain to terminate at a
	// whole record, which keyExists establishes, never a particular length.
	depth map[uint64]int
	// deltas and fulls count the decisions taken. They are the only way to tell a working
	// delta store from one that has quietly fallen back to storing whole ads on every write --
	// which reads back perfectly correctly and saves nothing, so no correctness test can catch
	// it. Also the ratio an operator wants when deciding whether DeltaMax is earning its keep.
	deltas, fulls atomic.Int64
}

func newDeltaTracker() *deltaTracker { return &deltaTracker{depth: make(map[uint64]int)} }

// maxTrackedKeys bounds the tracker's memory. It holds one small entry per key that has been
// written, which for a schedd mirror is one per job -- bounded, but not by anything the store
// controls, and a long-lived process churning through job ids would grow it without limit.
//
// Overflow drops the whole map rather than evicting cleverly: an absent key simply means "no
// full record is known", which forces the next write for it to be a full record. That is the
// conservative direction -- it costs writes, never correctness -- and it self-heals within one
// write per live key.
const maxTrackedKeys = 1 << 20

// next reports whether the write for key should be a delta, and records the decision. A
// caller that cannot use a delta (an attribute was deleted, nothing changed, the key has no
// full record yet, or the bound is reached) gets false and the key's depth resets.
func (t *deltaTracker) next(h uint64, eligible, baseExists bool, limit int) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	if len(t.depth) >= maxTrackedKeys {
		clear(t.depth)
	}
	d := t.depth[h]
	// Absence means "depth 0" now, not "no base": collapseSealedChains guarantees every live
	// key has a whole record, so the only question left is whether the key exists at all --
	// which the caller answers with a location lookup, no decode. Treating absence as "no
	// base" instead would force a whole record per key per seal.
	if !eligible || !baseExists || d >= limit {
		t.depth[h] = 0 // this write is a full record; the chain restarts here
		t.fulls.Add(1)
		return false
	}
	t.depth[h] = d + 1
	t.deltas.Add(1)
	return true
}

// forget drops a key's depth so its next write is a full record. Used when a key is deleted
// and when compaction materializes, so the tracker never claims a base exists that the store
// no longer holds.
func (t *deltaTracker) forget(h uint64) {
	t.mu.Lock()
	delete(t.depth, h)
	t.mu.Unlock()
}

// mustCompose marks a key so its next write stores a WHOLE record rather than extending a
// chain, whatever the tracker previously believed about its depth.
//
// It exists for the key whose collapse FAILED. reset() runs before the collapse and wipes every
// depth, and absence means "depth 0, base exists" -- so a key that was not collapsed looks
// freshly collapsed to the next write, which then starts a new chain on a base that is not
// there. That is what grew baseless chains to 29-41 versions on a production mirror: DeltaMax
// never bit, because the count restarted at every pass. Forcing a compose makes the next write
// either repair the key or be refused, instead of silently lengthening something unreadable.
func (t *deltaTracker) mustCompose(h uint64) {
	t.mu.Lock()
	t.depth[h] = math.MaxInt // >= any caller's max, so next() always takes the full-record branch
	t.mu.Unlock()
}

// reset empties the tracker: every chain it described has just been collapsed.
func (t *deltaTracker) reset() {
	t.mu.Lock()
	clear(t.depth)
	t.mu.Unlock()
}

// deltaAd builds the ad to store in a delta record: the named attributes, taken from the
// full ad the caller already has. Attribute names are case-insensitive, so the wanted set is
// matched folded. Returns nil if any name is missing, which forces a full record rather than
// storing an incomplete delta.
func deltaAd(full *classad.ClassAd, changed []string) *ast.ClassAd {
	if full == nil || len(changed) == 0 {
		return nil
	}
	want := make(map[string]struct{}, len(changed))
	for _, n := range changed {
		want[strings.ToLower(n)] = struct{}{}
	}
	src := full.AST()
	if src == nil {
		return nil
	}
	out := &ast.ClassAd{Attributes: make([]*ast.AttributeAssignment, 0, len(changed))}
	for _, a := range src.Attributes {
		if _, ok := want[strings.ToLower(a.Name)]; ok {
			out.Attributes = append(out.Attributes, &ast.AttributeAssignment{Name: a.Name, Value: a.Value})
			delete(want, strings.ToLower(a.Name))
		}
	}
	if len(want) != 0 {
		return nil // a named attribute was not on the ad: store a full record instead
	}
	return out
}

// mergeDelta applies a delta's attributes over base, last write winning. base is mutated.
func mergeDelta(base, delta *classad.ClassAd) {
	if delta == nil {
		return
	}
	mergeDeltaAST(base, delta.AST())
}

// mergeDeltaAST is mergeDelta for a caller holding the delta as a decoded AST rather than as a
// ClassAd. Merging only ever reads the AST's attribute list, so wrapping one in a ClassAd first
// bought nothing and cost a full name-index rebuild per delta merged (classad.FromAST calls
// rebuildIndex) -- which on a real queue replay was the largest single item under materializeAt
// after the decode itself.
func mergeDeltaAST(base *classad.ClassAd, d *ast.ClassAd) {
	if base == nil || d == nil {
		return
	}
	for _, a := range d.Attributes {
		base.Insert(a.Name, a.Value)
	}
}

// Why a patch write had to store a WHOLE record instead of a delta. Each one costs a read of the
// stored ad (storeReads), which on a real queue replay was the largest single item in the write
// path's allocation -- so which reason dominates decides what is worth fixing.
//
//	fallbackRemoval    -- the write DELETED an attribute, which a delta of present attributes
//	                      cannot express. A schedd log is full of these.
//	fallbackBound      -- the chain reached DeltaMax; this is the bound doing its job.
//	fallbackNoBase     -- the key has no whole record yet (its first write, or just after a seal
//	                      collapse emptied the tracker).
//	fallbackIneligible -- delta mode off for this collection, or nothing to patch.
var (
	fallbackRemoval    atomic.Int64
	fallbackBound      atomic.Int64
	fallbackNoBase     atomic.Int64
	fallbackIneligible atomic.Int64
	// fallbackUnreadableBase counts patch writes REFUSED because the key is in the store but its
	// current record could not be read. Distinct from fallbackNoBase (key genuinely absent, a
	// create): this one is a resolve miss, and the write is reported to the caller as a conflict
	// rather than stored against an empty ad.
	fallbackUnreadableBase atomic.Int64
)

// FallbackReasons reports why patch writes stored whole records rather than deltas.
func FallbackReasons() (removal, bound, noBase, ineligible int64) {
	return fallbackRemoval.Load(), fallbackBound.Load(), fallbackNoBase.Load(), fallbackIneligible.Load()
}

// storeReads counts reads of a stored record made to satisfy a write. It exists so a test can
// assert that patching an attribute performs NONE: the removal of that read is the point of
// delta records, it is invisible in the results, and nothing else would notice it coming back.
var storeReads atomic.Int64

// deltaHdrDispatch selects how a reader decides whether a record is a delta.
//
//	true  -- from the record HEADER (recIsDelta): a 4-byte read, no decompression.
//	false -- from the record PAYLOAD (isDeltaRecord): decompress the record first, which is how
//	         delta records were first implemented.
//
// Production always uses the header; nothing outside a test writes this. It exists because the
// two dispatches are the whole subject of a measurement -- running them as separate builds
// compares two machine states as much as two implementations, and running them in one process
// over one dataset does not -- and because a differential test that runs both is a stronger
// check on the header flag than any assertion about it: for every record a test writes, the two
// independent encodings of "this is a delta" must lead to the same ad.
var deltaHdrDispatch = true

// sealWalkRecords and sealWalkDeltas count what the seal-time walk (liveDeltaKeys) examines:
// every live record in a sealing segment, and the few that are actually open chains. The ratio is
// the argument for classifying from the header: under the payload dispatch every record counted
// here cost a decompression, and only the second counter's worth of them needed one. Internal
// because it answers a design question, not an operational one.
var (
	sealWalkRecords atomic.Int64
	sealWalkDeltas  atomic.Int64
)

// pendingSealRetired counts segments the seal-time walk found retired before it reached them, and
// so did not walk. Internal: it exists so a test can tell the case was reached.
var pendingSealRetired atomic.Int64

// liveDeltaWalkHook, when set, is called with each segment the seal-time walk is about to read,
// under the shard lock. A test hook: whether a walk read a segment that was already unmapped is
// otherwise visible only as a fault, and only when the address was not reused.
var liveDeltaWalkHook func(sh *shard, seg *segment)

// segRecIsDelta classifies a record under whichever dispatch is selected. Only the seal-time
// walk uses it: that walk visits every live record in a sealing segment, so it is where the
// payload dispatch was most expensive -- tens of thousands of decompressions per seal, to find
// the handful of keys whose chains are still open.
func segRecIsDelta(seg *segment, off uint32) bool {
	if deltaHdrDispatch {
		return recIsDelta(seg.data, off)
	}
	body, codec := recBody(seg.data, off, seg.codec)
	raw, err := codec.Decompress(nil, body)
	return err == nil && isDeltaRecord(raw)
}

// isDeltaRecord reports whether decompressed record bytes are a delta, according to the flag in
// the record's PAYLOAD. The header flag (recIsDelta) is what the read paths dispatch on, because
// it needs no decompression; this is the independent second copy, used to check that the two
// agree at the one place where disagreement would be silent (see materializeAt).
func isDeltaRecord(rec []byte) bool { return wire.IsDelta(rec) }

// compactLiveDeltas counts live delta records met by a compaction, which collapseBeforeRewrite
// is supposed to make impossible; each one aborts that shard's compaction.
// compactDroppedDeltas counts superseded delta versions dropped from the time-travel window
// rather than carried forward (see the compaction loop).
// deltaDecodeFailHook is a test seam: consulted after each participant of a chain decodes, so
// a test can fail a CHOSEN position. Base and patch decode failures are separate reasons, and
// the difference between them is which call in this loop returned the error -- which no test
// can arrange from outside, because bytes that decompress and then refuse to decode are not
// something a caller can write. Production leaves it nil.
var deltaDecodeFailHook func() error

// deltaFlagMismatches counts records whose header flag and payload flag disagree -- a refused
// read, and the signal that a copy path lost or invented a flag.
var (
	// deltaChainGapScans counts delta reads whose versions did not join up and that read the
	// active segment directly to find the rest (see deltaChainGap). Zero on a healthy store.
	deltaChainGapScans atomic.Int64
	// deltaChainGapsUnclosed counts delta reads refused because the gap stayed open after the
	// active segment was read (failDeltaChainGap). Zero on a healthy store.
	deltaChainGapsUnclosed atomic.Int64
	// deltaActScans counts every direct read of the active segment a chain walk made, for either
	// reason (no whole record found, or a gap). Each one is a linear pass over the write target, so
	// it should be rare: on a healthy store the chain and the sealed probe find every version.
	deltaActScans atomic.Int64
	// collapsePasses counts collapseLiveChains runs. A pass walks the active segments and
	// materializes what it finds, so it is meant to happen at a seal or before a rewrite, not
	// once per commit.
	collapsePasses       atomic.Int64
	compactLiveDeltas    atomic.Int64
	compactDroppedDeltas atomic.Int64
	deltaFlagMismatches  atomic.Int64
	// compactDeferredLiveDelta counts shards a compaction left alone because their active segment
	// still held a live delta when its turn came. Deferring is the correct outcome -- the
	// alternative is sealing the fragment away from every collapse -- but a rising count means
	// the pre-pass collapse is routinely being overtaken by writers.
	compactDeferredLiveDelta atomic.Int64
	// migrateSkippedLiveDelta counts shards the sealed-attribute migration left alone because
	// their active segment still held a live delta. The migration is one-shot per store, so a
	// non-zero count means that shard's legacy records are still unmigrated and the pass needs
	// running again.
	migrateSkippedLiveDelta atomic.Int64
	// resealDroppedDeltas counts superseded delta records a reseal left out of the segment it
	// rebuilt (see resealSegmentsAs).
	resealDroppedDeltas atomic.Int64
)

// DeltaChainGapsUnclosed reports, process-wide, how many delta reads were refused because a version
// between the chain's whole record and its newest record could not be found (reason
// "delta-chain-gap"). Zero on a healthy store; such a key reads as absent until it is written whole.
func DeltaChainGapsUnclosed() int64 { return deltaChainGapsUnclosed.Load() }

// DeltaAnomalies reports the three things that should all stay zero in a healthy delta store:
// live deltas met by compaction, superseded deltas dropped from the travel window, and records
// whose header and payload disagree about being a delta.
func DeltaAnomalies() (liveAtCompact, droppedFromHistory, flagMismatch int64) {
	return compactLiveDeltas.Load(), compactDroppedDeltas.Load(), deltaFlagMismatches.Load()
}

// CompactDeferredLiveDelta reports how many shard compactions were deferred because the active
// segment still held a live delta. See compactDeferredLiveDelta.
func CompactDeferredLiveDelta() int64 { return compactDeferredLiveDelta.Load() }

// MigrateSkippedLiveDelta reports how many shards the sealed-attribute migration skipped because
// their active segment still held a live delta. See migrateSkippedLiveDelta.
func MigrateSkippedLiveDelta() int64 { return migrateSkippedLiveDelta.Load() }

// encodeDelta encodes the record bytes for a write: a delta holding only the changed
// attributes when the collection has delta mode on and this write qualifies, else the whole
// ad exactly as before. The decision is recorded in the tracker, so the caller does not have
// to reason about the chain length.
//
// Delta mode is off unless Options.DeltaMax is set, so every existing caller and store keeps
// byte-identical behavior.
// h is the key's hash, which the caller has already computed: taking the key as a string and
// re-deriving it here cost a string allocation for the parameter and a []byte allocation per use
// of it, three per write, for a number the caller was holding.
//
// The error is encodeAd's: a value that would not seal. Nothing is to be stored for the write, and
// the tracker has already counted it, so the caller must make the key's next write whole (see
// deltaTracker.mustCompose).
func (c *Collection) encodeDelta(dst, key []byte, h uint64, ad *classad.ClassAd, changed []string, removed bool) ([]byte, bool, error) {
	if c.deltaMax <= 0 || c.deltas == nil || !c.inline {
		raw, err := c.encodeAdInto(dst, ad.AST())
		return raw, false, err
	}
	var d *ast.ClassAd
	eligible := !removed && len(changed) > 0
	if eligible {
		if d = deltaAd(ad, changed); d == nil {
			eligible = false
		}
	}
	// canWriteDelta LAST, and only when a delta is actually wanted: it records the store's
	// delta mode, and asking it on every write recorded it for stores that only ever held whole
	// records -- which is the permanence this lazy marker exists to avoid.
	if eligible && !c.canWriteDelta() {
		eligible = false
	}
	if !c.deltas.next(h, eligible, c.keyExists(key, h), c.deltaMax) {
		raw, err := c.encodeAdInto(dst, ad.AST())
		return raw, false, err
	}
	// Deltas are encoded with the inline-name form and no hot header: the hot header indexes
	// a whole ad for the match fast path, and a fragment has no business claiming to be one.
	raw, err := wire.EncodeInlineDeltaSealed(dst, d, nil, c.shouldEncrypt, c.sealer)
	return raw, true, err
}

// materializeAt reconstructs the whole ad for key as of snapshot s0 from a delta chain,
// returning uncompressed wire bytes. The caller must hold at least the shard read lock: this
// reads segment bytes, and a segment's mapping is only guaranteed alive under that lock.
//
// It gathers every version of the key visible at s0 from BOTH resolution routes -- the
// in-directory bucket chain and the sealed key index -- rather than walking one of them,
// because which route holds a given version depends on compaction and reopens, and a delta
// whose base moved to the other route would otherwise be unresolvable. The versions are
// ordered by commit sequence, the newest full record among them is the base, and the deltas
// after it are merged over it in order.
//
// A chain with no full record cannot happen by construction (a key's first write is always
// full, and anything that drops versions materializes first), so it is reported as a miss
// rather than guessed at: returning a partial ad would look like data and be wrong.
// hasFull reports whether any gathered version is a whole record, i.e. whether the chain can
// be resolved from what has been found so far.
func (sh *shard) hasFull(vers []deltaVer) bool {
	for _, v := range vers {
		if !recIsDelta(v.seg.data, v.off) {
			return true
		}
	}
	return false
}

// sortDeltaVers orders a key's versions by commit sequence and drops repeats: the chain walk, the
// sealed probe and the active-segment read can each reach the same record.
func sortDeltaVers(vers []deltaVer) []deltaVer {
	sort.Slice(vers, func(i, j int) bool {
		if vers[i].seq != vers[j].seq {
			return vers[i].seq < vers[j].seq
		}
		if vers[i].seg.id != vers[j].seg.id {
			return vers[i].seg.id < vers[j].seg.id
		}
		return vers[i].off < vers[j].off
	})
	out := vers[:0]
	for i, v := range vers {
		if i > 0 && v.seg == vers[i-1].seg && v.off == vers[i-1].off {
			continue
		}
		out = append(out, v)
	}
	return out
}

// deltaBase locates the base -- the newest whole record -- from the record HEADERS, so only it and
// what follows are decompressed. Establishing it by decompressing newest-first and stopping at the
// first whole record read the same set of records, but it could not know it had failed until it
// had decompressed every version. -1 when there is none.
func deltaBase(vers []deltaVer) int {
	for i := len(vers) - 1; i >= 0; i-- {
		if !recIsDelta(vers[i].seg.data, vers[i].off) {
			return i
		}
	}
	return -1
}

// deltaChainGap reports whether a key's versions from its base forward (sorted by sequence) may be
// missing one. Each write of a key supersedes its previous version AT the new version's sequence,
// so in a complete chain every version's supersededBySeq is the next one's seq. A version
// superseded at a sequence the next found version does not carry is followed by one the walk did
// not reach -- or it is a duplicate a crash recovery retired at its own sequence, which a second
// look costs only time to rule out. The newest version needs no such check: it is the one the
// caller found visible, by the same chain.
//
// A version recovery retired at its own sequence had its stamp rewritten, so it says nothing about
// its successor and is not checked: with an unclosed gap now a read failure, checking it would
// refuse a chain that merges correctly.
func deltaChainGap(vers []deltaVer) bool {
	for i := 0; i+1 < len(vers); i++ {
		v, next := vers[i], vers[i+1].seq
		if sup := recSuperseded(v.seg.data, v.off); next != v.seq && sup != next && sup != v.seq {
			return true
		}
	}
	return false
}

// want says which FORM the caller needs, and it decides how the merge is done -- the two forms
// have different cheapest routes and producing the unwanted one is pure waste:
//
//   - mWire alone: splice the entry bytes. Nothing is decoded and nothing is re-encoded, so this
//     is the cheap path, and it is what the scans, the watch publisher and the seal-time collapse
//     want (the collapse stores the bytes).
//   - mObj: decode and merge into an object, and encode only if mWire was asked for too. A point
//     read wants the object and nothing else, and used to get an encode of the merged ad that its
//     caller immediately decoded again.
//
// Asking for both is the expensive combination and only the collapse does it, only when the
// collection has an ordered index or a watcher -- the two things that need the object.
//
// dst, when non-nil, is where the merged BYTES are appended -- for a caller whose result is
// transient and who already owns a reusable buffer (the scan iterators do, and their contract
// already says the bytes live only until the next record). A caller that RETAINS the bytes must
// pass nil: the collapse buffers them until its commit lands.
func (sh *shard) materializeAt(c *Collection, key []byte, h, s0 uint64, want materializeWant, dst []byte) ([]byte, *classad.ClassAd, bool) {
	raw, ad, ok, _ := sh.materializeAtWhy(c, key, h, s0, want, dst)
	return raw, ad, ok
}

// materializeAtWhy is materializeAt carrying the reason the chain could not be materialized.
// Every exit below is a different fault with a different repair, and collapsing them into one
// answer is what left a production mirror reporting every refused write under a single count.
// See readFail.
func (sh *shard) materializeAtWhy(c *Collection, key []byte, h, s0 uint64, want materializeWant, dst []byte) ([]byte, *classad.ClassAd, bool, readFail) {
	vers, base, why := sh.chainVersions(key, h, s0)
	if why != failNone {
		return nil, nil, false, why
	}
	// Decompress the participants into reused buffers. They all have to be live at once (the
	// merge reads every one), so this is one buffer per chain position, reused across calls rather
	// than allocated per call -- which at DeltaMax deltas of a multi-KB ad was 9% of a real queue
	// replay's allocation. The pooled state therefore retains up to DeltaMax ad buffers per pooled
	// instance, which is the memory this trades for the churn.
	ds, _ := decompressPool.Get().(*decompressState) //nolint:errcheck // the pool's New returns exactly this type
	if ds == nil {
		ds = &decompressState{}
	}
	defer decompressPool.Put(ds)
	raws := ds.grow(len(vers))
	// A chain's participants do not all share one encoding. Records are written inline (each
	// carrying its own attribute names), but COMPACTION re-encodes what it rewrites as interned,
	// against a dictionary belonging to the segment it lands in. So the moment a key's base has
	// been through a compaction while its deltas are still in the active segment, the chain spans
	// both forms -- and decoding all of it one way fails on the other. Production reported
	// exactly that, in the decoder's own words: "DecodeInlineEnc requires an inline-names ad",
	// on the base, for every patch to every key whose base had been compacted.
	//
	// Each participant is therefore decoded against ITS OWN segment's dictionary, which is what
	// the ordinary read path does (getAt hands its caller seg.dict and decodes through it).
	dicts := ds.dicts
	for i := base; i < len(vers); i++ {
		stored, codec, ok := segStoredOrReassembled(c, vers[i].seg, vers[i].off)
		if !ok {
			return nil, nil, false, failDeltaReassemble
		}
		if d := vers[i].seg.dict.Load(); d != nil {
			// Build the id->name cache while the segment is guaranteed alive, as getAt does:
			// resolving out of a mapping compaction has since unmapped is a SIGSEGV.
			d.ensureNames()
			dicts[i] = d
		}
		raw, err := codec.Decompress(ds.bufs[i][:0], stored)
		if err != nil {
			return nil, nil, false, failDeltaDecompress
		}
		ds.bufs[i] = raw
		// The header said what this record is; the payload says so independently. They can only
		// disagree if a copy path lost or invented a flag, and the consequence of trusting the
		// header then is either merging onto a fragment or dropping every delta after it -- both
		// silent. Checked here because these bytes are decompressed anyway, so it is free.
		if isDeltaRecord(raw) != (i > base) {
			deltaFlagMismatches.Add(1)
			return nil, nil, false, failDeltaFlagMismatch
		}
		raws[i] = raw
	}
	// Bytes only, for a reader that never opens a sealed value: splice, after rewriting any interned
	// participant to inline names with its sealed values copied unopened. That reader must not reach
	// the decode below, which opens every sealed value with the key -- and for it the decode has
	// nothing to offer, since what it would open the reader may not see. A participant the rewrite or
	// the splice refuses is one the decode refuses too (malformed, standalone, or naming an id its
	// dictionary does not hold), so a refusal here is a miss for every reader.
	if want&mOpaque != 0 && want&mObj == 0 {
		spliced, why := c.spliceMergeUnopened(dst, raws[base:], dicts[base:], ds)
		return spliced, nil, why == failNone, why
	}
	// Bytes only: splice the entry bytes and never build an object. Splicing and then decoding
	// for a caller that wanted an object is no cheaper than decoding and merging -- measured as a
	// wash -- which is why this is gated on what the caller asked for rather than always tried.
	// No guard for a mixed-encoding chain here: AppendAdMergedInline already refuses an interned
	// participant and the splice falls back to the decode below (that refusal is what
	// spliceFallbacks counts). Which is precisely why the decode has to be right -- it is where
	// every chain spanning both encodings ends up for a reader that may open what it reads.
	if want&^mStore == mWire && (want&mStore == 0 || !c.chainHoldsUnsealed(dicts[base:], raws[base:])) {
		if spliced, ok := c.spliceMerge(dst, raws[base:]); ok {
			return spliced, nil, true, failNone
		}
	}
	if want&mObj != 0 {
		objectMerges.Add(1)
	}
	full, err := c.decodeWireDict(dicts[base], raws[base])
	if err == nil && deltaDecodeFailHook != nil {
		err = deltaDecodeFailHook()
	}
	if err != nil {
		noteDecodeFailure("base", err)
		return nil, nil, false, failDeltaBaseDecode
	}
	merged := classad.FromAST(full)
	for i := base + 1; i < len(vers); i++ {
		d, derr := c.decodeWireDict(dicts[i], raws[i])
		if derr == nil && deltaDecodeFailHook != nil {
			derr = deltaDecodeFailHook()
		}
		if derr != nil {
			noteDecodeFailure("patch", derr)
			return nil, nil, false, failDeltaPatchDecode
		}
		mergeDeltaAST(merged, d)
	}
	// Encode only for a caller that wants bytes. A point read does not: it takes the object, and
	// encoding the merged ad so that its caller could decode it again was the round trip this
	// whole path exists to avoid.
	if want&mWire == 0 {
		return nil, merged, true, failNone
	}
	raw, err := c.encodeAdInto(dst, merged.AST())
	if err != nil {
		return nil, nil, false, failSeal
	}
	return raw, merged, true, failNone
}

// chainVersions gathers every version of key visible at s0, sorted by commit sequence, and locates
// the base: the newest whole record, the one the deltas after it merge over. A failure names why the
// chain cannot be resolved. The caller holds at least the shard read lock.
func (sh *shard) chainVersions(key []byte, h, s0 uint64) ([]deltaVer, int, readFail) {
	var vers []deltaVer
	add := func(seg *segment, off uint32) {
		if seg == nil {
			return
		}
		if recSeq(seg.data, off) <= s0 && bytes.Equal(recKey(seg.data, off), key) {
			vers = append(vers, deltaVer{recSeq(seg.data, off), seg, off})
		}
	}
	chainBroke := false
	for l := sh.dirGet(h); l.valid(); {
		seg := sh.segForLoc(l, siteChainVersions)
		if seg == nil {
			// A link into a segment that no longer exists ends the walk -- and with it every
			// OLDER version, which is where a chain's whole record lives. Recorded because that
			// truncation and a base that was genuinely reclaimed are indistinguishable from the
			// empty result, and they are different faults.
			chainBroke = true
			break
		}
		add(seg, l.off)
		l = recNext(seg.data, l.off)
	}
	sealedSkipped := 0
	sh.forEachSealedRecordCounting(key, h, &sealedSkipped, func(seg *segment, off uint32) bool {
		add(seg, off)
		return true
	})
	// The active segment is the one place neither route above is guaranteed to cover:
	// forEachSealedRecord skips it by construction, so its records are reachable only through the
	// chain. relinkActiveChains rebuilds that chain at Open, but a chain is only as good as every
	// path that writes one, and the cost of a miss is a merge that silently drops a delta. So the
	// versions found are checked for completeness from the record headers below, and the active
	// segment is read directly when they are not: when no whole record was found, or when the
	// versions from the base forward do not join up.
	actScanned := false
	scanAct := func() {
		actScanned = true
		deltaActScans.Add(1)
		seg := sh.act
		for off := uint32(0); off < uint32(seg.used); {
			if end, ok := seg.damaged().skip(off); ok {
				off = end
				continue
			}
			tl := recTotalLen(seg.data, off)
			if tl == 0 || off+tl > uint32(seg.used) {
				break
			}
			// recIsMarker, not recKeyLen()&markerFlag: recKeyLen MASKS the flag bits off, so that
			// test was always true and this walk never skipped a marker. Harmless as it stood --
			// a marker is keyless and add() matches on the key -- but it was not doing what it
			// said, and with a second flag now in the same field it would matter.
			if !recIsMarker(seg.data, off) {
				add(seg, off)
			}
			off += tl
		}
	}
	if !sh.hasFull(vers) && sh.act != nil {
		scanAct()
	}
	if len(vers) == 0 {
		return nil, -1, failDeltaNoVersions
	}
	vers = sortDeltaVers(vers)
	base := deltaBase(vers)
	if !actScanned && sh.act != nil {
		gap := base >= 0 && deltaChainGap(vers[base:])
		if gap || !headVisible(vers, s0) {
			if gap {
				deltaChainGapScans.Add(1)
			}
			scanAct()
			vers = sortDeltaVers(vers)
			base = deltaBase(vers)
		}
	}
	// The newest version must be the one live at s0. Every version at or below s0 is gathered
	// whether or not it was superseded, so a key deleted at or before s0 still has all of them
	// here: merging those brought a deleted key back, and the collapse stored it.
	if !headVisible(vers, s0) {
		return nil, -1, failNotVisible
	}
	if base < 0 {
		// No whole record anywhere in the chain. Three different faults land here and the
		// repairs are unrelated, so record which one this was rather than leaving the caller
		// to guess: the walk truncated at a dead link, a sealed segment could not be probed
		// because its key index is not built yet (a WINDOW, so this one is transient and the
		// write would succeed on a retry), or the base is genuinely gone.
		noteNoBase(len(vers), chainBroke, sealedSkipped)
		switch {
		case chainBroke:
			return nil, -1, failDeltaChainBroken
		case sealedSkipped > 0:
			return nil, -1, failDeltaIndexPending
		}
		return nil, -1, failDeltaNoBase
	}
	if deltaChainGap(vers[base:]) {
		// A version between the base and the newest is missing even after reading the active
		// segment. Merging what was found serves an older state of the key as its current one:
		// the newest whole record found need not be the key's newest whole record.
		deltaChainGapsUnclosed.Add(1)
		return nil, -1, failDeltaChainGap
	}
	if !sh.retiredSeen() && chainHasRetired(vers[base:]) {
		sh.markRetiredSeen()
	}
	return vers, base, failNone
}

// chainHasRetired reports whether a chain that passed deltaChainGap did so by skipping a version
// recovery retired at its own sequence that is not a duplicate of the next one. Such a version says
// nothing about its successor, so the gap check cannot tell whether one was dropped after it -- by a
// reseal or a time-travel reclaim of a chain a collapse has superseded -- and the merge may be
// stale. See shard.retiredInChain.
func chainHasRetired(vers []deltaVer) bool {
	for i := 0; i+1 < len(vers); i++ {
		v := vers[i]
		if recSuperseded(v.seg.data, v.off) == v.seq && vers[i+1].seq != v.seq {
			return true
		}
	}
	return false
}

// headVisible reports whether the newest of a key's sorted versions is live at s0. Versions that
// share the newest sequence are duplicates (see deltaChainGap), and any one of them will do.
func headVisible(vers []deltaVer, s0 uint64) bool {
	top := vers[len(vers)-1].seq
	for i := len(vers) - 1; i >= 0 && vers[i].seq == top; i-- {
		if sup := recSuperseded(vers[i].seg.data, vers[i].off); sup == seqMax || sup > s0 {
			return true
		}
	}
	return false
}

// readWant is the form a point read needs: the object, except for a redacting read, which must
// take the bytes because redaction happens in the decode -- and which opens no sealed value in
// them, so they are merged without the key.
func readWant(redact bool) materializeWant {
	if redact {
		return sealedUnopened.want()
	}
	return mObj
}

// materializeWant is the set of forms a materialize caller needs back.
type materializeWant uint8

const (
	mWire materializeWant = 1 << iota // the merged ad as wire bytes
	mObj                              // the merged ad as an object
	// mOpaque: the caller opens no sealed value in the bytes (see sealedUnopened), so the merge
	// must not use the key either. Meaningful with mWire alone: an object is built by the keyed
	// decode, so mObj ignores it.
	mOpaque
	// mStore: the caller stores the merged bytes (the seal-time collapse, a columnar rebuild).
	// While the store is not certified clean such a caller is not handed a splice of a chain that
	// holds a value the policy seals stored unsealed (see chainHoldsUnsealed). Meaningful with mWire.
	mStore
)

// decompressState holds one reusable decompression buffer per chain position, for materializeAt.
type decompressState struct {
	bufs  [][]byte
	raws  [][]byte
	dicts []*segDictHandle
	// inl holds, per chain position, an interned participant rewritten to inline names for
	// spliceMergeUnopened. Reused as bufs is.
	inl [][]byte
}

// grow sizes the state for a chain of n participants and returns the raws slice to fill. The
// per-participant dictionary slice is sized alongside it: decoding each participant against its
// own segment's dictionary is per-READ work, so allocating it fresh put one allocation on every
// chain merge -- beside the pool that exists to keep exactly that off the read path.
func (d *decompressState) grow(n int) [][]byte {
	for len(d.bufs) < n {
		d.bufs = append(d.bufs, nil)
	}
	for len(d.inl) < n {
		d.inl = append(d.inl, nil)
	}
	if cap(d.raws) < n {
		d.raws = make([][]byte, n)
	}
	d.raws = d.raws[:n]
	clear(d.raws)
	if cap(d.dicts) < n {
		d.dicts = make([]*segDictHandle, n)
	}
	d.dicts = d.dicts[:n]
	// Cleared on acquire, as raws is: a handle left here would otherwise be read by the next
	// chain that happens to be shorter.
	clear(d.dicts)
	return d.raws
}

var decompressPool = sync.Pool{New: func() any { return &decompressState{} }}

// mergeState is spliceMerge's reusable scratch: the wire splicer's per-call state plus the
// overlay slice it takes. Pooled because materializeAt runs concurrently under the shard read
// lock, and because the whole point of splicing is to stop allocating per merge.
type mergeState struct {
	sc       wire.MergeScratch
	overlays []wire.Ad
}

var mergePool = sync.Pool{New: func() any { return &mergeState{} }}

// spliceMerge merges a chain -- raws[0] the whole record, the rest its deltas oldest-first -- by
// copying attribute entries rather than decoding them, and returns the merged wire bytes.
//
// It reports false when the splice does not apply, and the caller falls back to decoding, which
// is the source of truth: an interned or standalone ad names its attributes by an id into a table
// the other participants do not share, so entries cannot move between ads.
func (c *Collection) spliceMerge(dst []byte, raws [][]byte) ([]byte, bool) {
	if len(raws) == 0 || !c.inline {
		return nil, false
	}
	// No shortcut for a chain of one. Returning raws[0] directly would hand the caller a slice of
	// materializeAt's REUSED decompression buffer, which the next merge overwrites -- and the
	// collapse retains what it is given until its commit lands. The splice below copies.

	ms, _ := mergePool.Get().(*mergeState) //nolint:errcheck // the pool's New returns exactly this type
	if ms == nil {
		ms = &mergeState{}
	}
	defer func() {
		// Clear before pooling, do not just truncate: the scratch holds slices of the
		// DECOMPRESSED participant ads, and a pooled struct that keeps those pointers alive
		// pins one ad per overlay per pooled instance for as long as the pool holds it. Length
		// zero does not drop what the backing array still references.
		ms.overlays = ms.overlays[:0]
		clear(ms.overlays[:cap(ms.overlays)])
		ms.sc.Release()
		mergePool.Put(ms)
	}()
	ms.overlays = ms.overlays[:0]
	for _, r := range raws[1:] {
		ms.overlays = append(ms.overlays, wire.Ad(r))
	}
	out, ok := wire.AppendAdMergedInline(dst, wire.Ad(raws[0]), ms.overlays, &ms.sc)
	if !ok {
		spliceFallbacks.Add(1)
		return nil, false
	}
	spliceMerges.Add(1)
	return out, true
}

// chainHoldsUnsealed reports whether a chain about to be stored holds, in any participant, a value the
// policy seals stored unsealed, while the store is not yet certified clean (see sealCopyPending). The
// splice copies entries byte for byte, so it would write such a value into the active segment -- one a
// seal migration that has already retired its predecessor does not examine. The decode path instead
// re-encodes the merged ad, which seals it.
func (c *Collection) chainHoldsUnsealed(dicts []*segDictHandle, raws [][]byte) bool {
	if !c.sealCopyPending() {
		return false
	}
	for i, r := range raws {
		if c.recordHasUnsealedValue(dicts[i], r) {
			sealedOnCopy.Add(1)
			return true
		}
	}
	return false
}

// spliceMergeUnopened is spliceMerge for a reader that never opens a sealed value (mOpaque). The
// participants need not share an encoding: one from an interned segment (dicts[i] != nil) is first
// rewritten to inline names through its own segment's dictionary -- the resolver the keyed decode
// uses for it -- with its sealed values copied unopened (wire.AppendInlineFromInternedUnopened),
// and then every participant is inline and the splice applies.
//
// That is the chain the plain splice refuses, and the only other way to merge it is to decode every
// version with the key and seal the result again: work whose output this reader cannot see. The
// copied sealed values keep their plaintext in their segment's key form, which is why the result is
// only for this reader; see the wire function.
//
// raws[i] is replaced by the rewritten form, in ds's reused buffers. The reason a participant was
// refused is the one the keyed decode would give for it.
func (c *Collection) spliceMergeUnopened(dst []byte, raws [][]byte, dicts []*segDictHandle, ds *decompressState) ([]byte, readFail) {
	for i, d := range dicts {
		if d == nil {
			continue
		}
		out, ok := wire.AppendInlineFromInternedUnopened(ds.inl[i][:0], wire.Ad(raws[i]), d.resolve)
		if !ok {
			if i == 0 {
				noteDecodeFailure("base", errUnopenedRewrite)
				return nil, failDeltaBaseDecode
			}
			noteDecodeFailure("patch", errUnopenedRewrite)
			return nil, failDeltaPatchDecode
		}
		ds.inl[i] = out
		raws[i] = out
	}
	spliced, ok := c.spliceMerge(dst, raws)
	if !ok {
		noteDecodeFailure("splice", errUnopenedRewrite)
		return nil, failDecode
	}
	return spliced, failNone
}

// errUnopenedRewrite is a chain participant spliceMergeUnopened could not rewrite or splice.
var errUnopenedRewrite = errors.New("collections: delta chain participant could not be merged without the key")

// The three ways a delta merge can be served. Reported together because any one of them alone
// misleads: a store whose merges all fall back is paying for the splice attempt and getting the
// decode, and a store whose callers all want objects never attempts a splice at all -- both read
// back perfectly correctly, so nothing else would notice.
var (
	spliceMerges    atomic.Int64 // spliced entry bytes
	spliceFallbacks atomic.Int64 // splice attempted and refused (interned/standalone/malformed)
	objectMerges    atomic.Int64 // decoded and merged into an object, because the caller wanted one
)

// SpliceStats reports how delta merges were served: by splicing attribute bytes, by decoding
// after the splice refused, and by decoding because the caller asked for an object rather than
// bytes (a point read, or a collapse in a collection with an ordered index or a watcher).
func SpliceStats() (spliced, spliceRefused, objectPath int64) {
	return spliceMerges.Load(), spliceFallbacks.Load(), objectMerges.Load()
}

// DeltaStats reports how many records this collection has stored as deltas versus in full
// since it was opened. Both zero means delta mode is off (or nothing has been written).
//
// Both count decisions made by the delta tracker, which is the write path -- NOT every whole
// record the store writes. A COLLAPSE does not appear here at all: collapseBatch writes its
// merged records with tx.putWireAd, which takes bytes that are already encoded and so never
// consults the tracker. So fulls does not move when a collapse rewrites thousands of chains,
// and a "did the collapse do anything" check built on it reads zero in every case -- which is
// exactly the wrong answer to take from a counter that looks like it should know. Use
// SealWalkStats for what the collapse examined and found.
func (c *Collection) DeltaStats() (deltas, fulls int64) {
	if c.deltas == nil {
		return 0, 0
	}
	return c.deltas.deltas.Load(), c.deltas.fulls.Load()
}

// resolveDelta is the shared tail of the point-read paths (shard.get and shard.getAt) once a
// record's stored bytes are in hand. It reports "handled" only for a record that actually IS a
// delta; for everything else the caller proceeds exactly as it did before delta records existed.
//
// isDelta comes from the record HEADER (recIsDelta), read by the caller which has the segment and
// offset. It used to be established here by decompressing the record and looking at its payload,
// which meant that turning delta mode on made every point read of every ordinary record pay a
// decompression it had no use for. A store's records are mostly ordinary, so that was the common
// case.
//
// The third result is the merged ad as an OBJECT, which materializeAt built to produce the bytes.
// A caller wanting an object should take it rather than decode the bytes back -- but never for a
// redacting read, since the object holds every sealed value open.
//
// Callers must hold the shard read lock: materializeAt reads other segments' bytes.
//
//nolint:gocritic // the results are a read's whole answer; bundling them in a struct would allocate on the hottest path here
func (sh *shard) resolveDelta(c *Collection, key []byte, h, s0 uint64, isDelta bool, stored []byte, codec Codec, want materializeWant) ([]byte, Codec, *classad.ClassAd, bool, bool, readFail) {
	// nil dst: a point read's bytes are copied out from under the shard lock by its caller.
	if !c.deltaRead {
		return nil, nil, nil, false, true, failNone // not handled here; caller proceeds as before
	}
	if !deltaHdrDispatch { // see deltaHdrDispatch: the pre-header dispatch, for the A/B
		raw, err := codec.Decompress(nil, stored)
		if err != nil {
			return nil, nil, nil, true, false, failDeltaDecompress
		}
		if !isDeltaRecord(raw) {
			return raw, identityCodec{}, nil, true, true, failNone
		}
	} else if !isDelta {
		return nil, nil, nil, false, true, failNone
	}
	merged, mergedAd, ok, why := sh.materializeAtWhy(c, key, h, s0, want, nil)
	if !ok {
		return nil, nil, nil, true, false, why
	}
	return merged, identityCodec{}, mergedAd, true, true, failNone
}

// materializeOpenChains writes a full record for every key that currently ends in a delta,
// so that afterwards no surviving delta depends on an older version.
//
// This is how the one hard invariant of delta records is kept: replay needs the base to still
// be there, and compaction is free to DROP superseded versions once they fall below its retain
// floor. Rather than teach compaction to reconstruct fragments -- inside a function that reads
// segment bytes off-lock and already carries two production SIGSEGV scars -- the chains are
// collapsed from outside first, using nothing but ordinary reads and writes. After this every
// key's newest record is self-contained and every delta behind it is superseded, so whatever
// compaction reclaims, what remains is readable.
//
// It is called at the head of Compact, which is rare. The cost is one full write per key with
// an open chain, which is the write that delta mode deferred in the first place.
// collapseBeforeRewrite collapses every live delta chain ahead of anything that REWRITES
// records. It must be called by every route into compactShard -- Compact, RetrainDict, and the
// codec-change path -- not just Compact.
//
// Two separate hazards, either of which is permanent:
//   - compactShard drops superseded versions below the retain floor, so a surviving delta can
//     lose the whole record it merges from and the key becomes unreadable.
//   - its interning re-encode (compact.go, appendInterned) rebuilds a record from its AST and
//     does not carry the wire flags, so a delta comes out looking like a complete ad. That is
//     not a read-time miss that replay can recover; it is corruption written back to disk.
//
// RetrainDict reached compactShard with no collapse at all, which was reproduced as 40 of 40
// keys permanently truncated from 45 attributes to 5.
func (c *Collection) collapseBeforeRewrite() {
	// deltaRead, not deltas/deltaMax: a store REOPENED without DeltaMax still holds delta
	// records, and every guard in this feature used to key on the write-side variables -- so
	// such a store silently stopped collapsing before compaction and re-enabled
	// columnarization, which is precisely where its fragments get rewritten as whole ads.
	if !c.deltaRead {
		return
	}
	if c.deltas == nil {
		c.deltas = newDeltaTracker() // read-only reopen: still needs somewhere to track a collapse
	}
	// Pre-compaction: include the sealed segments. This is the last moment a stranded fragment
	// can still be rescued -- the rewrite about to run is what drops the superseded base it
	// depends on.
	c.collapseLiveChains(true)
}

// encodePatchOnly produces the record bytes for a write buffered as a bare patch (see
// Txn.PatchAttrs), where no whole ad was ever read or built.
//
// The fast path encodes the patch as a delta and touches nothing else -- which is the entire
// point: the write costs the encoding of the attributes it changed, not of the ad they belong
// to. The slow path is taken when a delta will not do, and only there is the stored ad read
// and merged: on a key's first write, when the chain has reached its bound, and when the write
// removed an attribute (which a delta of present attributes cannot express). So a read happens
// once per re-materialization rather than once per update.
// The fourth return names WHY a refusal happened, so the caller can say so. A refused write is
// reported to an operator as a dropped key; without the reason that line is a bare fact with no
// action attached, which on a production mirror meant reading the counters on the daemon ad and
// correlating by hand.
func (tx *Txn) encodePatchOnly(dst []byte, b *txnBuf, h uint64) (raw []byte, isDelta, ok bool, why readFail) {
	c := tx.c
	eligible := len(b.removed) == 0 && b.patch != nil
	// Evaluated in the order the test always was: canWriteDelta records the store's delta mode, so it
	// is asked only when a delta is otherwise possible.
	deltaOK := eligible && c.deltaMax > 0 && c.deltas != nil && c.inline && c.canWriteDelta()
	if deltaOK {
		if c.deltas.next(h, true, c.keyExists(b.key, h), c.deltaMax) {
			raw, err := wire.EncodeInlineDeltaSealed(dst, b.patch.AST(), nil, c.shouldEncrypt, c.sealer)
			if err != nil {
				return nil, false, false, failSeal
			}
			return raw, true, true, failNone
		}
		// The delta was permissible but the tracker declined: either the key has no whole record
		// to chain to, or the chain has reached DeltaMax. Distinguishing them matters because the
		// fixes differ -- one is a cold key, the other is the bound being too tight.
		if c.keyExists(b.key, h) {
			fallbackBound.Add(1)
		} else {
			fallbackNoBase.Add(1)
		}
	} else if c.deltas != nil {
		if len(b.removed) > 0 {
			fallbackRemoval.Add(1)
		} else {
			fallbackIneligible.Add(1)
		}
		// Record the decision so the chain restarts here even when delta mode declined.
		c.deltas.next(h, false, false, c.deltaMax)
	}
	// A transaction not entitled to sealed values reads them as undefined, so composing from its read
	// would store undefined over every one. It composes from the stored bytes instead.
	if tx.redact && c.SealsValues() {
		return tx.encodePatchKeyless(dst, b, h)
	}
	// A whole record is required: compose it from the stored ad plus this write's changes.
	// b.ad is filled in so the rest of Commit (ordered-index maintenance, watch publication)
	// sees the same object it would have for an ordinary Put.
	storeReads.Add(1)
	ad, ok, why := tx.readStoredWhy(b.key)
	if !ok {
		// The base could not be read. Whether inventing one is right depends on WHY, and the
		// two cases are opposites:
		//
		//	key genuinely absent -- a create. SetAttribute is documented to create, and a
		//	                        first write for a key has nothing to merge with.
		//	key present, unreadable -- NOT a create. Merging this write into an empty ad and
		//	                        storing it replaces a whole ad with just the attributes
		//	                        this one transaction touched.
		//
		// The second produced identity-less rows on a production mirror: a job-completion
		// transaction stored as a "whole" record holding CompletionDate, LastRemoteHost and
		// six siblings, with no ClusterId, no JobStatus and no Key -- and scheddsync's own
		// absent-key counter read ZERO, so the key was present and the STORE failed to
		// resolve it. Fabricating there turns a lookup miss into durable data loss for that
		// key; refusing costs a retry.
		if c.keyExists(b.key, h) {
			fallbackUnreadableBase.Add(1)
			// Record WHICH failure this was. The refusal is correct either way, but the
			// repair is not: a not-visible miss is an MVCC/snapshot problem, a reassemble
			// miss is a lost columnar payload, and a delta-chain miss is an unresolvable
			// chain. Without this the counter says only that something went wrong.
			unreadableByReason[why].Add(1)
			return nil, false, false, why
		}
		ad = classad.New()
	}
	mergeDelta(ad, b.patch)
	for _, n := range b.removed {
		ad.Delete(n)
	}
	b.ad = ad
	if raw, err := c.encodeAdInto(dst, ad.AST()); err == nil {
		return raw, false, true, failNone
	}
	return nil, false, false, failSeal
}

// deltaModeFile records that a store has written delta records, so a later open knows it must
// replay them whatever DeltaMax it was given. See initDeltaMode.
const deltaModeFile = "deltamode"

// deltaModeVersion is the marker's content: which of the two possible delta ENCODINGS the
// store's records use.
//
//	"1" -- pre-release: the only record of being a delta is a flag inside the record's
//	       compressed payload, so classifying a record required decompressing it.
//	"2" -- current: the record HEADER carries deltaFlag as well, so a reader classifies without
//	       decompressing (and the payload flag remains as a cross-check).
//
// A "1" store cannot be read by this code: its delta records have no header flag, so every one
// of them would be taken for a whole ad and served as a fragment -- exactly the failure the
// marker exists to prevent. It is refused at open instead. Only a build from the unmerged
// delta-records branch could have written one.
const deltaModeVersion = "2"

// errPreReleaseDeltaStore reports a store whose delta records predate the header flag.
var errPreReleaseDeltaStore = errors.New(
	"collections: store contains pre-release delta records (deltamode marker \"1\") that this build cannot read; " +
		"it was written by an unreleased build of the delta-records branch and must be rebuilt")

// initDeltaMode reconciles the configured DeltaMax with what the store on disk already holds.
//
// Writing deltas is a choice this process makes (deltaMax); READING them is not optional -- a
// store that contains even one delta must replay for the rest of its life, or it silently
// serves fragments. So the marker is written when delta mode is enabled and, once present,
// turns replay on regardless. Turning DeltaMax back to 0 therefore stops NEW deltas being
// written while leaving the existing ones readable, which is what makes the option safe to
// change and safe to roll back.
func (c *Collection) initDeltaMode(dir string) error {
	path := filepath.Join(dir, deltaModeFile)
	if b, err := os.ReadFile(path); err == nil {
		if v := string(bytes.TrimSpace(b)); v != deltaModeVersion {
			// Refusing to open beats opening and serving fragments. See deltaModeVersion.
			return errPreReleaseDeltaStore
		}
		c.deltaRead = true
		c.deltaMarked.Store(true) // already recorded; do not rewrite it
	} else if !os.IsNotExist(err) {
		return err
	}
	// The marker is NOT written here. It records that the store CONTAINS deltas, and enabling
	// the option is not the same as storing one -- writing it at open meant that setting
	// DeltaMax once, even if no delta was ever stored, turned replay on permanently with no
	// supported way back. It is written on the first actual delta write instead (see
	// markDeltaMode), which makes the option genuinely reversible: set it back to 0 and a store
	// that never wrote a delta is byte-for-byte an ordinary one.
	c.deltaDir = dir
	return nil
}

// markDeltaMode records, once and durably, that this store now contains delta records -- so a
// later open replays them whatever DeltaMax it is given. Called on the first delta write.
//
// Durability matters more here than anywhere else in the feature: this file decides whether the
// store's records are legible at all. Lose it and every delta is served as a whole ad, which is
// the 45-attributes-becomes-1 failure it exists to prevent, so it goes down via
// tmp+fsync+rename+dir-fsync rather than a bare os.WriteFile. (basecodec, which this otherwise
// mirrors, has that gap; it is not a precedent worth copying.)
//
// Ordering: called BEFORE the delta record it describes is committed, so a crash can leave the
// marker without the record -- harmless, a store with no deltas reads identically either way --
// but never the record without the marker.
func (c *Collection) markDeltaMode() {
	if c.deltaDir == "" || c.deltaMarked.Load() {
		return
	}
	c.deltaMarkMu.Lock()
	defer c.deltaMarkMu.Unlock()
	if c.deltaMarked.Load() {
		return
	}
	if err := writeFileDurable(filepath.Join(c.deltaDir, deltaModeFile), []byte(deltaModeVersion)); err != nil {
		return // could not record it: the next write tries again rather than storing a delta
	}
	c.deltaMarked.Store(true)
}

// canWriteDelta reports whether a delta may be stored, recording the store's delta mode first.
// A delta must never reach disk before the marker that makes it legible.
func (c *Collection) canWriteDelta() bool {
	if c.deltaDir == "" {
		return true // in-memory: nothing to persist, nothing to recover
	}
	c.markDeltaMode()
	return c.deltaMarked.Load()
}

// UnreadableBaseRefusals reports, process-wide, how many patch writes were refused because the
// key was present but its current record could not be read. Nonzero means the store failed to
// resolve a key it holds -- the write was reported as a conflict rather than stored as a fragment.
func UnreadableBaseRefusals() int64 { return fallbackUnreadableBase.Load() }

// TrackedKeys reports how many keys the delta tracker holds. The tracker is the one new
// in-memory structure delta records add -- one small entry per key that has been written -- so
// this is what an operator checks when asking what the feature costs in RAM, and what a test
// checks to confirm the bound is doing something.
func (c *Collection) TrackedKeys() int {
	if c.deltas == nil {
		return 0
	}
	c.deltas.mu.Lock()
	defer c.deltas.mu.Unlock()
	return len(c.deltas.depth)
}

// collapseSealedChains is the heart of the seal-scoped design: when a segment seals, every
// key whose chain is still open gets a whole record written, and the tracker is emptied.
//
// Two things follow, and together they are the reason to do it:
//
//   - No LIVE delta ever exists outside the active segment. Every fragment in a sealed
//     segment is superseded by the whole record written here, so anything that rewrites a
//     sealed segment -- columnarization above all -- can keep assuming each live record is a
//     whole ad. The sealed format is untouched.
//   - A chain can never span a seal, so the tracker only ever describes the ACTIVE segment
//     and can be dropped wholesale. Its size stops being a function of how many keys the
//     table holds and becomes a function of how many are touched between seals.
//
// Emptying the tracker is only safe BECAUSE of the first property: afterwards every live key
// provably has a whole record, so a missing tracker entry means "depth 0, base exists" rather
// than "no base known". Getting that backwards costs the entire optimization -- it forces a
// whole record per key per seal, which measured WORSE than not having deltas at all.
//
// Runs after a commit, never inside one: collapsing reads and writes keys, and the seal that
// triggers it happens under the shard write lock.
func (c *Collection) collapseSealedChains() {
	// deltaRead, not deltas: a store reopened with DeltaMax back at 0, or with time travel on,
	// writes no NEW deltas but still holds live ones on disk. Draining the seal flags without
	// collapsing them -- which the branch below does -- strands every one, deterministically,
	// on the first seal after such a reopen. The write-side variable was the wrong gate here for
	// the same reason collapseBeforeRewrite documents at its own head.
	if !c.deltaRead {
		// Delta mode off: nothing to collapse, but the seal bookkeeping still has to be
		// drained. writeRecord appends to pendingSeal unconditionally, and leaving it to grow
		// retains a pointer to every segment the shard has ever sealed -- including ones
		// compaction has retired and unmapped. That is a leak in the DEFAULT configuration,
		// which is exactly where it must not be.
		for _, sh := range c.shards {
			if sh.sealedPending.Swap(false) {
				sh.mu.Lock()
				sh.pendingSeal = nil
				sh.mu.Unlock()
			}
		}
		return
	}
	if c.deltas == nil {
		c.deltas = newDeltaTracker() // read-only reopen: still needs somewhere to track a collapse
	}
	sealed := false
	for _, sh := range c.shards {
		if sh.sealedPending.Load() {
			sealed = true
			break
		}
	}
	// A key parked in collapseRetry is also work waiting to be done, and it used to schedule
	// nothing: pending was computed from sealedPending alone, so a key whose collapse failed
	// waited for the next SEAL rather than the next commit. On a table that then went quiet, or a
	// process that then exited, it was never retried -- and collapseRetry is RAM only, so a
	// restart lost it and the fragment it named stayed live in a sealed segment forever.
	//
	// Only collapseRetry schedules a pass, not collapseUnresolved: a key there failed in a way
	// another attempt cannot fix, and when it scheduled one the pass ran on EVERY commit.
	pending := sealed
	if !pending {
		c.collapseMu.Lock()
		pending = len(c.collapseRetry) > 0
		c.collapseMu.Unlock()
	}
	if !pending || !c.collapsing.CompareAndSwap(false, true) {
		// Deliberately does NOT clear sealedPending before the CAS. Clearing it first meant a
		// committer that sealed while a collapse was in flight consumed its own flag and then
		// returned, so that seal was never collapsed and a live delta stayed in a sealed
		// segment -- silently breaking the invariant the whole design rests on. The flags are
		// consumed only by the goroutine that wins the CAS, in liveDeltaKeys.
		return
	}
	defer c.collapsing.Store(false)

	if !sealed {
		// Nothing sealed: the parked keys are the only work. Walking the active segments here
		// collapsed every chain open in them on every commit that found a parked key -- the
		// write amplification delta records exist to avoid -- and that work belongs to their seal.
		c.collapseParked()
		return
	}
	// Per-seal: active segments only. The fragments this pass exists for were just written, and
	// scanning every sealed segment on every seal would put a full scan on the write path.
	c.collapseLiveChains(false)
}

// collapseParked retries the keys in collapseRetry and nothing else. It leaves the tracker alone:
// the active segments' chains are still open, and the tracker is what bounds them.
func (c *Collection) collapseParked() {
	collapsePasses.Add(1)
	c.collapseMu.Lock()
	keys := make([][]byte, 0, len(c.collapseRetry))
	for k := range c.collapseRetry {
		keys = append(keys, []byte(k))
	}
	clear(c.collapseRetry)
	c.collapseMu.Unlock()
	c.collapseKeys(keys)
}

// collapseLiveChains writes a whole record for every key whose current record is a delta, and
// empties the tracker. It is the one operation behind both the seal collapse and the
// pre-compaction pass: in each case the requirement is the same -- afterwards no live fragment
// depends on anything that is about to be sealed away or reclaimed.
//
// The keys come from the active segments rather than the tracker, which is keyed by hash and
// cannot name them.
//
// includeSealed additionally scans the SEALED segments. That was long held to be unnecessary --
// "by this function's own invariant the active segment is the only place a live fragment can
// be" -- and production disproved it: an open-time check found 15 live fragments sitting in
// sealed segments of one table, four of the five sampled already unreadable because compaction
// had since reclaimed their bases. The invariant is what every collapse relies on and nothing
// enforced.
//
// It is passed only by the PRE-COMPACTION caller, because compaction is the step that turns a
// stranded fragment into a lost row, and compaction is rare. The per-seal caller keeps the cheap
// active-only scan, so the hot path is unchanged.
func (c *Collection) collapseLiveChains(includeSealed bool) {
	collapsePasses.Add(1)
	open := c.liveDeltaKeys(includeSealed)
	c.deltas.reset() // the tracker describes the active segment, which is now collapsed
	c.collapseKeys(open)
}

// collapseKeys collapses keys, retrying lost commit races, and parks what it could not finish.
func (c *Collection) collapseKeys(open [][]byte) {
	// Collapse in BATCHES, not one transaction per key. Each commit is durable, so a key per
	// transaction meant an fsync per key: a single compaction pass on a mirror of a real schedd
	// performed 6,174 of them. A transaction spanning many keys pays roughly one msync pass per
	// SHARD it touched instead (Commit syncs the touched shards concurrently and group-commits),
	// and the conflict check is unchanged -- each key's read still happens after its shard's
	// snapshot is taken and before the commit that could lose to a newer writer.
	//
	// Retry a lost race rather than abandoning the key. A conflict means a concurrent writer
	// committed in that window; the newer version is now current and may itself be a delta, so the
	// answer is to redo the read-modify-write against it. Skipping was silently permanent: see
	// collapseRetry.
	//
	// A chain that would not MATERIALIZE is not retried here. The same bytes give the same answer
	// a moment later, and each attempt at a chain with no whole record reads the whole active
	// segment looking for one.
	var failed []collapseFailure
	for attempt := 0; attempt < collapseAttempts && len(open) > 0; attempt++ {
		var f []collapseFailure
		open, f = c.collapseBatch(open)
		failed = append(failed, f...)
	}
	for _, key := range open {
		// Still not collapsed after the retries. Mark it so the next write cannot extend the
		// chain -- see mustCompose -- and remember it so a later pass tries again; a key
		// left ending in a delta is exactly what must not be forgotten.
		c.deltas.mustCompose(c.h.Hash(key))
		collapseConflictParks.Add(1)
		c.rememberCollapse(key)
	}
	for _, f := range failed {
		collapseFailures[f.why].Add(1)
		switch collapseOutcomeOf(f.why) {
		case collapseDropped:
			// Nothing of the key is left anywhere -- the walk covers the chain, every sealed
			// segment and the active one -- or it was deleted at the collapse's snapshot: there
			// is no live fragment to protect.
			c.forgetSince(f.key)
		case collapseRetried:
			c.deltas.mustCompose(c.h.Hash(f.key))
			c.parkCollapse(f.key, f.why, false)
		default:
			c.deltas.mustCompose(c.h.Hash(f.key))
			c.parkCollapse(f.key, f.why, true)
		}
	}
}

// collapseFailure is a key whose chain a collapse could not materialize, and why.
type collapseFailure struct {
	key []byte
	why readFail
}

// collapseFailureTransient reports whether a materialize failure can clear without the key being
// written again: a sealed segment whose key index is still being built, which the next reindex
// ends. Every other reason is a property of the bytes on disk. That includes a link into a segment
// that is gone: chainVersions reports it only when neither the sealed probe nor the active segment
// held a whole record either, so the base is lost, and retrying it ran a pass on every commit.
func collapseFailureTransient(why readFail) bool {
	return why == failDeltaIndexPending
}

// Batch bounds. A batch buffers each key's MERGED ad until it commits, so the byte bound is what
// keeps a collapse of tens of thousands of wide ads from holding all of them at once; the count
// bound keeps a batch of small ads from growing an unwieldy transaction. Whichever comes first.
const (
	maxCollapseBatch      = 512
	maxCollapseBatchBytes = 8 << 20
)

// collapseBatch collapses keys in batched transactions. It returns the keys whose commit lost a
// conflict, which are worth trying again at once, and separately the keys whose chain would not
// materialize, with the reason.
func (c *Collection) collapseBatch(keys [][]byte) (retry [][]byte, failed []collapseFailure) {
	tx := c.Begin()
	n, nbytes := 0, 0
	flush := func() {
		if n == 0 {
			return
		}
		res := tx.Commit()
		for _, k := range res.Conflicts {
			retry = append(retry, append([]byte(nil), k...))
		}
		tx = c.Begin()
		n, nbytes = 0, 0
	}
	for _, key := range keys {
		h := c.h.Hash(key)
		idx := c.shardOf(key, h)
		sh := c.shards[idx]
		// snapOf takes the shard read lock itself, so it must run BEFORE this one: Go's RWMutex is
		// not reentrant for RLock, and a writer arriving between the two acquisitions deadlocks the
		// pair. Caught once by the concurrent-writer test, which hung.
		s0 := tx.snapOf(idx)
		// Bytes are what the collapse stores. The object is wanted only by the two things that ask
		// Commit for one -- ordered-index maintenance and watch publication -- so asking for it
		// unconditionally would force the decode-and-encode route on every collapse in a collection
		// that has neither.
		want := mWire | mStore
		if c.hasOrdered() || sh.hub.watching() {
			want |= mObj
		}
		gen := c.sealGen.Load() // before the materialize reads the policy: see freshSealBody
		sh.mu.RLock()
		// nil dst: the collapse buffers these nbytes until its commit lands.
		merged, mergedAd, ok, why := sh.materializeAtWhy(c, key, h, s0, want, nil)
		sh.mu.RUnlock()
		if !ok {
			// Deleted underneath us, or already whole -- both mean nothing to collapse. But
			// "materialize failed" is not the same as "no longer a delta": a damaged chain also
			// lands here, and dropping it would leave the fragment behind. Ask the store.
			//
			// endsInDelta answers by INDEX lookup while the key was found by SCANNING segment
			// nbytes, and the two disagree exactly where it matters: lookupSealed skips a sealed
			// segment whose key index is not built, findCurrent stops at a dead link, and
			// segForLoc can return nil. Each makes a genuinely stranded fragment look absent, so
			// it was dropped here and re-found by the next scan, identically, forever. Trust the
			// scan that produced the key and keep it for a later pass (collapseKeys decides which);
			// a key that really is whole costs one wasted materialize there, where the previous
			// behaviour cost the row.
			failed = append(failed, collapseFailure{key: key, why: why})
			continue
		}
		if collapseRaceHook != nil {
			collapseRaceHook(key)
		}
		tx.putCollapse(key, merged, mergedAd, c.decodeWireAd, gen)
		n++
		nbytes += len(merged)
		if n >= maxCollapseBatch || nbytes >= maxCollapseBatchBytes {
			flush()
		}
	}
	flush()
	return retry, failed
}

// collapseAttempts bounds the immediate retries of one key's collapse. A conflict needs a
// concurrent writer to that same key, so a couple of attempts covers it; anything that survives
// this goes on the retry set for the next pass rather than spinning here, because the collapse
// runs on the way out of a commit and must not block on a contended key.
const collapseAttempts = 3

// rememberCollapse records a key whose collapse did not complete, for a later pass to retry.
func (c *Collection) rememberCollapse(key []byte) { c.parkCollapse(key, failNone, false) }

// rememberUnresolved records a key whose chain could not be materialized for a reason another
// attempt will not change -- most often a chain whose whole record is gone. It is tried again by
// passes that run anyway (a seal, a rewrite), once each, and never schedules one: retrying it on
// every commit cost a full read of the active segment per key per commit, and fixed nothing.
func (c *Collection) rememberUnresolved(key []byte) { c.parkCollapse(key, failNone, true) }

// parkCollapse records key in collapseUnresolved (unresolved) or collapseRetry, with the reason it
// was parked: why, or failNone for a commit that kept losing its conflict.
func (c *Collection) parkCollapse(key []byte, why readFail, unresolved bool) {
	now := time.Now()
	k := string(key)
	c.collapseMu.Lock()
	set := &c.collapseRetry
	if unresolved {
		set = &c.collapseUnresolved
	}
	if *set == nil {
		*set = map[string]readFail{}
	}
	(*set)[k] = why
	if c.collapseSince == nil {
		c.collapseSince = map[string]time.Time{}
	}
	if _, ok := c.collapseSince[k]; !ok {
		c.collapseSince[k] = now
	}
	c.collapseMu.Unlock()
	collapseDeferred.Add(1)
}

// forgetSince drops key's first-parked time once a pass has let it go, unless the key is parked
// again (by a concurrent pass).
func (c *Collection) forgetSince(key []byte) {
	c.collapseMu.Lock()
	defer c.collapseMu.Unlock()
	if len(c.collapseSince) == 0 {
		return
	}
	k := string(key)
	if _, ok := c.collapseRetry[k]; ok {
		return
	}
	if _, ok := c.collapseUnresolved[k]; ok {
		return
	}
	delete(c.collapseSince, k)
}

// forgetParked drops keys from collapseRetry and collapseUnresolved because each was just written
// whole, or deleted: either way its chain has nothing left to collapse. A whole write is how a key
// whose chain lost its base is repaired, and leaving it parked kept UnresolvedCollapses counting
// it, and kept it in the next pass.
func (c *Collection) forgetParked(keys [][]byte) {
	if len(keys) == 0 {
		return
	}
	c.collapseMu.Lock()
	defer c.collapseMu.Unlock()
	if len(c.collapseRetry) == 0 && len(c.collapseUnresolved) == 0 && len(c.collapseSince) == 0 {
		return
	}
	for _, k := range keys {
		delete(c.collapseRetry, string(k))
		delete(c.collapseUnresolved, string(k))
		delete(c.collapseSince, string(k))
	}
}

// UnresolvedCollapses reports how many keys end in a delta chain the collapse could not
// materialize for a reason a retry will not fix -- usually a chain whose whole record is gone, so
// the key no longer reads. They stay in the set, tried again at each seal, until the key is written
// whole (which repairs it) or deleted.
func (c *Collection) UnresolvedCollapses() int {
	c.collapseMu.Lock()
	defer c.collapseMu.Unlock()
	return len(c.collapseUnresolved)
}

// collapseDeferred counts collapses postponed to a later pass. It should be near zero; a climbing
// count means keys are repeatedly losing the race and their chains are living in sealed segments
// in the meantime.
var collapseDeferred atomic.Int64

// CollapseDeferrals reports how many delta-chain collapses have been postponed to a later pass.
func CollapseDeferrals() int64 { return collapseDeferred.Load() }

// SealWalkStats reports what the collapse walk has examined and found: live records looked at,
// and live deltas among them. The ratio is the walk's yield -- whether it is finding chains to
// collapse or scanning a segment to conclude there is nothing to do.
func SealWalkStats() (examined, deltas int64) {
	return sealWalkRecords.Load(), sealWalkDeltas.Load()
}

// collapseRaceHook, when non-nil, runs inside collapseBatch after the transaction's snapshot is
// taken and before it commits -- the window a concurrent writer has to make the collapse conflict.
// Test-only (nil in production): the race is otherwise not reachable on demand, and what it
// guards is the invariant that no live delta outlives its segment's seal.
var collapseRaceHook func(key []byte)

// endsInDelta reports whether key's CURRENT record is a delta, resolving the location without
// decoding anything. It answers the question the collapse needs when a materialize fails: "is
// there still a fragment here to worry about", as distinct from "did the merge work".
func (c *Collection) endsInDelta(key []byte) bool {
	h := c.h.Hash(key)
	sh := c.shards[c.shardOf(key, h)]
	sh.mu.RLock()
	defer sh.mu.RUnlock()
	return sh.endsInDeltaLocked(key, h)
}

// endsInDeltaLocked is endsInDelta for a caller holding the shard lock.
func (sh *shard) endsInDeltaLocked(key []byte, h uint64) bool {
	l, ok := sh.findCurrent(sh.dirGet(h), key)
	if !ok {
		if l, ok = sh.lookupSealed(key, h); !ok {
			return false // no live record at all
		}
	}
	seg := sh.segForLoc(l, siteResolve)
	return seg != nil && recIsDelta(seg.data, l.off)
}

// keyExists reports whether key has a live record, resolving its location without decoding
// anything. It is what replaces the tracker's old "have I written a base for this key"
// bookkeeping: after a seal-collapse the tracker is empty, so the question has to be asked of
// the store -- but only the cheap half of it. A key with no record must get a whole record,
// since a delta chained to nothing is unreadable.
func (c *Collection) keyExists(key []byte, h uint64) bool {
	sh := c.shards[c.shardOf(key, h)]
	sh.mu.RLock()
	defer sh.mu.RUnlock()
	// findCurrent, not findVisible with seqMax: a LIVE record carries supersededBySeq ==
	// seqMax, and findVisible asks for supersededBySeq > s0, so a seqMax snapshot matches
	// nothing at all. That mistake made every write look like a new key and turned every
	// delta back into a whole record -- silently, since the results stay correct.
	if l, ok := sh.findCurrent(sh.dirGet(h), key); ok {
		return sh.segForLoc(l, siteResolve) != nil
	}
	l, ok := sh.lookupSealed(key, h)
	return ok && sh.segForLoc(l, siteResolve) != nil
}

// liveDeltaKeys returns the keys whose CURRENT record is a delta, read from the active
// segments. The tracker is keyed by hash and so cannot name them; the active segments can,
// and by the seal-collapse invariant they are the only place a live fragment exists.
func (c *Collection) liveDeltaKeys(includeSealed bool) [][]byte {
	// Keys a previous pass could not finish come first: their segments are already sealed and
	// nothing else will ever scan them again (pendingSeal is consumed below), so this set is the
	// only thing standing between a lost collapse and a permanent live delta in a sealed segment.
	var out [][]byte
	seen := map[string]struct{}{}
	c.collapseMu.Lock()
	for _, set := range []map[string]readFail{c.collapseRetry, c.collapseUnresolved} {
		for k := range set {
			if _, dup := seen[k]; !dup {
				seen[k] = struct{}{}
				out = append(out, []byte(k))
			}
		}
		clear(set)
	}
	c.collapseMu.Unlock()

	for _, sh := range c.shards {
		// Resolve AND read under one unbroken read lock, with no segment pointer carried
		// across a release. Retirement happens under the write lock and the munmap runs after
		// it is dropped, so a pointer captured in one locked section and dereferenced in the
		// next is a use-after-munmap -- reproduced as a SIGSEGV in recTotalLen. The flags are
		// consumed here, by the collapse that is about to act on them.
		sh.mu.Lock()
		sh.sealedPending.Store(false)
		// A segment named here may since have been RETIRED -- columnarized, compacted, merged --
		// and nothing removes it from pendingSeal when that happens. Its mapping is then gone,
		// or reused by a newer segment, so walking it faults or reads another segment's bytes.
		// The shard's live set is the authority, under this lock. The retired segment's records
		// were carried to a sealed replacement this pass would not otherwise look at, so a
		// retirement widens the walk to every sealed segment, as the pre-compaction pass does.
		var segs []*segment
		sealed := includeSealed
		for _, seg := range sh.pendingSeal {
			if slices.Contains(sh.segs, seg) {
				segs = append(segs, seg)
			} else {
				pendingSealRetired.Add(1)
				sealed = true
			}
		}
		sh.pendingSeal = nil
		if sh.act != nil {
			segs = append(segs, sh.act)
		}
		if sealed {
			// Every sealed segment, not just the ones this shard remembers pending. What is
			// pending is in-memory and does not survive the process; a fragment stranded by a
			// restart, or by a collapse that failed and was then forgotten, is only findable
			// by looking at the segments themselves.
			for _, seg := range sh.segs {
				if seg != nil && seg != sh.act && seg.used > 0 {
					segs = append(segs, seg)
				}
			}
		}
		for _, seg := range segs {
			if liveDeltaWalkHook != nil {
				liveDeltaWalkHook(sh, seg)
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
				if !recIsMarker(seg.data, off) && recSuperseded(seg.data, off) == seqMax {
					sealWalkRecords.Add(1)
					if segRecIsDelta(seg, off) {
						sealWalkDeltas.Add(1)
						if k := recKey(seg.data, off); !mapHasBytes(seen, k) {
							seen[string(k)] = struct{}{}
							out = append(out, append([]byte(nil), k...))
						}
					}
				}
				off += tl
			}
		}
		sh.mu.Unlock()
	}
	return out
}

// writeFileDurable writes data to path so that it survives a crash: a temp file in the same
// directory, fsync'd, renamed into place, and the directory fsync'd so the rename itself is
// durable.
func writeFileDurable(path string, data []byte) error {
	tmp := path + ".tmp"
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	if _, writeErr := f.Write(data); writeErr != nil {
		f.Close()
		return writeErr
	}
	if syncErr := f.Sync(); syncErr != nil {
		f.Close()
		return syncErr
	}
	if closeErr := f.Close(); closeErr != nil {
		return closeErr
	}
	if renameErr := os.Rename(tmp, path); renameErr != nil {
		return renameErr
	}
	d, err := os.Open(filepath.Dir(path))
	if err != nil {
		return nil // the rename landed; an unopenable dir is not worth failing the open over
	}
	defer d.Close()
	return d.Sync()
}

// deltaVer is one version of a key: where it lives and when it was committed.
type deltaVer struct {
	seq uint64
	seg *segment
	off uint32
}

// errNoWireDecoder reports a wire-buffered write whose object was asked for without a decoder
// having been supplied. Only putWireAd creates such a buffer, and it always supplies one.
var errNoWireDecoder = errors.New("collections: wire-buffered write has no decoder")

// decodeWireAd is decodeWire returning the public ClassAd wrapper, for callers that need the
// object rather than the AST (see Txn.putWireAd).
func (c *Collection) decodeWireAd(w []byte) (*classad.ClassAd, error) {
	a, err := c.decodeWire(w)
	if err != nil {
		return nil, err
	}
	return classad.FromAST(a), nil
}

// hasOrdered reports whether the collection maintains any ordered index. Callers use it to
// skip preparing input that only ordered-index maintenance consumes.
func (c *Collection) hasOrdered() bool { return len(c.ordered) > 0 }

// mapHasBytes looks k up without allocating a string for it.
func mapHasBytes(m map[string]struct{}, k []byte) bool {
	_, ok := m[string(k)]
	return ok
}
