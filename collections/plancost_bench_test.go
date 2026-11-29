package collections

import (
	"bytes"
	"fmt"
	"os"
	"strconv"
	"testing"

	"github.com/PelicanPlatform/classad/classad"
	"github.com/PelicanPlatform/classad/collections/vm"
)

// planCostT0 is the fixture's first write time; record i is written at planCostT0+i.
const planCostT0 = 1700000000

// planCostOpts is an archive shaped like htcondordb's history/epoch tables on a real access point:
// encrypted, zone maps on the time and id columns, categorical and value indexes, columnar.
func planCostOpts(dir string) ArchiveOptions {
	return ArchiveOptions{Dir: dir, SegmentSize: 64 << 10,
		ValueAttrs:       []string{"ClusterId", "ProcId", "RunInstanceID"},
		CategoricalAttrs: []string{"Owner", "EpochAdType"},
		ZoneAttrs:        []string{"EpochWriteDate", "EnteredHistoryTime", "ClusterId", "ProcId", "RunInstanceID"},
		DataKey:          bytes.Repeat([]byte{7}, 32),
		EncryptedAttrs:   []string{"Environment"},
	}
}

// planCostAd is fixture record i: ten procs per cluster, written in time order.
func planCostAd(tb testing.TB, i int) *classad.ClassAd {
	tb.Helper()
	adType := `EpochAdType = "EPOCH"` + "\n"
	if i%7 == 0 {
		adType = "" // an older writer that never set it
	}
	vacate := ""
	if i%5 == 0 {
		vacate = fmt.Sprintf("VacateReasonCode = %d\n", 20+i%3)
	}
	ad, err := classad.ParseOld(fmt.Sprintf("ClusterId = %d\nProcId = %d\nRunInstanceID = \"r%d\"\nOwner = \"u%d\"\n"+
		"%s%sJobStatus = 4\nEpochWriteDate = %d\nEnteredHistoryTime = %d\nRemoteWallClockTime = %d.0\n"+
		"ExitCode = 0\nCmd = \"/home/u/run.sh\"\nArgs = \"--seed %d --input /data/set%d\"\n"+
		"RequestMemory = 2048\nRequestCpus = 1\nMemoryUsage = %d\nIwd = \"/home/u%d/work\"\nEnvironment = \"K=%d\"",
		100000+i/10, i%10, i, i%9, adType, vacate, planCostT0+i, planCostT0+i, 3000+i%600, i, i%17, 900+i%300, i%9, i))
	if err != nil {
		tb.Fatal(err)
	}
	return ad
}

// buildPlanCostArchive creates (or reopens, when dir already holds one) an archive of about
// segments sealed segments, columnar-converted, and reports the record count.
func buildPlanCostArchive(tb testing.TB, dir string, segments int, mod ...func(*ArchiveOptions)) (*Archive, int) {
	tb.Helper()
	opts := planCostOpts(dir)
	for _, m := range mod {
		m(&opts)
	}
	if _, err := os.Stat(dir + "/plancost-records"); err == nil {
		raw, _ := os.ReadFile(dir + "/plancost-records") //nolint:errcheck // existence checked
		n, _ := strconv.Atoi(string(raw))                //nolint:errcheck // written below
		a, err := OpenArchive(opts)
		if err != nil {
			tb.Fatal(err)
		}
		return a, n
	}
	a, err := CreateArchive(opts)
	if err != nil {
		tb.Fatal(err)
	}
	n := 0
	for ; planCostSegments(a) < segments; n++ {
		if aerr := a.Append(planCostAd(tb, n)); aerr != nil {
			tb.Fatal(aerr)
		}
	}
	if !a.BuildAndEnableSchemaScan(5000, 32) {
		tb.Fatal("no columnar schema")
	}
	a.Close()
	if werr := os.WriteFile(dir+"/plancost-records", []byte(strconv.Itoa(n)), 0o600); werr != nil {
		tb.Fatal(werr)
	}
	if a, err = OpenArchive(opts); err != nil {
		tb.Fatal(err)
	}
	return a, n
}

