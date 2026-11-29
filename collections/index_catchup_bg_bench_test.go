package collections

import (
	"fmt"
	"math/rand"
	"slices"
	"sort"
	"sync"
	"testing"
	"time"

	"github.com/PelicanPlatform/classad/classad"
	"github.com/PelicanPlatform/classad/collections/vm"
)

// BenchmarkTailWalkVsExtend is the measurement readCatchUpBytes is set from. A read that meets a
// segment whose index is behind can walk the uncovered tail, or extend the index over it and then
// probe. The background will extend it shortly anyway, so the read should extend only when that
// is cheaper FOR THIS READ than the walk: when extend < walk(tail).
//
// One shard's write target at a production queue's size (3,500 jobs written in full, ~4.5 MiB,
// the same fixture as BenchmarkExtendSegIndex), then updated (delta records) until the uncovered
// tail is the size under test. "walk" is the read with the tail uncovered minus nothing: compare
// it against "covered", the same read over a fully covered index, to get the walk's own cost.
// "extend" is extendSegIndex over that tail.
//
// The archive variant is an append log's open segment: history-shaped ads appended past an index
// covering the first 4 MiB.
func BenchmarkTailWalkVsExtend(b *testing.B) {
	tails := []int{16 << 10, 64 << 10, 256 << 10, 1 << 20, 4 << 20}
	b.Run("queue", func(b *testing.B) {
		for _, tail := range tails {
			b.Run(fmt.Sprintf("tail=%dKiB", tail>>10), func(b *testing.B) {
				c, err := Open(Options{Dir: b.TempDir(), Shards: 1, DeltaMax: 16, SegmentSize: 64 << 20,
					ValueAttrs:       []string{"JobStatus", "EnteredCurrentStatus", "QDate", "CompletionDate", "ClusterId"},
					CategoricalAttrs: []string{"Owner"}})
				if err != nil {
					b.Fatal(err)
				}
				defer c.Close()
				c.holdCatchUp()
				r := rand.New(rand.NewSource(1))
				const jobs = 3500
				for j := 0; j < jobs; j++ {
					if err := c.Put(benchQueueKey(j), benchQueueAd(j, benchQueueNow, r)); err != nil {
						b.Fatal(err)
					}
				}
				c.Reindex()
				seg := c.shards[0].act
				base := seg.idx.Load()
				for seg.used-int(base.upto) < tail {
					w := c.Begin()
					for k := 0; k < 20; k++ {
						w.PatchAttrs(benchQueueKey(r.Intn(jobs)), benchQueuePatch(r, benchQueueNow), nil)
					}
					w.Commit()
				}
				runTailWalkVsExtend(b, c, seg, base, []string{
					"ClusterId == 1001234",
					fmt.Sprintf("EnteredCurrentStatus >= %d && JobStatus == 2", benchQueueNow-3600),
				})
			})
		}
	})
	b.Run("archive", func(b *testing.B) {
		for _, tail := range tails {
			b.Run(fmt.Sprintf("tail=%dKiB", tail>>10), func(b *testing.B) {
				a, err := CreateArchive(ArchiveOptions{Dir: b.TempDir(), SegmentSize: 16 << 20,
					ValueAttrs:       []string{"ClusterId", "CompletionDate", "QDate"},
					CategoricalAttrs: []string{"Owner"}})
				if err != nil {
					b.Fatal(err)
				}
				defer a.Close()
				c := a.c
				c.holdCatchUp()
				r := rand.New(rand.NewSource(1))
				i := 0
				appendOne := func() {
					ad := benchQueueAd(i, benchQueueNow, r)
					ad.InsertAttr("CompletionDate", benchQueueNow-int64(r.Intn(86400)))
					if err := a.Append(ad); err != nil {
						b.Fatal(err)
					}
					i++
				}
				for c.shards[0].act == nil || c.shards[0].act.used < 4<<20 {
					appendOne()
				}
				if n, _ := c.catchUpIndexesOver(indexCatchUpBytes, false); n == 0 {
					b.Fatal("the open segment was not indexed")
				}
				seg := c.shards[0].act
				base := seg.idx.Load()
				for seg.used-int(base.upto) < tail {
					appendOne()
				}
				if c.shards[0].act != seg {
					b.Fatal("the open segment sealed under the fixture; raise SegmentSize")
				}
				runTailWalkVsExtend(b, c, seg, base, []string{
					"ClusterId == 1000003",
					fmt.Sprintf("CompletionDate >= %d && Owner == \"user7\"", benchQueueNow-600),
				})
			})
		}
	})
}

