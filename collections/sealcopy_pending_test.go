package collections

import (
	"fmt"
	"strings"
	"testing"
)

// Until a seal migration certifies the store clean, the paths that copy stored records forward seal a
// value the policy names in each record they copy, instead of carrying it into another segment unsealed.
// Once the store is certified they copy as they always have.

// commitSeqOf returns shard 0's commit sequence.
func commitSeqOf(c *Collection) uint64 {
	sh := c.shards[0]
	sh.mu.RLock()
	defer sh.mu.RUnlock()
	return sh.commitSeq
}

// unsealedRecordsSince counts the records committed after seq0 that hold a value the policy seals
// stored unsealed.
func unsealedRecordsSince(c *Collection, seq0 uint64) int {
	n := 0
	for _, sh := range c.shards {
		sh.mu.RLock()
		for _, sg := range sh.segs {
			if sg == nil || sg.used == 0 {
				continue
			}
			var buf []byte
			for off := uint32(0); off < uint32(sg.used); {
				tl := recTotalLen(sg.data, off)
				if tl == 0 {
					break
				}
				if !recIsMarker(sg.data, off) && recSeq(sg.data, off) > seq0 {
					if w, err := c.recordWireIn(sg, sg.data, off, buf[:0]); err == nil {
						buf = w
						if c.recordHasUnsealedValue(sg.dict.Load(), w) {
							n++
						}
					}
				}
				off += tl
			}
		}
		sh.mu.RUnlock()
	}
	return n
}

// checkClaimIDs fails the test unless every key k.0..k.n-1 reads back with its own ClaimId.
func checkClaimIDs(t *testing.T, c *Collection, marker string, n int) {
	t.Helper()
	for i := 0; i < n; i++ {
		ad, ok := c.Get([]byte(fmt.Sprintf("k.%d", i)))
		if !ok {
			t.Fatalf("k.%d missing", i)
		}
		if s, _ := ad.EvaluateAttr("ClaimId").StringValue(); s != fmt.Sprintf("%s-%d", marker, i) {
			t.Fatalf("k.%d ClaimId = %q", i, s)
		}
	}
}

func TestCollapseAndCompactionSealWhileMigrationPending(t *testing.T) {
	if !mmapSupported {
		t.Skip("persistence is unix-only")
	}
	dir := t.TempDir()
	const marker = "UnsealedClaimCopyMarker"
	const n = 150
	opts := writeUnsealedStore(t, dir, marker, n, 8)
	c, err := Open(opts)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.Close() }()
	if !c.sealCopyPending() {
		t.Fatal("a store reopened with a key over unsealed values should not be certified clean")
	}
	seq0 := commitSeqOf(c)
	// Patch only the even keys, so every odd key's current record is still the one written unsealed
	// when compaction copies it. The patches roll the active segment, so the seal-time collapse runs
	// among them; the explicit collapse after takes what is left.
	sealed0 := sealedOnCopy.Load()
	for r := 0; r < 3; r++ {
		for i := 0; i < n; i += 2 {
			patchOnly(t, c, fmt.Sprintf("k.%d", i), 2+r, strings.Repeat("r", 100+r))
		}
	}
	c.collapseLiveChains(true)
	if sealedOnCopy.Load() == sealed0 {
		t.Error("the collapse sealed no chain on copy, though every base holds an unsealed ClaimId")
	}
	if got := unsealedRecordsSince(c, seq0); got != 0 {
		t.Errorf("%d records written since the reopen hold an unsealed value", got)
	}
	checkClaimIDs(t, c, marker, n)

	sealed0 = sealedOnCopy.Load()
	ast0 := internViaAST.Load()
	c.Compact()
	if sealedOnCopy.Load() == sealed0 || internViaAST.Load() == ast0 {
		t.Error("compaction sealed no record on copy")
	}
	if segs := unsealedSegments(c); len(segs) > 0 {
		t.Errorf("after compaction, values left unsealed in %v", segs)
	}
	checkClaimIDs(t, c, marker, n)
	if err = c.Close(); err != nil {
		t.Fatal(err)
	}
	if hits := diskBytesContaining(t, dir, marker); len(hits) > 0 {
		t.Errorf("unsealed bytes on disk after collapse and compaction: %v", hits)
	}
	c, err = Open(opts)
	if err != nil {
		t.Fatal(err)
	}
	checkClaimIDs(t, c, marker, n)
}

