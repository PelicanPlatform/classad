package collections

import (
	"errors"
	"fmt"
	"sort"
	"sync"
	"sync/atomic"

	"github.com/PelicanPlatform/classad/collections/wire"
)

// indexOf returns the record index for arena offset off, and whether the segment holds a
// columnarized record there. The segment's offset map is strictly ascending (records are appended
// in order), so this is a binary search -- replacing a resident arena-offset -> index map that cost
// per-segment heap proportional to the record count.
func (cn *colNative) indexOf(off uint32) (int, bool) {
	n := cn.seg.offsLen()
	i := sort.Search(n, func(i int) bool { return cn.seg.offAt(i) >= off })
	if i < n && cn.seg.offAt(i) == off {
		return i, true
	}
	return 0, false
}

// COLUMNAR-NATIVE SEALED SEGMENTS.
//
// A sealed segment normally stores each record's whole ad, compressed on its own, and the columnar
// accelerator keeps a SECOND copy of the same values beside it in the sidecar. Measured on real
// OSPool machine ads, dictionary-compressed both ways:
//
//	row form, per record   3445 B/rec
//	columnar, same records  673 B/rec      (0.195x)
//
// Per-record compression cannot see across records; a column can, and on ads that share most of
// their values with their neighbours that is worth 5x. Keeping both copies means paying the larger
// one for nothing.
//
// So a columnarized segment stores each attribute exactly once. A record's own bytes carry only
// what the schema does NOT cover, and the schema'd values live in one columnar record at the end of
// the segment -- the same framing the per-segment dictionary already uses, so it shares the
// segment's record CRC, its fsync, and its lifetime. There is no way to open a segment and find its
// columns missing, which is the property that lets them be authoritative.
//
// WHAT CHANGES, AND WHAT DOES NOT
//
// The sidecar goes back to being purely derived: indexes and statistics, rebuildable from the
// segment at any time. The segment gains a region that is NOT derived, which is the real cost of
// this design -- losing it is data loss rather than a rebuild. That is why it lives inside the
// segment file rather than beside it.
//
// Only SEALED segments are columnarized, at the same point interning already rewrites them. The
// active segment stays whole-record, because it is still being appended to and a column cannot be
// extended in place. So a collection holds both shapes at once and every reader must handle both;
// recordWire is the one place that difference is resolved.

// colNative is a sealed segment's authoritative columnar payload, published on recovery the way a
// segment dictionary is.
//
//nolint:gocritic // this file is ordered as an explanation, narrowest concept last
type colNative struct {
	seg *colSegment // schema + blocks + per-record arena offsets
	// A reader holding an arena record offset finds its record index by BINARY SEARCH over the
	// segment's ascending offset map (indexOf), not a resident map: an arena-offset -> index map
	// was ~5 bytes per record of live heap for every columnarized segment (hundreds of MB on a
	// large archive), for an O(1) lookup that O(log n) over the offsets already in hand replaces.
	// cache decompresses the columnar regions once per block rather than per record read.
	cache *blockCache
	// dict is the segment's attribute dictionary when its records are interned, for translating
	// the schema's global ids into this segment's local ones.
	dict *segDictHandle

	// rec is the offset of the payload record in the segment, recorded in the sidecar so a
	// reopen goes straight to it instead of walking the segment's records to find it (the
	// dictionary record's offset is carried the same way; see segment.colRecOff).
	rec uint32

	// localOf translates the payload schema's GLOBAL intern ids into this segment's local
	// dictionary ids, resolved once when the payload is published.
	//
	// It was a dictionary probe per field per record: reassembling a record walks every field the
	// schema carries, and each one resolved global id -> name -> local id. Measured on 1500 real
	// OSPool ads that was 3.5s of an 11.2s scan -- 31% of the whole scan spent re-deriving a
	// mapping that is fixed for the life of the segment. nil when the records are not interned,
	// where no translation is needed at all.
	localOf map[uint32]uint32
}