func runTailWalkVsExtend(b *testing.B, c *Collection, seg *segment, base *segIndex, exprs []string) {
	spec := c.spec.Load()
	used := seg.used
	b.Logf("segment used=%d covered=%d tail=%d", used, base.upto, used-int(base.upto))
	full := extendSegIndex(c, seg, base, used, spec)
	for qi, e := range exprs {
		q, err := vm.Parse(e)
		if err != nil {
			b.Fatal(err)
		}
		read := func(b *testing.B) {
			for i := 0; i < b.N; i++ {
				for range c.QueryRawWireStats(q, []string{"ClusterId"}, false, nil) {
				}
			}
		}
		b.Run(fmt.Sprintf("q%d/walk", qi), func(b *testing.B) {
			seg.idx.Store(base)
			c.reindexMu.Lock() // a read finds it busy and walks the tail
			defer c.reindexMu.Unlock()
			read(b)
		})
		b.Run(fmt.Sprintf("q%d/covered", qi), func(b *testing.B) {
			seg.idx.Store(full)
			read(b)
		})
	}
	b.Run("extend", func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			extendSegIndex(c, seg, base, used, spec)
		}
	})
	seg.idx.Store(full)
}

// BenchmarkQueueReadsUnderWrites is the production shape this change is for: a 55k-job queue
// mirror in 16 shards (delta records), one writer committing two-job updates at a steady rate, and
// one reader issuing an indexed read every readEvery. Each read's latency and its
// PhaseIndexCatchUp time are recorded. Run with -benchtime 1x; each iteration is the whole run.
//
// arm=sync is the behavior before background catch-up: the background schedule is held and a
// read extends every tail over indexCatchUpBytes itself. arm=bg is the default schedule, and the
// bg-qN-mdM arms override its quiet interval and maximum delay (milliseconds).
func BenchmarkQueueReadsUnderWrites(b *testing.B) {
	for _, arm := range catchUpArms {
		b.Run("arm="+arm.name, func(b *testing.B) {
			for i := 0; i < b.N; i++ {
				runQueueReadsUnderWrites(b, arm, 1000, 50*time.Millisecond, 6*time.Second)
			}
		})
	}
}

type catchUpArm struct {
	name            string
	sync            bool
	quiet, maxDelay time.Duration
}

var catchUpArms = []catchUpArm{
	{name: "sync", sync: true},
	{name: "bg"},
	{name: "bg-q10-md50", quiet: 10 * time.Millisecond, maxDelay: 50 * time.Millisecond},
	{name: "bg-q20-md200", quiet: 20 * time.Millisecond, maxDelay: 200 * time.Millisecond},
}

func (arm catchUpArm) apply(c *Collection) {
	if arm.sync {
		c.holdCatchUp()
		c.catchUp.readTail = indexCatchUpBytes
	}
	c.catchUp.quiet, c.catchUp.maxDelay = arm.quiet, arm.maxDelay
}

func runQueueReadsUnderWrites(b *testing.B, arm catchUpArm, writeRate int, readEvery, dur time.Duration) {
	b.StopTimer()
	c, now := openBenchQueue(b, 55000, 2)
	arm.apply(c)
	c.Reindex()
	var qs []*vm.Query
	for _, s := range benchQueueShapes(now) {
		q, err := vm.Parse(s.expr)
		if err != nil {
			b.Fatal(err)
		}
		qs = append(qs, q)
	}
	b.StartTimer()
	stop := make(chan struct{})
	var wg sync.WaitGroup
	updates := 0
	var writeLat []time.Duration
	wg.Add(1)
	go func() {
		defer wg.Done()
		r := rand.New(rand.NewSource(2))
		start := time.Now()
		for {
			select {
			case <-stop:
				return
			default:
			}
			if due := start.Add(time.Duration(updates) * time.Second / time.Duration(writeRate)); time.Until(due) > 0 {
				time.Sleep(time.Until(due))
			}
			t0 := time.Now()
			w := c.Begin()
			for k := 0; k < 2; k++ {
				w.PatchAttrs(benchQueueKey(r.Intn(55000)), benchQueuePatch(r, now), nil)
			}
			w.Commit()
			writeLat = append(writeLat, time.Since(t0))
			updates += 2
		}
	}()
	var readLat, catchLat []time.Duration
	syncReads := 0
	start := time.Now()
	for i := 0; time.Since(start) < dur; i++ {
		if due := start.Add(time.Duration(i) * readEvery); time.Until(due) > 0 {
			time.Sleep(time.Until(due))
		}
		ph := &QueryPhases{}
		st := ScanStats{Phases: ph}
		n0 := c.catchUp.readExtended.Load()
		t0 := time.Now()
		for range c.QueryRawWireStats(qs[i%len(qs)], []string{"ClusterId"}, false, &st) {
		}
		readLat = append(readLat, time.Since(t0))
		catchLat = append(catchLat, ph.Dur[PhaseIndexCatchUp])
		if c.catchUp.readExtended.Load() > n0 {
			syncReads++
		}
	}
	close(stop)
	wg.Wait()
	b.StopTimer()
	pct := func(d []time.Duration, p float64) float64 {
		d = slices.Clone(d)
		sort.Slice(d, func(i, j int) bool { return d[i] < d[j] })
		return float64(d[min(len(d)-1, int(p*float64(len(d))))].Microseconds()) / 1000
	}
	b.ReportMetric(float64(updates)/dur.Seconds(), "updates/s")
	b.ReportMetric(pct(writeLat, 0.50), "commit-p50-ms")
	b.ReportMetric(pct(writeLat, 0.99), "commit-p99-ms")
	b.ReportMetric(pct(readLat, 0.50), "read-p50-ms")
	b.ReportMetric(pct(readLat, 0.99), "read-p99-ms")
	b.ReportMetric(pct(catchLat, 0.50), "catchup-p50-ms")
	b.ReportMetric(pct(catchLat, 0.99), "catchup-p99-ms")
	var sum time.Duration
	for _, d := range catchLat {
		sum += d
	}
	b.ReportMetric(float64(sum.Microseconds())/1000/float64(len(catchLat)), "catchup-mean-ms")
	b.ReportMetric(float64(syncReads)/float64(len(readLat)), "sync-catchup-reads/read")
	b.ReportMetric(float64(c.catchUp.bgExtended.Load()), "bg-extends")
	b.ReportMetric(float64(c.catchUp.runs.Load()), "bg-runs")
}

