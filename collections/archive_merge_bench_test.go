package collections

import (
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/PelicanPlatform/classad/classad"
)

// jobMetricsShapedAd is a resource-usage sample: a couple of dozen mostly numeric attributes,
// a few hundred bytes on the wire -- the shape of htcondordb's job_metrics archive.
func jobMetricsShapedAd(tb testing.TB, i int) *classad.ClassAd {
	tb.Helper()
	ad, err := classad.ParseOld(fmt.Sprintf(
		"ClusterId = %d\nProcId = %d\nSampleTime = %d\nOwner = \"user%d\"\n"+
			"ResidentSetSize = %d\nProportionalSetSize = %d\nCurrentResidentSetSize = %d\n"+
			"MemoryUsage = %d\nImageSize = %d\nDiskUsage = %d\nRemoteWallClockTime = %d.0\n"+
			"CommittedTime = %d\nRemoteUserCpu = %d.%d\nRemoteSysCpu = %d.%d\nBytesSent = %d\n"+
			"BytesRecvd = %d\nProjectName = \"Project%d\"\nMATCH_EXP_JOBGLIDEIN_ResourceName = \"Site%d\"\n"+
			"JobStatus = %d\nRequestMemory = %d",
		12000000+i/2000, i%2000, 1764500000+i*3, i%97,
		100000+(i*7919)%4000000, 90000+(i*104729)%3000000, 80000+(i*1299709)%2000000,
		(i*31)%16384, 200000+(i*15485863)%8000000, 1000+(i*49979687)%9000000, (i*13)%86400,
		(i*11)%86400, (i*17)%50000, i%100, (i*3)%5000, i%100, (i*982451653)%1000000000,
		(i*674506111)%1000000000, i%53, i%211, 2, 1024*(1+i%32)))
	if err != nil {
		tb.Fatal(err)
	}
	return ad
}

// historyShapedAd is a wide completed-job ad: ~130 attributes, paths, hostnames, expressions.
func historyShapedAd(tb testing.TB, i int) *classad.ClassAd {
	tb.Helper()
	var sb strings.Builder
	fmt.Fprintf(&sb, "ClusterId = %d\nProcId = %d\nOwner = \"user%d\"\nCmd = \"/home/user%d/project%d/run_%d.sh\"\n", 12000000+i/50, i%50, i%97, i%97, i%13, i%7)
	fmt.Fprintf(&sb, "Iwd = \"/home/user%d/project%d/out\"\nRemoteHost = \"slot1_%d@e%d.chtc.wisc.edu\"\nLastRemoteHost = \"slot1_%d@e%d.chtc.wisc.edu\"\n", i%97, i%13, i%32, 2000+i%600, i%32, 2000+i%600)
	fmt.Fprintf(&sb, "Requirements = (TARGET.Arch == \"X86_64\") && (TARGET.OpSys == \"LINUX\") && (TARGET.Disk >= RequestDisk) && (TARGET.Memory >= RequestMemory) && (TARGET.HasFileTransfer)\n")
	fmt.Fprintf(&sb, "Environment = \"PATH=/usr/bin:/bin HOME=/home/user%d RUN=%d\"\nArguments = \"--seed %d --input data_%d.csv --iterations %d\"\n", i%97, i, i*7, i%500, 1000+i%9000)
	for k := 0; k < 110; k++ {
		switch k % 5 {
		case 0:
			fmt.Fprintf(&sb, "Attr%03d = %d\n", k, (i*(k+7919))%1000000)
		case 1:
			fmt.Fprintf(&sb, "Attr%03d = %d.%d\n", k, (i*(k+31))%10000, k)
		case 2:
			fmt.Fprintf(&sb, "Attr%03d = \"value_%d_%d\"\n", k, k, i%(k+3))
		case 3:
			fmt.Fprintf(&sb, "Attr%03d = %t\n", k, (i+k)%3 == 0)
		default:
			fmt.Fprintf(&sb, "Attr%03d = %d\n", k, 1764500000+i*3+k)
		}
	}
	ad, err := classad.ParseOld(sb.String())
	if err != nil {
		tb.Fatal(err)
	}
	return ad
}

// mergeBenchArchiveOf builds a production-shaped archive of gen's ads: interned, dictionary-compressed,
// columnarized at seal, many small sealed segments waiting to be merged.
func mergeBenchArchiveOf(tb testing.TB, n int, gen func(testing.TB, int) *classad.ClassAd) *Archive {
	tb.Helper()
	base, err := NewZSTDCodec(nil)
	if err != nil {
		tb.Fatal(err)
	}
	a, err := CreateArchive(ArchiveOptions{Dir: tb.TempDir(), SegmentSize: 1 << 20, Codec: base})
	if err != nil {
		tb.Fatal(err)
	}
	half := n / 4
	for i := 0; i < half; i++ {
		if err := a.Append(gen(tb, i)); err != nil {
			tb.Fatal(err)
		}
	}
	if _, err := a.RetrainDict(0); err != nil {
		tb.Fatal(err)
	}
	if !a.BuildAndEnableSchemaScan(4000, 8) {
		tb.Fatal("BuildAndEnableSchemaScan returned false")
	}
	for i := half; i < n; i++ {
		if err := a.Append(gen(tb, i)); err != nil {
			tb.Fatal(err)
		}
	}
	a.c.waitColSeal()
	return a
}

// BenchmarkMergeSmallRecords times one merge pass over an archive of small records, reported
// per record merged. MERGE_SHAPE=history uses wide history-shaped ads instead, and MERGE_ROWFORM=1
// runs the row-form rewrite instead of concatenating columnar payloads. The pass includes
// the Reindex that follows it. Compare wall time: a CPU profile on macOS undercounts.
func BenchmarkMergeSmallRecords(b *testing.B) {
	n := 200000
	gen := jobMetricsShapedAd
	if os.Getenv("MERGE_SHAPE") == "history" {
		n, gen = 120000, historyShapedAd
	}
	colMergeRefuseHook = func(reason string) { b.Logf("columnar merge refused: %s", reason) }
	colMergeDisabled = os.Getenv("MERGE_ROWFORM") != ""
	defer func() { colMergeRefuseHook, colMergeDisabled = nil, false }()
	for b.Loop() {
		b.StopTimer()
		a := mergeBenchArchiveOf(b, n, gen)
		before := a.c.sealedSegmentCount()
		usedBefore := a.Stats().UsedBytes
		b.StartTimer()
		t0 := time.Now()
		merges := a.MergePass(MergeOptions{TargetSegmentBytes: 16 << 20, MaxBytesPerPass: 1 << 40, MaxMerges: 1 << 20})
		el := time.Since(t0)
		b.StopTimer()
		after := a.c.sealedSegmentCount()
		b.ReportMetric(float64(el.Nanoseconds())/float64(n), "ns/record")
		b.ReportMetric(float64(merges), "merges")
		b.Logf("codec=%s", a.c.currentCodec().Name())
		concat, transcoded, recompressed, fellBack := ColumnarMerges()
		b.Logf("segments %d -> %d, used %d -> %d bytes, %v, colRewrites=%d", before, after, usedBefore, a.Stats().UsedBytes, el, RewritesColumnarized())
		b.Logf("columnar merges: concatenated=%d transcoded=%d recompressed=%d fellBack=%d", concat, transcoded, recompressed, fellBack)
		_ = a.Close()
		b.StartTimer()
	}
}
