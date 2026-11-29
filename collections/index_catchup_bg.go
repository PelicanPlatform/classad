package collections

import (
	"sync"
	"sync/atomic"
	"time"
)

// BACKGROUND INDEX CATCH-UP.
//
// The writes that grow a segment's uncovered tail schedule its catch-up (index_extend.go), so the
// first indexed read after them no longer pays it inside its request.
//
// The schedule is one pending job per collection, however many writes arrive: a commit that finds
// a job already pending only notes the time (one atomic load and one store), and one that finds
// none arms a timer. The job runs once the collection has had no write for catchUpQuiet, so it
// does not compete with a write burst for the CPU, or once it has been pending for
// catchUpMaxDelay, so a table that is never quiet -- a queue mirror schedd-sync updates every few
// milliseconds -- still catches up a few times a second.
//
// Nothing runs while nothing is pending. The job is a time.AfterFunc rather than a goroutine per
// collection, so an idle collection holds no goroutine, and one a caller forgets to Close is not
// kept reachable by one.
//
// The job does not work out on the write path whether a tail is long enough to be worth
// extending: that needs the shard lock and every segment's index, and the job's own gather
// (catchUpIndexesOver) answers it off the write path. A write that left every tail short costs one
// gather pass a quiet interval later -- the same pass every indexed read used to run -- and
// extends nothing.
//
// The job is a reader like any other. It enters through the close gate, pins the segments it
// extends, and takes reindexMu with TryLock one segment at a time, so it never blocks a writer, a
// Reindex waits at most for one segment's extension, and a Close or StopMaintenance stops it at
// the next segment. A job that finds reindexMu busy is re-armed after catchUpMaxDelay rather than
// spinning against the Reindex that holds it. Close stops the timer and waits for a job in
// flight, so nothing runs against a collection after Close returns.

const (
	// catchUpQuiet is how long a collection must go without a write before its pending catch-up
	// runs. Long enough to coalesce a burst of commits (a transaction stream's commits are
	// sub-millisecond apart), short enough that a read arriving after a burst has ended usually
	// finds it done.
	catchUpQuiet = 20 * time.Millisecond
	// catchUpMaxDelay bounds how long a catch-up waits for quiet. On a continuously written table
	// it is the catch-up period, so it bounds the tail a read can meet to what the table writes in
	// this long; and it is the retry interval when the job found reindexMu busy.
	catchUpMaxDelay = 200 * time.Millisecond
)

// catchUpEpoch is the zero of catchUpNow.
var catchUpEpoch = time.Now()

// catchUpNow is a monotonic clock in nanoseconds, cheap to store in an atomic.
func catchUpNow() int64 { return int64(time.Since(catchUpEpoch)) }

// catchUpSched is a collection's background catch-up schedule. The zero value is ready to use.
type catchUpSched struct {
	// pending is set while a job is armed and has not started its run. A write that finds it set
	// has nothing to schedule and only records itself in lastWrite.
	pending atomic.Bool
	// lastWrite is catchUpNow at the newest write noted while pending.
	lastWrite atomic.Int64

	mu     sync.Mutex
	timer  *time.Timer
	first  int64 // catchUpNow when the pending job was armed
	closed bool  // stop was called: never arm again
	// held keeps the schedule from arming, for a test that needs a tail to stay uncovered until
	// it looks at it. Never set outside tests.
	held bool
	// quiet and maxDelay override catchUpQuiet and catchUpMaxDelay, and readTail overrides
	// readCatchUpTail, when non-zero. Tests and benchmarks only.
	quiet, maxDelay time.Duration
	readTail        int
	// onPass, when set, is called at the start of every background pass, inside the close gate.
	// Tests only: it lets one hold a pass in flight.
	onPass func()
	// wg counts jobs that passed the closed check and are running, so stop can wait them out.
	wg sync.WaitGroup

	// Per-collection counts, beside the process-wide ones (tests assert on these: the global
	// counters move under every collection a parallel test has open).
	runs         atomic.Int64 // jobs that ran a catch-up pass
	retries      atomic.Int64 // passes that left work behind (reindexMu busy) and re-armed
	bgExtended   atomic.Int64 // segment indexes those passes extended
	readExtended atomic.Int64 // segment indexes reads extended synchronously
	segVisits    atomic.Int64 // segments catch-up passes examined finding targets (catchUpCandidates)
}

func (s *catchUpSched) quietInterval() time.Duration {
	if s.quiet > 0 {
		return s.quiet
	}
	return catchUpQuiet
}

