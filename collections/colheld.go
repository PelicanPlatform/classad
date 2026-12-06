package collections

import (
	"encoding/binary"
	"sort"
	"sync"
	"sync/atomic"

	"github.com/RoaringBitmap/roaring/v2"

	"github.com/PelicanPlatform/classad/collections/wire"
)

// VALUES A COLUMNARIZED SEGMENT LEFT IN ITS RECORDS.
//
// Columnarizing a sealed segment moves every LITERAL into its columnar payload and leaves everything
// else -- expressions, nested ads, lists, sealed values -- in the record (see storableInColumn). The
// payload's blocks are built from the literal half alone, so to the block a schema field whose value
// stayed in the record looks exactly like a field the record does not have: the escape bit is set, the
// cold tail has no entry, and the escape class says MISSING.
//
// Every reader that answered "escaped and not in the cold tail" with UNDEFINED was therefore wrong for
// those cells, and not slightly: `MemoryUsage is undefined` counted every record whose MemoryUsage is
// `((ResidentSetSize + 1023) / 1024)`, which on a history table is nearly all of them. The count, the
// numeric GROUP BY and the presence count all agreed with one another, because they share the column
// readers; only a scan, which reassembles the record, disagreed.
//
// The block's own cells cannot tell the two apart, so the payload says it separately: a HELD SECTION
// (colPayloadFlagHeldBitmaps), written when the segment is columnarized, holding per schema field the
// set of the segment's records that keep it. The writer knows exactly which cells it left in each
// remnant, so recording them costs nothing to compute, and a reader answers from roaring bitmaps that
// are views of the payload (FromBuffer, as the archive index reads its postings): no remnant read. A
// cell outside the set that is escaped and absent from the cold tail really is absent.
//
// A payload written before the section existed carries no flag, and its answer comes from the records
// themselves: one pass over the segment's remnants, the first time a reader needs it, noting which
// records hold which schema field (scanHeld), kept as the same per-field roaring bitmaps. That pass
// decompresses every remnant of the segment, once per segment per process, which on a network-backed
// archive whose queries visit many segments is the dominant cost of a cold query.
//
// Only schema fields are recorded -- base and group -- so the set is as sparse as the exceptions it
// describes. Group fields are answered on the BASE block, by base record, exactly as the readers ask
// (a group block holds only its members' literals; an expression in a group attribute keeps the record
// out of the group and in the base block's held set), so group blocks need nothing of their own.
//
// THE FIELD SPACE. A field is named by ORDINAL: the base schema's field index, then each group schema's
// fields in payload order (heldOrdinal). Both are stored by name and in order in the payload, so the
// ordinal means the same field after a reopen renumbers every intern id, and two payloads with
// byte-identical schemas -- which is what a concatenating merge requires -- share the space.
//
// THE ENCODING. One roaring bitmap per held field PER SEGMENT, of segment record indices, run-optimized:
// a field held in every record is one run, and a block-sized bitmap would pay roaring's container
// header on every sixteen records. The section is
//
//	u32 length of what follows (0: no field is held anywhere)
//	{ u32 ordinal | u32 n | n bytes of portable-format roaring }...   ascending ordinal
//
// framed as the archive index frames its postings. The bitmaps are read once per segment, on first use,
// and validated then: a bitmap that does not parse to exactly its bytes, fails roaring's own Validate, is
// empty, or names a record past the segment drops the whole section, and the segment is read as one
// without it.

// heldOrdinal maps a global attribute id to its ordinal in the held field space: the base schema's
// fields, then each group schema's in order. An id in more than one schema takes its first place, the
// same on both sides of the format.
func heldOrdinal(base *adSchema, groups []*colGroup, id uint32) (int, bool) {
	if base == nil {
		return 0, false
	}
	if idx, ok := base.byID[id]; ok {
		return idx, true
	}
	at := len(base.fields)
	for _, g := range groups {
		if idx, ok := g.schema.byID[id]; ok {
			return at + idx, true
		}
		at += len(g.schema.fields)
	}
	return 0, false
}

