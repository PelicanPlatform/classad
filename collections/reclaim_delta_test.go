package collections

import (
	"fmt"
	"testing"

	"github.com/PelicanPlatform/classad/classad"
)

// openReclaimDelta opens a one-shard delta store with small segments, so a test can tell which
// segment a record lands in.
func openReclaimDelta(t *testing.T) (*Collection, *shard) {
	t.Helper()
	c, err := Open(Options{Dir: t.TempDir(), Shards: 1, SegmentSize: 1 << 16, DeltaMax: 16})
	if err != nil {
		t.Fatal(err)
	}
	return c, c.shards[0]
}

// fillUntilRoll writes whole filler records until the shard leaves its current write target, and
// returns the filler keys.
func fillUntilRoll(t *testing.T, c *Collection, sh *shard, prefix string) [][]byte {
	t.Helper()
	sh.mu.RLock()
	was := sh.act
	sh.mu.RUnlock()
	var keys [][]byte
	for i := 0; ; i++ {
		sh.mu.RLock()
		rolled := sh.act != was
		sh.mu.RUnlock()
		if rolled {
			return keys
		}
		k := []byte(fmt.Sprintf("%s%d", prefix, i))
		keys = append(keys, k)
		tx := c.Begin()
		tx.Put(k, jobAd(i, nil))
		if r := tx.Commit(); r.Conflicted() {
			t.Fatal("filler conflicted")
		}
	}
}

func deleteAll(t *testing.T, c *Collection, keys [][]byte) {
	t.Helper()
	tx := c.Begin()
	for _, k := range keys {
		tx.Delete(k)
	}
	if r := tx.Commit(); r.Conflicted() {
		t.Fatal("delete conflicted")
	}
}

func patchInt(t *testing.T, c *Collection, key, attr string, v int64) {
	t.Helper()
	p := classad.New()
	p.InsertAttr(attr, v)
	tx := c.Begin()
	tx.PatchAttrs([]byte(key), p, nil)
	if r := tx.Commit(); r.Conflicted() {
		t.Fatal("patch conflicted")
	}
}

// A delta written after Compact's collapse can supersede the last live record of a sealed
// segment -- the whole record it merges onto. The segment is then all superseded, and reclaiming
// it left the key with a delta and nothing to merge it onto: unreadable, and every later patch to
// it refused.
func TestReclaimKeepsTheBaseOfALiveDelta(t *testing.T) {
	c, sh := openReclaimDelta(t)
	defer c.Close()

	tx := c.Begin()
	tx.Put([]byte("k.0"), jobAd(1, nil))
	if r := tx.Commit(); r.Conflicted() {
		t.Fatal("seed conflicted")
	}
	deleteAll(t, c, fillUntilRoll(t, c, sh, "f"))
	patchInt(t, c, "k.0", "JobStatus", 4)
	if !c.endsInDelta([]byte("k.0")) {
		t.Fatal("k.0 does not end in a delta: nothing for the test to watch")
	}
	if !sh.hasReclaimableSegment() {
		t.Fatal("no segment is all superseded: the base's segment is not in the state under test")
	}

	c.reclaimDeadShard(sh)

	got, ok := c.Get([]byte("k.0"))
	if !ok {
		t.Fatal("k.0 no longer reads: the reclaim unlinked the whole record its delta merges onto")
	}
	if v, _ := got.EvaluateAttrInt("JobStatus"); v != 4 {
		t.Errorf("JobStatus = %d, want 4", v)
	}
	if v, _ := got.EvaluateAttrInt("ClusterId"); v != 1 {
		t.Errorf("ClusterId = %d, want 1 from the whole record", v)
	}

	// Once the chain is collapsed the segment holds nothing anyone reads, and goes.
	c.collapseLiveChains(false)
	if c.reclaimDeadShard(sh) == 0 {
		t.Error("the segment was not reclaimed after the chain was collapsed")
	}
	if got, ok := c.Get([]byte("k.0")); !ok {
		t.Error("k.0 does not read after the collapse and reclaim")
	} else if v, _ := got.EvaluateAttrInt("JobStatus"); v != 4 {
		t.Errorf("JobStatus = %d after the collapse, want 4", v)
	}
}
