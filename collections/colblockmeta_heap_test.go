package collections

import (
	"fmt"
	"runtime"
	"strings"
	"testing"
)

// metaHeapAd is a job-ad-shaped record: 36 numeric attributes (a zone each), low-cardinality strings
// (a dictionary each), and a field that is sometimes missing and sometimes the wrong type (a mixed
// escape class, so an exception list).
func metaHeapAd(i int) string {
	var b strings.Builder
	for f := range 36 {
		fmt.Fprintf(&b, "N%02d=%d\n", f, (i*(f+3))%(1000+f*37))
	}
	for f := range 4 {
		fmt.Fprintf(&b, "S%d=\"v%d\"\n", f, (i+f)%5)
	}
	switch i % 8 {
	case 0: // missing
	case 3:
		b.WriteString("Mixed=\"text\"\n") // out of slot
	default:
		fmt.Fprintf(&b, "Mixed=%d\n", i)
	}
	return b.String()
}

// metaHeapSegment encodes nBlocks blocks of perBlock metaHeapAd records each.
func metaHeapSegment(t *testing.T, c *Collection, nBlocks, perBlock int) *colSegment {
	t.Helper()
	var wires [][]byte
	for i := range nBlocks * perBlock {
		wires = append(wires, mustEncodeAd(c.encodeAd(mustAdOld(t, metaHeapAd(i)).AST())))
	}
	s := buildAdSchema(wires, adSchemaOpts{Presence: 0.50, Fit: 0.90, Strings: true})
	layout := resolveColLayout(s, hotHalf(s))
	cs := &colSegment{offsB: make([]byte, len(wires)*4)}
	for b := range nBlocks {
		rows := encodeRows(s, wires[b*perBlock:(b+1)*perBlock])
		cs.blocks = append(cs.blocks, encodeColumnarBlock(s, rows, layout, identityCodec{}, nil))
	}
	return cs
}

// metaCounts counts the fields of b that answer a zone and a dictionary lookup.
func metaCounts(b *columnarBlock) (zones, dicts int) {
	for idx := range b.schema.fields {
		if _, ok := b.zone(idx); ok {
			zones++
		}
		if _, ok := b.strDictOf(idx); ok {
			dicts++
		}
	}
	return zones, dicts
}

// heapRetainedBy reports the live heap, in bytes, that build's result keeps reachable.
func heapRetainedBy(build func() any) (uint64, any) {
	var m0, m1 runtime.MemStats
	runtime.GC()
	runtime.GC()
	runtime.ReadMemStats(&m0)
	kept := build()
	runtime.GC()
	runtime.ReadMemStats(&m1)
	if m1.HeapAlloc < m0.HeapAlloc {
		return 0, kept
	}
	return m1.HeapAlloc - m0.HeapAlloc, kept
}

// TestColBlockMetaHeapPerBlock measures the Go heap a reopened block keeps resident beyond the bytes it
// is read from, on both paths a block is reopened through: an in-segment payload (unmarshalColPayload,
// what publishColRecord calls) and a sidecar section body (unmarshalColSegment, what publishSidecarRead
// calls). The blobs are built first and held outside the measurement, as the mmap is.
//
// Blocks are job-ad shaped at ~16 records each, the size a production archive seals at. With the zone,
// dictionary and exception tables decoded into Go slices and maps a block kept ~2.5 KB here; aliasing the
// stored records left the block struct itself, ~714 B with a slice header per stream; spans of one shared
// store bring that to ~234 B (see colblockstore.go).
func TestColBlockMetaHeapPerBlock(t *testing.T) {
	c := New(Options{Shards: 1})
	defer c.Close()
	const nBlocks, perBlock = 2000, 16
	cs := metaHeapSegment(t, c, nBlocks, perBlock)
	if z, d := metaCounts(cs.blocks[0]); z < 30 || d == 0 || len(cs.blocks[0].escClassBytes()) == 0 {
		t.Fatalf("fixture blocks carry %d zones and %d dictionaries, want job-ad-shaped metadata", z, d)
	}
	payload := marshalColPayload(cs, c.intern.Name)
	sidecar := marshalColSegment(cs, c.intern.Name)
	cs = nil //nolint:ineffassign,wastedassign // drop the encoded blocks before measuring
	runtime.GC()

	perBlockHeap := map[string]float64{}
	for _, path := range []struct {
		name  string
		parse func() *colSegment
	}{
		{"payload", func() *colSegment {
			got, err := unmarshalColPayload(payload, identityCodec{}, c.intern.Intern)
			if err != nil {
				t.Fatal(err)
			}
			return got
		}},
		{"sidecar", func() *colSegment { return unmarshalColSegment(sidecar, identityCodec{}, c.intern.Intern) }},
	} {
		var got *colSegment
		bytes, kept := heapRetainedBy(func() any {
			got = path.parse()
			return got
		})
		if got == nil || len(got.blocks) != nBlocks {
			t.Fatalf("%s: parsed %v", path.name, got)
		}
		for _, b := range got.blocks {
			if z, d := metaCounts(b); z < 30 || d == 0 {
				t.Fatalf("%s: a reopened block answers %d zones and %d dictionaries", path.name, z, d)
			}
		}
		runtime.KeepAlive(kept)
		perBlockHeap[path.name] = float64(bytes) / nBlocks
		t.Logf("%s: %d blocks of %d records retain %d heap bytes, %.0f per block", path.name, nBlocks, perBlock, bytes, perBlockHeap[path.name])
	}
	// The block struct with its streams as spans is 224 bytes, plus its slot in the segment's block list.
	// A slice header per stream was ~700 B and the decoded tables several times that, so the bound fails if
	// either comes back.
	for name, v := range perBlockHeap {
		if v > 320 {
			t.Errorf("%s: %.0f heap bytes per reopened block, want at most 320", name, v)
		}
	}
}