// heldOrdinals is the size of the held field space.
func heldOrdinals(base *adSchema, groups []*colGroup) int {
	if base == nil {
		return 0
	}
	n := len(base.fields)
	for _, g := range groups {
		n += len(g.schema.fields)
	}
	return n
}

// heldSet is a segment's held cells: per held field ordinal, ascending, the bitmap of the segment
// records keeping it. The one representation both a held section's views and the remnant scan give.
type heldSet struct {
	ords []int
	bms  []*roaring.Bitmap
}

// of returns field ord's bitmap, nil when no record keeps it.
func (s *heldSet) of(ord int) *roaring.Bitmap {
	i := sort.SearchInts(s.ords, ord)
	if i < len(s.ords) && s.ords[i] == ord {
		return s.bms[i]
	}
	return nil
}

// size is the set's resident bytes, roughly.
func (s *heldSet) size() int {
	n := 8*cap(s.ords) + 8*cap(s.bms)
	for _, bm := range s.bms {
		n += int(bm.GetSizeInBytes())
	}
	return n
}

// heldSetBuilder collects a segment's held cells into a heldSet.
type heldSetBuilder struct {
	byOrd map[int]*roaring.Bitmap
}

func (b *heldSetBuilder) mark(ord int, rec uint32) {
	if b.byOrd == nil {
		b.byOrd = map[int]*roaring.Bitmap{}
	}
	bm := b.byOrd[ord]
	if bm == nil {
		bm = roaring.New()
		b.byOrd[ord] = bm
	}
	bm.Add(rec)
}

// set returns the collected cells, every bitmap run-optimized.
func (b *heldSetBuilder) set() heldSet {
	var s heldSet
	for ord := range b.byOrd {
		s.ords = append(s.ords, ord)
	}
	sort.Ints(s.ords)
	for _, ord := range s.ords {
		bm := b.byOrd[ord]
		bm.RunOptimize()
		s.bms = append(s.bms, bm)
	}
	return s
}

// marshalHeldSection serializes a held set as a section body (see THE ENCODING), without the leading
// length. Empty for a set with nothing held.
func marshalHeldSection(s heldSet) ([]byte, error) {
	var out []byte
	for i, ord := range s.ords {
		p, err := s.bms[i].MarshalBinary()
		if err != nil {
			return nil, err
		}
		out = appendU32(out, uint32(ord))
		out = appendBytes(out, p)
	}
	return out, nil
}

// appendHeldSection appends cs's held section: its length, then the body.
func appendHeldSection(dst []byte, cs *colSegment) []byte {
	dst = appendU32(dst, uint32(len(cs.heldSec)))
	return append(dst, cs.heldSec...)
}

// readHeldSection reads a held section at the cursor, keeping its body (aliasing the cursor's buffer)
// for the views built on first use. A section that does not fit the payload is damage (false). One
// whose framing does not hold -- ordinals not ascending inside the field space, a bitmap running past
// the section -- is skipped whole, and the segment reads as one without it: the held set is then
// learned from the records, which is slower and never wrong.
func readHeldSection(c *cursor, cs *colSegment) bool {
	l := int(c.u32())
	if c.err != nil || l < 0 || !c.need(l) {
		return false
	}
	sec := c.b[c.i : c.i+l : c.i+l]
	c.i += l
	if !heldSectionFramed(sec, heldOrdinals(cs.schema(), cs.groups)) {
		return true
	}
	cs.heldBitmaps, cs.heldSec, cs.heldSecBytes = true, sec, uint32(4+l)
	return true
}

// heldSectionFramed reports whether a section body is well framed over a field space of nOrd ordinals.
func heldSectionFramed(sec []byte, nOrd int) bool {
	prev := -1
	for p := 0; p < len(sec); {
		if len(sec)-p < 8 {
			return false
		}
		ord := int(binary.LittleEndian.Uint32(sec[p:]))
		n := int(binary.LittleEndian.Uint32(sec[p+4:]))
		p += 8
		if ord <= prev || ord >= nOrd || n <= 0 || n > len(sec)-p {
			return false
		}
		prev, p = ord, p+n
	}
	return true
}

