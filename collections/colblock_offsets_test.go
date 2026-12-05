package collections

import (
	"bytes"
	"encoding/binary"
	"errors"
	"testing"
)

// decreasingOffsetsPayload is a valid payload with block 0's string offsets made to run backwards at
// record 1, as damage that keeps every length field intact would leave it. The record CRC is not part of
// a payload blob, so only the parse can catch it.
func decreasingOffsetsPayload(t testing.TB) (good, bad []byte, c *Collection) {
	c = New(Options{Shards: 1})
	var wires [][]byte
	for i := range 32 {
		wires = append(wires, mustEncodeAd(c.encodeAd(mustAdOld(t, metaHeapAd(i)+"Note=\"n"+string(rune('a'+i%26))+"\"\n").AST())))
	}
	s := buildAdSchema(wires, adSchemaOpts{Presence: 0.50, Fit: 0.90, Strings: true})
	layout := resolveColLayout(s, hotHalf(s))
	cs := &colSegment{offsB: make([]byte, len(wires)*4)}
	for b := range 2 {
		cs.blocks = append(cs.blocks, encodeColumnarBlock(s, encodeRows(s, wires[b*16:(b+1)*16]), layout, identityCodec{}, nil))
	}
	good = marshalColPayload(cs, c.intern.Name)
	bad = bytes.Clone(good)
	parsed, err := unmarshalColPayload(bad, identityCodec{}, c.intern.Intern)
	if err != nil {
		t.Fatal(err)
	}
	offs := parsed.blocks[0].strOffBytes() // aliases bad
	if len(offs) < 12 || binary.LittleEndian.Uint32(offs[8:]) == 0 {
		t.Fatal("setup: block 0 has no string offsets to reverse")
	}
	binary.LittleEndian.PutUint32(offs[4:], binary.LittleEndian.Uint32(offs[8:])+1) // offs[1] > offs[2]
	return good, bad, c
}

// TestDecreasingOffsetsAreMalformed: a payload whose per-record offsets run backwards is malformed --
// the segment is marked damaged, as for any payload that does not parse -- rather than published to
// readers that would compute a negative record length and panic.
func TestDecreasingOffsetsAreMalformed(t *testing.T) {
	good, bad, c := decreasingOffsetsPayload(t)
	defer c.Close()
	if _, err := unmarshalColPayload(good, identityCodec{}, c.intern.Intern); err != nil {
		t.Fatalf("the unmodified payload does not parse: %v", err)
	}
	if _, err := unmarshalColPayload(bad, identityCodec{}, c.intern.Intern); !errors.Is(err, errColPayloadMalformed) {
		t.Fatalf("a payload with decreasing offsets read as %v, want errColPayloadMalformed", err)
	}
}

// TestReconstructRejectsBadOffsets: reconstructing a record whose offsets run backwards, or past their
// decompressed region, returns an error rather than panicking on a negative length.
func TestReconstructRejectsBadOffsets(t *testing.T) {
	c := New(Options{Shards: 1})
	defer c.Close()
	b := metaHeapSegment(t, c, 1, 16).blocks[0]
	for name, edit := range map[string]func([]byte){
		"backwards": func(o []byte) { binary.LittleEndian.PutUint32(o[4:], binary.LittleEndian.Uint32(o[8:])+1) },
		"past the region": func(o []byte) {
			binary.LittleEndian.PutUint32(o[len(o)-4:], binary.LittleEndian.Uint32(o[len(o)-4:])+1000)
		},
	} {
		bb := cloneColumnarBlock(b)
		offs := bytes.Clone(bb.strOffBytes())
		edit(offs)
		bb.setBytes(&bb.strOffS, offs)
		for k := range bb.n {
			func() {
				defer func() {
					if r := recover(); r != nil {
						t.Fatalf("%s: reconstruct(%d) panicked: %v", name, k, r)
					}
				}()
				_, _ = bb.reconstruct(k, nil)
			}()
		}
		if _, err := bb.reconstruct(1, nil); !errors.Is(err, errBadColBlock) && name == "backwards" {
			t.Errorf("%s: reconstruct(1) = %v, want errBadColBlock", name, err)
		}
	}
}

// FuzzColPayloadBlockReads parses mutated payload bodies of every version and, for any that parse,
// runs the per-block reads -- offsets, escapes, record reconstruction, zones, dictionaries, numeric
// columns. Nothing a parse admitted may panic.
func FuzzColPayloadBlockReads(f *testing.F) {
	good, bad, c := decreasingOffsetsPayload(f)
	f.Cleanup(func() { c.Close() })
	for _, blob := range [][]byte{good, bad} {
		body, v, err := splitColPayload(blob)
		if err != nil {
			f.Fatal(err)
		}
		f.Add(body, v)
	}
	f.Fuzz(func(t *testing.T, body []byte, v uint32) {
		v %= colPayloadMaxVersion + 1
		cs := unmarshalColSegmentAs(body, identityCodec{}, c.intern.Intern, v)
		if cs == nil {
			return
		}
		visit := func(b *columnarBlock) {
			if b == nil || b.n > 1<<12 {
				return
			}
			for k := 0; k <= b.n; k++ {
				if len(b.strOffBytes()) >= (b.n+1)*4 {
					_ = b.strOffAt(k)
				}
				if len(b.coldOffBytes()) >= (b.n+1)*4 {
					_ = b.coldOffAt(k)
				}
			}
			if len(b.bitsBytes()) < b.n*b.stride() || len(b.strOffBytes()) < (b.n+1)*4 || len(b.coldOffBytes()) < (b.n+1)*4 {
				return // short arrays: u32At's bound panics by design, outside what this target checks
			}
			for k := 0; k < b.n; k++ {
				_ = b.escapeAt(k)
				_, _ = b.reconstruct(k, nil)
			}
			for idx := range b.schema.fields {
				_, _ = b.zone(idx)
				_, _ = b.strDictOf(idx)
				_ = b.escClassOf(idx)
			}
		}
		forEachPayloadBlock(cs, visit)
	})
}
