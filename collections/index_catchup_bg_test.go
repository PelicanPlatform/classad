package collections

import (
	"fmt"
	"math/rand"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/PelicanPlatform/classad/classad"
	"github.com/PelicanPlatform/classad/collections/vm"
)

// bgQueueAd is a small job ad: Grp and JobStatus are indexed, Pad makes records big enough that a
// few dozen updates cross indexCatchUpBytes.
func bgQueueAd(id, grp, status int, pad string) *classad.ClassAd {
	ad := classad.New()
	ad.InsertAttr("ClusterId", int64(id))
	ad.InsertAttr("Grp", int64(grp))
	ad.InsertAttr("JobStatus", int64(status))
	ad.InsertAttrString("Owner", fmt.Sprintf("user%d", id%7))
	ad.InsertAttrString("Pad", pad)
	return ad
}

func bgKey(id int) []byte { return []byte(fmt.Sprintf("job.%d", id)) }

// openBgQueue opens an in-memory indexed table: the catch-up logic is the same as on disk, and a
// durable commit per write would make these tests fsync-bound. openBgQueueDisk is the persistent
// variant, for the paths that differ (sidecar-sealed segments, Close's write-out).
func openBgQueue(t *testing.T, shards, deltaMax, segSize int) *Collection {
	t.Helper()
	c := New(bgQueueOptions(shards, deltaMax, segSize))
	t.Cleanup(func() { c.Close() })
	return c
}

func openBgQueueDisk(t *testing.T, shards, deltaMax, segSize int) *Collection {
	t.Helper()
	opts := bgQueueOptions(shards, deltaMax, segSize)
	opts.Dir = t.TempDir()
	c, err := Open(opts)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	return c
}

func bgQueueOptions(shards, deltaMax, segSize int) Options {
	return Options{Shards: shards, DeltaMax: deltaMax, SegmentSize: segSize,
		ValueAttrs:       []string{"ClusterId", "Grp", "JobStatus"},
		CategoricalAttrs: []string{"Owner"}}
}

// maxUncoveredTail reports the longest uncovered tail of any unsealed segment that carries an
// index under the current configuration, and whether any unsealed, nonempty segment has none.
func maxUncoveredTail(c *Collection) (tail int, unindexed bool) {
	spec := c.spec.Load()
	for _, sh := range c.shards {
		sh.mu.RLock()
		for _, seg := range sh.segs {
			if seg == nil || seg.used == 0 || seg.msidx.Load() != nil {
				continue
			}
			si := seg.idx.Load()
			if si == nil || si.specGen != spec.gen {
				unindexed = true
				continue
			}
			tail = max(tail, seg.used-int(si.upto))
		}
		sh.mu.RUnlock()
	}
	return
}

// bgIndexAll writes a few records to every shard and reindexes, so each shard holds an index the
// catch-up keeps current: Reindex of an empty store builds none, and catch-up leaves a shard with
// no index alone. It holds the schedule while it does so.
func bgIndexAll(t *testing.T, c *Collection, pad string) {
	t.Helper()
	c.holdCatchUp()
	for i := 0; i < 100; i++ {
		if err := c.Put(bgKey(i), bgQueueAd(i, i%10, 0, pad)); err != nil {
			t.Fatal(err)
		}
	}
	c.Reindex()
	if tail, unindexed := maxUncoveredTail(c); tail != 0 || unindexed {
		t.Fatalf("after Reindex: tail %d, unindexed segment %v", tail, unindexed)
	}
	c.releaseCatchUp()
}

// waitFor polls cond until it holds or the deadline passes.
func waitFor(t *testing.T, d time.Duration, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(d)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out after %v waiting for %s", d, what)
		}
		time.Sleep(2 * time.Millisecond)
	}
}

// TestBackgroundCatchUpAfterWrites: writes through every commit path that grow the uncovered tails
// past indexCatchUpBytes get them extended by background work, with no read anywhere.
func TestBackgroundCatchUpAfterWrites(t *testing.T) {
	t.Parallel()
	pad := strings.Repeat("p", 200)
	writers := map[string]func(c *Collection, i int) error{
		"put": func(c *Collection, i int) error { return c.Put(bgKey(i), bgQueueAd(i, i%10, 2, pad)) },
		"update": func(c *Collection, i int) error {
			return c.Update([]AdUpdate{{Key: bgKey(i), Ad: bgQueueAd(i, i%10, 2, pad)}})
		},
		"update-old": func(c *Collection, i int) error {
			return c.UpdateOld([]OldAdUpdate{{Key: bgKey(i), Text: bgQueueAd(i, i%10, 2, pad).MarshalOld()}})
		},
		"txn": func(c *Collection, i int) error {
			w := c.Begin()
			w.Put(bgKey(i), bgQueueAd(i, i%10, 2, pad))
			w.Commit()
			return nil
		},
	}
	for name, write := range writers {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			c := openBgQueue(t, 4, 0, 0)
			c.catchUp.quiet, c.catchUp.maxDelay = 5*time.Millisecond, 50*time.Millisecond
			bgIndexAll(t, c, pad)
			runs0, ext0 := c.catchUp.runs.Load(), c.catchUp.bgExtended.Load()
			for i := 0; i < 400; i++ {
				if err := write(c, i); err != nil {
					t.Fatal(err)
				}
			}
			waitFor(t, 5*time.Second, "background catch-up", func() bool {
				tail, _ := maxUncoveredTail(c)
				return tail <= indexCatchUpBytes && c.catchUp.bgExtended.Load() > ext0
			})
			if c.catchUp.runs.Load() == runs0 {
				t.Fatal("tails were extended but no background pass ran")
			}
			if n := c.catchUp.readExtended.Load(); n != 0 {
				t.Fatalf("no read ran, yet %d read catch-ups were counted", n)
			}
		})
	}
}