// parseHeldSection builds the views of a framed section body over a segment of nrec records. ok is
// false when any bitmap is not a valid, non-empty set of records of the segment; nothing of the
// section may then be trusted.
func parseHeldSection(sec []byte, nrec int) (s heldSet, ok bool) {
	for p := 0; p < len(sec); {
		ord := int(binary.LittleEndian.Uint32(sec[p:]))
		n := int(binary.LittleEndian.Uint32(sec[p+4:]))
		buf := sec[p+8 : p+8+n : p+8+n]
		p += 8 + n
		bm, good := heldBitmapView(buf, nrec)
		if !good {
			return heldSet{}, false
		}
		s.ords = append(s.ords, ord)
		s.bms = append(s.bms, bm)
	}
	return s, true
}

// heldBitmapView reads one portable-format bitmap as a view of buf, admitting it only when it parses to
// exactly buf, passes roaring's own consistency check, is not empty, and names no record at or past
// nrec. Bytes that are not a bitmap are refused rather than allowed to panic the reader.
func heldBitmapView(buf []byte, nrec int) (bm *roaring.Bitmap, ok bool) {
	defer func() {
		if r := recover(); r != nil {
			bm, ok = nil, false
		}
	}()
	if !heldRunsBounded(buf) {
		return nil, false
	}
	bm = roaring.New()
	n, err := bm.FromBuffer(buf)
	if err != nil || n != int64(len(buf)) || bm.Validate() != nil || bm.IsEmpty() || int64(bm.Maximum()) >= int64(nrec) {
		return nil, false
	}
	// Validate does not check that a run's start+length fits in 16 bits, and Maximum() wraps on one
	// that does not; every value must lie in [0, nrec) by count, not only by the reported maximum.
	if bm.GetCardinality() != bm.CardinalityInRange(0, uint64(nrec)) {
		return nil, false
	}
	return bm, true
}

// heldMaxRuns is the most runs roaring keeps in a run container before a bitmap is smaller; Validate
// refuses more, but only after comparing every pair of runs.
const heldMaxRuns = 2047

// heldRunsBounded walks a portable-format bitmap's container headers and reports false when a run
// container declares more than heldMaxRuns runs, so Validate's pairwise check never sees one. It does
// not otherwise validate: a header it cannot walk returns true and is left to FromBuffer to refuse.
func heldRunsBounded(buf []byte) bool {
	const serialCookie, noOffsetThreshold = 12347, 4
	if len(buf) < 4 {
		return true
	}
	cookie := binary.LittleEndian.Uint32(buf)
	if cookie&0xFFFF != serialCookie {
		return true // no run containers in the other format
	}
	size := int(cookie>>16) + 1
	pos := 4
	runBits := (size + 7) / 8
	if pos+runBits+4*size > len(buf) {
		return true
	}
	isRun := buf[pos : pos+runBits]
	pos += runBits
	cards := make([]int, size)
	for k := 0; k < size; k++ {
		cards[k] = int(binary.LittleEndian.Uint16(buf[pos+4*k+2:])) + 1
	}
	pos += 4 * size
	if size >= noOffsetThreshold {
		pos += 4 * size
	}
	for k := 0; k < size; k++ {
		if pos > len(buf) {
			return true
		}
		switch {
		case isRun[k/8]&(1<<(k%8)) != 0:
			if pos+2 > len(buf) {
				return true
			}
			runs := int(binary.LittleEndian.Uint16(buf[pos:]))
			if runs > heldMaxRuns {
				return false
			}
			pos += 2 + 4*runs
		case cards[k] > 4096:
			pos += 8192
		default:
			pos += 2 * cards[k]
		}
	}
	return true
}

