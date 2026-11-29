package collections

import (
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	"github.com/PelicanPlatform/classad/collections/vm"
)

// phaseFixture is orderedFixture with its sealed segments columnarized, so the scans below take
// the column-decided paths as well as the reassembling ones.
func phaseFixture(t testing.TB, n, par int) *Collection {
	t.Helper()
	c := orderedFixture(t, n, par)
	if !c.BuildAndEnableSchemaScan(2000, 4) {
		t.Fatal("no sealed segments to columnarize")
	}
	c.Reindex()
	return c
}

// phaseScans are the store reads the dbrpc ops traced queries spend their time in, each run once
// to completion with the given stats.
func phaseScans(t testing.TB) map[string]func(c *Collection, st *ScanStats) int {
	t.Helper()
	parse := func(s string) *vm.Query {
		q, err := vm.Parse(s)
		if err != nil {
			t.Fatal(err)
		}
		return q
	}
	filter, indexed := parse("JobStatus == 3"), parse("ClusterId >= 100 && ClusterId < 900")
	proj := []string{"ClusterId", "Owner", "Cmd"}
	count := func(n *int) { *n++ }
	return map[string]func(c *Collection, st *ScanStats) int{
		"wire refs": func(c *Collection, st *ScanStats) (n int) {
			for range c.QueryRawWireRefsStats(filter, proj, false, st) {
				count(&n)
			}
			return n
		},
		"wire refs indexed": func(c *Collection, st *ScanStats) (n int) {
			for range c.QueryRawWireRefsStats(indexed, proj, false, st) {
				count(&n)
			}
			return n
		},
		"wire": func(c *Collection, st *ScanStats) (n int) {
			for range c.QueryRawWireStats(filter, proj, false, st) {
				count(&n)
			}
			return n
		},
		"wire refs unconstrained": func(c *Collection, st *ScanStats) (n int) {
			for range c.ScanRawWireRefsStats(proj, false, st) {
				count(&n)
			}
			return n
		},
		"raw projected refs": func(c *Collection, st *ScanStats) (n int) {
			for range c.QueryRawProjectedStats(filter, proj, true, false, st) {
				count(&n)
			}
			return n
		},
		"project": func(c *Collection, st *ScanStats) (n int) {
			for range c.QueryProjectStats(filter, proj, st) {
				count(&n)
			}
			return n
		},
	}
}

// countClock replaces phaseClock with a counting one for the rest of the test. Not safe beside a
// parallel test, which is why the tests that use it do not call t.Parallel.
func countClock(t *testing.T) *atomic.Int64 {
	t.Helper()
	var reads atomic.Int64
	prev := phaseClock
	phaseClock = func() time.Time { reads.Add(1); return time.Now() }
	t.Cleanup(func() { phaseClock = prev })
	return &reads
}

// The untraced path reads no clock. A scan with no stats, or with counts but no Phases, is every
// query nobody traced; timing it would cost each of them a clock read per shard, segment and batch
// for a result nobody asked for. The traced runs afterwards prove the counter sees the reads it
// would have to see, so a zero above is not a seam nobody calls.
func TestUntracedScanReadsNoClock(t *testing.T) {
	reads := countClock(t)
	fixtures := map[string]*Collection{"serial": phaseFixture(t, 20000, 1), "fanout": phaseFixture(t, 20000, 8)}
	for fname, c := range fixtures {
		for name, scan := range phaseScans(t) {
			reads.Store(0)
			fanned := wireOrderedFanouts.Load()
			scan(c, nil)
			scan(c, &ScanStats{})
			if got := reads.Load(); got != 0 {
				t.Errorf("%s/%s: the untraced scan read the clock %d times", fname, name, got)
			}
			var ph QueryPhases
			scan(c, &ScanStats{Phases: &ph})
			if reads.Load() == 0 || ph.Accounted() <= 0 {
				t.Errorf("%s/%s: the traced scan recorded nothing (%d clock reads)", fname, name, reads.Load())
			}
			if fname == "fanout" && wireOrderedFanouts.Load() > fanned && ph.Workers == 0 && name != "raw projected refs" && name != "project" {
				t.Errorf("%s/%s: the read fanned out but reported no workers", fname, name)
			}
		}
	}
}

// Timing a scan allocates nothing: the phases live in the caller's struct, every interval is a
// pair of clock reads, and the plan carries a pointer. Measured on the serial walk, where the
// fan-out's per-worker bookkeeping (a slice of busy times, allocated only when traced) is absent,
// so the counts-only and traced runs of one scan must allocate exactly alike.
func TestPhaseTimingAddsNoAllocations(t *testing.T) {
	if raceEnabled {
		t.Skip("allocation counts vary under the race detector")
	}
	c := phaseFixture(t, 20000, 1)
	for name, scan := range phaseScans(t) {
		if name == "wire refs unconstrained" {
			continue // the no-WHERE path pays for a phases-only ScanStats in db, not here
		}
		untraced := minAllocs(func() { scan(c, &ScanStats{}) })
		nostats := minAllocs(func() { scan(c, nil) })
		var ph QueryPhases
		traced := minAllocs(func() { ph = QueryPhases{}; scan(c, &ScanStats{Phases: &ph}) })
		if traced != untraced {
			t.Errorf("%s: %v allocations traced, %v with counts only", name, traced, untraced)
		}
		t.Logf("%-20s allocs: no stats %v, counts %v, traced %v", name, nostats, untraced, traced)
	}
}

