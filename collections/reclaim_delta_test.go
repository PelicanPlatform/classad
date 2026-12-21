package collections

import (
	"fmt"
	"math/rand"
	"sync"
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

// A key written while compaction copies -- a whole record and deltas over it, all in the write
// target -- must still be reachable along its bucket chain afterwards. The directory rebuild used
// to link only each key's current record, cutting it off from the versions behind it; the sealed
// probe skips the write target, so every read of such a key read the whole segment to find them.
func TestCompactionKeepsChainsWrittenDuringTheCopy(t *testing.T) {
	c, _ := openReclaimDelta(t)
	defer c.Close()

	const n = 300
	// Rewriting half the keys leaves every segment half superseded: over the compaction threshold,
	// and not reclaimable whole.
	churn := func(r, step int) {
		tx := c.Begin()
		for i := 0; i < n; i += step {
			tx.Put([]byte(fmt.Sprintf("%d.0", i)), jobAd(i, map[string]int64{"Round": int64(r)}))
		}
		if res := tx.Commit(); res.Conflicted() {
			t.Fatal("churn conflicted")
		}
	}
	churn(0, 1)
	fired := false
	compactPhase2Hook = func([]*segment) {
		if fired {
			return
		}
		fired = true
		tx := c.Begin()
		tx.Put([]byte("new.0"), jobAd(9999, nil))
		if r := tx.Commit(); r.Conflicted() {
			t.Error("write during the copy conflicted")
		}
		patchInt(t, c, "new.0", "First", 1)
		patchInt(t, c, "new.0", "Second", 2)
	}
	defer func() { compactPhase2Hook = nil }()
	for r := 1; r <= 10 && !fired; r++ {
		churn(r, 2)
		c.Compact()
	}
	if !fired {
		t.Fatal("no compaction rewrote the shard: nothing was written during a copy")
	}
	if !c.endsInDelta([]byte("new.0")) {
		t.Fatal("new.0 does not end in a delta: the chain under test was collapsed")
	}

	a0 := deltaActScans.Load()
	got, ok := c.Get([]byte("new.0"))
	if !ok {
		t.Fatal("new.0 does not read")
	}
	if scans := deltaActScans.Load() - a0; scans != 0 {
		t.Errorf("reading new.0 scanned the active segment %d times: its chain does not reach its versions", scans)
	}
	for attr, want := range map[string]int64{"ClusterId": 9999, "First": 1, "Second": 2} {
		if v, _ := got.EvaluateAttrInt(attr); v != want {
			t.Errorf("%s = %d, want %d", attr, v, want)
		}
	}
}

// End to end: the mirror's write pattern -- batches of small patches to a hot set, attribute
// removals, jobs leaving and arriving -- with Compact running concurrently and a reopen halfway.
// Every key must still read at the end, and no chain may be left that the collapse cannot finish.
// Before the reclaim kept the versions live chains read, a run like this lost a dozen or more keys
// in roughly a third of runs; which runs depends on how the compactions interleave with the commits.
func TestCompactionUnderWritesLosesNoDeltaChain(t *testing.T) {
	if testing.Short() {
		t.Skip("seconds of writes with concurrent compaction")
	}
	opts := Options{Dir: t.TempDir(), Shards: 4, SegmentSize: 1 << 20, DeltaMax: 16}
	c, err := Open(opts)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { c.Close() }()
	const n, hot, batch = 20000, 2000, 50
	keys := make([][]byte, n)
	for i := range keys {
		keys[i] = []byte(fmt.Sprintf("%d.0", i))
	}
	tx := c.Begin()
	for i, k := range keys {
		tx.Put(k, jobAd(i, map[string]int64{"LastJobLeaseRenewal": 100}))
	}
	if r := tx.Commit(); r.Conflicted() {
		t.Fatal("seed conflicted")
	}
	rng := rand.New(rand.NewSource(7))
	next := n
	var wg sync.WaitGroup
	for r := 1; r <= 40; r++ {
		if r == 20 {
			wg.Wait()
			if err := c.Close(); err != nil {
				t.Fatal(err)
			}
			if c, err = Open(opts); err != nil {
				t.Fatal(err)
			}
		}
		if r%5 == 2 {
			wg.Add(1)
			go func(c *Collection) { defer wg.Done(); c.Compact() }(c)
		}
		for i := 0; i < hot; i += batch {
			// Decide the batch once, then commit it until it lands: Compact's own collapse writes
			// keys too, and a commit can lose to it.
			var ops []func(*Txn)
			renamed := map[int][]byte{}
			for j := i; j < i+batch; j++ {
				k := keys[j]
				switch x := rng.Intn(100); {
				case x < 2: // a job leaves and another arrives
					nk := []byte(fmt.Sprintf("%d.0", next))
					id := next
					next++
					renamed[j] = nk
					ops = append(ops, func(tx *Txn) { tx.Delete(k); tx.Put(nk, jobAd(id, nil)) })
				case x < 5: // an attribute removed: a whole record
					p := classad.New()
					p.InsertAttr("LastJobLeaseRenewal", int64(100+r))
					ops = append(ops, func(tx *Txn) { tx.PatchAttrs(k, p, []string{"Pad03"}) })
				default:
					p := classad.New()
					p.InsertAttr("LastJobLeaseRenewal", int64(100+r))
					p.InsertAttr("ImageSize", int64(r*7))
					ops = append(ops, func(tx *Txn) { tx.PatchAttrs(k, p, nil) })
				}
			}
			for attempt := 0; ; attempt++ {
				if attempt == 10 {
					t.Fatal("a batch conflicted ten times")
				}
				tx := c.Begin()
				for _, op := range ops {
					op(tx)
				}
				if !tx.Commit().Conflicted() {
					break
				}
			}
			for j, nk := range renamed {
				keys[j] = nk
			}
		}
	}
	wg.Wait()
	lost := 0
	for _, k := range keys {
		if _, ok := c.Get(k); !ok {
			lost++
		}
	}
	if lost > 0 {
		t.Errorf("%d of %d keys no longer read", lost, len(keys))
	}
	if u := c.UnresolvedCollapses(); u > 0 {
		t.Errorf("%d keys end in a chain the collapse cannot materialize", u)
	}
}
