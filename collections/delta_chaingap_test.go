package collections

import (
	"testing"

	"github.com/PelicanPlatform/classad/classad"
)

// gapStore leaves k.0 ending in a delta whose base -- its newest whole record -- is gone, while an
// OLDER whole record of it survives: the chain from that older record to the delta has a hole.
func gapStore(t *testing.T) (*Collection, *shard) {
	t.Helper()
	c, sh := openReclaimDelta(t)
	tx := c.Begin()
	tx.Put([]byte("k.0"), jobAd(1, nil)) // the older whole record, kept alive by its neighbours
	if r := tx.Commit(); r.Conflicted() {
		t.Fatal("seed conflicted")
	}
	fa := fillUntilRoll(t, c, sh, "a") // the last one landed in the next segment
	tx = c.Begin()
	tx.Put([]byte("k.0"), jobAd(2, map[string]int64{"Extra": 1})) // the base
	if r := tx.Commit(); r.Conflicted() {
		t.Fatal("base conflicted")
	}
	fb := fillUntilRoll(t, c, sh, "b")
	deleteAll(t, c, append(fb, fa[len(fa)-1]))
	patchInt(t, c, "k.0", "JobStatus", 4)
	reclaimIgnoresDeltaChains = true
	n := c.reclaimDeadShard(sh)
	reclaimIgnoresDeltaChains = false
	if n == 0 {
		c.Close()
		t.Fatal("no segment reclaimed: the base was not dropped")
	}
	return c, sh
}

// A chain whose versions do not join up, and that the active-segment read does not close, used to
// be merged anyway over the newest whole record found. With the newest one gone that is an older
// state of the key, served as its current one with no error.
func TestUnclosedChainGapIsAReadFailure(t *testing.T) {
	c, _ := gapStore(t)
	defer c.Close()

	g0 := deltaChainGapsUnclosed.Load()
	if ad, ok := c.Get([]byte("k.0")); ok {
		v, _ := ad.EvaluateAttrInt("ClusterId")
		t.Fatalf("k.0 read with its base gone (ClusterId %d, the older whole record's): a stale merge", v)
	}
	if deltaChainGapsUnclosed.Load() == g0 {
		t.Error("the refused read was not counted")
	}

	// A scan skips it and says why, as for any delta it cannot complete.
	s0 := readSkips[skipDeltaUnresolved].Load()
	for ad := range c.Scan() {
		if v, _ := ad.EvaluateAttrInt("JobStatus"); v == 4 { // k.0 is the only ad patched to 4
			t.Error("a scan served k.0 from a chain with a gap")
		}
	}
	if readSkips[skipDeltaUnresolved].Load() == s0 {
		t.Error("the scan skipped k.0 without counting it")
	}

	// A collapse cannot finish it and must not retry it every commit.
	c.collapseLiveChains(true)
	if retry, unresolved := parkedCount(c); retry != 0 || unresolved != 1 {
		t.Errorf("after a collapse: retry %d, unresolved %d; want 0 and 1", retry, unresolved)
	}

	// A patch that has to compose is refused, under its own reason.
	r0 := unreadableByReason[failDeltaChainGap].Load()
	p := classad.New()
	p.InsertAttr("JobStatus", int64(5))
	tx := c.Begin()
	tx.PatchAttrs([]byte("k.0"), p, nil)
	res := tx.Commit()
	if !res.HasUnapplied() || res.UnappliedReasons[0] != "delta-chain-gap" {
		t.Errorf("patch to k.0: %+v, want it unapplied as delta-chain-gap", res)
	}
	if unreadableByReason[failDeltaChainGap].Load() == r0 {
		t.Error("the refused patch was not counted under delta-chain-gap")
	}
}
