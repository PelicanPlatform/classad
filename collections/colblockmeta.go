package collections

import (
	"encoding/binary"
	"math"
	"slices"
	"sort"
)

// A block's per-field metadata -- numeric zones, string-dictionary descriptors, the exceptional-record
// lists of mixed escape classes -- is held as the FIXED-WIDTH RECORDS it is stored as, not decoded into
// Go slices and maps. A reopened block aliases the payload (the mmap) here, so it costs no heap at all;
// a freshly encoded block holds the same bytes, encoded once at build time, so there is one lookup path.
//
// Decoded, the metadata was most of a large archive's resident heap: ~2.5M blocks of ~36 zone entries
// each (32 B apiece in Go), plus the dictionary descriptors (48 B apiece) and a map per block with a
// mixed field. On disk the same entries are 24 bytes each and already where the payload put them.
//
// A lookup binary-searches the records by their leading idx and decodes the one it lands on.

const (
	// zoneEntrySize is one zone record: idx u32 | min u64 | max u64 | escaped u32.
	zoneEntrySize = 4 + 8 + 8 + 4
	// strDictEntrySize is one dictionary descriptor: idx | codeStart | codeWidth | dictStart | count |
	// noEscape, each a u32.
	strDictEntrySize = 6 * 4
)

// Whether a block's zone and dictionary records are known to be in idx order, which the binary search
// needs. A payload of colPayloadVersionSortedMeta or later promises it for every block, and a block this
// build encodes is sorted by construction. An older payload, or a sidecar section, promises nothing: the
// writer before e88e4684 stored zones in map-iteration order. Such a block checks its own records on its
// first lookup, rather than every block being checked at Open.
//
// The block's meta pointer carries the answer in one word: nil is not yet known, metaSortedMark is
// sorted (use zoneB and strDictB), and anything else is the sorted copy of a block that was not.
const (
	metaUnchecked uint32 = iota // not known; checked on the first lookup
	metaSorted                  // zoneB and strDictB are in idx order
	metaResorted                // they were not; meta holds sorted copies
)

// sortedMeta is the sorted copy of a block's zone and dictionary records, made only for a block whose
// stored records turned out to be out of order.
type sortedMeta struct {
	zones, strDict []byte
}

// metaSortedMark is the meta value of a block whose stored records are in order.
var metaSortedMark = &sortedMeta{}

// markMetaSorted records that b's stored records are in idx order.
func (b *columnarBlock) markMetaSorted() { b.meta.Store(metaSortedMark) }

// metaState reports which of metaUnchecked, metaSorted and metaResorted b is in.
func (b *columnarBlock) metaState() uint32 {
	switch m := b.meta.Load(); m {
	case nil:
		return metaUnchecked
	case metaSortedMark:
		return metaSorted
	}
	return metaResorted
}

// encodeZones lays out zone entries as zone records, in the order given (the encoder's is idx-sorted).
func encodeZones(es []blockZoneEntry) []byte {
	if len(es) == 0 {
		return nil
	}
	b := make([]byte, 0, len(es)*zoneEntrySize)
	for _, e := range es {
		b = appendZoneRecord(b, e)
	}
	return b
}

func appendZoneRecord(b []byte, e blockZoneEntry) []byte {
	b = binary.LittleEndian.AppendUint32(b, uint32(e.idx))
	b = binary.LittleEndian.AppendUint64(b, math.Float64bits(e.Min))
	b = binary.LittleEndian.AppendUint64(b, math.Float64bits(e.Max))
	esc := uint32(0)
	if e.escaped {
		esc = 1
	}
	return binary.LittleEndian.AppendUint32(b, esc)
}

// zoneRecordAt decodes the i'th zone record of zb.
func zoneRecordAt(zb []byte, i int) blockZoneEntry {
	r := zb[i*zoneEntrySize : (i+1)*zoneEntrySize]
	return blockZoneEntry{
		idx: int(binary.LittleEndian.Uint32(r)),
		blockZone: blockZone{
			Min:     math.Float64frombits(binary.LittleEndian.Uint64(r[4:])),
			Max:     math.Float64frombits(binary.LittleEndian.Uint64(r[12:])),
			escaped: binary.LittleEndian.Uint32(r[20:]) != 0,
		},
	}
}

