package collections

import (
	"fmt"
	"slices"
	"testing"

	"github.com/PelicanPlatform/classad/classad"
)

// TestSidecarReleasingWritesTheSamePostings: serializing with the postings released as they are
// written answers every posting an ordinary build holds, releases every posting, and fits the
// size hint, so the buffer is allocated once.
func TestSidecarReleasingWritesTheSamePostings(t *testing.T) {
	a, err := OpenArchive(ArchiveOptions{Dir: t.TempDir(), SegmentSize: 1 << 16,
		CategoricalAttrs: []string{"Owner", "Session", "Host"},
		ValueAttrs:       []string{"Seq", "Time"},
		CompositeAttrs:   [][]string{{"Owner", "Seq"}},
		TextIndexes:      [][]string{{"*"}, {"Msg"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	for i := range 3000 {
		ad, err := classad.Parse(fmt.Sprintf(`[ Owner = %q; Session = "%016x"; Host = "h%d.Example.org"; Seq = %d; Time = %d.5; Msg = "request %d from user%d failed: %x" ]`,
			[]string{"alice", "Bob", "BOB", "carol"}[i%4], uint64(i)*0x9e3779b97f4a7c15, i%17, i, 1700000000+i, i, i%13, i*31))
		if err != nil {
			t.Fatal(err)
		}
		if err := a.Append(ad); err != nil {
			t.Fatal(err)
		}
	}
	if err := a.Flush(); err != nil {
		t.Fatal(err)
	}
	c := a.c
	spec := c.spec.Load()
	checked := 0
	for _, sh := range c.shards {
		sh.mu.RLock()
		segs := slices.Clone(sh.segs)
		act := sh.act
		sh.mu.RUnlock()
		for _, seg := range segs {
			if seg == nil || seg == act || seg.used == 0 {
				continue
			}
			ref := buildSegIndex(c, seg, seg.used, spec)
			si := buildSegIndex(c, seg, seg.used, spec)
			hint := sidecarSizeHint(si)
			got, err := buildSidecarIndexReleasing(si)
			if err != nil {
				t.Fatal(err)
			}
			// Serialization is not byte-deterministic (the bitmap region follows map order), so
			// compare what a reader gets back: every posting of an unreleased build of the same
			// segment, found through the written sidecar.
			sidecarMatches(t, got, ref)
			if len(got) > hint {
				t.Errorf("segment %d: %d bytes overran the size hint %d", seg.id, len(got), hint)
			}
			held := 0
			for _, cp := range si.cat {
				for _, bm := range cp.post {
					if bm != nil {
						held++
					}
				}
				for _, bm := range cp.exact {
					if bm != nil {
						held++
					}
				}
			}
			for _, vp := range si.val {
				for _, bm := range vp.post {
					if bm != nil {
						held++
					}
				}
			}
			for _, cp := range si.comp {
				for _, bm := range cp.post {
					if bm != nil {
						held++
					}
				}
			}
			for _, tp := range si.text {
				for _, bm := range tp.post {
					if bm != nil {
						held++
					}
				}
			}
			if held != 0 {
				t.Errorf("segment %d: %d postings still held after a releasing build", seg.id, held)
			}
			checked++
		}
	}
	if checked == 0 {
		t.Fatal("no sealed segment to check")
	}
}

// sidecarMatches checks that the serialized sidecar b answers every posting of ref.
func sidecarMatches(t *testing.T, b []byte, ref *segIndex) {
	t.Helper()
	if !sidecarCRCValid(b) {
		t.Fatal("sidecar CRC does not verify")
	}
	mm, err := parseMmapSidecar(b)
	if err != nil {
		t.Fatal(err)
	}
	same := func(what string, off uint32, ok bool, want interface{ Equals(o interface{}) bool }) {
		t.Helper()
		if !ok {
			t.Fatalf("%s: not found", what)
		}
		if !want.Equals(mm.bitmapAt(off)) {
			t.Fatalf("%s: posting differs", what)
		}
	}
	if !ref.all.Equals(mm.allBitmap()) {
		t.Fatal("all bitmap differs")
	}
	for id, cp := range ref.cat {
		ao := mm.catDir[id]
		for k, bm := range cp.post {
			off, ok := mm.catFind(ao, k)
			same(fmt.Sprintf("cat %d %q", id, k), off, ok, bm)
		}
		for k, bm := range cp.exact {
			off, ok := mm.catFindExact(ao, k)
			same(fmt.Sprintf("cat exact %d %q", id, k), off, ok, bm)
		}
	}
	for id, vp := range ref.val {
		ao := mm.valDir[id]
		for k, bm := range vp.post {
			off, ok := mm.valFind(ao, k)
			same(fmt.Sprintf("val %d %v", id, k), off, ok, bm)
		}
	}
	for _, cp := range ref.comp {
		var blk uint32
		found := false
		for _, mc := range mm.comps {
			if mc.spec.key == cp.spec.key {
				blk, found = mc.off, true
			}
		}
		if !found {
			t.Fatalf("composite %q missing", cp.spec.key)
		}
		for k, bm := range cp.post {
			off, ok := mm.compFind(blk, k)
			same(fmt.Sprintf("comp %q", k), off, ok, bm)
		}
	}
	for key, tp := range ref.text {
		blk, ok := mm.textBlock(key)
		if !ok {
			t.Fatalf("text block %q missing", key)
		}
		n, _, bmOffBase, _, _ := mm.textBases(blk)
		if int(n) != len(tp.post) {
			t.Fatalf("text %q: %d tokens written, %d built", key, n, len(tp.post))
		}
		for i := 0; i < int(n); i++ {
			tok := string(mm.textTok(blk, i))
			same(fmt.Sprintf("text %q %q", key, tok), le32(mm.data, bmOffBase+4*uint32(i)), tp.post[tok] != nil, tp.post[tok])
		}
	}
}
