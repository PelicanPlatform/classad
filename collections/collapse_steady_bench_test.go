package collections

import (
	"fmt"
	"testing"

	"github.com/PelicanPlatform/classad/classad"
)

// WHAT DOES A COMMIT PAY FOR THE SEAL COLLAPSE?
//
// The collapse is meant to run when a segment seals: a few times per segment's worth of writes.
// A mirror of a busy job queue was seen spending most of its CPU in it on every commit instead,
// almost all of it reading the active segment record by record, once per key the pass tried.
//
// The workload here is that mirror's shape: tens of thousands of keys, a few thousand hot ones,
// each commit a batch of small attribute updates to the hot keys. A handful of keys are given
// chains whose whole record is gone -- the state that mirror's store was in -- because a key
// like that is what a collapse cannot finish, and what it then keeps retrying.

// steadyStore is a delta store seeded with n keys, plus the keys of it whose base was dropped.
type steadyStore struct {
	c        *Collection
	keys     [][]byte
	stranded [][]byte
}

// openSteadyStore seeds n keys, then creates `stranded` more and strands them. They are new keys
// so that no older whole version of them exists: a key with one still reads, merged onto that.
func openSteadyStore(tb testing.TB, n, hot, stranded int) *steadyStore {
	tb.Helper()
	c, err := Open(Options{Dir: tb.TempDir(), Shards: 4, SegmentSize: 1 << 20, DeltaMax: 16})
	if err != nil {
		tb.Fatal(err)
	}
	s := &steadyStore{c: c}
	for i := 0; i < n; i++ {
		s.keys = append(s.keys, []byte(fmt.Sprintf("%d.0", i)))
	}
	tx := c.Begin()
	for i, k := range s.keys {
		tx.Put(k, jobAd(i, map[string]int64{"LastJobLeaseRenewal": 100}))
	}
	if r := tx.Commit(); r.Conflicted() {
		tb.Fatal("seed conflicted")
	}
	for i := 0; i < stranded; i++ {
		s.stranded = append(s.stranded, []byte(fmt.Sprintf("stranded%d.0", i)))
	}
	if stranded > 0 {
		strandDeltaBases(tb, c, s.stranded)
	}
	return s
}

// strandDeltaBases leaves each key ending in a delta whose whole record is gone: the base is
// written into a segment that holds nothing else live, the key is patched, and the segment --
// now all superseded -- is reclaimed as a build without keepDeltaChainVersions reclaimed it.
func strandDeltaBases(tb testing.TB, c *Collection, keys [][]byte) {
	tb.Helper()
	filler := 0
	var fillers [][]byte
	// rollAll writes whole filler records until every shard has left the segment it was writing.
	rollAll := func() {
		was := make([]*segment, len(c.shards))
		for i, sh := range c.shards {
			sh.mu.RLock()
			was[i] = sh.act
			sh.mu.RUnlock()
		}
		for {
			rolled := true
			for i, sh := range c.shards {
				sh.mu.RLock()
				same := sh.act == was[i]
				sh.mu.RUnlock()
				if same {
					rolled = false
				}
			}
			if rolled {
				return
			}
			tx := c.Begin()
			for j := 0; j < 64; j++ {
				k := []byte(fmt.Sprintf("filler%d", filler))
				filler++
				fillers = append(fillers, k)
				tx.Put(k, jobAd(filler, nil))
			}
			if r := tx.Commit(); r.Conflicted() {
				tb.Fatal("filler conflicted")
			}
		}
	}
	rollAll() // the bases go into fresh segments
	tx := c.Begin()
	for i, k := range keys {
		tx.Put(k, jobAd(i, map[string]int64{"LastJobLeaseRenewal": 100}))
	}
	if r := tx.Commit(); r.Conflicted() {
		tb.Fatal("base write conflicted")
	}
	rollAll() // and are sealed there behind fillers
	tx = c.Begin()
	for _, k := range fillers {
		tx.Delete(k)
	}
	if r := tx.Commit(); r.Conflicted() {
		tb.Fatal("filler delete conflicted")
	}
	tx = c.Begin()
	for _, k := range keys {
		p := classad.New()
		p.InsertAttr("LastJobLeaseRenewal", int64(101))
		tx.PatchAttrs(k, p, nil)
	}
	if r := tx.Commit(); r.Conflicted() {
		tb.Fatal("patch conflicted")
	}
	// The reclaim no longer unlinks a segment a live chain still reads; the stores this models
	// were left by one that did.
	reclaimIgnoresDeltaChains = true
	reclaimed := 0
	for _, sh := range c.shards {
		reclaimed += c.reclaimDeadShard(sh)
	}
	reclaimIgnoresDeltaChains = false
	lost := 0
	for _, k := range keys {
		if _, ok := c.Get(k); !ok {
			lost++
		}
	}
	if lost != len(keys) {
		tb.Fatalf("stranded %d of %d keys (reclaimed %d segments): the store is not in the state under test", lost, len(keys), reclaimed)
	}
}

// commit applies one batch of small patches to `batch` hot keys starting at hot[from].
func (s *steadyStore) commit(tb testing.TB, round, from, batch, hot int) {
	tx := s.c.Begin()
	for j := 0; j < batch; j++ {
		k := s.keys[(from+j)%hot]
		p := classad.New()
		p.InsertAttr("LastJobLeaseRenewal", int64(100+round))
		p.InsertAttr("ImageSize", int64(round*7+j))
		tx.PatchAttrs(k, p, nil)
	}
	if r := tx.Commit(); r.Conflicted() {
		tb.Fatal("patch conflicted")
	}
}

// BenchmarkCollapseSteadyState measures one commit of the mirror's shape, with and without keys
// whose chain cannot be collapsed. Besides ns/op it reports collapse passes and active-segment
// scans per commit: a pass belongs to a seal, which this workload reaches every several hundred
// commits, and a scan is a linear read of the write target.
func BenchmarkCollapseSteadyState(b *testing.B) {
	const n, hot, batch = 20000, 2000, 50
	for _, stranded := range []int{0, 20} {
		b.Run(fmt.Sprintf("stranded=%d", stranded), func(b *testing.B) {
			s := openSteadyStore(b, n, hot, stranded)
			defer s.c.Close()
			// One round over the hot set first, so the measured commits start from open chains.
			for i := 0; i < hot; i += batch {
				s.commit(b, 1, i, batch, hot)
			}
			p0, a0 := collapsePasses.Load(), deltaActScans.Load()
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				s.commit(b, 2+i*batch/hot, i*batch, batch, hot)
			}
			b.StopTimer()
			passes, scans := collapsePasses.Load()-p0, deltaActScans.Load()-a0
			b.ReportMetric(float64(passes)/float64(b.N), "passes/commit")
			b.ReportMetric(float64(scans)/float64(b.N), "actscans/commit")
			if passes > 0 {
				b.ReportMetric(float64(scans)/float64(passes), "actscans/pass")
			}
		})
	}
}