// TestBackgroundCatchUpRetriesWhenBusy: a pass that finds reindexMu held (a Reindex in flight)
// re-arms itself, so the tail is still caught up once the lock frees, with no further write to
// schedule it.
func TestBackgroundCatchUpRetriesWhenBusy(t *testing.T) {
	t.Parallel()
	c := openBgQueue(t, 2, 0, 0)
	c.catchUp.quiet, c.catchUp.maxDelay = time.Millisecond, 5*time.Millisecond
	pad := strings.Repeat("r", 300)
	bgIndexAll(t, c, pad)
	c.reindexMu.Lock()
	for i := 0; i < 200; i++ {
		if err := c.Put(bgKey(i), bgQueueAd(i, 1, 1, pad)); err != nil {
			c.reindexMu.Unlock()
			t.Fatal(err)
		}
	}
	deadline := time.Now().Add(5 * time.Second)
	for c.catchUp.retries.Load() == 0 {
		if time.Now().After(deadline) {
			c.reindexMu.Unlock()
			t.Fatal("no background pass found reindexMu busy and re-armed")
		}
		time.Sleep(time.Millisecond)
	}
	if n := c.catchUp.bgExtended.Load(); n != 0 {
		c.reindexMu.Unlock()
		t.Fatalf("a pass extended %d indexes with reindexMu held", n)
	}
	c.reindexMu.Unlock()
	waitFor(t, 5*time.Second, "the retried pass", func() bool {
		tail, _ := maxUncoveredTail(c)
		return tail <= indexCatchUpBytes && c.catchUp.bgExtended.Load() > 0
	})
}

// TestBackgroundCatchUpCoalesced: a burst of commits arms ONE job, and it waits for the burst to
// end; a table that never goes quiet still catches up within the maximum delay.
func TestBackgroundCatchUpCoalesced(t *testing.T) {
	t.Parallel()
	pad := strings.Repeat("p", 200)
	t.Run("burst", func(t *testing.T) {
		c := openBgQueue(t, 2, 0, 0)
		// A quiet interval no burst below can outlast, and no maximum delay to cut it short.
		c.catchUp.quiet, c.catchUp.maxDelay = time.Hour, time.Hour
		for i := 0; i < 500; i++ {
			if err := c.Put(bgKey(i%50), bgQueueAd(i%50, i%10, i%3, pad)); err != nil {
				t.Fatal(err)
			}
		}
		if !c.catchUp.pending.Load() {
			t.Fatal("500 commits armed no catch-up job")
		}
		c.catchUp.mu.Lock()
		first := c.catchUp.first
		c.catchUp.mu.Unlock()
		for i := 0; i < 100; i++ {
			if err := c.Put(bgKey(i%50), bgQueueAd(i%50, i%10, i%3, pad)); err != nil {
				t.Fatal(err)
			}
		}
		c.catchUp.mu.Lock()
		again := c.catchUp.first
		c.catchUp.mu.Unlock()
		if again != first {
			t.Fatal("a commit while a job was pending re-armed it: each write must not schedule its own")
		}
		// Two writers can both find pending clear and race into armCatchUp; the second must not
		// re-arm the job the first armed.
		time.Sleep(time.Millisecond)
		c.armCatchUp(time.Hour)
		c.catchUp.mu.Lock()
		again = c.catchUp.first
		c.catchUp.mu.Unlock()
		if again != first {
			t.Fatal("armCatchUp re-armed a pending job")
		}
		if n := c.catchUp.runs.Load(); n != 0 {
			t.Fatalf("%d passes ran inside the quiet interval", n)
		}
	})
	t.Run("quiet", func(t *testing.T) {
		c := openBgQueue(t, 2, 0, 0)
		c.catchUp.quiet, c.catchUp.maxDelay = 150*time.Millisecond, time.Hour
		start := time.Now()
		for i := 0; i < 300; i++ {
			if err := c.Put(bgKey(i%50), bgQueueAd(i%50, i%10, i%3, pad)); err != nil {
				t.Fatal(err)
			}
		}
		burst := time.Since(start)
		waitFor(t, 5*time.Second, "the pass after the burst", func() bool { return c.catchUp.runs.Load() > 0 })
		time.Sleep(300 * time.Millisecond) // anything else that was going to run has
		if burst < c.catchUp.quiet {
			// The whole burst fit inside one quiet interval, so exactly one pass may follow it.
			if n := c.catchUp.runs.Load(); n != 1 {
				t.Fatalf("a %v burst of 300 commits ran %d passes, want 1", burst, n)
			}
		} else if n := c.catchUp.runs.Load(); n > 300/10 {
			t.Fatalf("a %v burst of 300 commits ran %d passes: not coalesced", burst, n)
		}
	})
	t.Run("waits-for-quiet", func(t *testing.T) {
		c := openBgQueue(t, 2, 0, 0)
		// Written every 2ms for 400ms against a 150ms quiet interval and no maximum delay: the
		// table is never quiet, so nothing may run until the writes stop.
		c.catchUp.quiet, c.catchUp.maxDelay = 150*time.Millisecond, time.Hour
		deadline := time.Now().Add(400 * time.Millisecond)
		for i := 0; time.Now().Before(deadline); i++ {
			if err := c.Put(bgKey(i%50), bgQueueAd(i%50, i%10, i%3, pad)); err != nil {
				t.Fatal(err)
			}
			time.Sleep(2 * time.Millisecond)
		}
		if n := c.catchUp.runs.Load(); n != 0 {
			t.Fatalf("%d passes ran while the table was written every 2ms (quiet interval 150ms)", n)
		}
		waitFor(t, 5*time.Second, "the pass once the writes stopped", func() bool { return c.catchUp.runs.Load() > 0 })
	})
	t.Run("never-quiet", func(t *testing.T) {
		c := openBgQueue(t, 2, 0, 0)
		// The table is written every millisecond, so it is never quiet for 50ms: only the
		// maximum delay can start a pass.
		c.catchUp.quiet, c.catchUp.maxDelay = 50*time.Millisecond, 60*time.Millisecond
		start := time.Now()
		deadline := start.Add(600 * time.Millisecond)
		commits := 0
		for i := 0; time.Now().Before(deadline); i++ {
			if err := c.Put(bgKey(i%50), bgQueueAd(i%50, i%10, i%3, pad)); err != nil {
				t.Fatal(err)
			}
			commits++
			time.Sleep(time.Millisecond)
		}
		n := c.catchUp.runs.Load()
		elapsed := time.Since(start)
		if n == 0 {
			t.Fatalf("%d commits over 600ms, never quiet, and no pass ran: the maximum delay does not bound it", commits)
		}
		// Coalescing promises at most one pass per maximum delay, whatever the commit rate. The old
		// bound, a fifth of the commits, assumed a commit took about the 1ms sleep. On a loaded CI
		// runner a commit took ~25ms, so 24 commits allowed 4 passes while the 600ms legitimately
		// held 7 ("7 passes for 24 commits: not coalesced"). A pass per commit still fails this.
		if limit := int64(elapsed/c.catchUp.maxDelay) + 1; n > limit {
			t.Fatalf("%d passes in %v for %d commits: more than one per %v maximum delay, not coalesced",
				n, elapsed, commits, c.catchUp.maxDelay)
		}
	})
}

