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