// heldIndex is what a columnarized segment's held cells are read into, once per segment: the views of
// its held section, or, for a payload without one (or with one that did not validate), the schema
// fields' set learned from its records (scanHeld). For every columnarized segment, also the bitmaps of
// the NON-schema attributes vectorized cold-tail loads ask about (attrs), which no held section covers.
type heldIndex struct {
	// The held section's views, built on first use (secOnce); secOK false when it did not validate.
	secOnce sync.Once
	secOK   bool
	sec     heldSet

	// The remnant scan's set, built on first use (once); ok false when the remnants could not be read,
	// so nothing may be assumed absent.
	once  sync.Once
	built atomic.Bool
	ok    bool
	set   heldSet

	// uncomputed caches, per (block's first record, field index), how many of the block's held cells
	// of that field have no computed value -- the per-record exception budget (heldValueNode).
	excMu      sync.Mutex
	uncomputed map[[2]int]int

	// attrs holds, per NON-schema attribute a vectorized cold-tail load has asked about, which of
	// the segment's records keep it in their remnant (a value the cold tail does not hold: an
	// expression, a list, an ad). Built on first ask -- one remnant pass for every attribute a
	// query wants that is not yet built -- and kept as a bitmap, one bit per record per attribute
	// asked about, rather than in the schema fields' set, which would cost every occurrence of every
	// remnant attribute whether anything asks or not.
	attrMu sync.Mutex
	attrs  map[uint32]*heldAttr
}

// heldAttr is one non-schema attribute's held bitmap (see heldIndex.attrs).
type heldAttr struct {
	bits []uint64 // bit i: segment record i holds the attribute in its remnant
	ok   bool     // false: the remnants could not be read, so every record may hold it
}

// heldIndexBuilds counts remnant passes, so a test can see the index is built once per segment, and
// that a segment with a held section never builds one for its schema fields.
var heldIndexBuilds atomic.Int64

// heldSectionRejects counts held sections that did not validate, each then read from its remnants.
var heldSectionRejects atomic.Int64

// held returns the segment's held-cell index with the schema fields' set learned from its remnants,
// building it on first use. nil for a segment that is not columnarized, whose blocks hold every value
// they describe. A reader asks heldView, which answers from the held section when the payload has a
// valid one and comes here only when it does not.
//
// The caller must have the segment pinned (a reader holding its window), since the pass reads the
// arena.
func (cs *colSegment) held() *heldIndex {
	if cs == nil || cs.arena == nil {
		return nil
	}
	h := cs.heldIdx
	h.once.Do(func() { cs.buildHeld(h, nil) })
	return h
}

// buildHeld learns the schema fields' set into h, passing every (record, attribute) the walk visits
// to also as well when it is not nil. Run under h.once.
func (cs *colSegment) buildHeld(h *heldIndex, also func(rec int, gid uint32)) {
	heldIndexBuilds.Add(1)
	h.set, h.ok = cs.scanHeldWith(also)
	h.built.Store(true)
}

// sectionSet returns the views of the segment's held section, building them on first use; ok false
// when the payload has none or it did not validate.
func (cs *colSegment) sectionSet() (*heldSet, bool) {
	if !cs.heldBitmaps {
		return nil, false
	}
	h := cs.heldIdx
	h.secOnce.Do(func() {
		h.sec, h.secOK = parseHeldSection(cs.heldSec, cs.offsLen())
		if !h.secOK {
			heldSectionRejects.Add(1)
		}
	})
	return &h.sec, h.secOK
}

// scanHeld walks the segment's remnants and records, per schema field, the records holding it.
func (cs *colSegment) scanHeld() (heldSet, bool) { return cs.scanHeldWith(nil) }

// scanHeldWith is scanHeld also handing every visit of the walk to also, when it is not nil.
func (cs *colSegment) scanHeldWith(also func(rec int, gid uint32)) (heldSet, bool) {
	base := cs.schema()
	var b heldSetBuilder
	ok := cs.walkRemnants(func(i int, gid uint32) {
		if also != nil {
			also(i, gid)
		}
		if ord, isField := heldOrdinal(base, cs.groups, gid); isField {
			b.mark(ord, uint32(i))
		}
	})
	if !ok {
		return heldSet{}, false
	}
	return b.set(), true
}