// encodeStrDict lays out dictionary entries as descriptor records, in the order given (sortStrDict's is
// idx-sorted).
func encodeStrDict(es []strDictEntry) []byte {
	if len(es) == 0 {
		return nil
	}
	b := make([]byte, 0, len(es)*strDictEntrySize)
	for _, e := range es {
		b = appendStrDictRecord(b, e)
	}
	return b
}

func appendStrDictRecord(b []byte, e strDictEntry) []byte {
	b = binary.LittleEndian.AppendUint32(b, uint32(e.idx))
	b = binary.LittleEndian.AppendUint32(b, uint32(e.codeStart))
	b = binary.LittleEndian.AppendUint32(b, uint32(e.codeWidth))
	b = binary.LittleEndian.AppendUint32(b, uint32(e.dictStart))
	b = binary.LittleEndian.AppendUint32(b, uint32(e.count))
	ne := uint32(0)
	if e.noEscape {
		ne = 1
	}
	return binary.LittleEndian.AppendUint32(b, ne)
}

// strDictRecordAt decodes the i'th descriptor record of db.
func strDictRecordAt(db []byte, i int) strDictEntry {
	r := db[i*strDictEntrySize : (i+1)*strDictEntrySize]
	return strDictEntry{
		idx: int(binary.LittleEndian.Uint32(r)),
		strDictField: strDictField{
			codeStart: int(binary.LittleEndian.Uint32(r[4:])),
			codeWidth: int(binary.LittleEndian.Uint32(r[8:])),
			dictStart: int(binary.LittleEndian.Uint32(r[12:])),
			count:     int(binary.LittleEndian.Uint32(r[16:])),
			noEscape:  binary.LittleEndian.Uint32(r[20:]) != 0,
		},
	}
}

// recIdx is the leading idx of the i'th record of a table of size-byte records.
func recIdx(tab []byte, size, i int) int {
	return int(binary.LittleEndian.Uint32(tab[i*size:]))
}

// searchRecs binary-searches a table of size-byte records, sorted by their leading idx, for idx.
func searchRecs(tab []byte, size, idx int) (int, bool) {
	n := len(tab) / size
	i := sort.Search(n, func(i int) bool { return recIdx(tab, size, i) >= idx })
	return i, i < n && recIdx(tab, size, i) == idx
}

// recsSorted reports whether a table of size-byte records is in non-decreasing idx order.
//
//nolint:unparam // zone and dictionary records happen to share a width; the width is each table's own
func recsSorted(tab []byte, size int) bool {
	for i := 1; i < len(tab)/size; i++ {
		if recIdx(tab, size, i-1) > recIdx(tab, size, i) {
			return false
		}
	}
	return true
}

// sortedRecs returns a copy of a table of size-byte records, stably sorted by idx.
func sortedRecs(tab []byte, size int) []byte {
	n := len(tab) / size
	order := make([]int, n)
	for i := range order {
		order[i] = i
	}
	sort.SliceStable(order, func(a, b int) bool { return recIdx(tab, size, order[a]) < recIdx(tab, size, order[b]) })
	out := make([]byte, 0, len(tab))
	for _, i := range order {
		out = append(out, tab[i*size:(i+1)*size]...)
	}
	return out
}

// metaTables returns the block's zone and dictionary records in idx order: the stored ones when they
// are known sorted, else the sorted copy, making it on the first call for a block that has not been
// checked.
func (b *columnarBlock) metaTables() (zones, dict []byte) {
	switch m := b.meta.Load(); m {
	case metaSortedMark:
		return b.zoneBytes(), b.strDictBytes()
	case nil:
		return b.checkMetaOrder()
	default:
		return m.zones, m.strDict
	}
}

