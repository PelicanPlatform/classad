package collections

import (
	"bytes"
	"reflect"
	"testing"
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
				if _, ok := (&colStore{b: blob}).spanOf(p); !ok {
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
	storeLen, before := len(orig.store.b), streamsOf(orig)
	cp := cloneColumnarBlock(orig)
	cp.setBytes(&cp.coldOffS, bytes.Repeat([]byte{7}, 64))
	if len(orig.store.b) != storeLen || !reflect.DeepEqual(streamsOf(orig), before) {
		t.Fatal("writing a copy changed the original's store")
	}
	if cp.store == orig.store {
		t.Fatal("the copy kept writing into the original's store")
	}
}

// TestColStoreSpanOf covers the bounds a span must fall inside to alias rather than copy.
func TestColStoreSpanOf(t *testing.T) {
	buf := make([]byte, 64)
	st := &colStore{b: buf[8:40]}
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
	} {
		got, ok := st.spanOf(tc.p)
		if ok != tc.ok || got != tc.want {
			t.Errorf("%s: spanOf = %+v, %v; want %+v, %v", tc.name, got, ok, tc.want, tc.ok)
		}
	}
}
