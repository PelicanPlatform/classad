package collections

import (
	"bytes"
	"encoding/binary"
	"errors"
	"math"
	"math/rand/v2"
	"slices"
	"testing"
)

// metaRef is a block's metadata as the decoded maps the aliased tables replaced: the reference every
// lookup is checked against.
type metaRef struct {
	zones map[int]blockZone
	dicts map[int]strDictField
	exc   map[int][]uint32
}

// randomMeta draws metadata for a block of nRecs records over nFields fields: a random subset of fields
// with a zone, another with a dictionary, another with an exception list.
func randomMeta(r *rand.Rand, nFields, nRecs int) metaRef {
	m := metaRef{zones: map[int]blockZone{}, dicts: map[int]strDictField{}, exc: map[int][]uint32{}}
	vals := []float64{0, -1, 1, math.Inf(1), math.Inf(-1), math.MaxInt64, -math.MaxInt64, 1e-300, 0.5}
	for idx := range nFields {
		if r.IntN(3) != 0 {
			lo, hi := vals[r.IntN(len(vals))], vals[r.IntN(len(vals))]
			if r.IntN(2) == 0 {
				lo, hi = r.NormFloat64()*1e6, r.NormFloat64()*1e6
			}
			m.zones[idx] = blockZone{Min: lo, Max: hi, escaped: r.IntN(4) == 0}
		}
		if r.IntN(4) == 0 {
			m.dicts[idx] = strDictField{codeStart: r.IntN(1 << 20), codeWidth: 1 + r.IntN(2), dictStart: r.IntN(1 << 20),
				count: r.IntN(1 << 16), noEscape: r.IntN(2) == 0}
		}
		if r.IntN(6) == 0 {
			var recs []uint32
			for k := range nRecs {
				if r.IntN(5) == 0 {
					recs = append(recs, uint32(k))
				}
			}
			m.exc[idx] = recs // possibly empty: listed, with no record exceptional
		}
	}
	return m
}

// apply installs m on b the way the encoder would, and marks every field mixed so escapeIsMissing
// consults the lists.
func (m metaRef) apply(b *columnarBlock, nFields int) {
	var zs []blockZoneEntry
	for idx, z := range m.zones {
		zs = append(zs, blockZoneEntry{idx: idx, blockZone: z})
	}
	slices.SortFunc(zs, func(a, b blockZoneEntry) int { return a.idx - b.idx })
	b.setZones(zs)
	b.setStrDict(sortStrDict(m.dicts))
	b.setBytes(&b.escExcS, encodeEscExc(m.exc))
	b.setBytes(&b.escClassS, bytes.Repeat([]byte{escMixedCls}, nFields))
}

// shuffleMeta permutes the zone and dictionary records of a block's tables in place, as a writer that
// iterated a map stored them.
func shuffleMeta(r *rand.Rand, b *columnarBlock) {
	shuffle := func(tab []byte, size int) {
		n := len(tab) / size
		tmp := make([]byte, size)
		r.Shuffle(n, func(i, j int) {
			copy(tmp, tab[i*size:(i+1)*size])
			copy(tab[i*size:(i+1)*size], tab[j*size:(j+1)*size])
			copy(tab[j*size:(j+1)*size], tmp)
		})
	}
	shuffle(b.zoneBytes(), zoneEntrySize)
	shuffle(b.strDictBytes(), strDictEntrySize)
}

// checkMeta compares every lookup on b with m, for every field index and one either side of the schema.
func checkMeta(t *testing.T, what string, b *columnarBlock, m metaRef, nFields int) {
	t.Helper()
	for idx := -1; idx <= nFields; idx++ {
		z, ok := b.zone(idx)
		wz, wok := m.zones[idx]
		if ok != wok || math.Float64bits(z.Min) != math.Float64bits(wz.Min) || math.Float64bits(z.Max) != math.Float64bits(wz.Max) || z.escaped != wz.escaped {
			t.Fatalf("%s: zone(%d) = %v, %v; want %v, %v", what, idx, z, ok, wz, wok)
		}
		d, ok := b.strDictOf(idx)
		wd, wok := m.dicts[idx]
		if ok != wok || d != wd {
			t.Fatalf("%s: strDictOf(%d) = %+v, %v; want %+v, %v", what, idx, d, ok, wd, wok)
		}
		if idx < 0 || idx >= nFields {
			continue
		}
		recs, listed := m.exc[idx]
		for k := range b.n {
			missing, ok := b.escapeIsMissing(idx, k)
			wantMissing := listed && !slices.Contains(recs, uint32(k))
			if ok != listed || missing != wantMissing {
				t.Fatalf("%s: escapeIsMissing(%d, %d) = %v, %v; want %v, %v", what, idx, k, missing, ok, wantMissing, listed)
			}
		}
	}
}