// walkRemnants calls visit with every (segment record index, global attribute id) a remnant of the
// segment holds. ok=false when a remnant cannot be read to its end or names an attribute this
// process cannot resolve: then nothing may be concluded from what was or was not visited.
func (cs *colSegment) walkRemnants(visit func(rec int, gid uint32)) bool {
	c, seg := cs.owner, cs.arena
	if c == nil || c.intern == nil {
		return false
	}
	d := seg.dict.Load()
	var buf []byte
	n := cs.offsLen()
	dm := seg.damaged()
	var exp []byte
	bc := c.sharedColCache()
	bi, blkEnd := 0, 0
	for i := 0; i < n; i++ {
		// The base block record i belongs to, whose dictionary its remnant's references point into.
		for i >= blkEnd && bi < len(cs.blocks) {
			blkEnd += cs.blocks[bi].n
			bi++
		}
		if i >= blkEnd {
			return false // a row past every block: the payload does not describe this record
		}
		blk := cs.blocks[bi-1]
		o := cs.offAt(i)
		if int(o) >= len(seg.data) {
			return false
		}
		if dm.covers(o) {
			continue // a damaged record's row: nothing of the record can be read
		}
		body, codec := recBody(seg.data, o, seg.codec)
		raw, err := codec.Decompress(buf[:0], body)
		if err != nil {
			return false
		}
		buf = raw
		// Expanded: the walk below must step over every node, and a reference is not one wire knows.
		if e, expanded, eerr := blk.expandRemnant(raw, i-(blkEnd-blk.n), bc, exp[:0]); eerr != nil {
			return false
		} else if expanded {
			exp, raw = e, e
		}
		bad := false
		// A walk that stops short of the record's end leaves every attribute after the stop out of the
		// index, and a cell the index omits is read as absent -- so a remnant that does not parse to
		// its end makes the whole index untrusted, exactly as an unresolvable name does.
		whole := wire.Ad(raw).ForEachRaw(func(id uint32, name string, _ []byte) bool {
			gid, ok := c.globalIDOf(d, id, name)
			if !ok {
				// An attribute the remnant names but this process cannot resolve. It cannot be a
				// field the columns describe under a name we know, but it cannot be ruled out
				// either, so the index is not trusted.
				bad = true
				return false
			}
			visit(i, gid)
			return true
		})
		if bad || !whole {
			return false
		}
	}
	return true
}

// heldAttrBits returns the held bitmap of a NON-schema attribute: bit i set when segment record i
// keeps it in its remnant, where neither the columns nor the cold tail hold it. ok=false when the
// remnants cannot be read, so a reader must treat every record as holding it. want names every
// attribute the caller will ask about; the ones not yet built are built together, in one remnant
// pass. nil, true for a segment that is not columnarized, whose records hold nothing outside it.
//
// A segment whose payload carries no held section and whose schema fields' set is not yet learned
// learns it in the same pass, since a reader of the segment will ask for it next. One with a held
// section never learns that set: the section is it.
//
// The pass runs outside attrMu, so a query asking about an attribute already built does not wait
// for another query's pass over the same segment. Two queries asking about the same unbuilt
// attribute at once may each walk; the first to finish installs its bitmap and the other keeps it,
// both being the same function of the same remnants.
func (cs *colSegment) heldAttrBits(id uint32, want []uint32) ([]uint64, bool) {
	if cs == nil || cs.arena == nil || cs.heldIdx == nil {
		return nil, true
	}
	h := cs.heldIdx
	h.attrMu.Lock()
	if ha := h.attrs[id]; ha != nil {
		h.attrMu.Unlock()
		return ha.bits, ha.ok
	}
	build := map[uint32][]uint64{}
	words := (cs.offsLen() + 63) / 64
	for i, w := range append([]uint32{id}, want...) {
		if _, built := h.attrs[w]; built || (i > 0 && cs.isSchemaField(w)) {
			continue // a schema field is the held index's, and asked about through heldAt
		}
		build[w] = make([]uint64, words)
	}
	h.attrMu.Unlock()

	mark := func(i int, gid uint32) {
		if bits, asked := build[gid]; asked {
			bits[i/64] |= 1 << uint(i%64)
		}
	}
	// One pass for both when the schema fields' set is still to learn. The once runs it here or has
	// run it already, in which case this pass is the attributes' alone. Either way the walk and its ok
	// are the ones each would have had on its own.
	shared, ok := false, false
	if !cs.heldBitmaps {
		h.once.Do(func() {
			shared = true
			cs.buildHeld(h, mark)
			ok = h.ok
		})
	}
	if !shared {
		if hook := heldAttrWalkHook; hook != nil {
			hook()
		}
		heldIndexBuilds.Add(1)
		ok = cs.walkRemnants(mark)
	}

	h.attrMu.Lock()
	defer h.attrMu.Unlock()
	if h.attrs == nil {
		h.attrs = map[uint32]*heldAttr{}
	}
	for w, bits := range build {
		if _, built := h.attrs[w]; !built {
			h.attrs[w] = &heldAttr{bits: bits, ok: ok}
		}
	}
	ha := h.attrs[id]
	return ha.bits, ha.ok
}

