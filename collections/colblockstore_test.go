package collections

import (
	"bytes"
	"fmt"
	"reflect"
	"testing"
	"unsafe"
)

// streamsOf copies every stream of b, for comparing a block before and after a change.
func streamsOf(b *columnarBlock) [][]byte {
	var out [][]byte
	for _, sp := range b.spans() {
		out = append(out, bytes.Clone(b.bytesOf(*sp)))
	}
	return out
}

// TestColStoreParseAliases: a parsed block's streams are spans of the buffer it was read from, shared by
// every block of the parse, and no stream is copied.
func TestColStoreParseAliases(t *testing.T) {
	c := New(Options{Shards: 1})
	defer c.Close()
	cs := metaHeapSegment(t, c, 4, 16)
	blob := marshalColPayload(cs, c.intern.Name)
	got, err := unmarshalColPayload(blob, identityCodec{}, c.intern.Intern)
	if err != nil {
		t.Fatal(err)
	}
	st := got.blocks[0].store
	for bi, b := range got.blocks {
		if b.store != st || b.store.owner != nil {
			t.Fatalf("block %d does not share the parse's store", bi)
		}
		for si, want := range streamsOf(cs.blocks[bi]) {
			p := b.bytesOf(*b.spans()[si])
			if !bytes.Equal(p, want) {
				t.Fatalf("block %d stream %d differs from the encoded block", bi, si)
			}
			if len(p) > 0 {
				if _, ok := (&colStore{base: blob}).spanOf(p); !ok {
					t.Fatalf("block %d stream %d does not alias the payload", bi, si)
				}
				if cap(p) != len(p) {
					t.Fatalf("block %d stream %d can be appended into the next stream", bi, si)
				}
			}
		}
	}
}

// TestColStoreWriteDetaches: writing a stream of a parsed block leaves the shared buffer and every other
// block untouched; the written block moves its streams into a store of its own.
func TestColStoreWriteDetaches(t *testing.T) {
	c := New(Options{Shards: 1})
	defer c.Close()
	cs := metaHeapSegment(t, c, 3, 16)
	blob := marshalColPayload(cs, c.intern.Name)
	orig := bytes.Clone(blob)
	got, err := unmarshalColPayload(blob, identityCodec{}, c.intern.Intern)
	if err != nil {
		t.Fatal(err)
	}
	b0, b1 := got.blocks[0], got.blocks[1]
	before0, before1 := streamsOf(b0), streamsOf(b1)
	b0.setBytes(&b0.coldCompS, []byte("a replacement stream"))
	if !bytes.Equal(blob, orig) {
		t.Fatal("a setter wrote into the shared buffer")
	}
	if b0.store == b1.store || b0.store.owner != b0 {
		t.Fatal("the written block still indexes the shared store")
	}
	// Only the rewritten stream was copied: the rest still alias the shared buffer.
	if len(b0.store.tail) != len("a replacement stream") || unsafe.SliceData(b0.store.base) != unsafe.SliceData(b1.store.base) {
		t.Fatalf("detaching copied %d bytes to rewrite %d, or left the shared base", len(b0.store.tail), len("a replacement stream"))
	}
	if !reflect.DeepEqual(streamsOf(b1), before1) {
		t.Fatal("writing one block changed another")
	}
	after0 := streamsOf(b0)
	for si := range after0 {
		want := before0[si]
		if b0.spans()[si] == &b0.coldCompS {
			want = []byte("a replacement stream")
		}
		if !bytes.Equal(after0[si], want) {
			t.Fatalf("stream %d of the written block is %q, want %q", si, after0[si], want)
		}
	}
}