// checkMetaOrder settles a block of unknown order: sorted, or sorted copies kept for this block only.
// Concurrent first lookups may both do the work; they compute the same answer, and the first one stored
// wins.
func (b *columnarBlock) checkMetaOrder() (zones, dict []byte) {
	m := metaSortedMark
	if !recsSorted(b.zoneBytes(), zoneEntrySize) || !recsSorted(b.strDictBytes(), strDictEntrySize) {
		m = &sortedMeta{zones: sortedRecs(b.zoneBytes(), zoneEntrySize), strDict: sortedRecs(b.strDictBytes(), strDictEntrySize)}
	}
	b.meta.CompareAndSwap(nil, m)
	return b.metaTables()
}

// metaZones and metaDict are metaTables' halves, for a lookup that needs only one: each derives only the
// span it returns.
func (b *columnarBlock) metaZones() []byte {
	switch m := b.meta.Load(); m {
	case metaSortedMark:
		return b.zoneBytes()
	case nil:
		zones, _ := b.checkMetaOrder()
		return zones
	default:
		return m.zones
	}
}

func (b *columnarBlock) metaDict() []byte {
	switch m := b.meta.Load(); m {
	case metaSortedMark:
		return b.strDictBytes()
	case nil:
		_, dict := b.checkMetaOrder()
		return dict
	default:
		return m.strDict
	}
}

// dictOwnsIn reports whether field idx has a dictionary in dict, a block's metaDict -- dictOwns for a
// per-record loop, which takes the table once.
func dictOwnsIn(dict []byte, idx int) bool {
	_, ok := searchRecs(dict, strDictEntrySize, idx)
	return ok
}

// zone returns field idx's numeric zone and whether the block carries one.
func (b *columnarBlock) zone(idx int) (blockZone, bool) {
	zb := b.metaZones()
	if i, ok := searchRecs(zb, zoneEntrySize, idx); ok {
		return zoneRecordAt(zb, i).blockZone, true
	}
	return blockZone{}, false
}

// strDictOf returns field idx's string-dictionary metadata and whether the block has one.
func (b *columnarBlock) strDictOf(idx int) (strDictField, bool) {
	db := b.metaDict()
	if i, ok := searchRecs(db, strDictEntrySize, idx); ok {
		return strDictRecordAt(db, i).strDictField, true
	}
	return strDictField{}, false
}

// zoneCount and strDictCount are how many fields carry a zone or a dictionary in this block.
func (b *columnarBlock) zoneCount() int    { return len(b.zoneBytes()) / zoneEntrySize }
func (b *columnarBlock) strDictCount() int { return len(b.strDictBytes()) / strDictEntrySize }

// zoneEntries and strDictEntries decode every entry, in idx order. For tests and diagnostics; a lookup
// uses zone or strDictOf.
func (b *columnarBlock) zoneEntries() []blockZoneEntry {
	zb, _ := b.metaTables()
	out := make([]blockZoneEntry, 0, len(zb)/zoneEntrySize)
	for i := 0; i < len(zb)/zoneEntrySize; i++ {
		out = append(out, zoneRecordAt(zb, i))
	}
	return out
}

func (b *columnarBlock) strDictEntries() []strDictEntry {
	_, db := b.metaTables()
	out := make([]strDictEntry, 0, len(db)/strDictEntrySize)
	for i := 0; i < len(db)/strDictEntrySize; i++ {
		out = append(out, strDictRecordAt(db, i))
	}
	return out
}

// setZones and setStrDict install encoder-built entries, which are idx-sorted.
func (b *columnarBlock) setZones(es []blockZoneEntry) { b.setBytes(&b.zoneS, encodeZones(es)) }
func (b *columnarBlock) setStrDict(es []strDictEntry) { b.setBytes(&b.strDictS, encodeStrDict(es)) }

// The exceptional-record lists are stored as
//
//	{ idx u32 | cnt u32 | cnt x record u32 }...
//
// one entry per mixed field, each list ascending, and escExcB holds exactly those entries. Variable
// width, so a lookup walks the entries; there is about one mixed field per block (see colescclass.go).