// TestBackgroundCatchUpNotForUnindexedStore: a collection with no index configured schedules
// nothing.
func TestBackgroundCatchUpNotForUnindexedStore(t *testing.T) {
	t.Parallel()
	c, err := Open(Options{Dir: t.TempDir(), Shards: 2})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	for i := 0; i < 200; i++ {
		if err := c.Put(bgKey(i), bgQueueAd(i, 0, 0, strings.Repeat("p", 200))); err != nil {
			t.Fatal(err)
		}
	}
	if c.catchUp.pending.Load() {
		t.Fatal("a store with no index configured armed a catch-up job")
	}
}

// bgModel is the truth a differential compares reads against: each live key's indexed values.
type bgModel map[int][2]int // id -> {Grp, JobStatus}

func (m bgModel) want(pred func(grp, st int) bool) []int64 {
	var out []int64
	for id, v := range m {
		if pred(v[0], v[1]) {
			out = append(out, int64(id))
		}
	}
	slices.Sort(out)
	return out
}

type bgQuery struct {
	expr string
	pred func(grp, st int) bool
}

var bgQueries = []bgQuery{
	{"Grp == 3", func(g, _ int) bool { return g == 3 }},
	{"JobStatus == 2", func(_, s int) bool { return s == 2 }},
	{"Grp >= 7 && JobStatus == 1", func(g, s int) bool { return g >= 7 && s == 1 }},
	{"Grp == 1 || JobStatus == 4", func(g, s int) bool { return g == 1 || s == 4 }},
	{"Grp < 2", func(g, _ int) bool { return g < 2 }},
}

func bgRead(t *testing.T, c *Collection, expr string) []int64 {
	t.Helper()
	q, err := vm.Parse(expr)
	if err != nil {
		t.Fatal(err)
	}
	var out []int64
	for ad := range c.Query(q) {
		v, ok := ad.EvaluateAttrInt("ClusterId")
		if !ok {
			t.Fatal("row has no ClusterId")
		}
		out = append(out, v)
	}
	slices.Sort(out)
	return out
}

// TestReadBeforeBackgroundCatchUpDifferential is the correctness bar: an indexed read that runs
// after writes and BEFORE background catch-up has run -- walking tails of every length, below and
// above the read's own threshold -- returns exactly the rows it returns after the catch-up, and
// both equal the model. Many random interleavings of puts, updates, deletes and reads, on a plain
// store and a delta-record store, with segment rotation.
func TestReadBeforeBackgroundCatchUpDifferential(t *testing.T) {
	t.Parallel()
	for _, deltaMax := range []int{0, 8} {
		for seed := int64(1); seed <= 7; seed++ {
			disk := seed == 7 // one interleaving per store kind on disk: durable commits are slow
			t.Run(fmt.Sprintf("delta=%d/seed=%d/disk=%v", deltaMax, seed, disk), func(t *testing.T) {
				t.Parallel()
				r := rand.New(rand.NewSource(seed))
				open := openBgQueue
				if disk {
					open = openBgQueueDisk
				}
				c := open(t, 2, deltaMax, 64<<10)
				pad := strings.Repeat("q", 50+r.Intn(200))
				bgIndexAll(t, c, pad)
				c.holdCatchUp()
				// Reads never extend for odd seeds, and extend tails over 16 KiB for even ones.
				c.catchUp.readTail = []int{16 << 10, 1 << 30}[seed%2]
				model := bgModel{}
				for i := 0; i < 100; i++ {
					model[i] = [2]int{i % 10, 0} // what bgIndexAll wrote
				}
				rounds := 25
				if disk {
					rounds = 8
				}
				longTails := 0 // rounds whose read met a tail catch-up would have extended
				for round := 0; round < rounds; round++ {
					// A batch of writes of random size: some leave tails under indexCatchUpBytes,
					// some several segments' worth.
					nw := []int{3, 40, 400}[r.Intn(3)]
					for k := 0; k < nw; k++ {
						id := r.Intn(300)
						switch op := r.Intn(10); {
						case op == 0:
							c.Delete(bgKey(id))
							delete(model, id)
						case op < 4 && deltaMax > 0:
							if _, live := model[id]; !live {
								continue
							}
							st := r.Intn(5)
							w := c.Begin()
							p := classad.New()
							p.InsertAttr("JobStatus", int64(st))
							w.PatchAttrs(bgKey(id), p, nil)
							w.Commit()
							model[id] = [2]int{model[id][0], st}
						default:
							g, st := r.Intn(10), r.Intn(5)
							if err := c.Put(bgKey(id), bgQueueAd(id, g, st, pad)); err != nil {
								t.Fatal(err)
							}
							model[id] = [2]int{g, st}
						}
					}
					if r.Intn(6) == 0 {
						c.Reindex()
					}
					q := bgQueries[r.Intn(len(bgQueries))]
					want := model.want(q.pred)
					if tail, _ := maxUncoveredTail(c); tail > indexCatchUpBytes {
						longTails++
					}
					before := bgRead(t, c, q.expr)
					if !slices.Equal(before, want) {
						tail, _ := maxUncoveredTail(c)
						t.Fatalf("round %d %q before catch-up (tail %d): got %d rows %v, want %d %v",
							round, q.expr, tail, len(before), before, len(want), want)
					}
					c.catchUpIndexesOver(indexCatchUpBytes, true)
					if tail, _ := maxUncoveredTail(c); tail > indexCatchUpBytes {
						t.Fatalf("round %d: catch-up left a %d-byte tail", round, tail)
					}
					after := bgRead(t, c, q.expr)
					if !slices.Equal(after, before) {
						t.Fatalf("round %d %q: %v before catch-up, %v after", round, q.expr, before, after)
					}
				}
				if longTails == 0 {
					t.Fatal("no read met a tail longer than indexCatchUpBytes: the differential compared nothing")
				}
				if c.catchUp.readTail < 1<<30 && c.catchUp.readExtended.Load() == 0 {
					t.Fatal("the low read threshold never made a read extend: the synchronous arm went untested")
				}
			})
		}
	}
}

