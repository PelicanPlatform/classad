package collections

import (
	"sync/atomic"
	"time"

	"github.com/PelicanPlatform/classad/collections/wire"
)

// wireRowBatch is one worker's assembled wire-form rows: row i occupies
// buf[offs[i]:offs[i+1]] (offs always starts with 0). Rows build DIRECTLY into
// the arena -- the subset assembler appends to it -- so a row is copied exactly
// once between the decompressed record and the consumer.
type wireRowBatch struct {
	buf  []byte
	offs []int
}

// wireBatchArena is a worker's target arena size before handing rows to the
// yielding goroutine -- large enough to amortize channel handoffs, small enough
// that W workers' in-flight arenas stay a few hundred KB total.
const wireBatchArena = 64 << 10

// wirePrefixBytes is how much of a compressed record a projected scan
// decompresses first: the hot region is encoded as a physical prefix (hot
// header + hot entries, typically ~1-2KB for a monitoring hot set), so this
// covers it with margin. A subset that the prefix cannot satisfy -- offsets
// beyond it, a projected attribute that is cold -- falls back to a full
// decompress of that record.
const wirePrefixBytes = 3 << 10

// runParallelWireScan fans the wire-row subset scan across the collection's
// segment windows, using the same worker budget, work-size gate and
// work-stealing pattern as runParallelQuery: per-record ZSTD decompression is
// the scan's dominant cost and is embarrassingly parallel across segments.
// Rows arrive at yield in arbitrary order (queries do not order rows).
//
// Returns false without consuming the yield when parallelism is not engaged -- too little work or no
// budget -- and the caller runs the serial path.
//
// An encrypted collection used to be excluded here too, on the grounds that the Sealer contract is
// single-goroutine per pass. That is not the contract wire.Sealer states, and it is not what the code
// does: the parallel QUERY path already opens sealed values from its workers (parallel_scan.go), and the
// only implementation, dataKeySealer, is safe for concurrent use (crypt.AEAD gives each call its own
// cipher, with a crypto/rand nonce). Excluding encrypted stores cost them parallel wire scans for a
// constraint that was never true.
func (c *Collection) runParallelWireScan(sel *wireSubsetSelector, needed int, yield func([]byte) bool) bool {
	return c.runParallelWireScanAs(sel, needed, nil, yield)
}