// BenchmarkArchiveReadsUnderAppends is the archive shape: history ads appended at a steady rate
// (segments sealing along the way), an indexed read every readEvery. Arms as in
// BenchmarkQueueReadsUnderWrites.
func BenchmarkArchiveReadsUnderAppends(b *testing.B) {
	for _, arm := range catchUpArms {
		b.Run("arm="+arm.name, func(b *testing.B) {
			for i := 0; i < b.N; i++ {
				runArchiveReadsUnderAppends(b, arm, 2000, 50*time.Millisecond, 6*time.Second)
			}
		})
	}
}

func runArchiveReadsUnderAppends(b *testing.B, arm catchUpArm, appendRate int, readEvery, dur time.Duration) {
	b.StopTimer()
	a, err := CreateArchive(ArchiveOptions{Dir: b.TempDir(), SegmentSize: 8 << 20,
		ValueAttrs:       []string{"ClusterId", "CompletionDate", "QDate"},
		CategoricalAttrs: []string{"Owner"}})
	if err != nil {
		b.Fatal(err)
	}
	defer a.Close()
	c := a.c
	arm.apply(c)
	r := rand.New(rand.NewSource(1))
	mk := func(i int) *classad.ClassAd {
		ad := benchQueueAd(i, benchQueueNow, r)
		ad.InsertAttr("CompletionDate", benchQueueNow-86400+int64(i/10))
		return ad
	}
	i := 0
	for ; i < 20000; i++ { // a few sealed segments before the run
		if err := a.Append(mk(i)); err != nil {
			b.Fatal(err)
		}
	}
	queries := []string{
		"ClusterId == 1000003",
		fmt.Sprintf("CompletionDate >= %d && Owner == \"user7\"", benchQueueNow-600),
		"Owner == \"user11\" && ClusterId >= 1002000",
	}
	var qs []*vm.Query
	for _, s := range queries {
		q, err := vm.Parse(s)
		if err != nil {
			b.Fatal(err)
		}
		qs = append(qs, q)
	}
	b.StartTimer()
	stop := make(chan struct{})
	var wg sync.WaitGroup
	appended := 0
	var appendLat []time.Duration
	wg.Add(1)
	go func() {
		defer wg.Done()
		start := time.Now()
		for {
			select {
			case <-stop:
				return
			default:
			}
			if due := start.Add(time.Duration(appended) * time.Second / time.Duration(appendRate)); time.Until(due) > 0 {
				time.Sleep(time.Until(due))
			}
			t0 := time.Now()
			if err := a.Append(mk(i + appended)); err != nil {
				b.Error(err)
				return
			}
			appendLat = append(appendLat, time.Since(t0))
			appended++
		}
	}()
	var readLat, catchLat []time.Duration
	start := time.Now()
	for k := 0; time.Since(start) < dur; k++ {
		if due := start.Add(time.Duration(k) * readEvery); time.Until(due) > 0 {
			time.Sleep(time.Until(due))
		}
		ph := &QueryPhases{}
		st := ScanStats{Phases: ph}
		t0 := time.Now()
		for range c.QueryRawWireStats(qs[k%len(qs)], []string{"ClusterId"}, false, &st) {
		}
		readLat = append(readLat, time.Since(t0))
		catchLat = append(catchLat, ph.Dur[PhaseIndexCatchUp])
	}
	close(stop)
	wg.Wait()
	b.StopTimer()
	pct := func(d []time.Duration, p float64) float64 {
		d = slices.Clone(d)
		sort.Slice(d, func(i, j int) bool { return d[i] < d[j] })
		return float64(d[min(len(d)-1, int(p*float64(len(d))))].Microseconds()) / 1000
	}
	b.ReportMetric(float64(appended)/dur.Seconds(), "appends/s")
	b.ReportMetric(pct(appendLat, 0.50), "append-p50-ms")
	b.ReportMetric(pct(appendLat, 0.99), "append-p99-ms")
	b.ReportMetric(pct(readLat, 0.50), "read-p50-ms")
	b.ReportMetric(pct(readLat, 0.99), "read-p99-ms")
	b.ReportMetric(pct(catchLat, 0.50), "catchup-p50-ms")
	b.ReportMetric(pct(catchLat, 0.99), "catchup-p99-ms")
	b.ReportMetric(float64(c.catchUp.bgExtended.Load()), "bg-extends")
	b.ReportMetric(float64(c.catchUp.readExtended.Load()), "read-extends")
}