// heldAttrWalkHook, when non-nil, runs before heldAttrBits's own remnant pass. Tests only.
var heldAttrWalkHook func()

// isSchemaField reports whether id is a field of the segment's base or group schemas.
func (cs *colSegment) isSchemaField(id uint32) bool {
	if sch := cs.schema(); sch != nil {
		if _, ok := sch.byID[id]; ok {
			return true
		}
	}
	for _, g := range cs.groups {
		if _, ok := g.schema.byID[id]; ok {
			return true
		}
	}
	return false
}

// heldView returns the held set block b's segment answers from, whether it can be trusted (known), and
// whether b belongs to a columnarized segment at all (native): the held section's views when the payload
// carries a valid one, else the segment's remnant scan.
func (b *columnarBlock) heldView() (s *heldSet, known, native bool) {
	cs := b.native
	if cs == nil || cs.arena == nil {
		return nil, false, false
	}
	if s, ok := cs.sectionSet(); ok {
		return s, true, true
	}
	h := cs.held()
	if !h.ok {
		return nil, false, true
	}
	return &h.set, true, true
}

// heldBitmapOf returns field id's bitmap in s, nil when no record of the segment keeps it.
func (b *columnarBlock) heldBitmapOf(s *heldSet, id uint32) *roaring.Bitmap {
	if len(s.ords) == 0 {
		return nil
	}
	ord, ok := heldOrdinal(b.schema, b.native.groups, id)
	if !ok {
		return nil
	}
	return s.of(ord)
}

// heldAt reports whether record k of this block holds field id in its record rather than in the
// columns -- a value the block cannot read. Always false for a block that is not part of a
// columnarized segment, and always true when the segment's held set cannot be read: a reader told
// true declines to the record, which is never wrong.
func (b *columnarBlock) heldAt(k int, id uint32) bool {
	s, known, native := b.heldView()
	if !native {
		return false
	}
	if !known {
		return true
	}
	bm := b.heldBitmapOf(s, id)
	return bm != nil && bm.Contains(uint32(b.segBase+k))
}

// heldKnown is heldAt without the benefit of the doubt: true only when the held set is readable and
// says record k holds field id. A caller that SKIPS work on true uses this; a caller that declines on
// true uses heldAt.
func (b *columnarBlock) heldKnown(k int, id uint32) bool {
	s, known, native := b.heldView()
	if !native || !known {
		return false
	}
	bm := b.heldBitmapOf(s, id)
	return bm != nil && bm.Contains(uint32(b.segBase+k))
}

// heldAny reports whether any record of this block holds field id in its record. See heldAt.
func (b *columnarBlock) heldAny(id uint32) bool {
	s, known, native := b.heldView()
	if !native {
		return false
	}
	if !known {
		return true
	}
	bm := b.heldBitmapOf(s, id)
	return bm != nil && bm.CardinalityInRange(uint64(b.segBase), uint64(b.segBase+b.n)) > 0
}