// publishColNative finds a segment's columnar record and parses it, as publishSegDictAt does for the
// dictionary. A segment without one is whole-record and reads unchanged.
//
// A payload that fails its checksum or does not parse marks the segment colDamaged and returns nil:
// that is corruption, and reads of the segment's records fail from then on. A payload whose format
// version this build does not read is NOT damage -- it is intact data in a layout a newer build wrote
// -- so it is neither published nor marked; the error (ErrUnsupportedColumnarVersion, wrapped) is
// returned for Open to refuse the collection with. Marking it damaged would let scans skip its records
// silently, and the payload is the only copy of what they are missing.
func publishColNative(c *Collection, seg *segment, hint uint32, flags uint16) error {
	if seg == nil || seg.colNative.Load() != nil {
		return nil
	}
	// An interned segment's payload is keyed through the segment's dictionary, so it is not published
	// without one. Every record of the segment already fails on the dictionary (errSegDictUnusable).
	if seg.dictUnusable.Load() {
		return nil
	}
	// The sidecar says this sealed segment holds no payload record. Without this the search below
	// reads every record of every segment at every open to conclude the same (see kidxNoColRec).
	if flags&kidxNoColRec != 0 {
		return nil
	}
	// Or it names where the payload is, so the search is one verified record read rather than a
	// walk to the end of the segment.
	if hint > 0 && colRecordAt(seg, hint) {
		return publishColRecord(c, seg, hint)
	}
	// The fallback search reads one record header after another, which is the other half of what
	// made opening a store scale with its record count; count what it examines (see
	// OpenTiming.RecordsWalked).
	walked := 0
	defer func() { c.recWalked.Add(int64(walked)) }()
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
		walked++
		// The PAYLOAD record, which is a marker; a remnant carries colFlag too (recIsStripped)
		// and must not be parsed as one.
		if recIsCol(seg.data, o) && recIsMarker(seg.data, o) {
			return publishColRecord(c, seg, o)
		}
		off += int(total)
	}
	return nil
}

// publishColRecord parses the columnar payload record at o and publishes it as the segment's
// authoritative columnar data. Shared by the sidecar-hinted path and the fallback search, so both
// verify and publish identically; o must name a framed payload record (colRecordAt).
func publishColRecord(c *Collection, seg *segment, o uint32) error {
	// VERIFY the payload before trusting it. Every other region of a segment is either
	// replaceable (the sidecar rebuilds) or one record's worth of damage; these bytes are
	// the only copy of every schema'd attribute in the segment, so a flipped bit here is a
	// silently wrong value with nothing to fall back on.
	//
	// The record CRC is otherwise checked in exactly one place -- recovery's extent scan,
	// which the recorded-extent shortcut normally skips -- so it functions as a torn-tail
	// detector rather than an integrity check. That is fine for a row record and not fine
	// for this one, which is why it is checked here explicitly rather than relied upon.
	if seg.persistent && !recVerifyCRC(seg.data, o) {
		colNativeCRCFailures.Add(1)
		seg.colDamaged.Store(true)
		return nil
	}
	blob := recPayload(seg.data, o)
	// The REGION codec, not the segment's record codec: a block's regions are
	// compressed dictionary-less (see Collection.regionCodec), and decoding them with
	// the segment's trained dictionary fails or, worse, succeeds into nonsense.
	cs, err := unmarshalColPayload(blob, c.regionCodec(), func(name string) uint32 {
		return c.intern.Intern(name)
	})
	if errors.Is(err, ErrUnsupportedColumnarVersion) {
		colNativeUnsupported.Add(1)
		return fmt.Errorf("segment %s: %w", seg.path, err)
	}
	if err != nil {
		colNativeCRCFailures.Add(1)
		seg.colDamaged.Store(true)
		return nil
	}
	// A payload that verifies can still describe records that are no longer where it says:
	// a repair that packed the records of a columnarized segment moved every record after a
	// dropped one onto its predecessor's offset, and each then read its predecessor's row.
	// The read-time check cannot see that (each lookup finds a row, just the wrong one), so
	// the ends of the offset map are checked against the records here. Fsck checks every row.
	if !colOffsetsFitRecords(seg, cs) {
		colNativeOffsetMismatches.Add(1)
		seg.colDamaged.Store(true)
		return nil
	}
	c.canonColSchemas(cs) // one schema object per layout, not one per segment (schemacanon.go)
	cs.schemaOnly = true
	// The collection's ONE shared block cache, not a fresh per-segment cache: a cache
	// per segment made ristretto's fixed admission metadata scale with segment count (a
	// multi-GB reopen leak on a large archive). A nil cache (creation failed) is valid --
	// blockCache methods then decompress every time -- so it never damages the segment.
	cs.bindNative(c, seg)
	c.noteListFields(cs)
	cn := &colNative{seg: cs, cache: c.sharedColCache(), rec: o}
	cn.dict = seg.dict.Load()
	// A columnarized segment's dictionary is published before its payload is looked for, so a
	// dictionary-keyed payload finds one here; its records, keyed by the same dictionary, could not be
	// read without it either.
	cs.bindDictRemap(c, cn.dict)
	if cn.dict != nil {
		cn.localOf = make(map[uint32]uint32, 256)
		schemas := make([]*adSchema, 0, len(cs.blocks)+len(cs.groups))
		for _, b := range cs.blocks {
			schemas = append(schemas, b.schema)
		}
		for _, g := range cs.groups {
			// The group schemas too: reassembly translates their fields into the record's id
			// space exactly as it does base fields, and doing that with a dictionary probe per
			// field per record is the cost this cache exists to remove.
			schemas = append(schemas, g.schema)
		}
		for _, sch := range schemas {
			if sch == nil {
				continue
			}
			for _, f := range sch.fields {
				if _, done := cn.localOf[f.id]; done {
					continue
				}
				name, ok := c.intern.Name(f.id)
				if !ok {
					continue
				}
				if lid, ok := cn.dict.lookup(name); ok {
					cn.localOf[f.id] = lid
				}
			}
		}
	}
	seg.colNative.Store(cn)
	// Publish it as the segment's read-path columnar block too. It IS a colSegment, so
	// every existing columnar reader -- the aggregate scans, the presence count, the
	// per-record resolver, the vectorized evaluator -- works against the in-segment copy
	// unchanged. That is what makes the sidecar's copy redundant rather than merely
	// duplicated: the builder skips a segment that already has one (see enableSchemaScan),
	// so nothing rebuilds it and nothing writes it.
	c.installColblk(seg, cs)
	return nil
}