// planCostSegments counts the archive's segments.
func planCostSegments(a *Archive) int {
	n := 0
	for _, sh := range a.c.shards {
		sh.mu.RLock()
		n += len(sh.segs)
		sh.mu.RUnlock()
	}
	return n
}

// planCostQueries are the production shapes: a point lookup that matches nothing, a zone-pruned
// recent window, and the epoch issues read.
func planCostQueries(records int) []struct{ name, constraint string } {
	recent := planCostT0 + records - records/20
	return []struct{ name, constraint string }{
		{"point-miss", "ClusterId == 99"},
		{"point-miss-owner", `ClusterId == 99 && Owner == "u3"`},
		{"recent-window", fmt.Sprintf("EnteredHistoryTime >= %d", recent)},
		{"epoch-issues", fmt.Sprintf(`EpochWriteDate >= %d && VacateReasonCode isnt undefined && `+
			`(EpochAdType =?= undefined || EpochAdType == "EPOCH")`, recent)},
	}
}

// planOnly runs the planning a filtered raw projected read does (newQueryPlan + planReadShape),
// without the index catch-up or the walk.
func planOnly(c *Collection, q *vm.Query, redact bool) readPlan {
	qp := c.newQueryPlan(q, nil, nil, redact)
	return c.planReadShape(qp)
}

// planCostProjection is a 64-attribute projection, the width of production's history reads.
func planCostProjection() []string {
	out := []string{"ClusterId", "ProcId", "Owner", "EpochWriteDate", "EnteredHistoryTime", "RunInstanceID"}
	for i := len(out); i < 64; i++ {
		out = append(out, fmt.Sprintf("Attr%d", i))
	}
	return out
}

// BenchmarkArchivePlanCost measures planning time against segment count.
//
//	go test ./collections/ -run '^$' -bench ArchivePlanCost -benchtime 200x
func BenchmarkArchivePlanCost(b *testing.B) {
	root := os.Getenv("PLANCOST_FIXTURE_DIR")
	if root == "" {
		root = b.TempDir()
	}
	for _, segs := range []int{100, 500, 1000, 2000} {
		dir := fmt.Sprintf("%s/segs-%d", root, segs)
		a, records := buildPlanCostArchive(b, dir, segs)
		for _, qc := range planCostQueries(records) {
			q, err := vm.Parse(qc.constraint)
			if err != nil {
				b.Fatal(err)
			}
			for _, redact := range []bool{false, true} {
				b.Run(fmt.Sprintf("segs=%d/%s/redact=%v/plan", segs, qc.name, redact), func(b *testing.B) {
					for b.Loop() {
						planOnly(a.c, q, redact)
					}
				})
				if os.Getenv("PLANCOST_PLAN_ONLY") != "" {
					continue
				}
				b.Run(fmt.Sprintf("segs=%d/%s/redact=%v/query", segs, qc.name, redact), func(b *testing.B) {
					var plan, prune, snap float64
					for b.Loop() {
						st := &ScanStats{Phases: &QueryPhases{}}
						for range a.QueryRawProjectedStats(q, planCostProjection(), false, redact, st) {
						}
						plan += float64(st.Phases.Dur[PhasePlan].Nanoseconds())
						prune += float64(st.Phases.Dur[PhaseZonePrune].Nanoseconds())
						snap += float64(st.Phases.Dur[PhaseSnapshot].Nanoseconds())
					}
					b.ReportMetric(plan/float64(b.N)/1e3, "plan-us/op")
					b.ReportMetric(prune/float64(b.N)/1e3, "prune-us/op")
					b.ReportMetric(snap/float64(b.N)/1e3, "snapshot-us/op")
				})
			}
		}
		a.Close()
	}
}