// heldEachOf calls fn with each record of this block known to hold field id, ascending, until fn
// returns false. known is false when the held set cannot be read, and then fn is never called.
func (b *columnarBlock) heldEachOf(id uint32, fn func(k int) bool) (known bool) {
	s, known, native := b.heldView()
	if !native || !known {
		return false
	}
	bm := b.heldBitmapOf(s, id)
	if bm == nil {
		return true
	}
	for k := 0; k < b.n; k++ {
		if bm.Contains(uint32(b.segBase+k)) && !fn(k) {
			break
		}
	}
	return true
}

// bindNative ties a columnarized segment's blocks to it, so a block can ask which of its cells the
// records still hold. Called once when the payload is published.
func (cs *colSegment) bindNative(c *Collection, seg *segment) {
	cs.owner, cs.arena = c, seg
	cs.heldIdx = &heldIndex{}
	base := 0
	for _, b := range cs.blocks {
		b.native, b.segBase = cs, base
		base += b.n
	}
}

// setHeldSet installs s as cs's held section, serialized, and marks the payload as carrying it.
func (cs *colSegment) setHeldSet(s heldSet) bool {
	sec, err := marshalHeldSection(s)
	if err != nil {
		return false
	}
	cs.heldBitmaps, cs.heldSec, cs.heldSecBytes = true, sec, uint32(4+len(sec))
	return true
}

// attachHeldSections records which of cs's records keep which schema field in bodies -- the remnants as
// they will be stored, indexed by segment record, before any remnant dictionary rewrites them -- as cs's
// held section. The names are resolved as scanHeld resolves them, against the records' key space d.
// False, with nothing attached, when a name does not resolve or the bodies do not walk: the segment is
// then written without the section, and its readers learn the set from the records, which refuse in
// exactly the same way.
func (c *Collection) attachHeldSections(cs *colSegment, bodies [][]byte, d *segDictHandle) bool {
	if c.intern == nil || c.heldBitmapsOff.Load() {
		return false
	}
	base := cs.schema()
	if base == nil {
		return false
	}
	total := 0
	for _, blk := range cs.blocks {
		total += blk.n
	}
	if total != len(bodies) {
		return false
	}
	var b heldSetBuilder
	for i, body := range bodies {
		bad := false
		whole := wire.Ad(body).ForEachRaw(func(id uint32, name string, _ []byte) bool {
			gid, ok := c.globalIDOf(d, id, name)
			if !ok {
				bad = true
				return false
			}
			if ord, isField := heldOrdinal(base, cs.groups, gid); isField {
				b.mark(ord, uint32(i))
			}
			return true
		})
		if bad || !whole {
			return false
		}
	}
	return cs.setHeldSet(b.set())
}

// mergeHeldSections gives the merged payload cs the union of its sources' held sets, each moved to where
// its records land in the merged segment. A source whose payload carries a valid section lends its views;
// one without has its set learned from its published segment's remnants (held), the pass its readers
// would otherwise make. srcs and published pair up; nrecs is each source's record count. False when some
// source's set cannot be read: cs is then written without the section.
func mergeHeldSections(cs *colSegment, srcs, published []*colSegment, nrecs []int) (learned int, ok bool) {
	var b heldSetBuilder
	base := uint64(0)
	for i, src := range srcs {
		var s heldSet
		if src.heldBitmaps {
			var good bool
			if s, good = parseHeldSection(src.heldSec, nrecs[i]); !good {
				return 0, false
			}
		} else {
			p := published[i]
			if p == nil {
				return 0, false
			}
			h := p.held()
			if h == nil || !h.ok {
				return 0, false
			}
			s = h.set
			learned++
		}
		for j, ord := range s.ords {
			if b.byOrd == nil {
				b.byOrd = map[int]*roaring.Bitmap{}
			}
			moved := roaring.AddOffset64(s.bms[j], int64(base))
			if cur := b.byOrd[ord]; cur != nil {
				cur.Or(moved)
			} else {
				b.byOrd[ord] = moved
			}
		}
		base += uint64(nrecs[i])
	}
	if base > 1<<32 {
		return 0, false
	}
	return learned, cs.setHeldSet(b.set())
}
