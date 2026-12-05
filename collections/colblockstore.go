package collections

import (
	"encoding/binary"
	"fmt"
	"maps"
	"slices"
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
// it may be the mmap. A store has two parts, a read-only BASE and an OWNED tail of bytes appended to it,
// which a span addresses as one range: offsets below len(base) are in the base, the rest in the tail. A
// parse's store is all base. A block built in memory owns a store that is all tail.
//
// Writing a stream of a block that does not own its store -- a shared one, or one a copy of the block
// still points at -- first gives the block a store of its own over the SAME base, carrying over only the
// tail (detach). So rewriting one stream of a parsed block copies that stream and nothing else, and
// bytes another block reads are never touched.

// colSpan locates one stream in a block's store.
type colSpan struct{ off, n uint32 }

// colStore is the buffer a block's spans index.
type colStore struct {
	base []byte // read only: never written or appended to through the store
	tail []byte // appended to by setters of owner alone
	// owner is the one block a setter may append to this store's tail for; nil for a shared store.
	owner *columnarBlock
}

// newSharedStore is the store for blocks parsed from buf, which is never written through it.
func newSharedStore(buf []byte) *colStore {
	return &colStore{base: buf[:len(buf):len(buf)]}
}

// within reports where p lies in buf, if wholly inside it.
func within(buf, p []byte) (uint64, bool) {
	if len(buf) == 0 {
		return 0, false
	}
	start := uintptr(unsafe.Pointer(unsafe.SliceData(buf)))
	ptr := uintptr(unsafe.Pointer(unsafe.SliceData(p)))
	if ptr < start {
		return 0, false
	}
	off := ptr - start
	if off > uintptr(len(buf)) || uintptr(len(p)) > uintptr(len(buf))-off {
		return 0, false
	}
	return uint64(off), true
}

// spanOf reports where p lies in the store, if it lies wholly inside its base or its tail. An empty p is
// the empty span.
func (st *colStore) spanOf(p []byte) (colSpan, bool) {
	if len(p) == 0 {
		return colSpan{}, true
	}
	if st == nil {
		return colSpan{}, false
	}
	off, ok := within(st.base, p)
	if !ok {
		if off, ok = within(st.tail, p); !ok {
			return colSpan{}, false
		}
		off += uint64(len(st.base))
	}
	if off+uint64(len(p)) > 1<<32-1 {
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
	st := b.store
	off, end := int(s.off), int(s.off)+int(s.n)
	if off >= len(st.base) {
		off, end = off-len(st.base), end-len(st.base)
		return st.tail[off:end:end]
	}
	return st.base[off:end:end]
}

// spans lists every span field of the block, for the operations that walk them all.
func (b *columnarBlock) spans() [15]*colSpan {
	return [15]*colSpan{&b.bitsS, &b.hotColS, &b.coldNumCompS, &b.strCompS, &b.coldCompS, &b.strOffS, &b.coldOffS,
		&b.strDictS, &b.strDictCompS, &b.strCodeCompS, &b.zoneS, &b.escClassS, &b.escExcS, &b.escAbsentS, &b.remDictCompS}
}

// setBytes points span sp at p: in place when p already lies in the block's store (a parse reading its
// own buffer), else as a copy appended to the tail of a store the block owns.
func (b *columnarBlock) setBytes(sp *colSpan, p []byte) {
	if s, ok := b.store.spanOf(p); ok {
		*sp = s
		return
	}
	if b.store == nil || b.store.owner != b {
		b.detach(len(p))
	}
	st := b.store
	at := uint64(len(st.base)) + uint64(len(st.tail))
	if at+uint64(len(p)) > 1<<32-1 {
		panic("collections: a columnar block's streams exceed 4 GiB")
	}
	*sp = colSpan{off: uint32(at), n: uint32(len(p))}
	st.tail = append(st.tail, p...)
}

// detach gives the block a store of its own over the same base, with a copy of the current tail -- the
// streams earlier setters appended -- and room for extra more bytes. The base is shared, not copied.
func (b *columnarBlock) detach(extra int) {
	st := &colStore{owner: b}
	if old := b.store; old != nil {
		st.base = old.base
		st.tail = append(make([]byte, 0, len(old.tail)+extra), old.tail...)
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
	b.store = &colStore{tail: make([]byte, 0, total), owner: b}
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
	// owner is the block that may write this extension. A copy of a block shares it until its first
	// write, which gives the copy its own (xw).
	owner *columnarBlock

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

// x returns the block's extension for reading, as a VALUE: the zero extension when it has none. A value
// so that a write through it does not compile -- writes go through xw. A per-record path reads b.ext
// directly rather than copying the extension.
func (b *columnarBlock) x() blockExt {
	if b.ext != nil {
		return *b.ext
	}
	return blockExt{}
}

// xw returns the block's extension for writing: made on first use, and copied first when the block does
// not own it (a copy of another block), so a write never reaches another block. Like every other block
// field, it is written only before the block is published.
func (b *columnarBlock) xw() *blockExt {
	switch {
	case b.ext == nil:
		b.ext = &blockExt{owner: b}
	case b.ext.owner != b:
		o := b.ext
		b.ext = &blockExt{
			owner:   b,
			coldIDs: maps.Clone(o.coldIDs),
			ccols:   slices.Clone(o.ccols), ccBlob: slices.Clip(o.ccBlob),
			computed: slices.Clone(o.computed), computedComp: slices.Clip(o.computedComp),
			listIDs: slices.Clone(o.listIDs), listNames: slices.Clone(o.listNames), listComp: slices.Clip(o.listComp),
			listMoved: o.listMoved,
		}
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
	if p >= len(st.base) {
		p -= len(st.base)
		return int(binary.LittleEndian.Uint32(st.tail[p : p+4]))
	}
	return int(binary.LittleEndian.Uint32(st.base[p : p+4]))
}