// TestColBlockMetaHeapPerBlockOpen is the same measurement through Open, for each place a reopened block
// comes from: a columnarized segment's payload, and -- with ColumnarSegmentBudget negative, so segments
// stay whole-record -- the sidecar section. The heap Open retains includes everything else it builds, so
// this is an upper bound per block.
func TestColBlockMetaHeapPerBlockOpen(t *testing.T) {
	if !mmapSupported {
		t.Skip("persistence is unix-only")
	}
	for _, tc := range []struct {
		name   string
		budget int
	}{{"payload", 0}, {"sidecar", -1}} {
		t.Run(tc.name, func(t *testing.T) {
			native, sidecar, bytes := openMetaHeapStore(t, tc.budget)
			if tc.budget < 0 && (native != 0 || sidecar < 1000) || tc.budget >= 0 && native < 1000 {
				t.Fatalf("reopened with %d payload and %d sidecar blocks; not the store this case measures", native, sidecar)
			}
			t.Logf("Open retains %d heap bytes over %d payload + %d sidecar blocks: %.0f per block",
				bytes, native, sidecar, float64(bytes)/float64(native+sidecar))
		})
	}
}

// openMetaHeapStore writes a persistent store of metaHeapAd records, enables the schema scan, closes it,
// and reports the blocks the reopened store published from payloads and from sidecars, and the heap the
// reopen retained.
func openMetaHeapStore(t *testing.T, budget int) (native, sidecar int, bytes uint64) {
	dir := t.TempDir()
	opts := Options{Dir: dir, Shards: 1, SegmentSize: 1 << 20, RowGroupBytes: 1536, RemnantDictionary: -1, RawRecords: -1,
		ColumnarSegmentBudget: budget}
	c, err := Open(opts)
	if err != nil {
		t.Fatal(err)
	}
	const n = 24000
	put := func(lo, hi int) {
		for i := lo; i < hi; i++ {
			if err := c.Put(fmt.Appendf(nil, "%d.0", i), mustAdOld(t, metaHeapAd(i))); err != nil {
				t.Fatal(err)
			}
		}
	}
	// The scan is enabled over a first tranche; the rest seals with it on.
	put(0, n/4)
	if !c.BuildAndEnableSchemaScan(4096, 8) {
		c.Close()
		t.Fatal("schema scan did not enable")
	}
	put(n/4, n)
	if err := c.Close(); err != nil {
		t.Fatal(err)
	}
	c = nil //nolint:ineffassign,wastedassign // the first instance must not be live while Open is measured

	var re *Collection
	bytes, _ = heapRetainedBy(func() any {
		var err error
		if re, err = Open(opts); err != nil {
			t.Fatal(err)
		}
		return re
	})
	t.Cleanup(func() { re.Close() })
	for _, sh := range re.shards {
		for _, seg := range sh.segs {
			if seg == nil {
				continue
			}
			cn := seg.colNative.Load()
			if cn != nil {
				native += len(cn.seg.blocks)
			}
			// A columnarized segment's accelerator is its payload's blocks, not a second copy.
			if cs := seg.colblk.Load(); cs != nil && (cn == nil || cn.seg != cs) {
				sidecar += len(cs.blocks)
			}
		}
	}
	return native, sidecar, bytes
}
