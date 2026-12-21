package collections

import (
	"fmt"
	"testing"

	"github.com/PelicanPlatform/classad/classad"
)

// A key parked in collapseRetry is work waiting to be done, and nothing used to schedule it: the
// pass only ran when a shard had sealedPending set, so a failed collapse waited for the next
// SEAL rather than the next commit. On a table that went quiet it was never retried, and
// collapseRetry is RAM only -- so a restart lost it and the fragment it named stayed live in a
// sealed segment permanently.
func TestAParkedRetryKeySchedulesACollapse(t *testing.T) {
	c, _ := openDelta(t, 16)
	defer c.Close()

	ad := classad.New()
	ad.InsertAttr("ClusterId", int64(1))
	tx := c.Begin()
	tx.Put([]byte("1.0"), ad)
	if r := tx.Commit(); r.Conflicted() {
		t.Fatal("seed conflicted")
	}

	// Park a key, with no shard flagged: exactly the state a failed collapse leaves.
	c.rememberCollapse([]byte("1.0"))
	for _, sh := range c.shards {
		sh.sealedPending.Store(false)
	}
	c.collapseMu.Lock()
	parked := len(c.collapseRetry)
	c.collapseMu.Unlock()
	if parked == 0 {
		t.Fatal("nothing parked: the state under test was not created")
	}

	// An ordinary commit that seals nothing must still pick it up.
	ad2 := classad.New()
	ad2.InsertAttr("ClusterId", int64(2))
	w := c.Begin()
	w.Put([]byte("2.0"), ad2)
	w.Commit()

	c.collapseMu.Lock()
	left := len(c.collapseRetry)
	c.collapseMu.Unlock()
	if left == parked {
		t.Error("the parked key was not picked up: a failed collapse still waits for a seal")
	}
}

// Collection.Put does not go through Txn.Commit, which was the only thing that scheduled the
// collapse drain. A Put that rolls a segment therefore flagged a seal and walked away, leaving
// every open chain in that segment waiting on some later transaction -- and stranded outright if
// the process exited first.
func TestPutSchedulesItsOwnCollapseDrain(t *testing.T) {
	c, _ := openDelta(t, 16)
	defer c.Close()

	// Enough Puts to roll several segments.
	for i := range 3000 {
		ad := classad.New()
		ad.InsertAttr("ClusterId", int64(i))
		for j := range 20 {
			ad.InsertAttr(fmt.Sprintf("Pad%02d", j), int64(j))
		}
		if err := c.Put([]byte(fmt.Sprintf("%d.0", i)), ad); err != nil {
			t.Fatal(err)
		}
	}

	// No shard may be left holding an undrained seal: that is the bookkeeping whose only consumer
	// is a collapse pass, and nothing else will run one.
	for i, sh := range c.shards {
		if sh.sealedPending.Load() {
			t.Errorf("shard %d still flags an undrained seal after Put-driven rollovers", i)
		}
		sh.mu.RLock()
		n := len(sh.pendingSeal)
		sh.mu.RUnlock()
		if n != 0 {
			t.Errorf("shard %d retains %d pending-seal segment(s) after Put-driven rollovers", i, n)
		}
	}
}

// A key whose chain has lost its whole record cannot be collapsed, and retrying it fixes nothing.
// It used to go back on the retry set after every failure, and the retry set schedules a pass --
// so every commit ran a collapse, each pass read the whole active segment three times per such
// key looking for the missing record, and walked every active segment for good measure.
func TestUnresolvableChainDoesNotCollapseEveryCommit(t *testing.T) {
	const n, hot, batch, stranded = 3000, 300, 30, 3
	s := openSteadyStore(t, n, hot, stranded)
	defer s.c.Close()
	c := s.c

	// A pass that sees the stranded keys, as a seal or a rewrite would.
	c.collapseLiveChains(true)
	if got := c.UnresolvedCollapses(); got != stranded {
		t.Fatalf("%d keys unresolved after a full pass, want %d", got, stranded)
	}
	c.collapseMu.Lock()
	retry := len(c.collapseRetry)
	c.collapseMu.Unlock()
	if retry != 0 {
		t.Fatalf("%d unresolvable keys were put on the retry set, which schedules a pass per commit", retry)
	}

	acts := func() []*segment {
		out := make([]*segment, len(c.shards))
		for i, sh := range c.shards {
			sh.mu.RLock()
			out[i] = sh.act
			sh.mu.RUnlock()
		}
		return out
	}
	p0, a0 := collapsePasses.Load(), deltaActScans.Load()
	seals := 0
	for r := 0; r < 40; r++ {
		before := acts()
		s.commit(t, 2+r, r*batch, batch, hot)
		for i, a := range acts() {
			if a != before[i] {
				seals++
			}
		}
	}
	passes, scans := collapsePasses.Load()-p0, deltaActScans.Load()-a0
	if passes > int64(seals) {
		t.Errorf("%d collapse passes over 40 commits and %d seals: unresolvable keys still schedule passes", passes, seals)
	}
	// A seal retries each unresolvable key once, and each retry reads the active segment once;
	// nothing else may. With no seal that is no scan at all.
	if scans > int64(seals*stranded) {
		t.Errorf("%d active-segment scans over 40 commits and %d seals: more than one per unresolvable key per seal", scans, seals)
	}

	// The next seal retries each of them once: one materialize, so at most one scan, per key.
	c.shards[0].sealedPending.Store(true)
	a0 = deltaActScans.Load()
	c.collapseSealedChains()
	if got := deltaActScans.Load() - a0; got > stranded {
		t.Errorf("a seal pass scanned the active segment %d times for %d unresolvable keys", got, stranded)
	}
	if got := c.UnresolvedCollapses(); got != stranded {
		t.Errorf("%d keys unresolved after the seal pass, want %d still remembered", got, stranded)
	}
}