// colOffsetsFitRecords reports whether a columnar payload's offset map fits seg's records at its
// ends: the first and last rows name keyed records, and the record after the last row is a marker
// (the dictionary or the payload, which a columnarized segment holds after its records). Constant
// work, so it adds nothing per record to an open.
//
// That is enough to catch records that moved under the payload. Dropping any keyed record and packing
// the rest moves the last one to a lower offset, so the last row then names the middle of a record,
// the dictionary, or a keyed record that is not the last.
//
// Keyed rather than remnant: segments columnarized before remnants carried colFlag hold unmarked
// remnants, and they are still read correctly.
func colOffsetsFitRecords(seg *segment, cs *colSegment) bool {
	n := cs.offsLen()
	if n == 0 {
		return true
	}
	// A row may name a damaged record (recovery continued past it); such a row ends where its damage
	// does, which recovery proved from this payload's own rows.
	dm := seg.damaged()
	recEnd := func(o uint32) (int, bool) {
		if end, ok := dm.skip(o); ok {
			return int(end), int(end) <= seg.used
		}
		if int(o)+recHeaderSize > seg.used {
			return 0, false
		}
		total := int(recTotalLen(seg.data, o))
		if total <= 0 || total%8 != 0 || int(o)+total > seg.used || recIsMarker(seg.data, o) {
			return 0, false
		}
		return int(o) + total, true
	}
	first, last := cs.offAt(0), cs.offAt(n-1)
	if _, ok := recEnd(first); !ok {
		return false
	}
	next, ok := recEnd(last)
	if !ok {
		return false
	}
	// The record after the last row is the dictionary or the payload; a damaged dictionary is a span.
	if _, damaged := dm.skip(uint32(next)); damaged {
		return true
	}
	return next+recHeaderSize <= seg.used && recIsMarker(seg.data, uint32(next))
}

// colNativeOffsetMismatches counts payloads refused because their offset map does not fit their
// segment's records.
var colNativeOffsetMismatches atomic.Int64

// ColNativeOffsetMismatches reports how many columnar payloads, since the process started, verified
// but were refused because their offset map does not fit their segment's records (see
// colOffsetsFitRecords). Like a payload refused for its checksum, such a segment's records then fail
// to read rather than return another record's values. Fsck names the segment.
func ColNativeOffsetMismatches() int64 { return colNativeOffsetMismatches.Load() }

