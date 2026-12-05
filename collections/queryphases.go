package collections

import "time"

// Where one query's wall time went.
//
// ScanStats counts the work a scan did; it cannot say which part of that work was slow. A query
// that walked a million records in 40ms and one that walked ten in 40ms because it waited on a shard
// lock report counts that point in opposite directions and the same duration. QueryPhases is the
// time beside the counts: plain durations accumulated at phase boundaries, so a trace of one query
// can show whether it planned, waited, walked records or waited on its consumer.
//
// It costs nothing unless asked for. Every method is nil-safe and returns at once on a nil
// receiver, so the paths that carry one through a scan pay a nil check where a caller did not ask.
// A caller asks by setting ScanStats.Phases (or ColumnScanStats.Phases). Timestamps are taken at
// phase boundaries -- once per query, per shard, per segment or per batch -- and never per record:
// a clock read costs tens of nanoseconds, which is the same order as deciding a record from its
// columns.
//
// The durations are EXCLUSIVE. An interval that encloses another (a segment walk enclosing the
// frame writes its consumer made) is recorded net of what was recorded inside it, so the phases of
// one goroutine never overlap and their sum is at most the query's wall time. What the sum does
// not reach is time no phase claimed: a phase missing from the instrumentation, not a phase of its
// own. Parallel workers are kept apart for the same reason -- their time runs concurrently with the
// query goroutine's, so it is reported as a sum (WorkerBusy) beside the wall-time phases, never in
// them.
//
// This stays a plain struct of durations rather than a tracing library's span, as the rest of this
// package stays dependency-free (see opstats.go): an embedder that has one turns these into span
// data at its edge. None of it is on the dbrpc wire.

// Phase names one place a query's wall time goes. The values are not on any wire and may be
// renumbered; Name is the stable spelling.
type Phase uint8

const (
	// PhaseParse is parsing the constraint text: the dbrpc private-attribute check and the db
	// layer's compile each parse it. Sequential: before anything is read.
	PhaseParse Phase = iota
	// PhasePlan is building the scan: the query's matcher and read plan, its projection and
	// selector, and the choice of index probes. Sequential: before any segment is touched.
	PhasePlan
	// PhaseIndexCatchUp is a read bringing the unsealed segments' indexes up to date before it
	// walks index candidates (catchUpIndexes). Sequential, right after planning.
	PhaseIndexCatchUp
	// PhaseSnapshot is taking a shard's snapshot: waiting for its read lock, then freezing and
	// pinning the segment windows. Once per shard, so interleaved with the shards' walks.
	PhaseSnapshot
	// PhaseZonePrune is testing each segment's zone map against the query. Once per shard.
	PhaseZonePrune
	// PhaseIndexProbe is reading the segment indexes for candidates: the postings intersection
	// (or its skip verdict) per segment and the delta scope a candidate walk adds to it.
	// Interleaved with the walk of the candidates it produced.
	PhaseIndexProbe
	// PhaseRecords is walking records on the query goroutine: framing, decompression, deciding
	// each record from its columns or reassembling it, evaluating the constraint, projecting, and
	// the consumer's own per-record work (encoding a row, folding it into an aggregate). These
	// alternate record by record, so they are one phase; ScanStats' counts say which dominated.
	// Frame writes the consumer makes inside the walk are PhaseWrite, not this.
	PhaseRecords
	// PhaseColumnar is a columnar producer's own work: reading a block's columns, running the
	// predicate over them and gathering the matches into a batch. The batches' consumer is not in
	// it. Interleaved, batch by batch, with PhaseEncode and PhaseWrite.
	PhaseColumnar
	// PhaseDeclined is an aggregate's strategies that looked at the request and declined it
	// before one answered. Sequential: the ladder tries them in order.
	PhaseDeclined
	// PhaseAggregate is the strategy that answered an aggregate, outside any record walk inside
	// it: the whole of a columnar or index strategy, or a scan strategy's final reduction. A scan
	// strategy's walk is PhaseRecords, its planning PhasePlan.
	PhaseAggregate
	// PhaseWorkerWait is the query goroutine blocked on its parallel workers for the next batch of
	// rows. Interleaved with PhaseEmit.
	PhaseWorkerWait
	// PhaseEmit is handing rows the workers assembled to the consumer, where that is separable from
	// the walk (a parallel scan's drain). In a serial walk the same work is inside PhaseRecords.
	PhaseEmit
	// PhaseEncode is building response frames from an answer the store has already produced: an
	// aggregate's rows, a top-K, a column batch. The writes themselves are PhaseWrite.
	PhaseEncode
	// PhaseWrite is handing response frames to the connection: waiting for its writer, then
	// writing. It is dbrpc's TraceResult.WriteBlocked, recorded as a phase so the walk it
	// interrupts is reported net of it.
	PhaseWrite

	// NumPhases is the number of phases, for iterating them.
	NumPhases
)

var phaseNames = [NumPhases]string{
	PhaseParse:        "parse",
	PhasePlan:         "plan",
	PhaseIndexCatchUp: "index_catchup",
	PhaseSnapshot:     "snapshot",
	PhaseZonePrune:    "zone_prune",
	PhaseIndexProbe:   "index_probe",
	PhaseRecords:      "records",
	PhaseColumnar:     "columnar",
	PhaseDeclined:     "declined",
	PhaseAggregate:    "aggregate",
	PhaseWorkerWait:   "worker_wait",
	PhaseEmit:         "emit",
	PhaseEncode:       "encode",
	PhaseWrite:        "write",
}

// Name is the phase's stable lower-case spelling, for a span attribute or a log field.
func (p Phase) Name() string {
	if p < NumPhases {
		return phaseNames[p]
	}
	return "unknown"
}