// TestReadsDuringBackgroundCatchUpDifferential runs the real schedule (a 1ms quiet interval) under
// a writer whose every write keeps each key's indexed values, so the answer to every query is
// fixed: reads that land before, during and after background passes must all return it.
func TestReadsDuringBackgroundCatchUpDifferential(t *testing.T) {
	t.Parallel()
	c := openBgQueue(t, 4, 8, 64<<10)
	c.catchUp.quiet, c.catchUp.maxDelay = time.Millisecond, 5*time.Millisecond
	model := bgModel{}
	pad := strings.Repeat("z", 120)
	for id := 0; id < 300; id++ {
		g, st := id%10, id%5
		if err := c.Put(bgKey(id), bgQueueAd(id, g, st, pad)); err != nil {
			t.Fatal(err)
		}
		model[id] = [2]int{g, st}
	}
	c.Reindex()
	stop := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		r := rand.New(rand.NewSource(9))
		for i := 0; ; i++ {
			select {
			case <-stop:
				return
			default:
			}
			id := r.Intn(300)
			v := model[id] // read-only after the fill: no race
			if i%3 == 0 {
				w := c.Begin()
				p := classad.New()
				p.InsertAttr("JobStatus", int64(v[1]))
				w.PatchAttrs(bgKey(id), p, nil)
				w.Commit()
			} else if err := c.Put(bgKey(id), bgQueueAd(id, v[0], v[1], pad)); err != nil {
				t.Error(err)
				return
			}
			if i%50 == 0 {
				time.Sleep(time.Duration(r.Intn(3)) * time.Millisecond) // let it go quiet now and then
			}
		}
	}()
	deadline := time.Now().Add(1500 * time.Millisecond)
	reads := 0
	for time.Now().Before(deadline) {
		q := bgQueries[reads%len(bgQueries)]
		if got, want := bgRead(t, c, q.expr), model.want(q.pred); !slices.Equal(got, want) {
			close(stop)
			wg.Wait()
			t.Fatalf("read %d %q: got %d rows, want %d", reads, q.expr, len(got), len(want))
		}
		reads++
	}
	close(stop)
	wg.Wait()
	if c.catchUp.bgExtended.Load() == 0 {
		t.Fatalf("%d reads under continuous writes and no background catch-up ran: the test exercised nothing", reads)
	}
	t.Logf("%d reads, %d background passes, %d background extends, %d read extends",
		reads, c.catchUp.runs.Load(), c.catchUp.bgExtended.Load(), c.catchUp.readExtended.Load())
}

// TestReadCatchUpFallbackThreshold: a read extends synchronously only a tail longer than its
// threshold, and hands a shorter one to the background.
func TestReadCatchUpFallbackThreshold(t *testing.T) {
	t.Parallel()
	pad := strings.Repeat("f", 300)
	fill := func(c *Collection, bytes int) {
		t.Helper()
		for i := 0; i < 1e6; i++ {
			if tail, _ := maxUncoveredTail(c); tail > bytes {
				return
			}
			if err := c.Put(bgKey(i%100), bgQueueAd(i%100, i%10, 1, pad)); err != nil {
				t.Fatal(err)
			}
		}
		t.Fatalf("a million writes did not leave a %d-byte tail", bytes)
	}
	t.Run("above", func(t *testing.T) {
		c := openBgQueue(t, 1, 0, 4<<20)
		bgIndexAll(t, c, pad)
		c.holdCatchUp()
		fill(c, readCatchUpBytes)
		ph := &QueryPhases{}
		q, _ := vm.Parse("Grp == 3")
		for range c.QueryRawWireStats(q, []string{"ClusterId"}, false, &ScanStats{Phases: ph}) {
		}
		if n := c.catchUp.readExtended.Load(); n != 1 {
			t.Fatalf("a read over a tail past readCatchUpBytes extended %d indexes, want 1", n)
		}
		if ph.Dur[PhaseIndexCatchUp] <= 0 {
			t.Fatal("a read that extended an index recorded no index_catchup time")
		}
		if tail, _ := maxUncoveredTail(c); tail != 0 {
			t.Fatalf("the read left a %d-byte tail", tail)
		}
	})
	t.Run("below", func(t *testing.T) {
		c := openBgQueue(t, 1, 0, 4<<20)
		bgIndexAll(t, c, pad)
		c.holdCatchUp()
		fill(c, indexCatchUpBytes*2)
		tail0, _ := maxUncoveredTail(c)
		if tail0 >= readCatchUpBytes {
			t.Fatalf("fixture tail %d is not under readCatchUpBytes", tail0)
		}
		c.releaseCatchUp()
		c.catchUp.quiet, c.catchUp.maxDelay = time.Hour, time.Hour // armed, never fires
		if c.catchUp.pending.Load() {
			t.Fatal("pending before the read; the kick below would prove nothing")
		}
		if got := bgRead(t, c, "Grp == 3"); len(got) == 0 {
			t.Fatal("the read matched nothing")
		}
		if n := c.catchUp.readExtended.Load(); n != 0 {
			t.Fatalf("a read over a %d-byte tail (threshold %d) extended %d indexes", tail0, readCatchUpBytes, n)
		}
		if tail, _ := maxUncoveredTail(c); tail != tail0 {
			t.Fatalf("the read moved the tail from %d to %d", tail0, tail)
		}
		if !c.catchUp.pending.Load() {
			t.Fatal("a read that walked a due tail did not hand it to the background")
		}
	})
}