// minAllocs is the fewest allocations f made per run over a few measurements. A scan that
// allocates thousands of times picks up a stray one now and then from the block cache and the
// runtime; noise only ever adds, so the minimum is the scan's own count.
func minAllocs(f func()) float64 {
	best := testing.AllocsPerRun(5, f)
	for range 4 {
		best = min(best, testing.AllocsPerRun(5, f))
	}
	return best
}

// A phase recorded inside another is subtracted from it, so the phases of one goroutine never
// overlap and their sum is at most the wall time between the outermost mark and its record.
func TestQueryPhasesExclusive(t *testing.T) {
	var p QueryPhases
	outer := p.Mark()
	time.Sleep(2 * time.Millisecond)
	inner := p.Mark()
	time.Sleep(3 * time.Millisecond)
	p.Record(PhaseWrite, inner)
	p.Record(PhaseRecords, outer)
	wall := time.Since(p.Start)
	if p.Dur[PhaseWrite] < 3*time.Millisecond {
		t.Errorf("inner phase %v, want >= 3ms", p.Dur[PhaseWrite])
	}
	if p.Dur[PhaseRecords] >= 3*time.Millisecond+p.Dur[PhaseWrite] {
		t.Errorf("outer phase %v includes the inner %v", p.Dur[PhaseRecords], p.Dur[PhaseWrite])
	}
	if p.Accounted() > wall {
		t.Errorf("phases sum to %v, more than the %v that passed", p.Accounted(), wall)
	}
	if p.Contiguous(PhaseRecords) {
		t.Error("an interval that enclosed another phase reports itself contiguous")
	}
	if !p.Contiguous(PhaseWrite) {
		t.Error("a leaf interval does not report itself contiguous")
	}
	// Back-to-back intervals of one phase are one stretch.
	m := p.Mark()
	p.Record(PhasePlan, m)
	m = p.Mark()
	time.Sleep(time.Millisecond)
	p.Record(PhasePlan, m)
	if !p.Contiguous(PhasePlan) {
		t.Errorf("back-to-back intervals not contiguous: first %v end %v dur %v", p.First[PhasePlan], p.End[PhasePlan], p.Dur[PhasePlan])
	}
	var nilp *QueryPhases
	nilp.Record(PhasePlan, nilp.Mark())
	nilp.Add(PhaseWrite, time.Now(), time.Now())
	if nilp.Accounted() != 0 || nilp.Contiguous(PhasePlan) {
		t.Error("a nil QueryPhases reported something")
	}
}

func TestPhaseNames(t *testing.T) {
	seen := map[string]bool{}
	for ph := range NumPhases {
		n := ph.Name()
		if n == "" || n == "unknown" || seen[n] {
			t.Errorf("phase %d has name %q", ph, n)
		}
		seen[n] = true
	}
}

// The phases of a serial scan land where they happen, not merely somewhere: planning is one
// stretch a trace can draw (every part of it recorded, back to back), the snapshot is taken before
// the walk rather than only released after it, and an index-candidate walk times its per-segment
// probes inside the walk, not only the delta scope set up before it. Each is a property the
// accounted fraction cannot see, because the time a missing interval would have claimed still
// lands in a neighbouring phase. Retried because a preemption between two back-to-back intervals
// can open a gap no code put there.
func TestPhasesLandWhereTheyHappen(t *testing.T) {
	c := phaseFixture(t, 20000, 1)
	scans := phaseScans(t)
	for _, name := range []string{"wire refs", "wire refs indexed", "project", "raw projected refs"} {
		var problems []string
		for range 3 {
			var ph QueryPhases
			scans[name](c, &ScanStats{Phases: &ph})
			problems = problems[:0]
			// The race detector's instrumentation stretches the few calls between back-to-back
			// intervals past Contiguous's tolerance, so contiguity is checked only without it.
			if !raceEnabled && !ph.Contiguous(PhasePlan) {
				problems = append(problems, fmt.Sprintf("plan is not one stretch: first %v end %v dur %v",
					ph.First[PhasePlan], ph.End[PhasePlan], ph.Dur[PhasePlan]))
			}
			if ph.First[PhaseSnapshot] >= ph.First[PhaseRecords] {
				problems = append(problems, fmt.Sprintf("first snapshot at %v, not before the walk at %v",
					ph.First[PhaseSnapshot], ph.First[PhaseRecords]))
			}
			if name == "wire refs indexed" && ph.End[PhaseIndexProbe] <= ph.First[PhaseRecords] {
				problems = append(problems, fmt.Sprintf("no index probe inside the walk: probes end %v, walk starts %v",
					ph.End[PhaseIndexProbe], ph.First[PhaseRecords]))
			}
			if len(problems) == 0 {
				break
			}
		}
		for _, p := range problems {
			t.Errorf("%s: %s", name, p)
		}
	}
}