func TestKeylessPatchSealsWhileMigrationPending(t *testing.T) {
	if !mmapSupported {
		t.Skip("persistence is unix-only")
	}
	dir := t.TempDir()
	const marker = "UnsealedClaimKeylessMarker"
	const n = 40
	opts := writeUnsealedStore(t, dir, marker, n, 0) // no deltas: every patch writes the whole record
	c, err := Open(opts)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.Close() }()
	if !c.sealCopyPending() {
		t.Fatal("a store reopened with a key over unsealed values should not be certified clean")
	}
	seq0 := commitSeqOf(c)
	sealed0 := sealedOnCopy.Load()
	for i := 0; i < n; i++ {
		tx := c.BeginRedacted()
		tx.PatchAttrs([]byte(fmt.Sprintf("k.%d", i)), mustAd(t, `[JobStatus=5]`), nil)
		if r := tx.Commit(); len(r.Conflicts) > 0 || len(r.Unapplied) > 0 {
			t.Fatalf("k.%d: %+v", i, r)
		}
	}
	if sealedOnCopy.Load()-sealed0 < n {
		t.Errorf("sealed %d records on copy, want at least %d", sealedOnCopy.Load()-sealed0, n)
	}
	if got := unsealedRecordsSince(c, seq0); got != 0 {
		t.Errorf("%d records written by the keyless patches hold an unsealed value", got)
	}
	checkClaimIDs(t, c, marker, n)
	for i := 0; i < n; i++ {
		ad, _ := c.Get([]byte(fmt.Sprintf("k.%d", i)))
		if v, _ := ad.EvaluateAttr("JobStatus").IntValue(); v != 5 {
			t.Fatalf("k.%d JobStatus = %d", i, v)
		}
	}
}

// On a store certified clean the copy paths check nothing: the collapse splices and compaction
// re-interns at the wire level.
func TestCopyPathsUnchangedOnACleanStore(t *testing.T) {
	if !mmapSupported {
		t.Skip("persistence is unix-only")
	}
	_, key := deriveDataKey(t)
	c, err := Open(Options{Shards: 1, Dir: t.TempDir(), SegmentSize: 1 << 16, DeltaMax: 8, DataKey: key})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.Close() }()
	if c.sealCopyPending() {
		t.Fatal("a store that opened empty should be certified clean")
	}
	const n = 150
	for i := 0; i < n; i++ {
		// Half the ads hold a sealed ClaimId, half nothing the policy seals.
		src := fmt.Sprintf(`[ClusterId=%d; Owner="u"; JobStatus=1; Pad=%q]`, i, strings.Repeat("p", 200))
		if i%2 == 0 {
			src = fmt.Sprintf(`[ClusterId=%d; Owner="u"; JobStatus=1; ClaimId="c-%d"; Pad=%q]`, i, i, strings.Repeat("p", 200))
		}
		if err := c.Put([]byte(fmt.Sprintf("k.%d", i)), mustAd(t, src)); err != nil {
			t.Fatal(err)
		}
	}
	for i := 0; i < n; i++ {
		patchOnly(t, c, fmt.Sprintf("k.%d", i), 2, "x")
	}
	sealed0, splice0 := sealedOnCopy.Load(), spliceMerges.Load()
	c.collapseLiveChains(true)
	if spliceMerges.Load() == splice0 {
		t.Error("the collapse did not splice on a clean store")
	}
	wire0 := internViaWire.Load()
	c.Compact()
	if internViaWire.Load() == wire0 {
		t.Error("compaction did not re-intern at the wire level on a clean store")
	}
	if sealedOnCopy.Load() != sealed0 {
		t.Errorf("a copy path sealed %d records on a clean store", sealedOnCopy.Load()-sealed0)
	}
	if segs := unsealedSegments(c); len(segs) > 0 {
		t.Errorf("values left unsealed in %v", segs)
	}
}