// catchUpGoroutines counts goroutines running a catch-up job.
func catchUpGoroutines() int {
	buf := make([]byte, 1<<20)
	buf = buf[:runtime.Stack(buf, true)]
	return strings.Count(string(buf), "collections.(*Collection).fireCatchUp")
}

// TestCloseStopsCatchUp: Close cancels a pending job, waits for one in flight (which stops at its
// next segment), and leaves no goroutine and no further pass behind.
func TestCloseStopsCatchUp(t *testing.T) {
	pad := strings.Repeat("c", 300)
	t.Run("pending", func(t *testing.T) {
		c := openBgQueueDisk(t, 2, 0, 0)
		c.catchUp.quiet, c.catchUp.maxDelay = 20*time.Millisecond, 20*time.Millisecond
		for i := 0; i < 200; i++ {
			if err := c.Put(bgKey(i), bgQueueAd(i, 1, 1, pad)); err != nil {
				t.Fatal(err)
			}
		}
		if !c.catchUp.pending.Load() {
			t.Fatal("no job pending before Close; the test proves nothing")
		}
		if err := c.Close(); err != nil {
			t.Fatal(err)
		}
		runs := c.catchUp.runs.Load()
		if c.catchUp.pending.Load() {
			t.Fatal("a job is still pending after Close")
		}
		time.Sleep(100 * time.Millisecond)
		if n := c.catchUp.runs.Load(); n != runs {
			t.Fatalf("%d passes ran after Close", n-runs)
		}
		c.noteWritten()
		c.kickCatchUp()
		if c.catchUp.pending.Load() {
			t.Fatal("the schedule armed again after Close")
		}
	})
	t.Run("discard", func(t *testing.T) {
		c, err := Open(Options{Dir: t.TempDir(), Shards: 2, ValueAttrs: []string{"Grp"}})
		if err != nil {
			t.Fatal(err)
		}
		c.catchUp.quiet, c.catchUp.maxDelay = time.Hour, time.Hour // pending until something cancels it
		for i := 0; i < 200; i++ {
			if err := c.Put(bgKey(i), bgQueueAd(i, 1, 1, pad)); err != nil {
				t.Fatal(err)
			}
		}
		if !c.catchUp.pending.Load() {
			t.Fatal("no job pending before Discard; the test proves nothing")
		}
		if err := c.Discard(); err != nil {
			t.Fatal(err)
		}
		if c.catchUp.pending.Load() {
			t.Fatal("a job is still pending after Discard")
		}
		// The timer itself is stopped, not just ignored when it fires: an armed timer holds the
		// collection reachable, here for an hour.
		if c.catchUp.timer.Stop() {
			t.Fatal("Discard left the catch-up timer running")
		}
		c.noteWritten()
		if c.catchUp.pending.Load() {
			t.Fatal("the schedule armed again after Discard")
		}
	})
	t.Run("in-flight", func(t *testing.T) {
		c := openBgQueue(t, 4, 0, 0)
		c.catchUp.quiet, c.catchUp.maxDelay = time.Millisecond, time.Millisecond
		bgIndexAll(t, c, pad)
		// Occupy reindexMu, so the pass's TryLock fails and it re-arms itself; Close must then
		// cancel the re-armed job.
		c.reindexMu.Lock()
		for i := 0; i < 400; i++ {
			if err := c.Put(bgKey(i), bgQueueAd(i, 1, 1, pad)); err != nil {
				t.Fatal(err)
			}
		}
		waitFor(t, 5*time.Second, "a pass that finds reindexMu busy", func() bool { return c.catchUp.retries.Load() > 0 })
		c.reindexMu.Unlock()
		done := make(chan error, 1)
		go func() { done <- c.Close() }()
		select {
		case err := <-done:
			if err != nil {
				t.Fatal(err)
			}
		case <-time.After(10 * time.Second):
			t.Fatal("Close did not return")
		}
		runs := c.catchUp.runs.Load()
		time.Sleep(3 * catchUpMaxDelay)
		if n := c.catchUp.runs.Load(); n != runs {
			t.Fatalf("%d passes ran after Close", n-runs)
		}
	})
	t.Run("no-goroutines", func(t *testing.T) {
		for k := 0; k < 5; k++ {
			c, err := Open(Options{Dir: t.TempDir(), Shards: 2, ValueAttrs: []string{"Grp"}})
			if err != nil {
				t.Fatal(err)
			}
			c.catchUp.quiet, c.catchUp.maxDelay = time.Millisecond, 2*time.Millisecond
			for i := 0; i < 300; i++ {
				if err := c.Put(bgKey(i), bgQueueAd(i, 1, 1, pad)); err != nil {
					t.Fatal(err)
				}
			}
			if err := c.Close(); err != nil {
				t.Fatal(err)
			}
		}
		deadline := time.Now().Add(2 * time.Second)
		for catchUpGoroutines() > 0 {
			if time.Now().After(deadline) {
				t.Fatalf("%d catch-up goroutines still running 2s after Close", catchUpGoroutines())
			}
			time.Sleep(5 * time.Millisecond)
		}
	})
	t.Run("stop-maintenance", func(t *testing.T) {
		c := openBgQueue(t, 2, 0, 0)
		// A job armed now would stay pending, so the check below sees it rather than racing the
		// pass that would discard it.
		c.catchUp.quiet, c.catchUp.maxDelay = time.Hour, time.Hour
		c.StopMaintenance()
		for i := 0; i < 300; i++ {
			if err := c.Put(bgKey(i), bgQueueAd(i, 1, 1, pad)); err != nil {
				t.Fatal(err)
			}
		}
		if c.catchUp.pending.Load() || c.catchUp.runs.Load() != 0 {
			t.Fatal("a collection told to stop maintenance scheduled background catch-up")
		}
	})
	t.Run("stop-maintenance-armed", func(t *testing.T) {
		c := openBgQueue(t, 2, 0, 0)
		c.catchUp.quiet, c.catchUp.maxDelay = 30*time.Millisecond, 30*time.Millisecond
		bgIndexAll(t, c, pad)
		for i := 0; i < 300; i++ {
			if err := c.Put(bgKey(i), bgQueueAd(i, 1, 1, pad)); err != nil {
				t.Fatal(err)
			}
		}
		if !c.catchUp.pending.Load() {
			t.Fatal("no job pending; the test proves nothing")
		}
		runs := c.catchUp.runs.Load()
		c.StopMaintenance() // after the job was armed
		time.Sleep(150 * time.Millisecond)
		if n := c.catchUp.runs.Load(); n != runs {
			t.Fatalf("%d passes ran after StopMaintenance", n-runs)
		}
	})
}

