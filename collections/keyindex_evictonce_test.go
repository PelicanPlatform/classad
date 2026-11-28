package collections

import (
	"fmt"
	"testing"

	"github.com/PelicanPlatform/classad/collections/wire"
)

// keyEvictWalks sums the shards' evictSegKeys walks.
func keyEvictWalks(c *Collection) int {
	n := 0
	for _, sh := range c.shards {
		sh.mu.RLock()
		n += sh.keyEvictWalks
		sh.mu.RUnlock()
	}
	return n
}

// keyIndexedSegments counts the sealed segments carrying a key index.
func keyIndexedSegments(c *Collection) int {
	n := 0
	for _, sh := range c.shards {
		sh.mu.RLock()
		for _, seg := range sh.segs {
			if seg != nil && seg.keyIdx.Load() != nil {
				n++
			}
		}
		sh.mu.RUnlock()
	}
	return n
}

// TestArchiveSealEvictsEachSegmentOnce: an archive with segment indexes reindexes at every seal,
// and the reindex evicts sealed segments' keys from the directory under the shard's write lock.
// Each sealed segment is walked once, not once per later seal: re-walking every sealed segment
// made a seal cost O(all sealed records), which on a hub with thousands of segments held the
// write lock for minutes.
func TestArchiveSealEvictsEachSegmentOnce(t *testing.T) {
	a, err := CreateArchive(ArchiveOptions{Dir: t.TempDir(), SegmentSize: 1 << 12, CategoricalAttrs: []string{"Owner"}})
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	const n = 4000
	for i := range n {
		appendWire(t, a, inlineAd([]rawAttr{
			{"N", wire.AppendIntNode(nil, int64(i))},
			{"Owner", wire.AppendStringNode(nil, fmt.Sprintf("u%d", i%7))},
		}))
	}
	sealed := keyIndexedSegments(a.c)
	if sealed < 20 {
		t.Fatalf("%d key-indexed segments; the test needs many seals", sealed)
	}
	walks := keyEvictWalks(a.c)
	if walks > sealed {
		t.Errorf("%d key-eviction walks for %d sealed segments: segments were re-walked at later seals", walks, sealed)
	}
	a.Reindex()
	if again := keyEvictWalks(a.c); again != walks {
		t.Errorf("a Reindex with nothing new sealed walked %d segments", again-walks)
	}
	if got := a.Count(); got != n {
		t.Errorf("Count = %d, want %d", got, n)
	}
}

// TestEvictionAfterDirectoryRebuild: compaction replaces a shard's directory wholesale, and the
// next eviction pass walks the segments again, so the resident directory comes back down. Gets
// still find every key.
func TestEvictionAfterDirectoryRebuild(t *testing.T) {
	const n = 3000
	c, err := Open(Options{Dir: t.TempDir(), Shards: 4, SegmentSize: 4096})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	for i := range n {
		if err := c.Put([]byte(fmt.Sprintf("k%05d", i)), mustAd(t, fmt.Sprintf(`[ N = %d ]`, i))); err != nil {
			t.Fatal(err)
		}
	}
	c.Reindex()
	evicted := residentDir(c)
	// Overwrite half the keys so compaction has something to reclaim, then compact.
	for i := 0; i < n; i += 2 {
		if err := c.Put([]byte(fmt.Sprintf("k%05d", i)), mustAd(t, fmt.Sprintf(`[ N = %d ]`, -i))); err != nil {
			t.Fatal(err)
		}
	}
	c.Compact()
	before := keyEvictWalks(c)
	c.Reindex()
	if keyEvictWalks(c) == before {
		t.Errorf("no segment was walked after compaction rebuilt the directory")
	}
	if after := residentDir(c); after > n/4 {
		t.Errorf("directory holds %d entries after compaction and Reindex (%d before), want a small active-segment fraction", after, evicted)
	}
	for i := range n {
		want := int64(i)
		if i%2 == 0 {
			want = -int64(i)
		}
		ad, ok := c.Get([]byte(fmt.Sprintf("k%05d", i)))
		if !ok {
			t.Fatalf("k%05d missing", i)
		}
		if v, _ := ad.EvaluateAttrInt("N"); v != want {
			t.Fatalf("k%05d: N = %d, want %d", i, v, want)
		}
	}
}

