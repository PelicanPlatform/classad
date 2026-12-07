package db

import (
	"fmt"
	"testing"

	"github.com/PelicanPlatform/classad/classad"
	"github.com/PelicanPlatform/classad/collections"
)

// BenchmarkVectorRungSelectiveIndex is the history shape: an archive of ~1,800 small segments with
// a categorical index on User, aggregated under `User == "needle"` (a few segments) and under
// unselective predicates the index does not narrow. It reports the segments each query scanned and
// pruned beside its time. "scan" is the reference scan rung alone, the path these queries took
// before the vectorized rung existed.
func BenchmarkVectorRungSelectiveIndex(b *testing.B) {
	a := newPruneBenchArchive(b, 60000)
	preds := []struct{ name, constraint string }{
		{"selective", `User == "needle"`},
		{"unselective-string", `Owner != "own1"`},
		{"unselective-numeric", `Wall > 100`},
	}
	run := func(b *testing.B, constraint string, groups []GroupCol, aggs []AggSpec, scanOnly bool) {
		var st collections.ScanStats
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			st = collections.ScanStats{}
			if scanOnly {
				ladder := a.aggLadder(&st, nil, false)
				if _, ok, err := ladder[len(ladder)-1].Answer(AggRequest{Constraint: constraint, GroupCols: groups, Aggs: aggs}); err != nil || !ok {
					b.Fatalf("scan: ok=%v err=%v", ok, err)
				}
				continue
			}
			if _, err := a.AggregateColsStats(constraint, groups, aggs, &st); err != nil {
				b.Fatal(err)
			}
		}
		b.StopTimer()
		b.ReportMetric(float64(st.SegmentsScanned), "segs-scanned")
		b.ReportMetric(float64(st.SegmentsPruned), "segs-pruned")
		b.ReportMetric(float64(st.SegmentsIndexSkipped), "segs-index-skipped")
		b.ReportMetric(float64(st.RecordsVisited), "records-visited")
	}
	for _, p := range preds {
		for _, sh := range pruneShapes() {
			b.Run(p.name+"/"+sh.name, func(b *testing.B) { run(b, p.constraint, sh.groups, sh.aggs, false) })
		}
		b.Run(p.name+"/scan-count", func(b *testing.B) {
			run(b, p.constraint, nil, []AggSpec{{Func: AggCount, Arg: "*"}}, true)
		})
	}
}

// newPruneBenchArchive is newPruneFixture's archive alone, at benchmark size.
func newPruneBenchArchive(b *testing.B, n int) *ArchiveTable {
	b.Helper()
	cat, err := OpenCatalogConfig(CatalogConfig{Dir: b.TempDir()})
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() { cat.Close() })
	a, err := cat.CreateArchiveTable("history", ArchiveConfig{
		SegmentSize:      1 << 12,
		CategoricalAttrs: []string{"User", "Owner"},
		ValueAttrs:       []string{"ClusterId"},
	})
	if err != nil {
		b.Fatal(err)
	}
	for i := 0; i < n; i++ {
		ad, err := classad.ParseOld(pruneAd(i))
		if err != nil {
			b.Fatal(err)
		}
		if err := a.Append(ad); err != nil {
			b.Fatal(err)
		}
	}
	if !a.BuildAndEnableSchemaScan(4000, 8) {
		b.Fatal("no columnar state")
	}
	a.Reindex()
	var st collections.ScanStats
	if _, err := a.AggregateColsStats("true", nil, []AggSpec{{Func: AggSum, Expr: "Cpus"}}, &st); err != nil {
		b.Fatal(err)
	}
	b.Logf("archive: %d records, %d segments", n, st.SegmentsTotal)
	return a
}

// BenchmarkVectorRungMutableIndex is BenchmarkVectorRungSelectiveIndex on a mutable table, where
// the planner's selectivity estimate (a walk over every segment's index stats) and the index
// catch-up are paid per aggregate. The estimate's cost is per segment, so it is measured at two
// segment sizes: 4 KiB (about 2,000 segments, 30 records each) and 1 MiB.
func BenchmarkVectorRungMutableIndex(b *testing.B) {
	for _, segSize := range []int{1 << 12, 1 << 20} {
		b.Run(fmt.Sprintf("seg=%dKiB", segSize>>10), func(b *testing.B) { benchMutableIndex(b, segSize) })
	}
}

func benchMutableIndex(b *testing.B, segSize int) {
	d, err := OpenConfig(Config{Dir: b.TempDir(), CategoricalAttrs: []string{"User", "Owner"},
		ValueAttrs: []string{"ClusterId"}, SegmentSize: segSize})
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() { d.Close() })
	const n = 60000
	tx := d.Begin()
	for i := 0; i < n; i++ {
		ad, err := classad.ParseOld(pruneAd(i))
		if err != nil {
			b.Fatal(err)
		}
		tx.NewClassAd(fmt.Sprint(i), ad)
	}
	if err := tx.Commit(); err != nil {
		b.Fatal(err)
	}
	d.EnableSchemaScan(4000, 8)
	d.Reindex()
	preds := []struct{ name, constraint string }{
		{"selective", `User == "needle"`},
		{"unselective-indexed", `Owner != "own1"`},
		{"unselective-unindexed", `Wall > 100`},
	}
	shapes := []pruneShape{
		{name: "count", aggs: []AggSpec{{Func: AggCount, Arg: "*"}}},
		{name: "expression", groups: []GroupCol{{Expr: "Cpus * 10"}}, aggs: []AggSpec{{Func: AggSum, Expr: "Wall * Cpus"}}},
	}
	for _, p := range preds {
		for _, sh := range shapes {
			b.Run(p.name+"/"+sh.name, func(b *testing.B) {
				var st collections.ScanStats
				b.ReportAllocs()
				for i := 0; i < b.N; i++ {
					st = collections.ScanStats{}
					if _, err := d.AggregateColsStats(p.constraint, sh.groups, sh.aggs, &st, nil); err != nil {
						b.Fatal(err)
					}
				}
				b.ReportMetric(float64(st.SegmentsTotal), "segs")
				b.ReportMetric(float64(st.SegmentsScanned), "segs-scanned")
				b.ReportMetric(float64(st.RecordsVisited), "records-visited")
			})
		}
	}
}