// A pass run only for a parked key must not collapse the chains open in the active segments:
// those belong to their segment's seal, and collapsing them early writes a whole record per key
// per commit.
func TestParkedKeyPassLeavesActiveChainsOpen(t *testing.T) {
	c, _ := openDelta(t, 16)
	defer c.Close()

	tx := c.Begin()
	tx.Put([]byte("1.0"), jobAd(1, nil))
	tx.Put([]byte("2.0"), jobAd(2, nil))
	if r := tx.Commit(); r.Conflicted() {
		t.Fatal("seed conflicted")
	}
	p := classad.New()
	p.InsertAttr("JobStatus", int64(5))
	tx = c.Begin()
	tx.PatchAttrs([]byte("2.0"), p, nil)
	if r := tx.Commit(); r.Conflicted() {
		t.Fatal("patch conflicted")
	}
	if !c.endsInDelta([]byte("2.0")) {
		t.Fatal("2.0 does not end in a delta: nothing for the test to watch")
	}

	c.rememberCollapse([]byte("1.0"))
	for _, sh := range c.shards {
		sh.sealedPending.Store(false)
	}
	p0 := collapsePasses.Load()
	tx = c.Begin()
	tx.Put([]byte("3.0"), jobAd(3, nil))
	tx.Commit()
	if collapsePasses.Load() == p0 {
		t.Fatal("the parked key scheduled no pass")
	}
	if !c.endsInDelta([]byte("2.0")) {
		t.Error("a pass for a parked key collapsed an open chain in the active segment")
	}
	got, ok := c.Get([]byte("2.0"))
	if !ok {
		t.Fatal("2.0 does not read")
	}
	if v, _ := got.EvaluateAttrInt("JobStatus"); v != 5 {
		t.Errorf("2.0 JobStatus = %d, want 5", v)
	}
}

// A chain that ends at a link into a segment that is gone, with no whole record found by the probe
// or the active-segment read either, is a lost base, not a race. It was parked for retry, and the
// retry set schedules a pass -- with an active-segment read -- on every commit.
func TestDanglingChainLinkIsNotRetriedEveryCommit(t *testing.T) {
	c, sh := openReclaimDelta(t)
	defer c.Close()
	tx := c.Begin()
	tx.Put([]byte("k.0"), jobAd(1, nil))
	if r := tx.Commit(); r.Conflicted() {
		t.Fatal("seed conflicted")
	}
	deleteAll(t, c, fillUntilRoll(t, c, sh, "f"))
	patchInt(t, c, "k.0", "JobStatus", 5)
	reclaimIgnoresDeltaChains = true
	n := c.reclaimDeadShard(sh)
	reclaimIgnoresDeltaChains = false
	if n == 0 {
		t.Fatal("no segment reclaimed: k.0's base is still there")
	}
	h := c.h.Hash([]byte("k.0"))
	sh.mu.Lock()
	l, ok := sh.findCurrent(sh.dirGet(h), []byte("k.0"))
	if ok {
		setRecNext(sh.segs[l.seg].data, l.off, loc{seg: 1 << 20})
	}
	sh.mu.Unlock()
	if !ok {
		t.Fatal("k.0 has no current record")
	}
	if _, _, why := func() ([]deltaVer, int, readFail) {
		sh.mu.RLock()
		defer sh.mu.RUnlock()
		return sh.chainVersions([]byte("k.0"), h, seqMax)
	}(); why != failDeltaChainBroken {
		t.Fatalf("chainVersions: %v, want delta-chain-broken: the state under test was not created", why)
	}

	c.collapseLiveChains(true)

	if retry, unresolved := parkedCount(c); retry != 0 || unresolved != 1 {
		t.Errorf("after a collapse: retry %d, unresolved %d; want 0 and 1", retry, unresolved)
	}
}