// TestCloseWaitsForInFlightCatchUp: Close called while a pass is in flight does not return until
// the pass has, and the pass, finding the collection closed, extends nothing more.
func TestCloseWaitsForInFlightCatchUp(t *testing.T) {
	c := openBgQueueDisk(t, 8, 0, 0)
	c.catchUp.quiet, c.catchUp.maxDelay = time.Millisecond, time.Millisecond
	entered, release := make(chan struct{}), make(chan struct{})
	var releaseOnce sync.Once
	releaseFn := func() { releaseOnce.Do(func() { close(release) }) }
	t.Cleanup(releaseFn) // runs before openBgQueueDisk's Close, so a failure cannot hang it
	pad := strings.Repeat("w", 400)
	c.holdCatchUp()
	for i := 0; i < 200; i++ {
		if err := c.Put(bgKey(i), bgQueueAd(i, i%10, 1, pad)); err != nil {
			t.Fatal(err)
		}
	}
	c.Reindex() // every shard indexed, so the writes below leave tails to extend
	var once sync.Once
	c.catchUp.onPass = func() {
		once.Do(func() {
			close(entered)
			<-release
		})
	}
	c.releaseCatchUp()
	for i := 0; i < 2000; i++ {
		if err := c.Put(bgKey(i), bgQueueAd(i, i%10, 1, pad)); err != nil {
			t.Fatal(err)
		}
	}
	select {
	case <-entered:
	case <-time.After(10 * time.Second):
		t.Fatal("no background pass started")
	}
	if tail, _ := maxUncoveredTail(c); tail <= indexCatchUpBytes {
		t.Fatalf("tail %d: the held pass has nothing to do, so stopping it proves nothing", tail)
	}
	done := make(chan error, 1)
	go func() { done <- c.Close() }()
	select {
	case <-done:
		t.Fatal("Close returned while a background pass was still in flight")
	case <-time.After(100 * time.Millisecond):
	}
	releaseFn()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Close did not return after the pass was released")
	}
	if n := c.catchUp.bgExtended.Load(); n != 0 {
		t.Fatalf("a pass released after Close began extended %d indexes; it must stop at its next segment", n)
	}
}