// TestColStoreCopyDoesNotShareWrites: a copy of a block still points at the original's private store, and
// writing the copy must not append to it -- the store belongs to the block that made it.
func TestColStoreCopyDoesNotShareWrites(t *testing.T) {
	c := New(Options{Shards: 1})
	defer c.Close()
	orig := metaHeapSegment(t, c, 1, 16).blocks[0]
	if orig.store.owner != orig {
		t.Fatal("an encoded block does not own its store")
	}
	storeLen, before := len(orig.store.tail), streamsOf(orig)
	cp := cloneColumnarBlock(orig)
	cp.setBytes(&cp.coldOffS, bytes.Repeat([]byte{7}, 64))
	if len(orig.store.tail) != storeLen || !reflect.DeepEqual(streamsOf(orig), before) {
		t.Fatal("writing a copy changed the original's store")
	}
	if cp.store == orig.store {
		t.Fatal("the copy kept writing into the original's store")
	}
}

// TestColStoreSpanOf covers the bounds a span must fall inside to alias rather than copy.
func TestColStoreSpanOf(t *testing.T) {
	buf := make([]byte, 64)
	tail := make([]byte, 8, 16)
	st := &colStore{base: buf[8:40], tail: tail[:7]}
	for _, tc := range []struct {
		name string
		p    []byte
		ok   bool
		want colSpan
	}{
		{"empty", nil, true, colSpan{}},
		{"inside", buf[10:20], true, colSpan{off: 2, n: 10}},
		{"whole", buf[8:40], true, colSpan{off: 0, n: 32}},
		{"before", buf[0:10], false, colSpan{}},
		{"overruns the end", buf[30:41], false, colSpan{}},
		{"past the end", buf[40:50], false, colSpan{}},
		{"elsewhere", make([]byte, 4), false, colSpan{}},
		{"in the tail", tail[2:6], true, colSpan{off: 34, n: 4}},
		{"overruns the tail", tail[6:], false, colSpan{}},
	} {
		got, ok := st.spanOf(tc.p)
		if ok != tc.ok || got != tc.want {
			t.Errorf("%s: spanOf = %+v, %v; want %+v, %v", tc.name, got, ok, tc.want, tc.ok)
		}
	}
}

// coldTailSegment is a parsed payload whose blocks have cold tails: every third record's Esc is a string
// with a quote, which does not fit the column.
func coldTailSegment(t *testing.T, c *Collection, nBlocks, perBlock int) *colSegment {
	t.Helper()
	var wires [][]byte
	for i := range nBlocks * perBlock {
		txt := metaHeapAd(i)
		if i%3 == 0 {
			txt += fmt.Sprintf("Esc=\"q\\\"u%d\"\n", i)
		}
		wires = append(wires, mustEncodeAd(c.encodeAd(mustAdOld(t, txt).AST())))
	}
	s := buildAdSchema(wires, adSchemaOpts{Presence: 0.50, Fit: 0.90, Strings: true})
	layout := resolveColLayout(s, hotHalf(s))
	cs := &colSegment{offsB: make([]byte, len(wires)*4)}
	for b := range nBlocks {
		cs.blocks = append(cs.blocks, encodeColumnarBlock(s, encodeRows(s, wires[b*perBlock:(b+1)*perBlock]), layout, identityCodec{}, nil))
	}
	got, err := unmarshalColPayload(marshalColPayload(cs, c.intern.Name), identityCodec{}, c.intern.Intern)
	if err != nil {
		t.Fatal(err)
	}
	return got
}

