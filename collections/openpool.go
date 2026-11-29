package collections

import (
	"runtime"
	"sync"
	"sync/atomic"
)

// Bounded parallelism for the per-segment phases of a shard's open.
//
// Opening a large store is bound by storage latency, not CPU: each segment costs a handful of
// small reads (its first record, its trailer, its sidecar's trailer and checksummed sections),
// and on a network block device each read that misses the page cache is a round trip. Walked
// one segment at a time, a 7,000-segment table spent tens of minutes at a few percent of one
// core, waiting on one fault after another. The segments are independent of each other for
// those reads, so a small pool keeps several faults in flight at once.
//
// Only work that touches nothing but its own segment runs in the pool. Everything that must
// observe a global order -- the segment sort and id assignment, directory replay and
// supersession, intern-id assignment, schema canonicalisation, the open diagnostics, eviction
// from the shard directory -- runs afterwards on the opening goroutine, in segment order, over
// the per-segment results.

// openPoolMaxWorkers caps the goroutines one shard's open runs per phase. The work is
// latency-bound, so the useful number is the number of reads worth keeping in flight against
// the device rather than the number of cores; it is capped because a catalog opens its tables
// concurrently, and every table's pool adds to the faults the device has queued at once.
const openPoolMaxWorkers = 16

// openPoolMinSegments is the segment count below which a phase runs on the opening goroutine
// alone. A small shard opens in milliseconds; starting goroutines for it buys nothing.
const openPoolMinSegments = 64

// Test seams: a positive value replaces the worker count, or the segment count below which a
// phase stays on the opening goroutine. Zero in production.
var (
	openPoolWorkersOverride int
	openPoolMinOverride     int
)

// openSegIOHook, when non-nil, is called once per segment by each pooled open phase, from the
// goroutine doing that segment's work and at the point where the segment's bytes are first
// read. A test uses it to inject storage latency. Nil in production.
var openSegIOHook func(OpenPhase)

// openPublishDict names the dictionary-publication phase for openSegIOHook. It is not an
// OpenProgress phase: that phase reports no progress.
const openPublishDict OpenPhase = "publish_dict"

func openSegIO(phase OpenPhase) {
	if h := openSegIOHook; h != nil {
		h(phase)
	}
}

// openPoolWorkers returns how many goroutines a phase over n segments runs on.
func openPoolWorkers(n int) int {
	minSegs := openPoolMinSegments
	if openPoolMinOverride > 0 {
		minSegs = openPoolMinOverride
	}
	if n < minSegs {
		return 1
	}
	w := min(runtime.GOMAXPROCS(0)*2, openPoolMaxWorkers)
	if openPoolWorkersOverride > 0 {
		w = openPoolWorkersOverride
	}
	return max(1, min(w, n))
}

// runOpenPool calls fn(i) for every i in [0, n) on up to workers goroutines and returns once
// every call has. Indices are claimed in increasing order, so the reads follow the files the way
// the sequential loop's did. fn must touch only what belongs to index i (its slot of a result
// slice, its own segment) plus state that is safe to share (atomic counters, mutex-guarded
// registries).
//
// stop, when non-nil, is consulted before an index is claimed: an index above stop() is skipped,
// which lets a phase that fails at index k avoid starting work past k. Indices below k still run,
// as they would have sequentially.
//
// With one worker it is exactly the sequential loop: fn runs on the caller's goroutine, in order,
// with prog stepped before each index.
func runOpenPool(n, workers int, prog *openProgressReporter, stop func() int, fn func(i int)) {
	if workers <= 1 {
		for i := 0; i < n; i++ {
			if stop != nil && i > stop() {
				return
			}
			prog.step(i)
			fn(i)
		}
		return
	}
	var (
		next   atomic.Int64
		progMu sync.Mutex
		done   int
		wg     sync.WaitGroup
	)
	for range workers {
		wg.Go(func() {
			for {
				i := int(next.Add(1) - 1)
				if i >= n || (stop != nil && i > stop()) {
					return
				}
				fn(i)
				progMu.Lock()
				done++
				prog.step(done)
				progMu.Unlock()
			}
		})
	}
	wg.Wait()
}