// recordWire returns record `off`'s FULL wire form: its own bytes for a whole-record segment, or
// its remnant spliced with its columnar values for a columnarized one.
//
// This is the one place the two shapes are reconciled. Every reader that wants a whole ad goes
// through it; readers that want a single attribute should ask the columns directly, which is the
// entire point of storing them that way.
// colNativeBlob returns a columnarized segment's payload for the sidecar writer, which must NOT
// duplicate it: the segment already holds the authoritative copy, and writing it again is the exact
// waste this format removes.
func colNativeBlobRedundant(seg *segment) bool { return seg != nil && seg.colNative.Load() != nil }

func (c *Collection) recordWire(seg *segment, off uint32) ([]byte, error) {
	return c.recordWireIn(seg, seg.data, off, nil)
}

// recordWireIn is recordWire reading through a caller-supplied view of the segment's bytes.
//
// A scan holds a frozen WINDOW over the segment, and that window is what keeps the mapping alive: a
// sealed segment can be retired and unmapped while a scan still walks it, so reading seg.data
// directly would be a use-after-munmap. The window's slice is passed in instead.
func (c *Collection) recordWireIn(seg *segment, data []byte, off uint32, buf []byte) ([]byte, error) {
	if seg.dictUnusable.Load() {
		return nil, errSegDictUnusable
	}
	body, codec := recBody(data, off, seg.codec)
	raw, err := codec.Decompress(buf[:0], body)
	if err != nil {
		return nil, err
	}
	cn := seg.colNative.Load()
	if cn == nil {
		// A segment holding a columnar record whose payload could not be trusted. Its records were
		// written WITHOUT the attributes that payload holds, so serving them would return ads
		// missing half their content -- indistinguishable, to a caller, from ads that never had it.
		// Fail instead: a read error is recoverable attention, a silently short ad is not. Checked
		// before the remnant flag so the error names the payload that was refused.
		if seg.colDamaged.Load() {
			return nil, errColDamaged
		}
		// Marked as a remnant, with no payload to complete it. Refusing is the whole point: the
		// bytes decode cleanly into an ad that is simply missing the schema'd attributes, so a
		// caller cannot tell it apart from a small ad and nothing downstream errors.
		if recIsStripped(data, off) {
			return nil, errColMissing
		}
		return raw, nil
	}
	k, ok := cn.indexOf(off)
	if !ok {
		// A remnant the payload has no row for: its bytes are only the attributes the schema does
		// not cover, so returning them would be a short ad nothing downstream can tell apart from a
		// small one. Fail, and count it.
		if recIsStripped(data, off) {
			colNativeRowMisses.Add(1)
			return nil, errColRowMissing
		}
		return raw, nil // not a columnarized record (a marker, or written after the transform)
	}
	// The remnant as it was before its block's dictionary replaced repeated nodes with references. No
	// reader past this point -- the splice, nor anything that consumes the whole ad -- ever sees one.
	blk, local := cn.blockFor(k)
	sc := getRecBuf()
	rem, expanded, err := blk.expandRemnant(raw, local, cn.cache, sc)
	if err != nil {
		putRecBuf(sc)
		return nil, err
	}
	if expanded {
		sc = rem
	}
	out, err := cn.spliceInto(c, rem, k, nil)
	putRecBuf(sc) // the splice copied the remnant into its own buffer
	return out, err
}