func (s *catchUpSched) maxDelayInterval() time.Duration {
	if s.maxDelay > 0 {
		return s.maxDelay
	}
	return catchUpMaxDelay
}

// noteWritten is called after every commit, off the shard locks. It arms the collection's
// catch-up job if none is pending, and otherwise records the write so the pending job waits for
// quiet. A collection with no index configured, or one asked to stop maintenance, schedules
// nothing.
func (c *Collection) noteWritten() {
	s := &c.catchUp
	if s.pending.Load() {
		s.lastWrite.Store(catchUpNow())
		return
	}
	if !c.spec.Load().any() || c.maintStopping() {
		return
	}
	c.armCatchUp(s.quietInterval())
}

// kickCatchUp arms the job for a read that walked a tail it left to the background: normally a
// write already armed it, and this is a no-op beyond an atomic load.
func (c *Collection) kickCatchUp() {
	if c.catchUp.pending.Load() || c.maintStopping() {
		return
	}
	c.armCatchUp(c.catchUp.quietInterval())
}

// armCatchUp arms the job to fire after d, unless one is already pending or the schedule is
// closed or held.
func (c *Collection) armCatchUp(d time.Duration) {
	s := &c.catchUp
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed || s.held || s.pending.Load() {
		return
	}
	now := catchUpNow()
	s.first = now
	s.lastWrite.Store(now)
	s.pending.Store(true)
	if s.timer == nil {
		s.timer = time.AfterFunc(d, c.fireCatchUp)
	} else {
		s.timer.Reset(d)
	}
}

// fireCatchUp is the timer's callback. It runs the pass if the collection has been quiet for the
// quiet interval or the job has waited the maximum delay, and otherwise re-arms the timer for
// whichever of the two comes first.
func (c *Collection) fireCatchUp() {
	s := &c.catchUp
	s.mu.Lock()
	if s.closed || !s.pending.Load() {
		s.mu.Unlock()
		return
	}
	now := catchUpNow()
	quiet, maxDelay := int64(s.quietInterval()), int64(s.maxDelayInterval())
	idle, age := now-s.lastWrite.Load(), now-s.first
	if idle < quiet && age < maxDelay {
		s.timer.Reset(time.Duration(min(quiet-idle, maxDelay-age)))
		s.mu.Unlock()
		return
	}
	// Cleared before the pass, not after: a write landing while it runs must arm the next job
	// rather than be absorbed by one whose gather has already passed it.
	s.pending.Store(false)
	s.wg.Add(1)
	s.mu.Unlock()
	defer s.wg.Done()
	c.runCatchUp()
}

// runCatchUp is one background pass.
func (c *Collection) runCatchUp() {
	if c.maintStopping() || !c.gate.acquire() {
		return
	}
	defer c.gate.release()
	s := &c.catchUp
	s.runs.Add(1)
	if s.onPass != nil {
		s.onPass()
	}
	n, left := c.catchUpIndexesOver(indexCatchUpBytes, true)
	if n > 0 {
		bgIndexCatchUps.Add(n)
		s.bgExtended.Add(n)
	}
	if left && !c.maintStopping() {
		// reindexMu was busy. Whatever holds it is either a Reindex, which may or may not cover
		// the tail, or another catch-up, which will; try again later either way.
		s.retries.Add(1)
		c.armCatchUp(s.maxDelayInterval())
	}
}

// stopCatchUp closes the schedule: no job is armed again, a pending one is cancelled, and a job
// in flight is waited for (it stops at its next segment, since the gate is closed or maintenance
// is stopping by the time this is called from Close). Idempotent.
//
// It must be called with no collection lock held and never from inside a job: it waits for jobs.
func (c *Collection) stopCatchUp() {
	s := &c.catchUp
	s.mu.Lock()
	s.closed = true
	if s.timer != nil {
		s.timer.Stop()
	}
	s.pending.Store(false)
	s.mu.Unlock()
	s.wg.Wait()
}

// holdCatchUp keeps the schedule from arming until releaseCatchUp, for tests that need a tail to
// stay uncovered. A job already pending is cancelled and one in flight is waited for.
func (c *Collection) holdCatchUp() {
	s := &c.catchUp
	s.mu.Lock()
	s.held = true
	if s.timer != nil {
		s.timer.Stop()
	}
	s.pending.Store(false)
	s.mu.Unlock()
	s.wg.Wait()
}

// releaseCatchUp undoes holdCatchUp. It does not arm the job; the next write does.
func (c *Collection) releaseCatchUp() {
	s := &c.catchUp
	s.mu.Lock()
	s.held = false
	s.mu.Unlock()
}