// Sequential reports whether the phase runs as one stretch of the query rather than interleaved
// with others: planning before the first segment, the declined strategies before the one that
// answered. Only such a phase can honestly be drawn as an interval on a timeline, and only when
// QueryPhases.Contiguous confirms this query ran it in one piece. An interleaved phase's duration is
// a sum over many short stretches, and drawing it as one would show a waterfall that never
// happened.
func (p Phase) Sequential() bool {
	switch p {
	case PhaseParse, PhasePlan, PhaseIndexCatchUp, PhaseDeclined, PhaseAggregate, PhaseEncode:
		return true
	}
	return false
}

// QueryPhases accumulates, for one query, the exclusive wall time spent in each Phase. Not safe for
// concurrent use: it belongs to the goroutine running the query, and parallel workers report
// through WorkerBusy instead (see the file comment).
type QueryPhases struct {
	// Start is the query's zero: First and End are offsets from it. The caller sets it to when the
	// query began; left zero, the first Mark sets it.
	Start time.Time

	// Dur is each phase's exclusive time, summed over every interval recorded for it.
	Dur [NumPhases]time.Duration
	// First and End are the offsets from Start at which the phase's first interval began and its
	// last ended. A phase run once, with nothing recorded inside it, has End-First == Dur; see
	// Contiguous.
	First [NumPhases]time.Duration
	End   [NumPhases]time.Duration

	// Workers is how many parallel workers ran for the query, and WorkerBusy the sum of the time
	// they spent walking segments. A sum over concurrent goroutines: it can exceed the query's
	// duration and is not part of the phases above, which account for the query goroutine alone.
	Workers    int
	WorkerBusy time.Duration

	// Steps are the query's passes, inclusive intervals in the order they ran (see Step), for a
	// query with more than one; NSteps of them are filled. StepsDropped counts the steps past
	// MaxSteps that were not recorded.
	Steps        [MaxSteps]StepSpan
	NSteps       int
	StepsDropped int

	// claimed is the sum of Dur: what an enclosing interval subtracts to be exclusive.
	claimed time.Duration
}

// phaseClock is the clock every phase interval reads, the parallel workers' busy time included.
// A variable only so a test can count its reads: the untraced path must make none (see
// TestUntracedScanReadsNoClock). Nothing else may change it.
var phaseClock = time.Now

// PhaseMark is the start of an interval, from QueryPhases.Mark.
type PhaseMark struct {
	t       time.Time
	claimed time.Duration
}

// Mark starts an interval. On a nil receiver it reads no clock and returns the zero mark.
func (p *QueryPhases) Mark() PhaseMark {
	if p == nil {
		return PhaseMark{}
	}
	now := phaseClock()
	if p.Start.IsZero() {
		p.Start = now
	}
	return PhaseMark{t: now, claimed: p.claimed}
}

// Record ends the interval m started and adds it to phase ph, less whatever was recorded inside
// it. Nil-safe.
func (p *QueryPhases) Record(ph Phase, m PhaseMark) {
	if p == nil {
		return
	}
	now := phaseClock()
	d := now.Sub(m.t) - (p.claimed - m.claimed)
	if d < 0 {
		// Cannot happen with a monotonic clock and properly nested intervals; a mark taken on
		// another QueryPhases is the one way to get here, and it is better clamped than negative.
		d = 0
	}
	p.add(ph, m.t, now, d)
}

// Add records [start, end) as an interval of phase ph that encloses no other recorded interval
// (a leaf), for a caller that has already read both clocks -- dbrpc's frame writer, which times
// each write for TraceResult.WriteBlocked anyway. Nil-safe.
func (p *QueryPhases) Add(ph Phase, start, end time.Time) {
	if p == nil {
		return
	}
	if p.Start.IsZero() {
		p.Start = start
	}
	p.add(ph, start, end, end.Sub(start))
}

func (p *QueryPhases) add(ph Phase, start, end time.Time, d time.Duration) {
	if p.End[ph] == 0 && p.Dur[ph] == 0 {
		p.First[ph] = start.Sub(p.Start)
	}
	p.End[ph] = end.Sub(p.Start)
	p.Dur[ph] += d
	p.claimed += d
}

// addWorker folds one parallel worker's busy time in. Called on the query goroutine after the
// worker has finished.
func (p *QueryPhases) addWorker(busy time.Duration) {
	if p == nil {
		return
	}
	p.Workers++
	p.WorkerBusy += busy
}

// workerBusySlots is the per-worker busy-time slice a parallel scan fills when it is timed, nil
// when it is not. Assigned once, so the worker closures capture the slice header by value rather
// than moving a variable to the heap on the untraced path.
func workerBusySlots(p *QueryPhases, workers int) []time.Duration {
	if p == nil {
		return nil
	}
	return make([]time.Duration, workers)
}

// Accounted is the sum of every phase: the part of the query's wall time the phases explain.
func (p *QueryPhases) Accounted() time.Duration {
	if p == nil {
		return 0
	}
	return p.claimed
}

// Contiguous reports whether phase ph ran as one unbroken stretch, [First, End), with nothing
// recorded inside it: then, and only then, it can be drawn as one interval on a timeline. Several
// back-to-back intervals count as one stretch; an interval enclosing another phase does not, since
// its Dur is net of what it enclosed. The tolerance absorbs the clock reads between back-to-back
// intervals.
func (p *QueryPhases) Contiguous(ph Phase) bool {
	if p == nil || p.Dur[ph] == 0 {
		return false
	}
	gap := (p.End[ph] - p.First[ph]) - p.Dur[ph]
	return gap <= time.Microsecond || gap*100 <= p.Dur[ph]
}