// TestColStoreRewriteCopiesOnlyTheStream: a merge rekeying a parsed block's cold tail copies the two
// streams it rewrites and nothing else; the other thirteen keep aliasing the payload, as they did when
// every stream was a slice of its own.
func TestColStoreRewriteCopiesOnlyTheStream(t *testing.T) {
	c := New(Options{Shards: 1})
	defer c.Close()
	cs := coldTailSegment(t, c, 4, 16)
	shared := cs.blocks[0].store
	before := make([][][]byte, len(cs.blocks))
	for i, b := range cs.blocks {
		before[i] = streamsOf(b)
	}
	if !rekeyColdTails(cs, func(id uint32) (uint32, bool) { return id, true }) {
		t.Fatal("rekey")
	}
	rewritten := 0
	for bi, b := range cs.blocks {
		if b.store == shared {
			continue
		}
		rewritten++
		if got, want := len(b.store.tail), int(b.coldCompS.n+b.coldOffS.n); got != want {
			t.Errorf("block %d: %d bytes copied to rewrite %d", bi, got, want)
		}
		if unsafe.SliceData(b.store.base) != unsafe.SliceData(shared.base) {
			t.Errorf("block %d no longer aliases the payload", bi)
		}
		for si, p := range streamsOf(b) {
			if sp := b.spans()[si]; sp != &b.coldCompS && sp != &b.coldOffS && !bytes.Equal(p, before[bi][si]) {
				t.Errorf("block %d stream %d changed", bi, si)
			}
		}
	}
	if rewritten == 0 {
		t.Fatal("setup: no block had a cold tail to rekey")
	}
}

// TestComputedTrailerLeavesOtherBlocksBare: a payload carries the computed trailer, listing every block,
// when any block keeps a computed value. A reopened block that keeps none must not get an extension.
func TestComputedTrailerLeavesOtherBlocksBare(t *testing.T) {
	c := New(Options{Shards: 1})
	defer c.Close()
	cs := metaHeapSegmentComputed(t, c, 4, 16, true)
	got, err := unmarshalColPayload(marshalColPayload(cs, c.intern.Name), identityCodec{}, c.intern.Intern)
	if err != nil {
		t.Fatal(err)
	}
	if !got.blocks[0].anyComputed() {
		t.Fatal("the computed cell did not survive the round trip")
	}
	for bi, b := range got.blocks[1:] {
		if b.ext != nil {
			t.Errorf("block %d keeps no computed value but carries an extension: %+v", bi+1, *b.ext)
		}
	}
}

// TestColStoreCopyExtIsCopyOnWrite: a copy of a block shares the original's extension until it writes
// it; the write then goes to an extension of the copy's own.
func TestColStoreCopyExtIsCopyOnWrite(t *testing.T) {
	c := New(Options{Shards: 1})
	defer c.Close()
	orig := metaHeapSegment(t, c, 1, 8).blocks[0]
	orig.xw().listIDs = []uint32{1, 2}
	cp := cloneColumnarBlock(orig)
	cp.xw().listComp = []byte("copy's list")
	cp.xw().listIDs[0] = 9
	if orig.x().listComp != nil || orig.x().listIDs[0] != 1 {
		t.Errorf("writing the copy's extension changed the original's: %+v", orig.x())
	}
	if cp.ext == orig.ext || cp.x().listIDs[0] != 9 {
		t.Error("the copy did not get an extension of its own")
	}
}

// TestColStoreOffsetsStayInTheirSpan: a per-record offset read past the end of its array panics like an
// index out of range rather than reading the stream that follows it in the store -- in a payload the
// cold-tail offsets follow the string offsets after only their count, so an unchecked read returns a
// plausible offset.
func TestColStoreOffsetsStayInTheirSpan(t *testing.T) {
	c := New(Options{Shards: 1})
	defer c.Close()
	b := coldTailSegment(t, c, 1, 16).blocks[0]
	if gap := int(b.coldOffS.off) - int(b.strOffS.off+b.strOffS.n); gap < 0 || gap > 4 {
		t.Fatalf("setup: the cold-tail offsets are %d bytes past the string offsets", gap)
	}
	for name, read := range map[string]func(int) int{"strOffAt": b.strOffAt, "coldOffAt": b.coldOffAt} {
		for _, k := range []int{-1, b.n + 1, b.n + 2} {
			func() {
				defer func() {
					if recover() == nil {
						t.Errorf("%s(%d) of a %d-record block read past its array", name, k, b.n)
					}
				}()
				read(k)
			}()
		}
		if got := read(b.n); got < 0 {
			t.Errorf("%s(%d) = %d", name, b.n, got)
		}
	}
}