// encodeEscExc lays out the exception lists, in idx order so the bytes are reproducible.
func encodeEscExc(m map[int][]uint32) []byte {
	if len(m) == 0 {
		return nil
	}
	idxs := make([]int, 0, len(m))
	for idx := range m {
		idxs = append(idxs, idx)
	}
	slices.Sort(idxs)
	var b []byte
	for _, idx := range idxs {
		b = binary.LittleEndian.AppendUint32(b, uint32(idx))
		b = binary.LittleEndian.AppendUint32(b, uint32(len(m[idx])))
		for _, k := range m[idx] {
			b = binary.LittleEndian.AppendUint32(b, k)
		}
	}
	return b
}

// escExcCount is how many fields carry an exception list.
func (b *columnarBlock) escExcCount() int {
	n := 0
	b.forEachEscExc(func(int, []byte) bool { n++; return true })
	return n
}

// forEachEscExc calls fn with each mixed field's idx and its packed record list, until fn returns false.
func (b *columnarBlock) forEachEscExc(fn func(idx int, recs []byte) bool) {
	t := b.escExcBytes()
	for len(t) >= 8 {
		idx := int(binary.LittleEndian.Uint32(t))
		end := 8 + 4*int(binary.LittleEndian.Uint32(t[4:]))
		if end > len(t) {
			return // cannot happen for bytes readColBlock admitted
		}
		if !fn(idx, t[8:end]) {
			return
		}
		t = t[end:]
	}
}

// escExcRecsOf returns field idx's exceptional records, packed little-endian u32 ascending, and whether
// the block lists any for it.
func (b *columnarBlock) escExcRecsOf(idx int) (recs []byte, ok bool) {
	b.forEachEscExc(func(i int, r []byte) bool {
		if i == idx {
			recs, ok = r, true
			return false
		}
		return true
	})
	return recs, ok
}

// escExcMap decodes every exception list. For tests and diagnostics.
func (b *columnarBlock) escExcMap() map[int][]uint32 {
	out := map[int][]uint32{}
	b.forEachEscExc(func(idx int, r []byte) bool {
		recs := make([]uint32, len(r)/4)
		for i := range recs {
			recs[i] = binary.LittleEndian.Uint32(r[i*4:])
		}
		out[idx] = recs
		return true
	})
	return out
}

// readBlockMeta reads the n fixed-width records of a block's zone or dictionary table, aliasing the
// cursor's buffer. check validates one record; a table that does not fit, or a record that fails,
// returns ok=false. Nothing is decoded into the heap.
func readBlockMeta(c *cursor, size, maxN int, check func(rec []byte) bool) (tab []byte, ok bool) {
	n := int(c.u32())
	if c.err != nil || n < 0 || n > maxN {
		return nil, false
	}
	if n == 0 {
		return nil, true
	}
	if !c.need(n * size) {
		return nil, false
	}
	tab = c.b[c.i : c.i+n*size : c.i+n*size]
	c.i += n * size
	for i := 0; i < n; i++ {
		if !check(tab[i*size : (i+1)*size]) {
			return nil, false
		}
	}
	return tab, true
}

// readEscExc reads a block's exception lists, aliasing the cursor's buffer, and validates them: no more
// lists than fields, each field in the schema, each record inside the block.
func readEscExc(c *cursor, nFields, nRecs int) (tab []byte, ok bool) {
	nx := int(c.u32())
	if c.err != nil || nx < 0 || nx > nFields {
		return nil, false
	}
	if nx == 0 {
		return nil, true
	}
	start := c.i
	for j := 0; j < nx; j++ {
		idx := int(c.u32())
		cnt := int(c.u32())
		if c.err != nil || idx < 0 || idx >= nFields || cnt < 0 || !c.need(cnt*4) {
			return nil, false
		}
		for r := 0; r < cnt; r++ {
			if int(binary.LittleEndian.Uint32(c.b[c.i+r*4:])) >= nRecs {
				return nil, false // an exceptional record outside the block
			}
		}
		c.i += cnt * 4
	}
	return c.b[start:c.i:c.i], true
}
