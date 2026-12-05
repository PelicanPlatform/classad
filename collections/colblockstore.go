package collections

import (
	"encoding/binary"
	"fmt"
	"unsafe"
)

// A block's byte streams are SPANS of one byte store rather than slice headers of their own.
//
// A reopened block's streams all alias the payload (or sidecar section) it was read from, so they are
// all windows of the same buffer. A slice header is 24 bytes; an offset and a length into a buffer the
// block already references are 8. Over the fifteen streams a block carries that is most of the block
// struct, and a large archive keeps millions of blocks resident.
//
// The store of a reopened block is SHARED by every block parsed from the same buffer, and never written:
// it may be the mmap. A block built in memory, or one a merge rewrites, owns a private store instead,
// which a setter appends to. Writing a stream of a block that does not own its store -- a shared one, or
// one a copy of the block still points at -- first moves that block's streams into a store of its own
// (detach), so bytes another block reads are never touched.

// colSpan locates one stream in a block's store.
type colSpan struct{ off, n uint32 }

// colStore is the buffer a block's spans index.
type colStore struct {
	b []byte
	// owner is the one block a setter may append to this store for; nil for a shared store, which
	// other blocks index or which aliases read-only bytes.
	owner *columnarBlock
}

// newSharedStore is the store for blocks parsed from buf, which is never written through it. The cap is
// clipped so nothing could append into the bytes past it.
func newSharedStore(buf []byte) *colStore {
	return &colStore{b: buf[:len(buf):len(buf)]}
}

// spanOf reports where p lies in the store, if it lies wholly inside it. An empty p is the empty span.
func (st *colStore) spanOf(p []byte) (colSpan, bool) {
	if len(p) == 0 {
		return colSpan{}, true
	}
	if st == nil || len(st.b) == 0 {
		return colSpan{}, false
	}
	base := uintptr(unsafe.Pointer(unsafe.SliceData(st.b)))
	ptr := uintptr(unsafe.Pointer(unsafe.SliceData(p)))
	if ptr < base {
		return colSpan{}, false
	}
	off := ptr - base
	if off > uintptr(len(st.b)) || uintptr(len(p)) > uintptr(len(st.b))-off || uint64(off)+uint64(len(p)) > 1<<32-1 {
		return colSpan{}, false
	}
	return colSpan{off: uint32(off), n: uint32(len(p))}, true
}

// bytesOf returns span s of the block's store, its capacity clipped to its length so an append to it
// can never run into the next stream.
func (b *columnarBlock) bytesOf(s colSpan) []byte {
	if s.n == 0 {
		return nil
	}
	end := s.off + s.n
	return b.store.b[s.off:end:end]
}

// spans lists every span field of the block, for the operations that walk them all.
func (b *columnarBlock) spans() [15]*colSpan {
	return [15]*colSpan{&b.bitsS, &b.hotColS, &b.coldNumCompS, &b.strCompS, &b.coldCompS, &b.strOffS, &b.coldOffS,
		&b.strDictS, &b.strDictCompS, &b.strCodeCompS, &b.zoneS, &b.escClassS, &b.escExcS, &b.escAbsentS, &b.remDictCompS}
}

// setBytes points span sp at p: in place when p already lies in the block's store (a parse reading its
// own buffer), else as a copy appended to a store the block owns.
func (b *columnarBlock) setBytes(sp *colSpan, p []byte) {
	if s, ok := b.store.spanOf(p); ok {
		*sp = s
		return
	}
	if b.store == nil || b.store.owner != b {
		b.detach(len(p))
	}
	if uint64(len(b.store.b))+uint64(len(p)) > 1<<32-1 {
		panic("collections: a columnar block's streams exceed 4 GiB")
	}
	*sp = colSpan{off: uint32(len(b.store.b)), n: uint32(len(p))}
	b.store.b = append(b.store.b, p...)
}

// detach gives the block a private store holding its current streams, with room for extra more bytes.
func (b *columnarBlock) detach(extra int) {
	sps := b.spans()
	total := extra
	for _, sp := range sps {
		total += int(sp.n)
	}
	st := &colStore{b: make([]byte, 0, total), owner: b}
	for _, sp := range sps {
		p := b.bytesOf(*sp)
		*sp = colSpan{off: uint32(len(st.b)), n: uint32(len(p))}
		st.b = append(st.b, p...)
	}
	b.store = st
}

// setStreams installs a freshly built block's streams in one private store sized for exactly them, so an
// encoded block holds one allocation for its bytes rather than one per stream.
func (b *columnarBlock) setStreams(pairs ...streamInit) {
	total := 0
	for _, p := range pairs {
		total += len(p.b)
	}
	b.store = &colStore{b: make([]byte, 0, total), owner: b}
	for _, p := range pairs {
		b.setBytes(p.sp, p.b)
	}
}

// streamInit is one stream for setStreams.
type streamInit struct {
	sp *colSpan
	b  []byte
}