// spliceInto rebuilds a full ad from a record's remnant and its columnar values.
//
// Appends rather than merges in schema order: a ClassAd is a set of attributes, and every consumer
// here reads it by name or id, so the order the two halves are concatenated in does not change any
// answer. Merging in a canonical order would cost a sort per record for nothing.
func (cn *colNative) spliceInto(c *Collection, remnant []byte, k int, dst []byte) ([]byte, error) {
	blk, local := cn.blockFor(k)
	if blk == nil {
		return nil, errBadRemnant // an index past every block: the remnant alone is half an ad
	}
	hdr, entries, n, inline, ok := wire.Ad(remnant).SplitBody()
	if !ok {
		return nil, errBadRemnant
	}
	rec, err := blk.reconstructInto(getRecBuf(), local, cn.cache)
	if err != nil {
		return nil, err
	}
	// The column half, appended in the remnant's own key encoding. A persistent segment keys by
	// NAME and the schema keys by interned id, so the id is resolved on the way out; an in-memory
	// collection shares the id space and the lookup is skipped.
	// The remnant's key space, which is not the schema's. A persistent segment keys by NAME; an
	// INTERNED one keys by an id that means something only against that segment's dictionary. The
	// schema keys by global intern id in both cases, so it is translated on the way out -- writing
	// a global id into an interned record would resolve to whatever attribute happens to hold that
	// local id.
	extra := dst[:0]
	added := 0
	bad := false
	sd := cn.dict
	whole := blk.schema.forEachKeyed(rec, func(id uint32, node []byte, fromCold bool) bool {
		name := ""
		out := id
		if fromCold && sd == nil {
			// A cold-tail id in a segment with NO dictionary is the id the WRITING process assigned,
			// and this process numbers names differently -- so it has to be mapped back before the
			// name is resolved. Skipping this emitted an attribute under whatever name now holds that
			// number: an ad came back with `owner` twice, once correctly and once carrying another
			// field's integer.
			//
			// An interned segment needs no such step: its cold-tail ids are the segment dictionary's,
			// which is the record's own key space, so they are emitted exactly as stored.
			id = blk.remap.current(id)
		}
		switch {
		case inline:
			// An inline record is keyed by name, so each id is named through the table it belongs
			// to. A schema field's id is this process's; a cold-tail id is too, once remapped above,
			// unless the segment has a dictionary -- the payload keys its cold tail by that dictionary
			// whatever the key encoding of the record it came from, so an inline record in an
			// interned segment is named through the dictionary. Naming it through this process's
			// table instead would emit it under whatever attribute holds that number here.
			var nm string
			var ok bool
			if fromCold && sd != nil {
				nm, ok = sd.resolve(id)
			} else {
				nm, ok = c.intern.Name(id)
			}
			if !ok {
				bad = true
				return false
			}
			name = nm
		case sd != nil && !fromCold:
			// A SCHEMA field's id belongs to this process and has to be translated into the record's.
			// A COLD TAIL entry is already keyed by the segment dictionary -- translating it too looks
			// up a local id in a global table, misses, and silently drops the whole record.
			lid, ok := cn.localOf[id]
			if !ok {
				bad = true
				return false
			}
			out = lid
		}
		extra = wire.AppendKey(extra, inline, out, name)
		extra = append(extra, node...)
		added++
		return true
	})
	putRecBuf(rec) // rec's nodes were copied into extra above; done with it
	if !whole {
		// The row did not parse to its end -- in practice a cold tail whose entries do not split.
		// What came before the damage is in extra, so going on would return the ad short of every
		// attribute after it, which no reader can tell from an ad that never had them. Counted, as
		// a payload row that is missing outright is.
		colNativeBadRows.Add(1)
		return nil, errBadRemnant
	}
	if bad {
		return nil, errBadRemnant
	}
	// The GROUP columns. A group's attributes are not base schema fields, so the loop above does not
	// see them, and for a record that belongs to a group WHOLLY they are not in the record either --
	// the rewrite took them into that group's column. Without this they would be missing from the
	// reassembled ad entirely.
	//
	// Only whole members. A record holding part of a group was never put in the column and kept its
	// values in the record, so it needs nothing here; adding it would duplicate what the remnant
	// already supplied.
	if len(cn.seg.groups) > 0 {
		var gerr error
		extra, added, gerr = cn.appendGroupValues(c, extra, added, k, inline, sd, nil)
		if gerr != nil {
			return nil, gerr
		}
	}
	out := wire.BuildAd(nil, hdr, n+added, entries)
	return append(out, extra...), nil
}

// errBadRemnant marks a columnarized record whose halves cannot be rejoined. Returned rather than
// papered over: half an ad is a wrong answer, and this region is authoritative, so there is no
// correct fallback -- the caller must surface it.
var errBadRemnant = errors.New("collections: columnarized record cannot be reassembled")

// errColDamaged marks a segment whose columnar payload failed verification. Its records are short
// of every attribute the payload held, so there is no partial answer worth giving.
var errColDamaged = errors.New("collections: segment columnar payload failed verification")

// errColMissing is a remnant whose segment has no columnar payload at all -- the payload record was
// not found where the records say one must be. Distinct from errColDamaged (a payload that was
// found and rejected) because the causes differ: damage is corruption, absence is a segment that
// was columnarized and then lost, or never published, its payload.
var errColMissing = errors.New("collections: record needs a columnar payload its segment does not have")

// errColRowMissing is a remnant in a columnarized segment whose payload has no row at its offset.
// The payload maps rows to records by arena offset, so this is a payload that does not describe the
// records around it -- the records moved, or the map is wrong.
var errColRowMissing = errors.New("collections: columnarized record has no row in its segment's columnar payload")