// TestBackgroundCatchUpConcurrentMaintenance runs background catch-up flat out (1ms quiet) against
// writers, compaction, Reindex and, on an archive, seals and rotation, with readers checking an
// invariant answer throughout. Run it under -race.
func TestBackgroundCatchUpConcurrentMaintenance(t *testing.T) {
	t.Parallel()
	t.Run("table-compact", func(t *testing.T) {
		t.Parallel()
		c := openBgQueue(t, 2, 8, 32<<10)
		c.catchUp.quiet, c.catchUp.maxDelay = time.Millisecond, 3*time.Millisecond
		model := bgModel{}
		pad := strings.Repeat("m", 150)
		for id := 0; id < 200; id++ {
			if err := c.Put(bgKey(id), bgQueueAd(id, id%10, id%5, pad)); err != nil {
				t.Fatal(err)
			}
			model[id] = [2]int{id % 10, id % 5}
		}
		c.Reindex()
		stop := make(chan struct{})
		var wg sync.WaitGroup
		for w := 0; w < 2; w++ {
			wg.Add(1)
			go func(w int) {
				defer wg.Done()
				r := rand.New(rand.NewSource(int64(w)))
				for {
					select {
					case <-stop:
						return
					default:
					}
					id := r.Intn(200)
					v := model[id]
					if err := c.Put(bgKey(id), bgQueueAd(id, v[0], v[1], pad)); err != nil {
						t.Error(err)
						return
					}
				}
			}(w)
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; ; i++ {
				select {
				case <-stop:
					return
				case <-time.After(15 * time.Millisecond):
				}
				if i%2 == 0 {
					c.Compact()
				} else {
					c.Reindex()
				}
			}
		}()
		deadline := time.Now().Add(1500 * time.Millisecond)
		reads := 0
		for time.Now().Before(deadline) {
			q := bgQueries[reads%len(bgQueries)]
			if got, want := bgRead(t, c, q.expr), model.want(q.pred); !slices.Equal(got, want) {
				close(stop)
				wg.Wait()
				t.Fatalf("read %d %q: got %d rows, want %d", reads, q.expr, len(got), len(want))
			}
			reads++
		}
		close(stop)
		wg.Wait()
		if c.catchUp.bgExtended.Load() == 0 {
			t.Fatal("no background catch-up ran alongside the maintenance: the test exercised nothing")
		}
		t.Logf("%d reads, %d bg passes, %d bg extends", reads, c.catchUp.runs.Load(), c.catchUp.bgExtended.Load())
	})
	t.Run("archive-seal-rotate", func(t *testing.T) {
		t.Parallel()
		a, err := CreateArchive(ArchiveOptions{Dir: t.TempDir(), SegmentSize: 32 << 10,
			ValueAttrs: []string{"ClusterId"}, CategoricalAttrs: []string{"Owner"},
			Retention: Retention{MaxSegments: 6}})
		if err != nil {
			t.Fatal(err)
		}
		defer a.Close()
		a.c.catchUp.quiet, a.c.catchUp.maxDelay = time.Millisecond, 3*time.Millisecond
		var next atomic.Int64 // the next ClusterId to append; every id below it was appended
		stop := make(chan struct{})
		var wg sync.WaitGroup
		wg.Add(1)
		go func() {
			defer wg.Done()
			pad := strings.Repeat("a", 100)
			for {
				select {
				case <-stop:
					return
				default:
				}
				id := next.Load()
				ad := classad.New()
				ad.InsertAttr("ClusterId", id)
				ad.InsertAttrString("Owner", fmt.Sprintf("user%d", id%5))
				ad.InsertAttrString("Pad", pad)
				if err := a.Append(ad); err != nil {
					t.Error(err)
					return
				}
				next.Add(1)
			}
		}()
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-stop:
					return
				case <-time.After(10 * time.Millisecond):
				}
				if _, err := a.Rotate(float64(time.Now().Unix())); err != nil {
					t.Error(err)
					return
				}
			}
		}()
		deadline := time.Now().Add(1500 * time.Millisecond)
		reads := 0
		for time.Now().Before(deadline) {
			hi := next.Load() - 1 // appended before this read began: must be in its answer
			if hi < 10 {
				continue
			}
			lo := hi - 5 // the newest few: rotation drops whole old segments, never these
			q := mustProbeQuery(t, fmt.Sprintf("ClusterId >= %d", lo))
			got := clusterIDs(t, a, q)
			slices.Sort(got)
			for i := 1; i < len(got); i++ {
				if got[i] == got[i-1] {
					close(stop)
					wg.Wait()
					t.Fatalf("read %d: ClusterId %d returned twice", reads, got[i])
				}
			}
			for want := lo; want <= hi; want++ {
				if _, ok := slices.BinarySearch(got, want); !ok {
					close(stop)
					wg.Wait()
					t.Fatalf("read %d: ClusterId >= %d is missing %d (appended before the read)", reads, lo, want)
				}
			}
			reads++
		}
		close(stop)
		wg.Wait()
		if a.c.catchUp.bgExtended.Load() == 0 {
			t.Fatal("no background catch-up ran alongside the seals: the test exercised nothing")
		}
		t.Logf("%d reads, %d bg passes, %d bg extends, %d sealed", reads, a.c.catchUp.runs.Load(),
			a.c.catchUp.bgExtended.Load(), archiveSealedCount(a.c))
	})
}

// checkCatchUpCandidates holds the cached candidate list to its definition: after filtering out
// what it already filters (sealed since, or out of its slot), it names exactly the segments of
// segs that lack a sealed sidecar.
func checkCatchUpCandidates(t *testing.T, c *Collection, after string) {
	t.Helper()
	for i, sh := range c.shards {
		sh.mu.RLock()
		got := map[*segment]bool{}
		for _, seg := range sh.catchUpCandidates(nil) {
			// Every member is still in the shard: a removal drops the list, so it never holds a
			// retired segment reachable or offers one to be pinned.
			if int(seg.id) >= len(sh.segs) || sh.segs[seg.id] != seg {
				sh.mu.RUnlock()
				t.Fatalf("after %s: shard %d candidate list holds segment %d, which is no longer in the shard", after, i, seg.id)
			}
			if seg.msidx.Load() == nil {
				got[seg] = true
			}
		}
		want := map[*segment]bool{}
		for _, seg := range sh.segs {
			if seg != nil && seg.msidx.Load() == nil {
				want[seg] = true
			}
		}
		sh.mu.RUnlock()
		for seg := range want {
			if !got[seg] {
				t.Fatalf("after %s: shard %d segment %d lacks a sealed sidecar but is not a catch-up candidate", after, i, seg.id)
			}
		}
		for seg := range got {
			if !want[seg] {
				t.Fatalf("after %s: shard %d candidate %d is not an unsealed segment of the shard", after, i, seg.id)
			}
		}
	}
}

// warmCatchUpCandidates builds every shard's candidate list, so a mutation that forgot to
// invalidate it leaves a stale list behind for checkCatchUpCandidates to find.
func warmCatchUpCandidates(c *Collection) {
	for _, sh := range c.shards {
		sh.mu.RLock()
		sh.catchUpCandidates(nil)
		sh.mu.RUnlock()
	}
}