// TestCompactionReEvictsPostBarrierSegments: compaction does not hold reindexMu, so a segment
// written and sealed during its lock-free copy can be evicted by a concurrent Reindex. The commit
// then rebuilds the directory from those post-barrier segments' records, putting their keys back.
// The next eviction pass must walk them again rather than skip them as already evicted, or their
// keys stay resident until the store is reopened.
func TestCompactionReEvictsPostBarrierSegments(t *testing.T) {
	// Sized as compactpin_test.go is: churn that leaves partly dead segments for compaction
	// to rewrite, where a fixture whose old segments are all wholly dead is only unlinked.
	const n, during = 500, 5000
	c, err := Open(Options{Dir: t.TempDir(), Shards: 1, SegmentSize: 1 << 16})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	put := func(i, v int) {
		t.Helper()
		if err := c.Put([]byte(fmt.Sprintf("k%05d", i)), mustAd(t, fmt.Sprintf(`[ N = %d; Owner = "user%d" ]`, v, i%8))); err != nil {
			t.Fatal(err)
		}
	}
	for round := 0; round <= 20; round++ {
		for i := range n {
			put(i, round)
		}
	}
	c.Reindex()

	ran := false
	compactPhase2Hook = func([]*segment) {
		if ran {
			return
		}
		ran = true
		// New keys during the copy fill and seal post-barrier segments, and this Reindex
		// evicts them before the commit rebuilds the directory from their records.
		for i := n; i < n+during; i++ {
			put(i, i)
		}
		c.Reindex()
	}
	defer func() { compactPhase2Hook = nil }()
	c.Compact()
	if !ran {
		t.Fatal("compaction never reached its copy phase")
	}
	c.Reindex()
	if after, total := residentDir(c), n+during; after > total/3 {
		t.Errorf("directory holds %d of %d keys after compaction and Reindex, want only the active segment's", after, total)
	}
	for i := range n + during {
		if _, ok := c.Get([]byte(fmt.Sprintf("k%05d", i))); !ok {
			t.Fatalf("k%05d missing", i)
		}
	}
}

// TestSpliceClearsTheEvictionOfTheSegmentItRepoints: when the dead-segment splice moves a
// directory head onto an older record in a sealed segment whose keys were evicted, that segment
// is walked again at the next eviction pass. The head is normally current and so never in a dead
// segment; this sets that state up directly.
func TestSpliceClearsTheEvictionOfTheSegmentItRepoints(t *testing.T) {
	c, err := Open(Options{Dir: t.TempDir(), Shards: 1, SegmentSize: 4096})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	for i := range 1000 {
		if err := c.Put([]byte(fmt.Sprintf("k%05d", i)), mustAd(t, fmt.Sprintf(`[ N = %d ]`, i))); err != nil {
			t.Fatal(err)
		}
	}
	c.Reindex()
	sh := c.shards[0]
	key := []byte("k00003")
	h := c.h.Hash(key)

	sh.mu.RLock()
	var old loc
	var oldSeg *segment
	sh.forEachSealedRecord(key, h, func(seg *segment, off uint32) bool {
		old, oldSeg = loc{seg: seg.id, off: off}, seg
		return false
	})
	_, resident := sh.dir[h]
	sh.mu.RUnlock()
	if oldSeg == nil || resident {
		t.Fatalf("setup: key in a sealed segment %v, resident %v; want an evicted sealed key", oldSeg != nil, resident)
	}
	if oldSeg.keysEvicted.Load() == nil {
		t.Fatal("setup: the sealed segment is not marked evicted")
	}

	// A newer version, whose chain link is pointed at the sealed one and whose segment is then
	// treated as dead.
	if err := c.Put(key, mustAd(t, `[ N = -3 ]`)); err != nil {
		t.Fatal(err)
	}
	sh.mu.Lock()
	head := sh.dir[h]
	setRecNext(sh.segs[head.seg].data, head.off, old)
	sh.spliceDeadFromChain(h, map[uint32]struct{}{head.seg: {}}, c.h)
	moved := sh.dir[h]
	sh.mu.Unlock()
	if moved != old {
		t.Fatalf("splice left the head at %v, want the sealed record %v", moved, old)
	}
	if oldSeg.keysEvicted.Load() != nil {
		t.Error("the sealed segment the head now points into is still marked evicted")
	}
}