// BenchmarkWriteThroughputCatchUp is commit throughput with nothing reading: arm=bg pays the
// write-side cost of scheduling (an atomic load per commit, a clock read while a job is pending)
// and the background passes competing for the CPU; arm=held pays neither.
func BenchmarkWriteThroughputCatchUp(b *testing.B) {
	for _, arm := range []string{"held", "bg"} {
		b.Run("arm="+arm, func(b *testing.B) {
			b.StopTimer()
			c, now := openBenchQueue(b, 55000, 0)
			if arm == "held" {
				c.holdCatchUp()
			}
			r := rand.New(rand.NewSource(2))
			b.StartTimer()
			for i := 0; i < b.N; i++ {
				w := c.Begin()
				w.SetDurable(false)
				for k := 0; k < 2; k++ {
					w.PatchAttrs(benchQueueKey(r.Intn(55000)), benchQueuePatch(r, now), nil)
				}
				w.Commit()
			}
			b.StopTimer()
			b.ReportMetric(float64(c.catchUp.bgExtended.Load()), "bg-extends")
		})
	}
}

// BenchmarkCatchUpTargetSearch is the cost of finding a read's catch-up targets on an archive of
// 1,000 sealed segments with nothing to extend: "candidates" is catchUpIndexes as it is, reading
// the cached candidate list; "walk" is the search it replaced, two passes over every segment of
// the shard under its read lock.
func BenchmarkCatchUpTargetSearch(b *testing.B) {
	c := New(Options{AppendOnly: true, SegmentSize: 2 << 10, ValueAttrs: []string{"ClusterId"}})
	defer c.Close()
	c.holdCatchUp()
	sh := c.shards[0]
	for i := 0; ; i++ {
		sh.mu.RLock()
		n := len(sh.segs)
		sh.mu.RUnlock()
		if n > 1000 {
			break
		}
		ad := classad.New()
		ad.InsertAttr("ClusterId", int64(i))
		ad.InsertAttrString("Pad", "xxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxx")
		if err := c.Put(nil, ad); err != nil {
			b.Fatal(err)
		}
	}
	c.Reindex()
	spec := c.spec.Load()
	b.Run("candidates", func(b *testing.B) {
		for i := 0; i < b.N; i++ {
			c.catchUpIndexes()
		}
	})
	b.Run("walk", func(b *testing.B) {
		for i := 0; i < b.N; i++ {
			sh.mu.RLock()
			indexed := false
			for _, seg := range sh.segs {
				if seg == nil {
					continue
				}
				if mm := seg.msidx.Load(); mm != nil && mm.specGen == spec.gen {
					indexed = true
				} else if si := seg.idx.Load(); si != nil && si.specGen == spec.gen {
					indexed = true
				}
			}
			n := 0
			for _, seg := range sh.segs {
				if seg == nil || seg.used == 0 || seg.msidx.Load() != nil {
					continue
				}
				if catchUpDue(seg.idx.Load(), seg.used, spec, indexed, indexCatchUpBytes) {
					n++
				}
			}
			sh.mu.RUnlock()
			_ = n
		}
	})
}
