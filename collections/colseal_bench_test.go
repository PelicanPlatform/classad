package collections

import (
	"fmt"
	"os"
	"os/exec"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/PelicanPlatform/classad/classad"
	"github.com/PelicanPlatform/classad/collections/vm"
)

// TestColSealBench measures seal-time columnarization on an archive-shaped workload, against the
// before state (segments seal row-form; the per-seal reindex gives each a sidecar block) and against
// running the same rewrite inline on the appending goroutine. Opt-in: COLSEAL_BENCH=1. COLSEAL_ADS,
// COLSEAL_SEG and COLSEAL_ROUNDS size it; COLSEAL_DEFERRED=1 appends with AppendDeferred.
//
// Reported per arm: the writer's throughput, the latency of the appends that sealed a segment (p50,
// p99, max), the time until every sealed segment is columnarized, and a recent-window scan's
// records_column_decided, records_reassembled and median time. The arms alternate round by round,
// and `uptime` is logged with every round, because the machine this runs on is often loaded.
func TestColSealBench(t *testing.T) {
	if os.Getenv("COLSEAL_BENCH") == "" {
		t.Skip("set COLSEAL_BENCH=1")
	}
	ads := envInt("COLSEAL_ADS", 120000)
	segSize := envInt("COLSEAL_SEG", 1<<20)
	rounds := envInt("COLSEAL_ROUNDS", 3)
	deferred := os.Getenv("COLSEAL_DEFERRED") != "" // AppendDeferred, as a history importer appends
	appendOne := func(a *Archive, ad *classad.ClassAd) error {
		if deferred {
			return a.AppendDeferred(ad)
		}
		return a.Append(ad)
	}
	arms := []struct {
		name string
		mode colSealModeT
	}{{"before", colSealOff}, {"inline", colSealInline}, {"background", colSealBackground}}
	type result struct {
		ingest, drain               time.Duration
		sealP50, sealP99, sealMax   time.Duration
		seals, sealed, columnar     int
		decided, reassembled, match int
		scan                        time.Duration
	}
	all := map[string][]result{}
	for r := 0; r < rounds; r++ {
		order := arms
		if r%2 == 1 { // alternate the arm order, so neither always runs on the warmer machine
			order = []struct {
				name string
				mode colSealModeT
			}{arms[2], arms[1], arms[0]}
		}
		for _, arm := range order {
			t.Logf("round %d arm %s: %s", r, arm.name, uptimeLine())
			a, err := CreateArchive(ArchiveOptions{Dir: t.TempDir(), SegmentSize: segSize, GroupSchemaCount: -1,
				CategoricalAttrs: []string{"Owner"}, ZoneAttrs: []string{"CompletionDate"}})
			if err != nil {
				t.Fatal(err)
			}
			a.c.colSealMode.Store(int32(arm.mode))
			// The schema is derived over a first slice and committed, as a running server's first
			// schema review would; everything after is the measured ingest.
			warm := ads / 10
			for i := 0; i < warm; i++ {
				if err = a.Append(benchEpochAd(i)); err != nil {
					t.Fatal(err)
				}
			}
			installFixtureSchema(t, a.c)
			a.c.waitColSeal()
			var sealLat []time.Duration
			start := time.Now()
			last := a.c.appendSealSeq()
			for i := warm; i < ads; i++ {
				ad := benchEpochAd(i)
				t0 := time.Now()
				if err = appendOne(a, ad); err != nil {
					t.Fatal(err)
				}
				if s := a.c.appendSealSeq(); s != last {
					last = s
					sealLat = append(sealLat, time.Since(t0))
				}
			}
			if err = a.Flush(); err != nil {
				t.Fatal(err)
			}
			ingest := time.Since(start)
			a.c.waitColSeal()
			drain := time.Since(start)
			sealed, columnar := colsealCensus(a.c)
			sort.Slice(sealLat, func(i, j int) bool { return sealLat[i] < sealLat[j] })
			pct := func(p float64) time.Duration {
				if len(sealLat) == 0 {
					return 0
				}
				return sealLat[min(len(sealLat)-1, int(p*float64(len(sealLat))))]
			}
			// The recent window: the newest COLSEAL_WINDOW percent (default 5) of records by
			// CompletionDate, filtered on columns. COLSEAL_PROJECT=1 projects two attributes rather
			// than returning whole ads, so the output's own reassembly does not swamp the filter's.
			cut := 1700000000 + ads - ads*envInt("COLSEAL_WINDOW", 5)/100
			q, err := vm.Parse(fmt.Sprintf("CompletionDate >= %d && JobStatus == 4 && RequestMemory > 2048", cut))
			if err != nil {
				t.Fatal(err)
			}
			var proj []string
			if os.Getenv("COLSEAL_PROJECT") != "" {
				proj = []string{"ClusterId", "Owner"}
			}
			var st ScanStats
			var times []time.Duration
			match := 0
			for rep := 0; rep < 7; rep++ {
				st = ScanStats{}
				t0 := time.Now()
				match = 0
				for range a.QueryRawWireStats(q, proj, false, &st) {
					match++
				}
				times = append(times, time.Since(t0))
			}
			sort.Slice(times, func(i, j int) bool { return times[i] < times[j] })
			res := result{ingest: ingest, drain: drain, sealP50: pct(0.5), sealP99: pct(0.99), sealMax: pct(1),
				seals: len(sealLat), sealed: sealed, columnar: columnar,
				decided: st.RecordsColumnDecided, reassembled: st.RecordsReassembled, match: match, scan: times[len(times)/2]}
			all[arm.name] = append(all[arm.name], res)
			t.Logf("  %-10s ingest %6.2fs (%6.0f ads/s) drain %6.2fs seals %d seal-append p50 %v p99 %v max %v | sealed %d columnar %d | "+
				"recent scan: match %d decided %d reassembled %d median %v",
				arm.name, ingest.Seconds(), float64(ads-warm)/ingest.Seconds(), drain.Seconds(), res.seals,
				res.sealP50.Round(time.Microsecond), res.sealP99.Round(time.Microsecond), res.sealMax.Round(time.Microsecond),
				sealed, columnar, match, res.decided, res.reassembled, res.scan.Round(time.Microsecond))
			if err := a.Close(); err != nil {
				t.Fatal(err)
			}
		}
	}
	t.Logf("done: %s", uptimeLine())
}

