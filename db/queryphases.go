package db

import (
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
