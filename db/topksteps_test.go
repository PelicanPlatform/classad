package db

import (
	"fmt"
	"reflect"
	"testing"

	"github.com/PelicanPlatform/classad/classad"
	"github.com/PelicanPlatform/classad/collections"
)

// TopKWithStats answers what TopK does, with or without a phase sink, for either entitlement; with
// one it records each pass as a step, and without one it records nothing.
func TestTopKWithStatsSteps(t *testing.T) {
	arch, err := openArchiveTable(t.TempDir(), ArchiveConfig{SegmentSize: 1 << 13, ZoneAttrs: []string{"QDate"}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer arch.Close()
	for i := range 3000 {
		ad := classad.New()
		ad.InsertAttrString("Owner", fmt.Sprintf("o%d", i%7))
		ad.InsertAttr("QDate", int64(1700000000+i))
		ad.InsertAttr("JobStatus", int64(1+i%4))
		if aerr := arch.Append(ad); aerr != nil {
			t.Fatal(aerr)
		}
	}
	if err = arch.Flush(); err != nil {
		t.Fatal(err)
	}
	arch.BuildAndEnableSchemaScan(2000, 4)

	attrs := []string{"Owner", "QDate"}
	for _, tc := range []struct {
		name       string
		constraint string
		redact     bool
		want       []collections.Step
	}{
		{"numeric filter", "JobStatus == 2", false, []collections.Step{collections.StepTopKCutoff, collections.StepTopKProject}},
		{"numeric filter, redacted", "JobStatus == 2", true, []collections.Step{collections.StepTopKCutoff, collections.StepTopKProject}},
		{"string filter", `Owner == "o3"`, false, []collections.Step{collections.StepTopKCutoff, collections.StepTopKZoneWalk}},
		{"string filter, redacted", `Owner == "o3"`, true, []collections.Step{collections.StepTopKCutoff, collections.StepTopKZoneWalk}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			plain, withStats := arch.TopK, arch.TopKWithStats
			if tc.redact {
				plain, withStats = arch.TopKRedacted, arch.TopKWithStatsRedacted
			}
			want, err := plain(tc.constraint, attrs, "QDate", true, 10)
			if err != nil {
				t.Fatal(err)
			}
			untimed, err := withStats(tc.constraint, attrs, "QDate", true, 10, nil)
			if err != nil {
				t.Fatal(err)
			}
			var ph collections.QueryPhases
			stats := collections.ScanStats{Phases: &ph}
			timed, err := withStats(tc.constraint, attrs, "QDate", true, 10, &stats)
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(untimed, want) || !reflect.DeepEqual(timed, want) {
				t.Fatalf("TopKWithStats differs from TopK:\n got %v\n and %v\nwant %v", untimed, timed, want)
			}
			steps := ph.RecordedSteps()
			if len(steps) != len(tc.want) {
				t.Fatalf("%d steps %+v, want %v", len(steps), steps, tc.want)
			}
			for i, s := range steps {
				if s.Step != tc.want[i] {
					t.Errorf("step %d is %s, want %s", i, s.Step.Name(), tc.want[i].Name())
				}
			}
			if last := steps[len(steps)-1]; last.Rows != 10 || last.SegmentsScanned == 0 {
				t.Errorf("final pass kept %d rows from %d segments, want 10 from at least one", last.Rows, last.SegmentsScanned)
			}
		})
	}
}

// A mutable table's top-K, with and without a phase sink and for either entitlement, answers what
// TopK does. Without a columnar accelerator its cutoff declines and the projection runs on the
// constraint as given.
func TestDBTopKWithStatsSteps(t *testing.T) {
	d, err := Open("")
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	tx := d.Begin()
	for i := range 400 {
		ad := classad.New()
		ad.InsertAttrString("Owner", fmt.Sprintf("o%d", i%5))
		ad.InsertAttr("QDate", int64(1700000000+i))
		tx.NewClassAd(fmt.Sprintf("k%d", i), ad)
	}
	if err = tx.Commit(); err != nil {
		t.Fatal(err)
	}
	attrs := []string{"Owner"}
	for _, redact := range []bool{false, true} {
		plain, withStats := d.TopK, d.TopKWithStats
		if redact {
			plain, withStats = d.TopKRedacted, d.TopKWithStatsRedacted
		}
		want, err := plain(`Owner == "o2"`, attrs, "QDate", false, 7)
		if err != nil {
			t.Fatal(err)
		}
		var ph collections.QueryPhases
		stats := collections.ScanStats{Phases: &ph}
		got, err := withStats(`Owner == "o2"`, attrs, "QDate", false, 7, &stats)
		if err != nil {
			t.Fatal(err)
		}
		if len(want) != 7 || !reflect.DeepEqual(got, want) {
			t.Fatalf("redact=%v: TopKWithStats %v, TopK %v", redact, got, want)
		}
		steps := ph.RecordedSteps()
		if len(steps) != 2 || steps[0].Step != collections.StepTopKCutoff || steps[0].Outcome != collections.OutcomeDeclined ||
			steps[1].Step != collections.StepTopKProject || steps[1].Rows != 7 {
			t.Errorf("redact=%v: steps %+v, want a declined cutoff then a projection keeping 7", redact, steps)
		}
	}
}

// A cutoff that sees k rows or fewer reports it (OutcomeFew): there was nothing to narrow.
func TestTopKCutoffFewSteps(t *testing.T) {
	arch, err := openArchiveTable(t.TempDir(), ArchiveConfig{SegmentSize: 1 << 13, ZoneAttrs: []string{"QDate"}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer arch.Close()
	for i := range 2000 {
		ad := classad.New()
		ad.InsertAttr("QDate", int64(1700000000+i))
		ad.InsertAttr("JobStatus", int64(1+i%4))
		if aerr := arch.Append(ad); aerr != nil {
			t.Fatal(aerr)
		}
	}
	if err = arch.Flush(); err != nil {
		t.Fatal(err)
	}
	arch.BuildAndEnableSchemaScan(2000, 4)
	var ph collections.QueryPhases
	stats := collections.ScanStats{Phases: &ph}
	// Five rows match; k is ten.
	rows, err := arch.TopKWithStats("JobStatus == 2 && QDate < 1700000020", []string{"QDate"}, "QDate", true, 10, &stats)
	if err != nil {
		t.Fatal(err)
	}
	steps := ph.RecordedSteps()
	if len(rows) != 5 || len(steps) != 2 || steps[0].Outcome != collections.OutcomeFew || steps[0].Rows != 5 ||
		steps[1].Step != collections.StepTopKProject || steps[1].Rows != 5 {
		t.Errorf("%d rows, steps %+v: want 5 rows, a cutoff that saw 5 (few), then a projection keeping 5", len(rows), steps)
	}
}

// A view that has sealed answers its top-K from both halves; TopKWithStats returns TopK's rows and
// records each half's passes.
func TestViewTopKWithStatsSteps(t *testing.T) {
	cat, err := OpenCatalog(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer cat.Close()
	base, _ := cat.CreateTable("jobs")
	for i, q := range []int64{3600, 3700, 7200, 7300, 7400, 10800} {
		base.Put(fmt.Sprint(i), jobTS(t, q))
	}
	if err = cat.CreateView("jobs_ts", continuousSpec()); err != nil {
		t.Fatal(err)
	}
	waitSeries(t, cat, "jobs_ts", 3)
	v, _ := cat.View("jobs_ts")
	seal(v, 7200) // bucket 3600 to the archive; 7200 and 10800 stay live
	if _, sealed := v.SealedArchive(); !sealed {
		t.Fatal("the view did not seal")
	}
	attrs := []string{"metric_jobs"}
	want, err := v.TopK("true", attrs, "time", false, 2)
	if err != nil {
		t.Fatal(err)
	}
	untimed, err := v.TopKWithStats("true", attrs, "time", false, 2, nil)
	if err != nil {
		t.Fatal(err)
	}
	var ph collections.QueryPhases
	stats := collections.ScanStats{Phases: &ph}
	got, err := v.TopKWithStats("true", attrs, "time", false, 2, &stats)
	if err != nil {
		t.Fatal(err)
	}
	// The oldest two buckets: the sealed one (2 jobs) and the first live one (3 jobs).
	if len(want) != 2 || want[0][0].String() != "2" || want[1][0].String() != "3" {
		t.Fatalf("TopK %v, want the sealed bucket's count (2) then the oldest live bucket's (3)", want)
	}
	if !reflect.DeepEqual(untimed, want) || !reflect.DeepEqual(got, want) {
		t.Fatalf("TopKWithStats %v / %v, TopK %v", untimed, got, want)
	}
	var cutoffs int
	for _, s := range ph.RecordedSteps() {
		if s.Step == collections.StepTopKCutoff {
			cutoffs++
		}
	}
	if cutoffs != 2 {
		t.Errorf("steps %+v: want a cutoff for each half", ph.RecordedSteps())
	}
}

func TestClampI32(t *testing.T) {
	for in, want := range map[int]int32{-3: 0, 0: 0, 42: 42, 1 << 40: 1<<31 - 1} {
		if got := clampI32(in); got != want {
			t.Errorf("clampI32(%d) = %d, want %d", in, got, want)
		}
	}
}

// QueryRawStats yields what QueryRaw / QueryRawRedacted yield, with or without stats, for a
// constraint and for match-all, and counts a constrained scan.
func TestDBQueryRawStats(t *testing.T) {
	d, err := Open("")
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	tx := d.Begin()
	for i := range 100 {
		ad := classad.New()
		ad.InsertAttr("JobStatus", int64(1+i%4))
		ad.InsertAttrString("ClaimId", fmt.Sprintf("c%d", i))
		tx.NewClassAd(fmt.Sprintf("k%d", i), ad)
	}
	if err = tx.Commit(); err != nil {
		t.Fatal(err)
	}
	texts := func(seq func(func(collections.RawAd) bool)) []string {
		var out []string
		for ra := range seq {
			var b []byte
			for _, e := range ra.Exprs {
				b = append(append(b, e...), '\n')
			}
			out = append(out, string(b))
		}
		return out
	}
	if _, err := d.QueryRawStats("JobStatus ==", false, nil); err == nil {
		t.Error("a malformed constraint was accepted")
	}
	for _, constraint := range []string{"JobStatus == 3", "true", ""} {
		for _, redact := range []bool{false, true} {
			plain := d.QueryRaw
			if redact {
				plain = d.QueryRawRedacted
			}
			wantSeq, err := plain(constraint)
			if err != nil {
				t.Fatal(err)
			}
			want := texts(wantSeq)
			var ph collections.QueryPhases
			stats := collections.ScanStats{Phases: &ph}
			gotSeq, err := d.QueryRawStats(constraint, redact, &stats)
			if err != nil {
				t.Fatal(err)
			}
			got := texts(gotSeq)
			if !reflect.DeepEqual(got, want) || len(want) == 0 {
				t.Errorf("%q redact=%v: QueryRawStats gave %d ads, QueryRaw %d", constraint, redact, len(got), len(want))
			}
			if constraint == "JobStatus == 3" && (stats.RowsMatched != 25 || ph.Dur[collections.PhaseParse] <= 0) {
				t.Errorf("redact=%v: counted %d rows, parse %v; want 25 and a timed parse", redact, stats.RowsMatched, ph.Dur[collections.PhaseParse])
			}
		}
	}
}