// blockFor maps a segment-wide record index to its block and the index within it.
func (cn *colNative) blockFor(k int) (*columnarBlock, int) {
	for _, b := range cn.seg.blocks {
		if k < b.n {
			return b, k
		}
		k -= b.n
	}
	return nil, 0
}

// columnarized reports whether the segment stores its schema'd attributes columnar.
func (s *segment) columnarized() bool { return s != nil && s.colNative.Load() != nil }

// colRecOff returns the offset of the segment's columnar payload record, or 0 when it has none.
// Recorded in the sidecar (container v6) so a reopen need not search for it; 0 reads as "not
// recorded", and the search runs as before.
func (s *segment) colRecOff() uint32 {
	if cn := s.colNative.Load(); cn != nil {
		return cn.rec
	}
	return 0
}

// colRecordAt reports whether off names a framed columnar payload record inside seg's written
// data. The recorded offset is VERIFIED and not trusted, for the same reason the dictionary's is:
// these bytes hold every schema'd attribute the segment's records no longer carry, so publishing
// the wrong record would be silently wrong values rather than a failure.
func colRecordAt(seg *segment, off uint32) bool {
	if int(off)+recHeaderSize > seg.used || seg.damaged().covers(off) {
		return false
	}
	total := recTotalLen(seg.data, off)
	if total == 0 || int(off)+int(total) > seg.used {
		return false
	}
	return recIsCol(seg.data, off) && recIsMarker(seg.data, off)
}

// colNativeCRCFailures counts columnar payloads refused for a bad checksum or a body that does not
// parse. A nonzero value means a segment is missing the attributes its records no longer carry, which
// is data loss rather than a slow path -- so it is counted rather than merely logged, and a test can
// hold the line that a corrupt payload is refused instead of read.
var colNativeCRCFailures atomic.Int64

// ColNativeCRCFailures reports how many columnar payloads have been refused for a bad checksum or an
// unparseable body since the process started. A payload in a format version this build does not read
// is not counted here; see ColNativeUnsupportedVersions.
func ColNativeCRCFailures() int64 { return colNativeCRCFailures.Load() }

// colNativeRowMisses counts reads refused with errColRowMissing.
var colNativeRowMisses atomic.Int64

// ColNativeRowMisses reports how many record reads, since the process started, found a columnarized
// record whose segment's columnar payload has no row for it. Each such read fails rather than return
// the record's remnant as a whole ad; a scan skips the record. Nonzero means a segment's payload does
// not match its records.
func ColNativeRowMisses() int64 { return colNativeRowMisses.Load() }

// colNativeBadRows counts reads refused because the record's columnar row did not parse.
var colNativeBadRows atomic.Int64

// ColNativeBadRows reports how many record reads, since the process started, found the record's row
// in its segment's columnar payload unparseable -- a cold tail whose entries do not split, say. Each
// such read fails rather than return the part of the ad that preceded the damage; a scan skips the
// record. Nonzero means a payload is corrupt in a way its checksum did not catch.
func ColNativeBadRows() int64 { return colNativeBadRows.Load() }

// colNativeUnsupported counts columnar payloads refused because a newer build wrote them.
var colNativeUnsupported atomic.Int64

// ColNativeUnsupportedVersions reports how many columnar payloads have been found, since the process
// started, in a format version this build cannot read. Each one makes Open fail with
// ErrUnsupportedColumnarVersion.
func ColNativeUnsupportedVersions() int64 { return colNativeUnsupported.Load() }

// columnarizedSegments counts segments successfully rewritten into columnar form, and
// columnarizedBytesSaved the arena bytes the rewrites removed (negative if a rewrite grew a
// segment, which is worth seeing rather than clamping).
var (
	columnarizedSegments   atomic.Int64
	columnarizedBytesSaved atomic.Int64
)

// ColumnarizedSegments reports how many segments have been rewritten into columnar form, and how
// many arena bytes that removed, since the process started.
func ColumnarizedSegments() (segments, bytesSaved int64) {
	return columnarizedSegments.Load(), columnarizedBytesSaved.Load()
}