// runParallelWireScanAs is runParallelWireScan timed into ph (nil: untimed), as
// runParallelWireQuery times itself: the snapshot, the waits for workers and the rows handed on,
// with the workers' own time summed apart.
func (c *Collection) runParallelWireScanAs(sel *wireSubsetSelector, needed int, ph *QueryPhases, yield func([]byte) bool) bool {
	var gq queryPlan
	if ph != nil {
		gq.stats = &ScanStats{Phases: ph} // timed: its counts are discarded, as the unconstrained scan's always were
	}
	tasks, totalBytes, release := c.gatherTasksPruned(gq)
	W := 0
	if c.qsem != nil && len(tasks) >= 2 && totalBytes >= c.parallelMinBytes {
		want := c.queryPar
		if want > len(tasks) {
			want = len(tasks)
		}
		W = tryAcquire(c.qsem, want)
	}
	if W < 2 {
		for i := 0; i < W; i++ {
			<-c.qsem
		}
		release()
		return false
	}
	defer release()
	defer func() {
		for i := 0; i < W; i++ {
			<-c.qsem
		}
	}()

	// The key that opens a sealed value during assembly -- nil unless the store encrypts at rest,
	// read once rather than per record. The serial scan passes the same thing; passing nil here
	// did not leave an encrypted value sealed, it made the whole row fail to assemble and be
	// skipped, so a projection naming an encrypted attribute returned every ad stripped of it,
	// silently and only on the parallel path.
	seal := c.renderKey(sel.redact)

	workerBusy := workerBusySlots(ph, W)
	results := make(chan wireRowBatch, W)
	// Arena free-list: the consumer recycles drained batches back to the workers,
	// so a steady scan reuses ~2W arenas total instead of allocating one per 64KB
	// of result (a whole-pool unprojected scan would otherwise churn tens of MB of
	// garbage per query). getBatch falls back to allocation only until the pool
	// warms.
	recycle := make(chan wireRowBatch, 2*W+2)
	getBatch := func() wireRowBatch {
		select {
		case b := <-recycle:
			b.buf = b.buf[:0]
			b.offs = append(b.offs[:0], 0)
			return b
		default:
			return wireRowBatch{buf: make([]byte, 0, wireBatchArena), offs: []int{0}}
		}
	}
	var next int64
	var stopped atomic.Bool
	wg := workerGroup{stop: &stopped}
	for i := 0; i < W; i++ {
		wg.Go(func() {
			wi := i
			var dbuf []byte
			// Per-worker, like dbuf and sc: it holds reusable buffers and a resolved-projection
			// cache, so one shared between workers would both race and corrupt rows.
			var narrow wireNarrower
			asm := c.newWireRowAssembler(sel)
			// Adaptive prefix gate: a stretch of records that cannot be served from
			// their prefix (not yet re-encoded hot-first, or the projection is not
			// hot-covered) would pay a wasted prefix decompress each -- so after
			// eight consecutive fallbacks the worker stops trying for the rest of
			// its scan. Any success re-arms it.
			usePrefix := true
			consecFail := 0
			batch := getBatch()
			flush := func() {
				if len(batch.offs) > 1 {
					results <- batch
					batch = getBatch()
				}
			}
			for {
				if stopped.Load() {
					return
				}
				idx := int(atomic.AddInt64(&next, 1)) - 1
				if idx >= len(tasks) {
					flush()
					return
				}
				var t0 time.Time
				if workerBusy != nil {
					t0 = phaseClock()
				}
				dict := tasks[idx].win.dict()
				c.forEachVisibleWindowKeyed(tasks[idx].s0, tasks[idx].win, sealedUseFor(sel.redact), func(key, ad []byte, codec Codec) bool {
					if stopped.Load() {
						return false
					}
					if isSystemKeyBytes(key) {
						return true
					}
					start := len(batch.buf)
					if dict != nil {
						// Interned segment: the prefix/hot-first inline renderer needs inline
						// wire, so fully decompress and flatten via the dict, then subset.
						// Narrowing to the projection in the segment's own id space FIRST is
						// what keeps the flatten from re-encoding the whole ad (see
						// narrowProjected) -- the serial scan does the same.
						w, err := codec.Decompress(dbuf[:0], ad)
						dbuf = w
						if err != nil {
							return true
						}
						nw := c.narrowProjected(&narrow, sel, dict, w)
						out, ok := asm.appendRowConverted(batch.buf, dict, nw, needed, seal)
						if !ok {
							batch.buf = out[:start]
							return true
						}
						batch.buf = out
						batch.offs = append(batch.offs, len(out))
						if len(batch.buf) >= wireBatchArena {
							flush()
						}
						return true
					}
					// Projected reads try a PREFIX decompress first: the hot region is
					// a physical prefix of the record, so a hot-covered projection
					// never decompresses the rest. A truncated parse (or an unmet
					// selection) falls back to the full record.
					if pd, canPrefix := codec.(PrefixDecompressor); canPrefix && usePrefix && needed > 0 {
						w, perr := pd.DecompressPrefix(dbuf[:0], ad, wirePrefixBytes)
						dbuf = w
						if perr == nil {
							if out, ok := asm.appendRow(batch.buf, wire.Ad(w), needed, seal); ok {
								consecFail = 0
								batch.buf = out
								batch.offs = append(batch.offs, len(out))
								if len(batch.buf) >= wireBatchArena {
									flush()
								}
								return true
							} else {
								batch.buf = out[:start]
							}
						}
						consecFail++
						if consecFail >= 8 {
							usePrefix = false
						}
					}
					w, err := codec.Decompress(dbuf[:0], ad)
					dbuf = w
					if err != nil {
						return true // undecodable record: skip, matching the serial scan
					}
					out, ok := asm.appendRow(batch.buf, wire.Ad(w), needed, seal)
					if !ok {
						batch.buf = out[:start] // discard the partial append
						return true
					}
					batch.buf = out
					batch.offs = append(batch.offs, len(out))
					if len(batch.buf) >= wireBatchArena {
						flush()
					}
					return true
				})
				if workerBusy != nil {
					workerBusy[wi] += phaseClock().Sub(t0) // includes a send blocked on a full results channel
				}
			}
		})
	}
	go func() {
		wg.Wait()
		close(results)
	}()
	// Deferred in this order so the drain runs first: a worker's panic is re-raised here only once
	// every worker has returned, and a panic in yield still stops and waits for them before release()
	// unpins what they read.
	defer wg.rethrow()
	defer stopAndDrain(&stopped, results)
	// Runs after stopAndDrain, so every worker has returned and its busy time is final.
	defer func() {
		for _, b := range workerBusy {
			ph.addWorker(b)
		}
	}()
	for {
		m := ph.Mark()
		b, ok := <-results
		ph.Record(PhaseWorkerWait, m)
		if !ok {
			break
		}
		m = ph.Mark()
		stop := false
		for i := 0; i+1 < len(b.offs); i++ {
			if !yield(b.buf[b.offs[i]:b.offs[i+1]]) {
				stop = true
				break
			}
		}
		select {
		case recycle <- b:
		default: // free-list full; let the arena be collected
		}
		ph.Record(PhaseEmit, m)
		if stop {
			stopped.Store(true)
			for range results {
				// drain so the workers and closer finish
			}
			return true
		}
	}
	return true
}
