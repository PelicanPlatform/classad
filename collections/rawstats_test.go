package collections

import (
	"fmt"
	"iter"
	"strings"
	"testing"

	"github.com/PelicanPlatform/classad/classad"
	"github.com/PelicanPlatform/classad/collections/vm"
)

// rawTexts renders a raw scan's ads, so two scans can be compared ad for ad.
func rawTexts(seq iter.Seq[RawAd]) []string {
	var out []string
	for ra := range seq {
		var b strings.Builder
		b.WriteString(ra.MyType)
		for _, e := range ra.Exprs {
			b.WriteByte('\n')
			b.Write(e)
		}
		out = append(out, b.String())
	}
	return out
}

// QueryRawStats and ScanRawStats yield what QueryRaw / ScanRaw (and their redacted forms) yield,
// with or without stats; with stats they count the scan, and with a phase sink they time it.
func TestRawStatsMatchRaw(t *testing.T) {
	c := New(Options{Shards: 4})
	var batch []AdUpdate
	for i := range 300 {
		ad, err := classad.ParseOld(fmt.Sprintf("MyType = \"Job\"\nClusterId = %d\nJobStatus = %d\nClaimId = \"secret-%d\"\n", i, 1+i%4, i))
		if err != nil {
			t.Fatal(err)
		}
		batch = append(batch, AdUpdate{Key: []byte(fmt.Sprintf("k%d", i)), Ad: ad})
	}
	if err := c.Update(batch); err != nil {
		t.Fatal(err)
	}
	q, err := vm.Parse("JobStatus == 2")
	if err != nil {
		t.Fatal(err)
	}
	for _, redact := range []bool{false, true} {
		t.Run(fmt.Sprintf("redact=%v", redact), func(t *testing.T) {
			wantQ, wantS := rawTexts(c.QueryRaw(q)), rawTexts(c.ScanRaw())
			if redact {
				wantQ, wantS = rawTexts(c.QueryRawRedacted(q)), rawTexts(c.ScanRawRedacted())
			}
			if len(wantQ) != 75 || len(wantS) != 300 {
				t.Fatalf("corpus: %d matches and %d ads, want 75 and 300", len(wantQ), len(wantS))
			}

			if got := rawTexts(c.QueryRawStats(q, redact, nil)); strings.Join(got, "|") != strings.Join(wantQ, "|") {
				t.Errorf("QueryRawStats(nil) differs from the plain query")
			}
			var ph QueryPhases
			st := ScanStats{Phases: &ph}
			if got := rawTexts(c.QueryRawStats(q, redact, &st)); strings.Join(got, "|") != strings.Join(wantQ, "|") {
				t.Errorf("QueryRawStats(stats) differs from the plain query")
			}
			if st.RowsMatched != 75 || st.SegmentsTotal == 0 || ph.Dur[PhasePlan] <= 0 {
				t.Errorf("QueryRawStats counted %d rows over %d segments, plan %v; want 75 rows, some segments, a timed plan",
					st.RowsMatched, st.SegmentsTotal, ph.Dur[PhasePlan])
			}

			var sph QueryPhases
			sst := ScanStats{Phases: &sph}
			if got := rawTexts(c.ScanRawStats(redact, &sst)); strings.Join(got, "|") != strings.Join(wantS, "|") {
				t.Errorf("ScanRawStats differs from the plain scan")
			}
			if sph.Accounted() <= 0 {
				t.Error("ScanRawStats timed no phase")
			}
		})
	}
}