// Record-form scratch for reassembly.
//
// A pool rather than a buffer on the colNative, because a colNative is shared by every reader of its
// segment and the parallel scan runs several at once -- one buffer there would be a data race that
// shows up as two records' values interleaved. A pool rather than a per-call allocation, because
// this is once per record on every columnar full-ad read, which is exactly the allocation rate that
// made the garbage collector the largest single cost in a columnar scan's profile.
var recBufPool = sync.Pool{New: func() any { b := make([]byte, 0, 4096); return &b }}

// getRecBuf takes a buffer OUT of the pool and does not return it: putRecBuf does that, once the
// caller is finished. Returning it here would hand the same backing array to the next concurrent
// reader while this one still held it, which is the data race a pool is supposed to prevent.
func getRecBuf() []byte {
	return (*recBufPool.Get().(*[]byte))[:0] //nolint:errcheck // the pool's New returns exactly this type
}

// putRecBuf returns a buffer to the pool, keeping whatever capacity it grew to so the next record
// reuses it.
func putRecBuf(b []byte) {
	if cap(b) == 0 {
		return
	}
	b = b[:0]
	recBufPool.Put(&b)
}

// appendGroupValues appends the group-column values of record k, for every group the record belongs
// to wholly, in the key encoding the remnant uses.
// want, when non-nil, restricts the output to those global intern ids, so a projected read appends
// only the group attributes it was asked for.
func (cn *colNative) appendGroupValues(c *Collection, dst []byte, added, k int, inline bool, sd *segDictHandle, want map[uint32]struct{}) ([]byte, int, error) {
	gs := getGroupScopes()
	defer putGroupScopes(gs)
	bi, local := cn.blockIndexAndLocal(k)
	if bi < 0 {
		return dst, added, errBadRemnant
	}
	for gi, g := range cn.seg.groups {
		if bi >= len(g.blocks) {
			continue
		}
		gb := g.blocks[bi]
		if gb == nil {
			continue
		}
		idx, member := gb.index(local)
		if !member {
			continue // not in the column: either holds none of the group, or is an exception whose
			// values stayed in the record
		}
		sub := gs.scopeFor(c, cn, gi, gb)
		sub.k, sub.fellBack = idx, false
		for fi := range gb.blk.schema.fields {
			f := &gb.blk.schema.fields[fi]
			if want != nil {
				if _, in := want[f.id]; !in {
					continue
				}
			}
			out := f.id
			name := ""
			if inline {
				nm, ok := c.intern.Name(f.id)
				if !ok {
					return dst, added, errBadRemnant
				}
				name = nm
			}
			if sd != nil {
				lid, ok := cn.localOf[f.id]
				if !ok {
					return dst, added, errBadRemnant
				}
				out = lid
			}
			if testBit(gb.blk.escapeAt(idx), fi) {
				node, found, err := gb.blk.escapedNode(idx, f.id, sub.bc)
				if err != nil {
					return dst, added, err
				}
				if !found {
					continue
				}
				dst = wire.AppendKey(dst, inline, out, name)
				dst = append(dst, node...)
				added++
				continue
			}
			var ok bool
			dst = wire.AppendKey(dst, inline, out, name)
			dst, ok = sub.appendSlotNode(dst, fi, f)
			if !ok || sub.fellBack {
				return dst, added, errBadRemnant
			}
			added++
		}
	}
	return dst, added, nil
}

// groupScopes is a reusable set of per-group sub-scopes for reading group columns.
//
// Pooled rather than kept on the colNative, for the same reason the record buffer is: a colNative is
// shared by every reader of its segment and the parallel scan runs several at once, so a scope hanging
// off it would be two readers writing each other's block binding and record index -- values from the
// wrong record, silently.
type groupScopes struct {
	scopes []*colScope
}

var groupScopePool = sync.Pool{New: func() any { return &groupScopes{} }}

func getGroupScopes() *groupScopes { return groupScopePool.Get().(*groupScopes) } //nolint:errcheck // the pool's New returns exactly this type

func putGroupScopes(gs *groupScopes) {
	for _, sub := range gs.scopes {
		if sub != nil {
			sub.blk = nil // drop the reference so a retired block is not pinned by the pool
		}
	}
	groupScopePool.Put(gs)
}