// benchEpochAd is an epoch-history-shaped record: a few dozen attributes, a monotonically increasing
// completion time, and the handful of fields a recent-window query filters on.
func benchEpochAd(i int) *classad.ClassAd {
	a := classad.New()
	a.InsertAttr("ClusterId", int64(i/10))
	a.InsertAttr("ProcId", int64(i%10))
	a.InsertAttrString("Owner", fmt.Sprintf("user%d", i%37))
	a.InsertAttr("JobStatus", int64(1+i%5))
	a.InsertAttr("RequestMemory", int64((i%16)*512))
	a.InsertAttr("RequestCpus", int64(1+i%4))
	a.InsertAttr("CompletionDate", int64(1700000000+i))
	a.InsertAttr("EnteredCurrentStatus", int64(1700000000+i-i%300))
	a.InsertAttrFloat("RemoteWallClockTime", float64(i%7200)+0.5)
	a.InsertAttr("NumJobStarts", int64(1+i%3))
	a.InsertAttrString("Cmd", "/home/user/run.sh")
	a.InsertAttrString("GlobalJobId", fmt.Sprintf("ap2001#%d.%d#%d", i/10, i%10, 1700000000+i))
	a.InsertAttrString("LastRemoteHost", fmt.Sprintf("slot1@node%04d.example", i%4096))
	for k := 0; k < 20; k++ {
		a.InsertAttr(fmt.Sprintf("Pad%02d", k), int64((i*31+k)%1000))
	}
	return a
}

func uptimeLine() string {
	out, err := exec.Command("uptime").Output()
	if err != nil {
		return "uptime: " + err.Error()
	}
	return strings.TrimSpace(string(out))
}