// The streams, read. Each is a window of the store; a caller in a per-record loop takes it once, outside
// the loop.
func (b *columnarBlock) bitsBytes() []byte        { return b.bytesOf(b.bitsS) }
func (b *columnarBlock) hotColBytes() []byte      { return b.bytesOf(b.hotColS) }
func (b *columnarBlock) coldNumCompBytes() []byte { return b.bytesOf(b.coldNumCompS) }
func (b *columnarBlock) strCompBytes() []byte     { return b.bytesOf(b.strCompS) }
func (b *columnarBlock) coldCompBytes() []byte    { return b.bytesOf(b.coldCompS) }
func (b *columnarBlock) strOffBytes() []byte      { return b.bytesOf(b.strOffS) }
func (b *columnarBlock) coldOffBytes() []byte     { return b.bytesOf(b.coldOffS) }
func (b *columnarBlock) strDictBytes() []byte     { return b.bytesOf(b.strDictS) }
func (b *columnarBlock) strDictCompBytes() []byte { return b.bytesOf(b.strDictCompS) }
func (b *columnarBlock) strCodeCompBytes() []byte { return b.bytesOf(b.strCodeCompS) }
func (b *columnarBlock) zoneBytes() []byte        { return b.bytesOf(b.zoneS) }
func (b *columnarBlock) escClassBytes() []byte    { return b.bytesOf(b.escClassS) }
func (b *columnarBlock) escExcBytes() []byte      { return b.bytesOf(b.escExcS) }
func (b *columnarBlock) escAbsentBytes() []byte   { return b.bytesOf(b.escAbsentS) }
func (b *columnarBlock) remDictCompBytes() []byte { return b.bytesOf(b.remDictCompS) }

// stride is the bytes per record of the bits region.
func (b *columnarBlock) stride() int { return b.layout.bitsStride }

// blockExt holds what few blocks carry -- computed cells, list columns, a legacy computed region, the
// cold-tail ids of a block built in memory -- so the common block does not pay for the fields.
type blockExt struct {
	// coldIDs are the attribute ids this block's cold tail holds. A segment with no dictionary has
	// no durable id space of its own, so the section names these instead; see marshalColSegment.
	coldIDs map[uint32]struct{}

	// ccols marks, per field, the escaped cells of a columnarized segment's base block whose slot (or
	// dictionary code) holds the value of the expression the record keeps, computed when the segment was
	// columnarized (see colcomputed.go), sorted by field index. ccBlob is their persisted form, which the
	// bitmaps alias. Both empty for every other block.
	ccols  []computedCol
	ccBlob []byte
	// computed and computedComp are a LEGACY block's computed values, kept beside the column in a
	// compressed region of per-field sections; read, never written (see LEGACY COMPUTED REGIONS).
	computed     []computedEntry
	computedComp []byte

	// listIDs and listNames are the list-valued attributes this block keeps a typed copy of, in the
	// order listComp lays them out, and listComp that copy, compressed (see collist.go). All empty for a
	// block with none, and always for a block that is not a columnarized segment's base block.
	listIDs   []uint32
	listNames []string
	listComp  []byte
	// listMoved is how many of this block's records' list cells live ONLY in listComp: their records hold
	// a placeholder where the list was (collistmove.go), and a read puts the list back. 0 when every list
	// is still in its record, and then listComp is a copy.
	listMoved int
}

// noExt is what x returns for a block with no extension. Read only: writes go through xw.
var noExt blockExt

// x returns the block's extension for reading: the zero extension when it has none.
func (b *columnarBlock) x() *blockExt {
	if b.ext != nil {
		return b.ext
	}
	return &noExt
}

// xw returns the block's extension for writing, making it on first use. Like every other block field,
// it is written only before the block is published.
func (b *columnarBlock) xw() *blockExt {
	if b.ext == nil {
		b.ext = &blockExt{}
	}
	return b.ext
}

// escView is a block's per-record escape bitmaps, taken once ahead of a per-record loop so the loop
// indexes a slice rather than resolving the block's span on every record.
type escView struct {
	bits        []byte
	stride, esc int
}

// escapes returns the block's escape view.
func (b *columnarBlock) escapes() escView {
	return escView{bits: b.bitsBytes(), stride: b.stride(), esc: b.schema.escBytes}
}

// at returns record k's escape bitmap.
func (v escView) at(k int) []byte {
	base := k * v.stride
	return v.bits[base : base+v.esc]
}

// u32At reads the k'th little-endian u32 of span s, panicking like an index out of range when the span
// holds fewer: read per record, so it indexes the store directly rather than slicing the span first.
func (st *colStore) u32At(s colSpan, k int) int {
	i := uint64(k) * 4 // a negative k is out of range too
	if k < 0 || i+4 > uint64(s.n) {
		panic(fmt.Sprintf("collections: offset %d out of range for %d entries", k, s.n/4))
	}
	p := int(s.off) + int(i)
	return int(binary.LittleEndian.Uint32(st.b[p : p+4]))
}
