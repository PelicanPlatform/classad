package collections

import (
	"encoding/binary"
	"math/bits"
	"slices"
	"sort"
	"sync"
	"sync/atomic"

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
// (colPayloadFlagHeldBitmaps), written when the segment is columnarized, listing per base block which
// records keep which schema field. The writer knows exactly which cells it left in each remnant, so
// recording them costs nothing to compute, and a reader answers from bytes that alias the payload: no
// heap, and no remnant read. A cell outside the set that is escaped and absent from the cold tail
// really is absent.
//
// A payload written before the section existed carries no flag, and its answer comes from the records
// themselves: one pass over the segment's remnants, the first time a reader needs it, noting which
// records hold which schema field (scanHeld), kept in the same compact form the section uses. That
// pass decompresses every remnant of the segment, once per segment per process, which on a
// network-backed archive whose queries visit many segments is the dominant cost of a cold query.
//
// Only schema fields are recorded -- base and group -- so the set is as sparse as the exceptions it
// describes. Group fields are answered on the BASE block, by base record, exactly as the readers ask
// (a group block holds only its members' literals; an expression in a group attribute keeps the record
// out of the group and in the base block's held set). So the section covers group blocks through the
// base block they select from, and a group block carries none of its own.
//
// THE FIELD SPACE. An entry names its field by ORDINAL: the base schema's field index, then each group
// schema's fields in payload order (heldOrdinal). Both are stored by name and in order in the payload,
// so the ordinal means the same field after a reopen renumbers every intern id, and two payloads with
// byte-identical schemas -- which is what a concatenating merge requires -- share the space.
//
// THE ENCODING. A block's entries, ascending by ordinal, one per field at least one of its records
// holds:
//
//	hdr uvarint = gap<<2 | mode       gap: ordinal minus the previous entry's, minus one
//	mode 0 (heldAll)                  every record of the block; no body
//	mode 1 (heldBitmap)               (n+7)/8 bytes, bit k set for record k
//	mode 2 (heldList)                 uvarint c, then the c records holding it, ascending
//	mode 3 (heldExcept)               uvarint c, then the c records NOT holding it, ascending
//
// A list position is one byte in a block of at most 256 records and two in one of at most 65536; a
// larger block uses modes 0 and 1 only. The writer picks the smallest mode (a bitmap on a tie, then a
// list): a block is about sixteen job ads at the 128 KiB budget, where the per-entry header outweighs
// any density argument, and a field held in nearly every record (MemoryUsage) is cheapest as the few
// records that do not hold it. TestHeldSectionEncodingChoice measures the alternatives.
//
// The section itself is a u32 length, then per base block a uvarint length and that many bytes of
// entries; a length of 0 says no block holds any. A block's heldOff points at its length prefix inside the payload, so a lookup walks a
// handful of bytes of the mmap.

// The modes of a held entry.
const (
	heldAll = iota
	heldBitmap
	heldList
	heldExcept
)

// heldPosWidth is the bytes a list position takes in an n-record block, or 0 when the block is too
// large for lists.
func heldPosWidth(n int) int {
	switch {
	case n <= 1<<8:
		return 1
	case n <= 1<<16:
		return 2
	}
	return 0
}

// heldModeSize is the body size of a mode-m entry for c held records of an n-record block (0 < c),
// or -1 when the mode cannot express it.
func heldModeSize(m, n, c int) int {
	switch m {
	case heldAll:
		if c == n {
			return 0
		}
	case heldBitmap:
		return (n + 7) / 8
	case heldList, heldExcept:
		k := c
		if m == heldExcept {
			k = n - c
		}
		w := heldPosWidth(n)
		if w == 0 || k <= 0 || k >= n {
			return -1
		}
		return uvarintLen(uint64(k)) + k*w
	}
	return -1
}

// heldChooseMode is the mode the writer stores c held records of an n-record block in: the smallest,
// a bitmap on a tie and then a list, which read faster than a list and an exception list respectively.
func heldChooseMode(n, c int) int {
	if c == n {
		return heldAll
	}
	best, bestSize := heldBitmap, heldModeSize(heldBitmap, n, c)
	for _, m := range []int{heldList, heldExcept} {
		if sz := heldModeSize(m, n, c); sz >= 0 && sz < bestSize {
			best, bestSize = m, sz
		}
	}
	return best
}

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

// heldMarks collects one block's held cells while it is encoded.
type heldMarks struct {
	n    int
	ords []int
	bits map[int][]byte
}

func (m *heldMarks) reset(n int) {
	m.n = n
	m.ords = m.ords[:0]
	if m.bits == nil {
		m.bits = map[int][]byte{}
	}
	clear(m.bits)
}

// mark notes that record k holds the field at ordinal ord.
func (m *heldMarks) mark(ord, k int) {
	bm, ok := m.bits[ord]
	if !ok {
		bm = make([]byte, (m.n+7)/8)
		m.bits[ord] = bm
		m.ords = append(m.ords, ord)
	}
	setBit(bm, k)
}

// appendEntries appends the block's entries, ascending by ordinal.
func (m *heldMarks) appendEntries(dst []byte) []byte {
	slices.Sort(m.ords)
	prev := -1
	for _, ord := range m.ords {
		dst = appendHeldEntry(dst, ord-prev-1, m.n, m.bits[ord])
		prev = ord
	}
	return dst
}

// appendHeldEntry appends one entry: the field gap ordinals past the previous one, held by the records
// whose bits are set in bm, of an n-record block.
func appendHeldEntry(dst []byte, gap, n int, bm []byte) []byte {
	c := 0
	for _, x := range bm {
		c += bits.OnesCount8(x)
	}
	return appendHeldEntryAs(dst, gap, n, bm, c, heldChooseMode(n, c))
}

// appendHeldEntryAs is appendHeldEntry in a given mode, which must be able to express the c records
// set in bm (heldModeSize is not negative).
func appendHeldEntryAs(dst []byte, gap, n int, bm []byte, c, mode int) []byte {
	dst = binary.AppendUvarint(dst, uint64(gap)<<2|uint64(mode))
	switch mode {
	case heldBitmap:
		dst = append(dst, bm...)
	case heldList, heldExcept:
		want := mode == heldList
		k := c
		if !want {
			k = n - c
		}
		dst = binary.AppendUvarint(dst, uint64(k))
		w := heldPosWidth(n)
		for r := 0; r < n; r++ {
			if testBit(bm, r) != want {
				continue
			}
			if w == 1 {
				dst = append(dst, byte(r))
			} else {
				dst = binary.LittleEndian.AppendUint16(dst, uint16(r))
			}
		}
	}
	return dst
}

// heldNext decodes the entry at the front of ents for an n-record block whose previous entry had
// ordinal prev: its ordinal, mode and body, and the bytes after it. ok is false for bytes that are not
// an entry, which a section readHeldSection admitted never holds.
func heldNext(ents []byte, n, prev int) (ord, mode int, body, rest []byte, ok bool) {
	hdr, m := binary.Uvarint(ents)
	if m <= 0 || hdr>>2 > 1<<30 {
		return 0, 0, nil, nil, false
	}
	ents = ents[m:]
	ord, mode = prev+1+int(hdr>>2), int(hdr&3)
	size := 0
	switch mode {
	case heldBitmap:
		size = (n + 7) / 8
	case heldList, heldExcept:
		c, cm := binary.Uvarint(ents)
		w := heldPosWidth(n)
		if cm <= 0 || w == 0 || c == 0 || c >= uint64(n) {
			return 0, 0, nil, nil, false
		}
		ents = ents[cm:]
		size = int(c) * w
	}
	if size > len(ents) {
		return 0, 0, nil, nil, false
	}
	return ord, mode, ents[:size], ents[size:], true
}

// heldFind returns field ord's entry in a block's entries, if the block holds any cell of it.
func heldFind(ents []byte, n, ord int) (mode int, body []byte, ok bool) {
	prev := -1
	for len(ents) > 0 {
		o, md, b, rest, good := heldNext(ents, n, prev)
		if !good || o > ord {
			return 0, nil, false
		}
		if o == ord {
			return md, b, true
		}
		ents, prev = rest, o
	}
	return 0, nil, false
}

// heldPosIn reports whether record k is among a list body's positions.
func heldPosIn(body []byte, n, k int) bool {
	if heldPosWidth(n) == 1 {
		if k > 0xff {
			return false
		}
		i := sort.Search(len(body), func(i int) bool { return int(body[i]) >= k })
		return i < len(body) && int(body[i]) == k
	}
	m := len(body) / 2
	i := sort.Search(m, func(i int) bool { return int(binary.LittleEndian.Uint16(body[2*i:])) >= k })
	return i < m && int(binary.LittleEndian.Uint16(body[2*i:])) == k
}

// heldHas reports whether an entry of mode m and body covers record k of an n-record block.
func heldHas(m int, body []byte, n, k int) bool {
	switch m {
	case heldAll:
		return true
	case heldBitmap:
		return testBit(body, k)
	case heldList:
		return heldPosIn(body, n, k)
	}
	return !heldPosIn(body, n, k)
}

// heldEach calls fn with each record an entry covers, ascending, until fn returns false.
func heldEach(m int, body []byte, n int, fn func(k int) bool) {
	switch m {
	case heldAll:
		for k := 0; k < n; k++ {
			if !fn(k) {
				return
			}
		}
	case heldBitmap:
		for k := 0; k < n; k++ {
			if testBit(body, k) && !fn(k) {
				return
			}
		}
	default:
		w := heldPosWidth(n)
		pos := func(i int) int {
			if w == 1 {
				return int(body[i])
			}
			return int(binary.LittleEndian.Uint16(body[2*i:]))
		}
		cnt := len(body) / w
		if m == heldList {
			for i := 0; i < cnt; i++ {
				if !fn(pos(i)) {
					return
				}
			}
			return
		}
		i := 0
		for k := 0; k < n; k++ {
			if i < cnt && pos(i) == k {
				i++
				continue
			}
			if !fn(k) {
				return
			}
		}
	}
}

// heldEntriesValid reports whether ents are well-formed entries for an n-record block over a field
// space of nOrd ordinals: ascending ordinals inside the space, bodies inside the bytes, positions
// ascending inside the block, and every entry covering at least one record and not every record unless
// it says so.
func heldEntriesValid(ents []byte, n, nOrd int) bool {
	if n == 0 {
		return len(ents) == 0
	}
	prev := -1
	for len(ents) > 0 {
		ord, mode, body, rest, ok := heldNext(ents, n, prev)
		if !ok || ord >= nOrd {
			return false
		}
		switch mode {
		case heldBitmap:
			c := 0
			for _, x := range body {
				c += bits.OnesCount8(x)
			}
			if c == 0 || (n%8 != 0 && body[len(body)-1]>>(n%8) != 0) {
				return false // nothing held, or a bit past the block's last record
			}
		case heldList, heldExcept:
			w := heldPosWidth(n)
			last := -1
			for i := 0; i < len(body); i += w {
				p := int(body[i])
				if w == 2 {
					p = int(binary.LittleEndian.Uint16(body[i:]))
				}
				if p <= last || p >= n {
					return false
				}
				last = p
			}
		}
		ents, prev = rest, ord
	}
	return true
}

// heldEntries returns the block's held entries as stored, nil when it has none.
func (b *columnarBlock) heldEntries() []byte {
	if b.heldOff == 0 || b.store == nil {
		return nil
	}
	st := b.store
	off := int(b.heldOff - 1)
	var p []byte
	if off >= len(st.base) {
		p = st.tail[off-len(st.base):]
	} else {
		p = st.base[off:]
	}
	l, m := binary.Uvarint(p)
	if m <= 0 || uint64(len(p)-m) < l {
		return nil // cannot happen for a block readHeldSection or setHeld set
	}
	return p[m : m+int(l) : m+int(l)]
}

// setHeld installs the block's held entries: in place when they already lie in its store, with their
// length prefix in front (a parse reading its own payload), else as a copy appended to a store the
// block owns. prefixed is the entries WITH their uvarint length prefix.
func (b *columnarBlock) setHeld(prefixed []byte) {
	l, m := binary.Uvarint(prefixed)
	if m <= 0 || l == 0 {
		b.heldOff = 0
		return
	}
	var sp colSpan
	b.setBytes(&sp, prefixed)
	b.heldOff = sp.off + 1
}

// setHeldEntries is setHeld for entries without their prefix.
func (b *columnarBlock) setHeldEntries(ents []byte) {
	if len(ents) == 0 {
		b.heldOff = 0
		return
	}
	b.setHeld(append(binary.AppendUvarint(nil, uint64(len(ents))), ents...))
}

// appendHeldSection appends cs's held section: a u32 length, then each base block's entries behind
// their uvarint length -- or the length 0 alone when no block holds any, the common case of a table
// whose expressions are not schema fields.
func appendHeldSection(dst []byte, cs *colSegment) []byte {
	at := len(dst)
	dst = appendU32(dst, 0)
	if !slices.ContainsFunc(cs.blocks, func(b *columnarBlock) bool { return b.heldOff != 0 }) {
		return dst
	}
	for _, b := range cs.blocks {
		e := b.heldEntries()
		dst = binary.AppendUvarint(dst, uint64(len(e)))
		dst = append(dst, e...)
	}
	binary.LittleEndian.PutUint32(dst[at:], uint32(len(dst)-at-4))
	return dst
}

// readHeldSection reads a held section at the cursor and points each base block at its entries, which
// alias the cursor's buffer. A section that does not fit the payload is damage (false). One whose
// entries do not validate is skipped whole and the segment reads as one without it -- the held set is
// then learned from the records, which is slower and never wrong.
func readHeldSection(c *cursor, cs *colSegment) bool {
	l := int(c.u32())
	if c.err != nil || l < 0 || !c.need(l) {
		return false
	}
	sec := c.b[c.i : c.i+l : c.i+l]
	c.i += l
	if l == 0 {
		for _, b := range cs.blocks {
			b.heldOff = 0
		}
		cs.heldBitmaps, cs.heldSecBytes = true, 4
		return true
	}
	nOrd := heldOrdinals(cs.schema(), cs.groups)
	pos := 0
	offs := make([]int, len(cs.blocks)+1)
	valid := true
	for bi, b := range cs.blocks {
		offs[bi] = pos
		el, m := binary.Uvarint(sec[pos:])
		if m <= 0 || el > uint64(len(sec)-pos-m) || !heldEntriesValid(sec[pos+m:pos+m+int(el)], b.n, nOrd) {
			valid = false
			break
		}
		pos += m + int(el)
	}
	if !valid || pos != len(sec) {
		for _, b := range cs.blocks {
			b.heldOff = 0
		}
		return true
	}
	offs[len(cs.blocks)] = pos
	for bi, b := range cs.blocks {
		b.setHeld(sec[offs[bi]:offs[bi+1]])
	}
	cs.heldBitmaps = true
	cs.heldSecBytes = uint32(4 + l)
	return true
}

// heldIndex is what a columnarized segment's held cells are learned from its records. For a segment
// whose payload carries no held section, the schema fields' set (scanHeld), kept in the section's form:
// each block's entries, concatenated. For every columnarized segment, the bitmaps of the NON-schema
// attributes vectorized cold-tail loads ask about (attrs), which no held section covers.
type heldIndex struct {
	once  sync.Once
	built atomic.Bool
	ok    bool     // false: the remnants could not be read, so nothing may be assumed absent
	ents  []byte   // every base block's entries, in block order
	bases []uint32 // bases[i] is block i's first segment record (its segBase)
	ends  []uint32 // ends[i] is where block i's entries end in ents

	// uncomputed caches, per (block's first record, field index), how many of the block's held cells
	// of that field have no computed value -- the per-record exception budget (heldValueNode). Kept for
	// every columnarized segment, with a held section or without.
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

// blockEntries returns the entries of the block whose first record is segBase.
func (h *heldIndex) blockEntries(segBase uint32) []byte {
	i := sort.Search(len(h.bases), func(i int) bool { return h.bases[i] >= segBase })
	if i >= len(h.bases) || h.bases[i] != segBase {
		return nil
	}
	lo := uint32(0)
	if i > 0 {
		lo = h.ends[i-1]
	}
	return h.ents[lo:h.ends[i]]
}

// size is the schema fields' learned set's resident bytes beyond its header.
func (h *heldIndex) size() int { return cap(h.ents) + 4*cap(h.bases) + 4*cap(h.ends) }

// heldIndexBuilds counts remnant passes, so a test can see the index is built once per segment, and
// that a segment with a held section never builds one for its schema fields.
var heldIndexBuilds atomic.Int64

// held returns the segment's held-cell index with the schema fields' set learned from its remnants,
// building it on first use. nil for a segment that is not columnarized, whose blocks hold every value
// they describe. A reader asks heldView, which answers from the held section when the payload has one
// and comes here only when it does not.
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
	var s heldScan
	s, h.ok = cs.scanHeldWith(also)
	h.ents, h.bases, h.ends = s.ents, s.bases, s.ends
	h.built.Store(true)
}

// heldScan is scanHeld's result: per base block, the entries a held section would carry.
type heldScan struct {
	ents        []byte
	bases, ends []uint32
}

// scanHeld walks the segment's remnants and records, per base block, which of its records hold which
// schema field, in the held section's encoding.
func (cs *colSegment) scanHeld() (heldScan, bool) { return cs.scanHeldWith(nil) }

// scanHeldWith is scanHeld also handing every visit of the walk to also, when it is not nil.
func (cs *colSegment) scanHeldWith(also func(rec int, gid uint32)) (heldScan, bool) {
	base := cs.schema()
	out := heldScan{bases: make([]uint32, 0, len(cs.blocks)), ends: make([]uint32, 0, len(cs.blocks))}
	var marks heldMarks
	// The walk visits records in order, so the block being filled advances with it; each block is
	// encoded as the walk leaves it, and a block no visit reaches is encoded empty.
	next, lo, hi := 0, 0, 0
	open := func() {
		lo, hi = hi, hi+cs.blocks[next].n
		marks.reset(cs.blocks[next].n)
		next++
	}
	flush := func() {
		out.bases = append(out.bases, uint32(lo))
		out.ents = marks.appendEntries(out.ents)
		out.ends = append(out.ends, uint32(len(out.ents)))
	}
	if len(cs.blocks) > 0 {
		open()
	}
	inBlocks := true
	ok := cs.walkRemnants(func(i int, gid uint32) {
		if also != nil {
			also(i, gid)
		}
		for i >= hi && next < len(cs.blocks) {
			flush()
			open()
		}
		if i < lo || i >= hi {
			inBlocks = false // cannot happen: walkRemnants refuses a row past every block
			return
		}
		if ord, isField := heldOrdinal(base, cs.groups, gid); isField {
			marks.mark(ord, i-lo)
		}
	})
	if !ok || !inBlocks {
		return heldScan{}, false
	}
	if len(cs.blocks) > 0 {
		flush()
		for next < len(cs.blocks) {
			open()
			flush()
		}
	}
	if len(out.ents) == 0 {
		return heldScan{}, true // nothing held anywhere: nothing to keep per block
	}
	out.ents = slices.Clip(out.ents)
	return out, true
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
func (cs *colSegment) heldAttrBits(id uint32, want []uint32) ([]uint64, bool) {
	if cs == nil || cs.arena == nil || cs.heldIdx == nil {
		return nil, true
	}
	h := cs.heldIdx
	h.attrMu.Lock()
	defer h.attrMu.Unlock()
	if ha := h.attrs[id]; ha != nil {
		return ha.bits, ha.ok
	}
	if h.attrs == nil {
		h.attrs = map[uint32]*heldAttr{}
	}
	build := map[uint32][]uint64{}
	words := (cs.offsLen() + 63) / 64
	for i, w := range append([]uint32{id}, want...) {
		if _, built := h.attrs[w]; built || (i > 0 && cs.isSchemaField(w)) {
			continue // a schema field is the held index's, and asked about through heldAt
		}
		build[w] = make([]uint64, words)
	}
	mark := func(i int, gid uint32) {
		if bits, asked := build[gid]; asked {
			bits[i/64] |= 1 << uint(i%64)
		}
	}
	// One pass for both when the schema fields' set is still to learn. The once runs it here or has
	// run it already, in which case this pass is the attributes' alone. Either way the walk and its ok
	// are the ones each would have had on its own.
	shared := false
	if !cs.heldBitmaps {
		h.once.Do(func() {
			shared = true
			cs.buildHeld(h, mark)
		})
	}
	ok := h.ok
	if !shared {
		heldIndexBuilds.Add(1)
		ok = cs.walkRemnants(mark)
	}
	for w, bits := range build {
		h.attrs[w] = &heldAttr{bits: bits, ok: ok}
	}
	ha := h.attrs[id]
	return ha.bits, ha.ok
}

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

// heldView returns what block b says about the cells its records keep: its entries, whether they can
// be trusted (known), and whether b belongs to a columnarized segment at all (native). A payload with
// a held section answers from it; one without, from the segment's remnant scan.
func (b *columnarBlock) heldView() (ents []byte, known, native bool) {
	cs := b.native
	if cs == nil || cs.arena == nil {
		return nil, false, false
	}
	if cs.heldBitmaps {
		return b.heldEntries(), true, true
	}
	h := cs.held()
	if !h.ok {
		return nil, false, true
	}
	return h.blockEntries(b.segBase), true, true
}

// heldEntryOf returns field id's entry in ents, b's held entries.
func (b *columnarBlock) heldEntryOf(ents []byte, id uint32) (mode int, body []byte, ok bool) {
	if len(ents) == 0 {
		return 0, nil, false
	}
	ord, ok := heldOrdinal(b.schema, b.native.groups, id)
	if !ok {
		return 0, nil, false
	}
	return heldFind(ents, b.n, ord)
}

// heldAt reports whether record k of this block holds field id in its record rather than in the
// columns -- a value the block cannot read. Always false for a block that is not part of a
// columnarized segment, and always true when the segment's held set cannot be read: a reader told
// true declines to the record, which is never wrong.
func (b *columnarBlock) heldAt(k int, id uint32) bool {
	ents, known, native := b.heldView()
	if !native {
		return false
	}
	if !known {
		return true
	}
	m, body, ok := b.heldEntryOf(ents, id)
	return ok && heldHas(m, body, b.n, k)
}

// heldKnown is heldAt without the benefit of the doubt: true only when the held set is readable and
// says record k holds field id. A caller that SKIPS work on true uses this; a caller that declines on
// true uses heldAt.
func (b *columnarBlock) heldKnown(k int, id uint32) bool {
	ents, known, native := b.heldView()
	if !native || !known {
		return false
	}
	m, body, ok := b.heldEntryOf(ents, id)
	return ok && heldHas(m, body, b.n, k)
}

// heldAny reports whether any record of this block holds field id in its record. See heldAt.
func (b *columnarBlock) heldAny(id uint32) bool {
	ents, known, native := b.heldView()
	if !native {
		return false
	}
	if !known {
		return true
	}
	_, _, ok := b.heldEntryOf(ents, id)
	return ok
}

// heldEachOf calls fn with each record of this block known to hold field id, ascending, until fn
// returns false. known is false when the held set cannot be read, and then fn is never called.
func (b *columnarBlock) heldEachOf(id uint32, fn func(k int) bool) (known bool) {
	ents, known, native := b.heldView()
	if !native || !known {
		return false
	}
	if m, body, ok := b.heldEntryOf(ents, id); ok {
		heldEach(m, body, b.n, fn)
	}
	return true
}

// bindNative ties a columnarized segment's blocks to it, so a block can ask which of its cells the
// records still hold. Called once when the payload is published.
func (cs *colSegment) bindNative(c *Collection, seg *segment) {
	cs.owner, cs.arena = c, seg
	cs.heldIdx = &heldIndex{}
	base := uint32(0)
	for _, b := range cs.blocks {
		b.native, b.segBase = cs, base
		base += uint32(b.n)
	}
}

// attachHeldSections records, on each base block of cs, which of its records keep which schema field
// in bodies -- the remnants as they will be stored, indexed by segment record, before any remnant
// dictionary rewrites them -- and marks the payload as carrying the section. The names are resolved as
// scanHeld resolves them, against the records' key space d. False, with nothing attached, when a name
// does not resolve or the bodies do not walk: the segment is then written without the section, and its
// readers learn the set from the records, which refuse in exactly the same way.
func (c *Collection) attachHeldSections(cs *colSegment, bodies [][]byte, d *segDictHandle) bool {
	if c.intern == nil || c.heldBitmapsOff.Load() {
		return false
	}
	base := cs.schema()
	if base == nil {
		return false
	}
	per := make([][]byte, len(cs.blocks))
	var marks heldMarks
	i := 0
	for bi, blk := range cs.blocks {
		if i+blk.n > len(bodies) {
			return false
		}
		marks.reset(blk.n)
		for k := 0; k < blk.n; k++ {
			bad := false
			whole := wire.Ad(bodies[i+k]).ForEachRaw(func(id uint32, name string, _ []byte) bool {
				gid, ok := c.globalIDOf(d, id, name)
				if !ok {
					bad = true
					return false
				}
				if ord, isField := heldOrdinal(base, cs.groups, gid); isField {
					marks.mark(ord, k)
				}
				return true
			})
			if bad || !whole {
				return false
			}
		}
		per[bi] = marks.appendEntries(nil)
		i += blk.n
	}
	if i != len(bodies) {
		return false
	}
	for bi, blk := range cs.blocks {
		blk.setHeldEntries(per[bi])
	}
	cs.heldBitmaps = true
	return true
}

// carryHeldSections gives the base blocks of src -- a fresh parse of a published segment's payload,
// about to be concatenated into a merge -- the held entries the segment's records imply, when its
// payload carries none: learned from the published segment's remnants (held), which is the pass a
// reader of it would otherwise make. False when they cannot be read.
func carryHeldSections(src, published *colSegment) bool {
	if src.heldBitmaps {
		return true
	}
	if published == nil || len(published.blocks) != len(src.blocks) {
		return false
	}
	h := published.held()
	if h == nil || !h.ok {
		return false
	}
	if len(h.ents) == 0 {
		for _, b := range src.blocks {
			b.heldOff = 0
		}
		return true
	}
	if len(h.ends) != len(src.blocks) {
		return false
	}
	for bi, b := range src.blocks {
		if published.blocks[bi].n != b.n {
			return false
		}
	}
	lo := uint32(0)
	for bi, b := range src.blocks {
		b.setHeldEntries(h.ents[lo:h.ends[bi]])
		lo = h.ends[bi]
	}
	return true
}