// TestCatchUpCandidatesFollowSegmentChanges: every operation that changes a shard's segment list
// -- rotation, Reindex, compaction, merge, retrain, retention, truncation -- leaves the cached
// catch-up candidates equal to a full walk's answer, though the list was built before it ran.
func TestCatchUpCandidatesFollowSegmentChanges(t *testing.T) {
	t.Parallel()
	pad := strings.Repeat("s", 200)
	t.Run("table", func(t *testing.T) {
		t.Parallel()
		c := openBgQueueDisk(t, 2, 8, 16<<10)
		c.holdCatchUp()
		step := func(name string, op func()) {
			t.Helper()
			warmCatchUpCandidates(c)
			op()
			checkCatchUpCandidates(t, c, name)
		}
		put := func(n int) func() {
			return func() {
				for i := 0; i < n; i++ {
					if err := c.Put(bgKey(i%150), bgQueueAd(i%150, i%10, i%5, pad)); err != nil {
						t.Fatal(err)
					}
				}
			}
		}
		step("writes that rotate", put(600))
		step("Reindex", c.Reindex)
		step("more writes", put(600))
		step("Compact", func() { c.Compact() })
		step("writes after compaction", put(300))
		step("Reindex again", c.Reindex)
		step("Truncate", c.Truncate)
		step("writes after truncation", put(300))
	})
	t.Run("archive", func(t *testing.T) {
		t.Parallel()
		a, err := CreateArchive(ArchiveOptions{Dir: t.TempDir(), SegmentSize: 8 << 10,
			ValueAttrs: []string{"ClusterId"}, CategoricalAttrs: []string{"Owner"}})
		if err != nil {
			t.Fatal(err)
		}
		defer a.Close()
		c := a.c
		c.holdCatchUp()
		id := 0
		step := func(name string, op func()) {
			t.Helper()
			warmCatchUpCandidates(c)
			op()
			checkCatchUpCandidates(t, c, name)
		}
		appendN := func(n int) func() {
			return func() {
				for k := 0; k < n; k++ {
					ad := classad.New()
					ad.InsertAttr("ClusterId", int64(id))
					ad.InsertAttrString("Owner", fmt.Sprintf("user%d", id%5))
					ad.InsertAttrString("Pad", pad)
					if err := a.Append(ad); err != nil {
						t.Fatal(err)
					}
					id++
				}
			}
		}
		for k := 0; k < 8; k++ {
			step(fmt.Sprintf("appends that seal (%d)", k), appendN(40))
		}
		step("MergePass", func() {
			a.MergePass(MergeOptions{TargetSegments: 2, TriggerSegments: 2, MinMergeBytes: 1, KeepRecent: 1})
		})
		step("appends after merge", appendN(100))
		step("RetrainDict", func() { _, _ = c.RetrainDict(500) }) //nolint:errcheck // a declined retrain changes nothing, which is also checked
		step("InternSealed", c.InternSealed)
		step("Rotate", func() {
			c.SetRetention(Retention{MaxSegments: 2})
			if _, err := a.Rotate(float64(time.Now().Unix())); err != nil {
				t.Fatal(err)
			}
		})
		step("appends after rotation", appendN(100))
		step("Truncate", a.Truncate)
		step("appends after truncation", appendN(100))
	})
}

// TestReadCatchUpCostIndependentOfSealedSegments: finding a read's catch-up targets examines the
// segments that may lack a sealed sidecar, not every segment, so its cost is the same with 100
// sealed segments as with 2000.
func TestReadCatchUpCostIndependentOfSealedSegments(t *testing.T) {
	t.Parallel()
	pad := strings.Repeat("x", 100)
	for _, kind := range []string{"archive", "table"} {
		t.Run(kind, func(t *testing.T) {
			t.Parallel()
			perRead := map[int]float64{}
			for _, nseg := range []int{100, 2000} {
				opts := Options{SegmentSize: 2 << 10, ValueAttrs: []string{"ClusterId", "Grp"}}
				if kind == "archive" {
					opts.AppendOnly = true
				} else {
					opts.Shards = 2
				}
				c := New(opts) // in memory: Reindex seals each segment's index into an anonymous sidecar
				c.holdCatchUp()
				sealed := func() (n int) {
					for _, sh := range c.shards {
						sh.mu.RLock()
						for _, seg := range sh.segs {
							if seg != nil && seg != sh.act {
								n++
							}
						}
						sh.mu.RUnlock()
					}
					return n
				}
				for i := 0; sealed() < nseg; i++ {
					var key []byte
					if kind == "table" {
						key = bgKey(i) // all distinct: nothing is superseded, so nothing compacts away
					}
					if err := c.Put(key, bgQueueAd(i, i%10, 1, pad)); err != nil {
						t.Fatal(err)
					}
				}
				c.Reindex()
				unsealed := 0
				for _, sh := range c.shards {
					for _, seg := range sh.segs {
						if seg != nil && seg.msidx.Load() == nil {
							unsealed++
						}
					}
				}
				if unsealed > len(c.shards) {
					t.Fatalf("%d segments: %d still lack a sealed sidecar after Reindex; the fixture is not the shape under test", nseg, unsealed)
				}
				q, _ := vm.Parse("Grp == 3")
				read := func() {
					for range c.QueryRawWireStats(q, []string{"ClusterId"}, false, nil) {
					}
				}
				read() // builds the candidate lists
				v0 := c.catchUp.segVisits.Load()
				const reads = 20
				for k := 0; k < reads; k++ {
					read()
				}
				perRead[nseg] = float64(c.catchUp.segVisits.Load()-v0) / reads
				c.Close()
			}
			if perRead[2000] != perRead[100] || perRead[2000] > 2 {
				t.Fatalf("catch-up examined %.1f segments per read with 100 sealed segments and %.1f with 2000; "+
					"want the same, and no more than the unsealed ones", perRead[100], perRead[2000])
			}
			t.Logf("%s: %.1f candidate segments examined per read at 100 and 2000 sealed segments", kind, perRead[100])
		})
	}
}
