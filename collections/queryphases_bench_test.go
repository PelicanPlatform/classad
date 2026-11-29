package collections

import (
	"fmt"
	"testing"

	"github.com/PelicanPlatform/classad/collections/vm"
)

// BenchmarkUntracedQuery is the cost of the reads phase timing threads through, untraced: no
// stats at all, and counts with no phases (what a server aggregating its queries asks for). It
// uses only APIs that predate the timings, so the same file runs against the tree before them and
// the two can be compared directly. Arms alternate between rounds to cancel warm-up order.
func BenchmarkUntracedQuery(b *testing.B) {
	q, err := vm.Parse("JobStatus == 3")
	if err != nil {
		b.Fatal(err)
	}
	proj := []string{"ClusterId", "Owner", "Cmd"}
	for _, par := range []int{1, 8} {
		c := orderedFixture(b, 20000, par)
		if !c.BuildAndEnableSchemaScan(2000, 4) {
			b.Fatal("no sealed segments to columnarize")
		}
		arms := []struct {
			name  string
			stats func() *ScanStats
		}{
			{"nostats", func() *ScanStats { return nil }},
			{"counts", func() *ScanStats { return &ScanStats{} }},
		}
		for round := range 2 {
			if round == 1 {
				arms[0], arms[1] = arms[1], arms[0]
			}
			for _, arm := range arms {
				b.Run(fmt.Sprintf("par=%d/%s/r%d", par, arm.name, round), func(b *testing.B) {
					b.ReportAllocs()
					for b.Loop() {
						n := 0
						for range c.QueryRawWireRefsStats(q, proj, false, arm.stats()) {
							n++
						}
						if n != 4000 {
							b.Fatalf("%d rows, want 4000", n)
						}
					}
				})
			}
		}
	}
}
