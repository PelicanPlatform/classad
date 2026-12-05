package db

import (
	"math"

	"github.com/PelicanPlatform/classad/collections"
	"github.com/PelicanPlatform/classad/collections/vm"
)

// parseTimed is vm.Parse timed as collections.PhaseParse when the caller asked for phases
// (stats.Phases); otherwise exactly vm.Parse.
func parseTimed(constraint string, stats *collections.ScanStats) (*vm.Query, error) {
	if stats == nil || stats.Phases == nil {
		return vm.Parse(constraint)
	}
	m := stats.Phases.Mark()
	q, err := vm.Parse(constraint)
	stats.Phases.Record(collections.PhaseParse, m)
	return q, err
}

// phasesOnly is a ScanStats carrying only stats' phase sink, nil when the caller asked for none.
// It is for the no-WHERE scan paths, whose counts these methods document as left zero: their time
// still belongs to the query, and only the counts are discarded.
func phasesOnly(stats *collections.ScanStats) *collections.ScanStats {
	if stats == nil || stats.Phases == nil {
		return nil
	}
	return &collections.ScanStats{Phases: stats.Phases}
}

// phasesOf is stats' phase sink, nil when there is none.
func phasesOf(stats *collections.ScanStats) *collections.QueryPhases {
	if stats == nil {
		return nil
	}
	return stats.Phases
}

// stepMark is the start of one pass of a multi-pass query (collections.Step): a phase mark, and
// the segment counts stats held when the pass began, so the pass can report its own share. The
// zero value, which reads no clock, when the caller asked for no phases.
type stepMark struct {
	m                collections.PhaseMark
	scanned, skipped int
}

// beginStep starts a pass. Nil-safe: without a phase sink it reads no clock.
func beginStep(stats *collections.ScanStats) stepMark {
	ph := phasesOf(stats)
	if ph == nil {
		return stepMark{}
	}
	return stepMark{m: ph.Mark(), scanned: stats.SegmentsScanned, skipped: segmentsSkipped(stats)}
}

// endStep records the pass sm began as step, with what it produced (rows) and how it ended. Its
// segment counts are what stats gained since beginStep.
func endStep(stats *collections.ScanStats, sm stepMark, step collections.Step, outcome collections.StepOutcome, rows int) {
	ph := phasesOf(stats)
	if ph == nil {
		return
	}
	ph.AddStep(sm.m, collections.StepSpan{
		Step: step, Outcome: outcome, Rows: clampI32(rows),
		SegmentsScanned: clampI32(stats.SegmentsScanned - sm.scanned),
		SegmentsSkipped: clampI32(segmentsSkipped(stats) - sm.skipped),
	})
}

// segmentsSkipped is the segments stats passed over without reading a record.
func segmentsSkipped(stats *collections.ScanStats) int {
	return stats.SegmentsPruned + stats.SegmentsOrderSkipped
}

func clampI32(n int) int32 {
	switch {
	case n < 0:
		return 0
	case n > math.MaxInt32:
		return math.MaxInt32
	}
	return int32(n)
}