// scopeFor returns the sub-scope for group gi bound to gb's block, mirroring colScope.groupScope: a
// group column is read through exactly the same readers as a base column rather than a parallel copy
// that could diverge from them.
func (gs *groupScopes) scopeFor(c *Collection, cn *colNative, gi int, gb *colGroupBlock) *colScope {
	for len(gs.scopes) <= gi {
		gs.scopes = append(gs.scopes, nil)
	}
	sub := gs.scopes[gi]
	if sub == nil {
		sub = &colScope{bc: cn.cache, c: c}
		gs.scopes[gi] = sub
	}
	sub.bc = cn.cache
	if sub.blk != gb.blk {
		sub.setBlock(gb.blk)
	}
	return sub
}

// blockIndexAndLocal maps a segment-wide record index to its block position and index within it.
func (cn *colNative) blockIndexAndLocal(k int) (int, int) {
	for i, b := range cn.seg.blocks {
		if k < b.n {
			return i, k
		}
		k -= b.n
	}
	return -1, 0
}

// segIDMapper returns a global-intern-id -> segment-dictionary-id function, or nil when the segment
// has no dictionary and therefore no durable id space of its own.
//
// This is what lets a columnar payload survive a restart without storing a name table beside it: the
// segment already carries a dictionary naming every attribute its records use, so keying the payload
// by that dictionary makes both sides of a restart agree by construction rather than by luck.
func (c *Collection) segIDMapper(d *segDictHandle) func(uint32) (uint32, bool) {
	if d == nil {
		return nil
	}
	return func(id uint32) (uint32, bool) {
		name, ok := c.intern.Name(id)
		if !ok {
			return 0, false
		}
		return d.lookup(name)
	}
}

// bindDictRemap hands a dictionary-keyed payload's blocks, base and group, the translation between
// this process's intern ids and the segment dictionary's, so their cold tails are read in the space
// they were written in. It reports false when the payload is dictionary-keyed and d is nil: nothing
// can then translate a reader's id into the tail's, and the block must not be published.
//
// Every block of a dictionary-keyed payload needs it, wherever the payload came from. Its absence is
// not an error anyone sees: a block with no translation looks its tail up by the reader's own intern
// id, which names some other attribute of the dictionary or none, so values that are there read as
// absent and a type exception reads as a missing value.
//
// It is the WHOLE dictionary, not just the schema's fields. A cold tail also holds every attribute
// the schema does not carry, and a translation that covers only the fields answers each of those as
// absent from the payload.
//
// A globally-keyed payload is left alone: it carries its own translation, built from the names the
// section stores, and replacing it with a dictionary-derived one would point every cold-tail lookup
// at the wrong attribute.
func (cs *colSegment) bindDictRemap(c *Collection, d *segDictHandle) bool {
	if !cs.dictKeyed {
		return true
	}
	rm := segIDRemap(c, d)
	if rm == nil {
		// No dictionary. A section that stores no cold-tail names reads as dictionary-keyed, and so
		// does one written by a process with nothing to name: no record of the segment has a cold
		// tail. That payload needs no translation at all, and dropping it cost the segment its block
		// at every reopen. Only a block that has cold-tail bytes is unreadable without one.
		return !cs.hasColdTail()
	}
	for _, b := range cs.blocks {
		b.remap = rm
	}
	for _, g := range cs.groups {
		setGroupRemap(g.blocks, rm)
	}
	return true
}

// hasColdTail reports whether any record of the payload, in a base block or a group block, has a
// cold-tail entry. The per-record offsets are cumulative, so the last one is the tail's whole length.
func (cs *colSegment) hasColdTail() bool {
	tail := func(b *columnarBlock) bool {
		return b != nil && (len(b.coldOffBytes()) < (b.n+1)*4 || b.coldOffAt(b.n) != 0)
	}
	for _, b := range cs.blocks {
		if tail(b) {
			return true
		}
	}
	for _, g := range cs.groups {
		for _, gb := range g.blocks {
			if gb != nil && tail(gb.blk) {
				return true
			}
		}
	}
	return false
}

// segIDRemap rebuilds a reader's translation between this process's intern ids and the segment
// dictionary's, from the dictionary alone.
func segIDRemap(c *Collection, d *segDictHandle) *idRemap {
	if d == nil {
		return nil
	}
	n := d.count()
	r := &idRemap{toStored: make(map[uint32]uint32, n), toCurrent: make(map[uint32]uint32, n)}
	for lid := uint32(0); lid < n; lid++ {
		nm := d.name(lid)
		if nm == nil {
			continue
		}
		gid := c.intern.Intern(string(nm))
		r.toStored[gid] = lid
		r.toCurrent[lid] = gid
	}
	return r
}