// TestBlockMetaMatchesDecoded: over random blocks, the aliased tables answer every zone, dictionary and
// exception lookup -- present and absent fields alike -- exactly as the decoded maps did, on a freshly
// encoded block, on one read back from a version 5 payload, and on one read from an older payload whose
// records were stored out of order.
func TestBlockMetaMatchesDecoded(t *testing.T) {
	c := New(Options{Shards: 1})
	defer c.Close()
	src := metaHeapSegment(t, c, 1, 16).blocks[0]
	s, layout, nf := src.schema, src.layout, len(src.schema.fields)
	r := rand.New(rand.NewPCG(1, 2))
	for trial := range 300 {
		m := randomMeta(r, nf, src.n)
		b := encodeColumnarBlock(s, nil, layout, identityCodec{}, nil)
		b.n = src.n
		m.apply(b, nf)
		checkMeta(t, "encoded", b, m, nf)

		blob := appendColBlock(nil, b)
		for _, v := range []uint32{colPayloadVersion, colPayloadVersionRaw, colPayloadVersionSortedMeta} {
			rb := readColBlock(&cursor{b: blob}, s, layout, identityCodec{}, v)
			if rb == nil {
				t.Fatalf("trial %d: version %d block does not read back", trial, v)
			}
			checkMeta(t, "read back", rb, m, nf)
		}

		// Out of order, as the writer before e88e4684 could leave them: only an older version may carry
		// it, and the block must sort its own copy.
		unsorted := bytes.Clone(blob)
		ub := readColBlock(&cursor{b: unsorted}, s, layout, identityCodec{}, colPayloadVersionRaw)
		shuffleMeta(r, ub) // the tables alias unsorted, so this rewrites the stored bytes
		rb := readColBlock(&cursor{b: unsorted}, s, layout, identityCodec{}, colPayloadVersionRaw)
		if rb.metaState() != metaUnchecked {
			t.Fatal("an older payload's block was settled before its first lookup")
		}
		checkMeta(t, "unsorted", rb, m, nf)
		if !recsSorted(rb.zoneBytes(), zoneEntrySize) || !recsSorted(rb.strDictBytes(), strDictEntrySize) {
			if rb.metaState() != metaResorted {
				t.Fatalf("trial %d: an out-of-order block answered without its sorted copy", trial)
			}
		}
		// Written again, it is in order whatever it was read as.
		again := readColBlock(&cursor{b: appendColBlock(nil, rb)}, s, layout, identityCodec{}, colPayloadVersionSortedMeta)
		if !recsSorted(again.zoneBytes(), zoneEntrySize) || !recsSorted(again.strDictBytes(), strDictEntrySize) {
			t.Fatal("appendColBlock wrote an out-of-order table")
		}
		checkMeta(t, "rewritten", again, m, nf)
	}
}

// reverseMetaTables reverses the order of b's zone and dictionary records where they lie -- in the
// payload, for a block read from one -- and reports how many tables that changed.
func reverseMetaTables(b *columnarBlock) (reversed int) {
	for _, tab := range []struct {
		b    []byte
		size int
	}{{b.zoneBytes(), zoneEntrySize}, {b.strDictBytes(), strDictEntrySize}} {
		n := len(tab.b) / tab.size
		for i := range n / 2 {
			j := n - 1 - i
			a := bytes.Clone(tab.b[i*tab.size : (i+1)*tab.size])
			copy(tab.b[i*tab.size:], tab.b[j*tab.size:(j+1)*tab.size])
			copy(tab.b[j*tab.size:], a)
		}
		if n > 1 {
			reversed++
		}
	}
	return reversed
}

// TestBlockMetaSortedAtBuild: an encoded block's tables are in idx order, which every payload from
// version 5 on promises without being checked.
func TestBlockMetaSortedAtBuild(t *testing.T) {
	c := New(Options{Shards: 1})
	defer c.Close()
	cs := metaHeapSegment(t, c, 8, 16)
	for _, b := range cs.blocks {
		if b.metaState() != metaSorted || !recsSorted(b.zoneBytes(), zoneEntrySize) || !recsSorted(b.strDictBytes(), strDictEntrySize) {
			t.Fatal("an encoded block's tables are not in idx order")
		}
		if b.zoneCount() < 30 || b.strDictCount() == 0 || b.escExcCount() == 0 {
			t.Fatalf("fixture block carries %d zones, %d dictionaries, %d exception lists", b.zoneCount(), b.strDictCount(), b.escExcCount())
		}
	}
}

// TestBlockMetaVersion4UnsortedPayload: a version 4 payload whose zone and dictionary records are out of
// order -- hand-built, since this build never writes one -- opens and answers every lookup and every read
// as the in-order original does. Each block settles its own order on its first lookup.
func TestBlockMetaVersion4UnsortedPayload(t *testing.T) {
	c := New(Options{Shards: 1})
	defer c.Close()
	cs := metaHeapSegment(t, c, 6, 16)
	blob := marshalColPayloadAs(cs, c.intern.Name, colPayloadVersionRaw)
	// Reverse every block's records where they lie in the payload.
	parsed, err := unmarshalColPayload(blob, identityCodec{}, c.intern.Intern)
	if err != nil {
		t.Fatal(err)
	}
	reversed := 0
	for _, b := range parsed.blocks {
		reversed += reverseMetaTables(b)
	}
	if reversed == 0 {
		t.Fatal("no table had two records to reverse")
	}

	got, err := unmarshalColPayload(blob, identityCodec{}, c.intern.Intern)
	if err != nil || len(got.blocks) != len(cs.blocks) {
		t.Fatalf("the unsorted version 4 payload does not open: %v", err)
	}
	for bi, b := range got.blocks {
		want := cs.blocks[bi]
		if b.metaState() != metaUnchecked {
			t.Fatal("a version 4 block was checked at open")
		}
		if recsSorted(b.zoneBytes(), zoneEntrySize) {
			t.Fatal("setup: the reopened block's zones are in order")
		}
		for idx := -1; idx <= len(b.schema.fields); idx++ {
			z, ok := b.zone(idx)
			wz, wok := want.zone(idx)
			if ok != wok || z != wz {
				t.Fatalf("block %d: zone(%d) = %v, %v; want %v, %v", bi, idx, z, ok, wz, wok)
			}
			d, ok := b.strDictOf(idx)
			wd, wok := want.strDictOf(idx)
			if ok != wok || d != wd {
				t.Fatalf("block %d: strDictOf(%d) = %+v, %v; want %+v, %v", bi, idx, d, ok, wd, wok)
			}
		}
		if b.metaState() != metaResorted {
			t.Fatalf("block %d: state %d after lookups, want the sorted copy", bi, b.metaState())
		}
		// The dictionary decides which strings the positional region holds, so a record reads back
		// right only if every dictionary is found.
		for k := range b.n {
			a, rerr := b.reconstruct(k, nil)
			if rerr != nil {
				t.Fatal(rerr)
			}
			w, rerr := want.reconstruct(k, nil)
			if rerr != nil {
				t.Fatal(rerr)
			}
			if !bytes.Equal(a, w) {
				t.Fatalf("block %d record %d reads differently from the in-order original", bi, k)
			}
		}
	}

	// Re-laid out as the current version, the tables come out in order and promise it.
	v5 := marshalColPayload(got, c.intern.Name)
	if _, v, verr := splitColPayload(v5); verr != nil || v != colPayloadVersionSortedMeta {
		t.Fatalf("rewritten payload version %d, err %v", v, verr)
	}
	back, err := unmarshalColPayload(v5, identityCodec{}, c.intern.Intern)
	if err != nil {
		t.Fatal(err)
	}
	for bi, b := range back.blocks {
		if b.metaState() != metaSorted || !recsSorted(b.zoneBytes(), zoneEntrySize) || !recsSorted(b.strDictBytes(), strDictEntrySize) {
			t.Fatalf("block %d of the version 5 rewrite is not in promised order", bi)
		}
		if b.zoneCount() != cs.blocks[bi].zoneCount() || b.strDictCount() != cs.blocks[bi].strDictCount() {
			t.Fatalf("block %d lost metadata in the rewrite", bi)
		}
	}
}

// TestBlockMetaPayloadVersions: version 5 round-trips with its flags word, a payload marked raw reads
// back marked raw, and an unknown flag is refused like version 6, as something a newer build wrote.
func TestBlockMetaPayloadVersions(t *testing.T) {
	c := New(Options{Shards: 1})
	defer c.Close()
	cs := metaHeapSegment(t, c, 2, 16)
	for _, raw := range []bool{false, true} {
		cs.rawRecords = raw
		blob := marshalColPayload(cs, c.intern.Name)
		if _, v, err := splitColPayload(blob); err != nil || v != colPayloadVersionSortedMeta {
			t.Fatalf("raw=%v: payload version %d, err %v", raw, v, err)
		}
		got, err := unmarshalColPayload(blob, identityCodec{}, c.intern.Intern)
		if err != nil || got.rawRecords != raw || len(got.blocks) != 2 {
			t.Fatalf("raw=%v: round trip %v, err %v", raw, got, err)
		}
		if body, _, _ := splitColPayload(blob); !bytes.Equal(appendColSegmentAs(nil, got, c.intern.Name, colPayloadVersionSortedMeta), body) {
			t.Fatalf("raw=%v: the version 5 body does not re-marshal byte for byte", raw)
		}
	}
	cs.rawRecords = false
	blob := marshalColPayload(cs, c.intern.Name)
	// The flags word is the last thing in this body: nothing follows the list section but it.
	bad := bytes.Clone(blob)
	binary.LittleEndian.PutUint32(bad[len(bad)-4:], 1<<7)
	if _, err := unmarshalColPayload(bad, identityCodec{}, c.intern.Intern); !errors.Is(err, ErrUnsupportedColumnarVersion) {
		t.Fatalf("an unknown payload flag read as %v, want ErrUnsupportedColumnarVersion", err)
	}
	future := bytes.Clone(blob)
	binary.LittleEndian.PutUint32(future[4:], colPayloadVersionSortedMeta+1)
	if _, err := unmarshalColPayload(future, identityCodec{}, c.intern.Intern); !errors.Is(err, ErrUnsupportedColumnarVersion) {
		t.Fatalf("version 6 read as %v, want ErrUnsupportedColumnarVersion", err)
	}
}

// TestBlockMetaConcurrentFirstLookup: an older payload's block settles its order on whichever lookup
// comes first, and concurrent first lookups all answer correctly (run under -race in CI).
func TestBlockMetaConcurrentFirstLookup(t *testing.T) {
	c := New(Options{Shards: 1})
	defer c.Close()
	src := metaHeapSegment(t, c, 1, 16).blocks[0]
	s, layout, nf := src.schema, src.layout, len(src.schema.fields)
	r := rand.New(rand.NewPCG(3, 4))
	m := randomMeta(r, nf, src.n)
	b := encodeColumnarBlock(s, nil, layout, identityCodec{}, nil)
	b.n = src.n
	m.apply(b, nf)
	blob := appendColBlock(nil, b)
	shuffleMeta(r, readColBlock(&cursor{b: blob}, s, layout, identityCodec{}, colPayloadVersionRaw))
	for range 20 {
		rb := readColBlock(&cursor{b: blob}, s, layout, identityCodec{}, colPayloadVersionRaw)
		done := make(chan struct{})
		for range 8 {
			go func() {
				defer func() { done <- struct{}{} }()
				for idx := range nf {
					z, ok := rb.zone(idx)
					wz, wok := m.zones[idx]
					d, dok := rb.strDictOf(idx)
					wd, wdok := m.dicts[idx]
					if ok != wok || (ok && z.escaped != wz.escaped) || dok != wdok || d != wd {
						t.Errorf("field %d answered differently under concurrent first lookups", idx)
						return
					}
				}
			}()
		}
		for range 8 {
			<-done
		}
	}
}
