package collections

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/PelicanPlatform/classad/classad"
)

// COLLECTIONS_OPEN_POOL=<workers>[,<min segments>] forces the open pool's shape for a whole test
// run, so the entire suite can be run with every shard's open in parallel (min segments 1) or
// entirely sequential (workers 1).
func init() {
	v := os.Getenv("COLLECTIONS_OPEN_POOL")
	if v == "" {
		return
	}
	parts := strings.SplitN(v, ",", 2)
	if w, err := strconv.Atoi(parts[0]); err == nil {
		openPoolWorkersOverride = w
	}
	if len(parts) == 2 {
		if m, err := strconv.Atoi(parts[1]); err == nil {
			openPoolMinOverride = m
		}
	}
}

// withOpenPool runs fn with the open pool forced to workers goroutines for any shard of at least
// minSegs segments, restoring the previous shape afterwards.
func withOpenPool(workers, minSegs int, fn func()) {
	pw, pm := openPoolWorkersOverride, openPoolMinOverride
	openPoolWorkersOverride, openPoolMinOverride = workers, minSegs
	defer func() { openPoolWorkersOverride, openPoolMinOverride = pw, pm }()
	fn()
}

// openGlobals are the process-wide counters an open adds to.
type openGlobals struct {
	skipped, past, fpMismatch, dictUnusable, dictCRC, colCRC int64
}

func readOpenGlobals() openGlobals {
	return openGlobals{
		skipped:      damagedRecordsSkipped.Load(),
		past:         recordsPastDamage.Load(),
		fpMismatch:   dictFingerprintMismatches.Load(),
		dictUnusable: segDictsUnusable.Load(),
		dictCRC:      segDictCRCFailures.Load(),
		colCRC:       colNativeCRCFailures.Load(),
	}
}

func (g openGlobals) minus(o openGlobals) openGlobals {
	return openGlobals{g.skipped - o.skipped, g.past - o.past, g.fpMismatch - o.fpMismatch,
		g.dictUnusable - o.dictUnusable, g.dictCRC - o.dictCRC, g.colCRC - o.colCRC}
}

// openStateDump renders everything recovery derives for c's shards and segments, in shard and
// segment order, with dir replaced by a placeholder so two copies of one store compare equal.
func openStateDump(c *Collection, dir string) string {
	var b strings.Builder
	for si, sh := range c.shards {
		act := -1
		for i, seg := range sh.segs {
			if seg != nil && seg == sh.act {
				act = i
			}
		}
		fmt.Fprintf(&b, "shard %d: commitSeq=%d count=%d sys=%d act=%d segs=%d dirLen=%d\n",
			si, sh.commitSeq, sh.count, sh.sysCount, act, len(sh.segs), len(sh.dir))
		hs := make([]uint64, 0, len(sh.dir))
		for h := range sh.dir {
			hs = append(hs, h)
		}
		sort.Slice(hs, func(i, j int) bool { return hs[i] < hs[j] })
		dh := sha256.New()
		for _, h := range hs {
			fmt.Fprintf(dh, "%x:%d:%d;", h, sh.dir[h].seg, sh.dir[h].off)
		}
		fmt.Fprintf(&b, "  dir=%x\n", dh.Sum(nil))
		for i, seg := range sh.segs {
			if seg == nil {
				fmt.Fprintf(&b, "  [%d] nil\n", i)
				continue
			}
			fmt.Fprintf(&b, "  [%d] %s id=%d used=%d synced=%d seq=[%d,%d] maxSup=%d dead=%d stopped=%v unsaved=%v framingLost=%v\n",
				i, filepath.Base(seg.path), seg.id, seg.used, seg.synced, seg.minSeq, seg.maxSeq, seg.maxSup, seg.dead,
				seg.stoppedAtDamage, seg.damageUnsaved, seg.framingLost.Load())
			if dm := seg.damaged(); dm != nil {
				fmt.Fprintf(&b, "      damage=%v\n", dm.spans)
			}
			dictRec := int64(-1)
			if d := seg.dict.Load(); d != nil {
				dictRec = int64(d.rec)
			}
			colRec := int64(-1)
			if cn := seg.colNative.Load(); cn != nil {
				colRec = int64(cn.rec)
			}
			fmt.Fprintf(&b, "      dict=%d dictUnusable=%v col=%d colDamaged=%v colblk=%v carried=%v fp=%v opened=%v\n",
				dictRec, seg.dictUnusable.Load(), colRec, seg.colDamaged.Load(), seg.colblk.Load() != nil,
				seg.carriedDicts, seg.fingerprinted, seg.ct.opened.Load())
			if ki := seg.keyIdx.Load(); ki != nil {
				fmt.Fprintf(&b, "      keyIdx upto=%d count=%d flags=%#x\n", ki.upto, ki.count, ki.flags)
			}
			if mm := seg.msidx.Load(); mm != nil {
				fmt.Fprintf(&b, "      msidx upto=%d cat=%d val=%d\n", mm.upto, len(mm.catDir), len(mm.valDir))
			}
			if seg.zones != nil {
				names := make([]string, 0, len(seg.zones))
				byName := map[string]zoneRange{}
				for id, z := range seg.zones {
					n, _ := c.intern.Name(id)
					names = append(names, n)
					byName[n] = z
				}
				sort.Strings(names)
				for _, n := range names {
					fmt.Fprintf(&b, "      zone %s=%+v\n", n, byName[n])
				}
			}
			if p := seg.profile; p != nil {
				fmt.Fprintf(&b, "      profile attr=%s total=%d unknown=%d breaks=%d\n", p.attr, p.totalBytes, p.unknownBytes, len(p.breaks))
			}
		}
	}
	// What a reader gets back, in the order a scan returns it.
	h := sha256.New()
	n := 0
	for ad := range c.Scan() {
		n++
		fmt.Fprintln(h, ad.String())
	}
	fmt.Fprintf(&b, "scan: %d ads %x\n", n, h.Sum(nil))
	return strings.ReplaceAll(b.String(), dir, "<dir>")
}

// openDiagDump renders an OpenIndexDiag without its durations, which differ run to run.
func openDiagDump(d OpenIndexDiag, dir string) string {
	t := d.Timing
	d.Timing = OpenTiming{
		DirRebuilt: t.DirRebuilt, ZoneRecomputed: t.ZoneRecomputed, ZoneUpgraded: t.ZoneUpgraded,
		ZoneUpgradeFailed: t.ZoneUpgradeFailed, TrailerFlagsUpgraded: t.TrailerFlagsUpgraded,
		TrailerFlagsUpgradeFailed: t.TrailerFlagsUpgradeFailed, RecordsWalked: t.RecordsWalked,
	}
	return strings.ReplaceAll(fmt.Sprintf("%+v", d), dir, "<dir>")
}

// storeFilesDump hashes every file under dir, so two copies can be checked for having been left in
// the same state by an open (sidecar upgrades, damage write-back, horizons).
func storeFilesDump(t *testing.T, dir string) string {
	t.Helper()
	var b strings.Builder
	err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		data, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(dir, p)
		fmt.Fprintf(&b, "%s %d %x\n", rel, len(data), sha256.Sum256(data))
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return b.String()
}

// openResult is everything one open of a store copy produced.
type openResult struct {
	state, diag, files string
	globals            openGlobals
	err                string
}

// openForCompare opens a fresh copy of base with open(dir) under the given pool shape.
func openForCompare(t *testing.T, base string, workers int, open func(dir string) (*Collection, func() error, error)) openResult {
	t.Helper()
	dir := copyStore(t, base)
	var r openResult
	withOpenPool(workers, 1, func() {
		var diag OpenIndexDiag
		prev := OpenIndexDiagHook
		OpenIndexDiagHook = func(d OpenIndexDiag) { diag = d }
		defer func() { OpenIndexDiagHook = prev }()
		g0 := readOpenGlobals()
		c, closeFn, err := open(dir)
		r.globals = readOpenGlobals().minus(g0)
		if err != nil {
			r.err = strings.ReplaceAll(err.Error(), dir, "<dir>")
			return
		}
		r.files = storeFilesDump(t, dir)
		r.state = openStateDump(c, dir)
		r.diag = openDiagDump(diag, dir)
		if err := closeFn(); err != nil {
			t.Fatal(err)
		}
	})
	return r
}

// requireSameOpen opens two copies of base, one with every phase sequential and one with the pool
// at 8 workers, and requires the two to agree on everything recovery derived.
func requireSameOpen(t *testing.T, base string, open func(dir string) (*Collection, func() error, error)) openResult {
	t.Helper()
	seq := openForCompare(t, base, 1, open)
	par := openForCompare(t, base, 8, open)
	if seq.err != par.err {
		t.Fatalf("open error differs:\n sequential: %q\n parallel:   %q", seq.err, par.err)
	}
	if seq.globals != par.globals {
		t.Errorf("process counters differ: sequential %+v, parallel %+v", seq.globals, par.globals)
	}
	for _, f := range []struct{ name, a, b string }{
		{"state", seq.state, par.state}, {"diagnostics", seq.diag, par.diag}, {"files", seq.files, par.files},
	} {
		if f.a != f.b {
			t.Errorf("%s differ:\n%s", f.name, openFirstDiff(f.a, f.b))
		}
	}
	return seq
}

// openFirstDiff shows the first line where a and b differ.
func openFirstDiff(a, b string) string {
	al, bl := strings.Split(a, "\n"), strings.Split(b, "\n")
	for i := 0; i < len(al) || i < len(bl); i++ {
		var x, y string
		if i < len(al) {
			x = al[i]
		}
		if i < len(bl) {
			y = bl[i]
		}
		if x != y {
			return fmt.Sprintf("line %d:\n sequential: %s\n parallel:   %s", i+1, x, y)
		}
	}
	return "(equal)"
}

// removeGlob removes every file under dir matching pattern (a filepath.Match pattern on the base
// name) that keep does not exempt, and returns how many it removed.
func removeGlob(t *testing.T, dir, pattern string, keep func(i int) bool) int {
	t.Helper()
	var paths []string
	err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		if ok, _ := filepath.Match(pattern, d.Name()); ok {
			paths = append(paths, p)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	sort.Strings(paths)
	n := 0
	for i, p := range paths {
		if keep != nil && keep(i) {
			continue
		}
		removeFile(t, p)
		n++
	}
	return n
}

// segFilesOf returns a store's segment files in shard-directory order.
func segFilesOf(t *testing.T, dir string) []string {
	t.Helper()
	var out []string
	err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		if strings.HasPrefix(d.Name(), "seg-") && strings.HasSuffix(d.Name(), ".dat") {
			out = append(out, p)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	sort.Strings(out)
	return out
}

// sealedSegFiles returns the segment files that have a sidecar.
func sealedSegFiles(t *testing.T, dir string) []string {
	t.Helper()
	var out []string
	for _, p := range segFilesOf(t, dir) {
		if _, err := os.Stat(p + ".idx"); err == nil {
			out = append(out, p)
		}
	}
	return out
}

// damageSegments damages one keyed record in each of the sealed segments at the given positions,
// using damage, and removes those segments' sidecars when dropSidecar is set.
func damageSegments(t *testing.T, dir string, at []int, dropSidecar bool,
	damage func(t *testing.T, path string, data []byte, off int) string) {
	t.Helper()
	sealed := sealedSegFiles(t, dir)
	for _, i := range at {
		if i >= len(sealed) {
			t.Fatalf("want sealed segment %d, store has %d", i, len(sealed))
		}
		p := sealed[i]
		data, offs := keyedOffsets(t, p)
		if len(offs) < 3 {
			continue
		}
		damage(t, p, data, offs[len(offs)/2])
		if dropSidecar {
			removeFile(t, p+".idx")
		}
	}
}

func archiveOpener(dir string) (*Collection, func() error, error) {
	a, err := OpenArchive(ArchiveOptions{Dir: dir, ValueAttrs: []string{"ClusterId"}})
	if err != nil {
		return nil, nil, err
	}
	return a.c, a.Close, nil
}

// mutableOpts is the shape of the mutable fixture: two shards, small segments, a value index and a
// zone-mapped attribute.
func mutableOpts(dir string) Options {
	return Options{Dir: dir, Shards: 2, SegmentSize: 1 << 13, ValueAttrs: []string{"ClusterId"}}
}

func mutableOpener(dir string) (*Collection, func() error, error) {
	c, err := Open(mutableOpts(dir))
	if err != nil {
		return nil, nil, err
	}
	return c, c.Close, nil
}

func payloadOpener(dir string) (*Collection, func() error, error) {
	c, err := Open(payloadFixtureOpts(dir))
	if err != nil {
		return nil, nil, err
	}
	return c, c.Close, nil
}

// mutableFixture writes a mutable store with updates and deletes across many segments. With crash
// set it returns a copy taken while the store is still open -- the image an unclean shutdown
// leaves, with no directory snapshot and an unsealed write target -- instead of closing it.
func mutableFixture(t *testing.T, crash bool) string {
	t.Helper()
	dir := t.TempDir()
	c, err := Open(mutableOpts(dir))
	if err != nil {
		t.Fatal(err)
	}
	put := func(i, gen int) {
		ad := classad.New()
		_ = ad.Set("ClusterId", int64(i))
		_ = ad.Set("Gen", int64(gen))
		_ = ad.Set("Owner", fmt.Sprintf("user%d", i%13))
		if err := c.Put([]byte(fmt.Sprintf("%d.0", i)), ad); err != nil {
			t.Fatal(err)
		}
	}
	for i := range 3000 {
		put(i, 0)
	}
	for i := 0; i < 3000; i += 3 {
		put(i, 1)
	}
	for i := 1; i < 3000; i += 7 {
		if !c.Delete([]byte(fmt.Sprintf("%d.0", i))) {
			t.Fatalf("delete %d.0 found nothing", i)
		}
	}
	if crash {
		if err := c.syncAll(); err != nil {
			t.Fatal(err)
		}
		img := copyStore(t, dir)
		if err := c.Close(); err != nil {
			t.Fatal(err)
		}
		return img
	}
	if err := c.Close(); err != nil {
		t.Fatal(err)
	}
	return dir
}

// archiveCrashFixture is openScaleArchive's store copied while still open.
func archiveCrashFixture(t *testing.T, n, segSize int) string {
	t.Helper()
	dir := t.TempDir()
	a, err := CreateArchive(ArchiveOptions{Dir: dir, SegmentSize: segSize, ValueAttrs: []string{"ClusterId"}})
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < n; i++ {
		ad := classad.New()
		_ = ad.Set("ClusterId", int64(i))
		_ = ad.Set("Owner", "alice")
		if err := a.AppendDeferred(ad); err != nil {
			t.Fatal(err)
		}
	}
	if err := a.Flush(); err != nil {
		t.Fatal(err)
	}
	img := copyStore(t, dir)
	if err := a.Close(); err != nil {
		t.Fatal(err)
	}
	return img
}

// TestParallelOpenMatchesSequential opens copies of the same stores with every open phase on one
// goroutine and with the open pool at 8 workers, and requires the two to agree on everything
// recovery derives: the segment list, its order and ids, every segment's extent, bounds, damage,
// dictionary, columnar payload, key and attribute indexes, zone map and profile; each shard's
// directory, commit sequence and counts; what a scan returns; the open diagnostics, including the
// order of the damage it reports; the process-wide counters; and the files the open leaves behind.
func TestParallelOpenMatchesSequential(t *testing.T) {
	archive := openScaleArchive(t, 6000, 4096, false)
	columnar := openScaleArchive(t, 6000, 4096, true)
	payload := t.TempDir()
	payloadFixture(t, payload)
	mutable := mutableFixture(t, false)

	derive := func(t *testing.T, src string, mutate func(t *testing.T, dir string)) string {
		dir := copyStore(t, src)
		if mutate != nil {
			mutate(t, dir)
		}
		return dir
	}
	noSnap := func(t *testing.T, dir string) { removeGlob(t, dir, dirSnapName, nil) }
	someSidecars := func(t *testing.T, dir string) {
		noSnap(t, dir)
		if removeGlob(t, dir, "*.dat.idx", func(i int) bool { return i%5 != 2 }) == 0 {
			t.Fatal("no sidecar removed")
		}
	}

	cases := []struct {
		name   string
		src    string
		open   func(string) (*Collection, func() error, error)
		mutate func(t *testing.T, dir string)
		check  func(t *testing.T, r openResult)
	}{
		{name: "archive/clean", src: archive, open: archiveOpener},
		{name: "archive/no-dirsnap", src: archive, open: archiveOpener, mutate: noSnap,
			check: func(t *testing.T, r openResult) {
				if !strings.Contains(r.diag, "DirRebuilt:true") {
					t.Error("the directory was not rebuilt")
				}
			}},
		{name: "archive/sidecars-missing", src: archive, open: archiveOpener, mutate: someSidecars},
		{name: "archive/damage-past-sidecar", src: archive, open: archiveOpener, mutate: func(t *testing.T, dir string) {
			noSnap(t, dir)
			damageSegments(t, dir, []int{3, 17, 40}, true, damageKey)
		}, check: func(t *testing.T, r openResult) {
			if r.globals.past == 0 || !strings.Contains(r.diag, "DamageStops:[{") {
				t.Errorf("no damage stop recorded: %+v", r.globals)
			}
		}},
		{name: "archive/damage-in-trusted-extent", src: archive, open: archiveOpener, mutate: func(t *testing.T, dir string) {
			noSnap(t, dir)
			damageSegments(t, dir, []int{5, 6, 33}, false, damageTotal)
		}, check: func(t *testing.T, r openResult) {
			if r.globals.skipped == 0 {
				t.Errorf("no damaged record set aside: %+v", r.globals)
			}
		}},
		{name: "archive/crash", src: archiveCrashFixture(t, 6000, 4096), open: archiveOpener},
		{name: "columnar/clean", src: columnar, open: archiveOpener},
		{name: "columnar/no-dirsnap-sidecars-missing", src: columnar, open: archiveOpener, mutate: someSidecars},
		{name: "columnar/damage-past-sidecar", src: columnar, open: archiveOpener, mutate: func(t *testing.T, dir string) {
			noSnap(t, dir)
			damageSegments(t, dir, []int{2, 9}, true, damageKey)
		}},
		{name: "payload/clean", src: payload, open: payloadOpener},
		{name: "payload/no-dirsnap", src: payload, open: payloadOpener, mutate: noSnap},
		{name: "payload/damage-past-sidecar", src: payload, open: payloadOpener, mutate: func(t *testing.T, dir string) {
			damageSegments(t, dir, []int{0, 1}, true, damageKey)
		}, check: func(t *testing.T, r openResult) {
			if r.globals.skipped == 0 {
				t.Errorf("no damaged record set aside: %+v", r.globals)
			}
		}},
		{name: "mutable/clean", src: mutable, open: mutableOpener},
		{name: "mutable/no-dirsnap", src: mutable, open: mutableOpener, mutate: noSnap},
		{name: "mutable/sidecars-missing", src: mutable, open: mutableOpener, mutate: someSidecars},
		{name: "mutable/damage-in-trusted-extent", src: mutable, open: mutableOpener, mutate: func(t *testing.T, dir string) {
			noSnap(t, dir)
			damageSegments(t, dir, []int{1, 4}, false, damageKey)
		}},
		{name: "mutable/crash", src: mutableFixture(t, true), open: mutableOpener},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			base := derive(t, tc.src, tc.mutate)
			if n := len(segFilesOf(t, base)); n < 4 {
				t.Fatalf("fixture has %d segments; want several", n)
			}
			r := requireSameOpen(t, base, tc.open)
			if r.err != "" {
				t.Fatalf("open failed: %s", r.err)
			}
			if tc.check != nil {
				tc.check(t, r)
			}
		})
	}
}

// TestParallelOpenReportsFirstFailure: when several segment files fail to map, the open reports the
// first in file order, as the sequential loop did, whichever a worker reached first.
func TestParallelOpenReportsFirstFailure(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root opens unreadable files")
	}
	base := copyStore(t, openScaleArchive(t, 4000, 4096, false))
	segs := segFilesOf(t, base)
	if len(segs) < 40 {
		t.Fatalf("fixture has %d segments", len(segs))
	}
	// Sorted by name, which is not counter order; pick by counter so "first" is unambiguous.
	byNum := map[uint64]string{}
	var nums []uint64
	for _, p := range segs {
		var n uint64
		var d uint32
		if _, err := fmt.Sscanf(filepath.Base(p), "seg-%d.d%d.dat", &n, &d); err != nil {
			t.Fatal(err)
		}
		byNum[n] = p
		nums = append(nums, n)
	}
	sort.Slice(nums, func(i, j int) bool { return nums[i] < nums[j] })
	var unreadable []string
	for _, k := range []int{31, 12, 35} {
		rel, err := filepath.Rel(base, byNum[nums[k]])
		if err != nil {
			t.Fatal(err)
		}
		unreadable = append(unreadable, rel)
	}
	r := requireSameOpen(t, base, func(dir string) (*Collection, func() error, error) {
		for _, rel := range unreadable {
			if err := os.Chmod(filepath.Join(dir, rel), 0); err != nil {
				t.Fatal(err)
			}
		}
		return archiveOpener(dir)
	})
	want := filepath.Base(byNum[nums[12]])
	if !strings.Contains(r.err, want) {
		t.Fatalf("open error %q does not name the first unreadable segment %s", r.err, want)
	}
}

// TestOpenPoolWorkers holds the pool's shape: one goroutine below the segment floor, and never more
// than openPoolMaxWorkers or the segment count.
func TestOpenPoolWorkers(t *testing.T) {
	withOpenPool(0, 0, func() {
		if w := openPoolWorkers(openPoolMinSegments - 1); w != 1 {
			t.Errorf("below the floor: %d workers, want 1", w)
		}
		if w := openPoolWorkers(100000); w < 1 || w > openPoolMaxWorkers {
			t.Errorf("large shard: %d workers, want 1..%d", w, openPoolMaxWorkers)
		}
	})
	withOpenPool(8, 1, func() {
		if w := openPoolWorkers(3); w != 3 {
			t.Errorf("3 segments: %d workers, want 3", w)
		}
	})
}

// TestRunOpenPoolStop: indices past a reported failure are not started, those before it all run.
func TestRunOpenPoolStop(t *testing.T) {
	for _, workers := range []int{1, 4} {
		ran := make([]bool, 200)
		failAt := 50
		stop := 200
		var mu = make(chan struct{}, 1)
		mu <- struct{}{}
		runOpenPool(len(ran), workers, nil, func() int {
			<-mu
			defer func() { mu <- struct{}{} }()
			return stop
		}, func(i int) {
			ran[i] = true
			if i == failAt {
				<-mu
				stop = min(stop, i)
				mu <- struct{}{}
			}
		})
		for i := 0; i <= failAt; i++ {
			if !ran[i] {
				t.Fatalf("workers=%d: index %d before the failure did not run", workers, i)
			}
		}
		late := 0
		for i := failAt + 1; i < len(ran); i++ {
			if ran[i] {
				late++
			}
		}
		if workers == 1 && late != 0 {
			t.Fatalf("sequential pool ran %d indices past the failure", late)
		}
		if late > workers {
			t.Fatalf("workers=%d: %d indices past the failure ran; at most one per worker may be in flight", workers, late)
		}
	}
}

// BenchmarkOpenInjectedLatency opens an archive of many small segments with a fixed delay injected
// once per segment per pooled phase, at the point each phase first reads that segment's bytes. It
// stands in for a network block device, where those reads are page faults with a round trip
// behind each: the open is then bound by latency, and the wall time is driven by the injected
// delay rather than by the machine. delay=0 is the local-disk case, which must not regress.
//
// Reported per op: the open's wall time and each phase's (OpenTiming).
func BenchmarkOpenInjectedLatency(b *testing.B) {
	segs := 2000
	if v := os.Getenv("OPEN_BENCH_SEGMENTS"); v != "" {
		segs, _ = strconv.Atoi(v)
	}
	// About 30 ads to a 4 KiB segment.
	base := openBenchArchive(b, segs*30, 4096)
	for _, delay := range []time.Duration{0, 500 * time.Microsecond} {
		for _, mode := range []struct {
			name    string
			workers int
		}{{"sequential", 1}, {"parallel", 0}} {
			for _, snap := range []bool{true, false} {
				name := fmt.Sprintf("delay=%v/%s/dirsnap=%v", delay, mode.name, snap)
				b.Run(name, func(b *testing.B) {
					benchOpenOnce(b, base, delay, mode.workers, snap)
				})
			}
		}
	}
}

func benchOpenOnce(b *testing.B, base string, delay time.Duration, workers int, snap bool) {
	var tot OpenTiming
	var wall time.Duration
	nsegs := 0
	for i := 0; i < b.N; i++ {
		b.StopTimer()
		dir := copyStoreTB(b, base)
		if !snap {
			if err := removeAllNamed(dir, dirSnapName); err != nil {
				b.Fatal(err)
			}
		}
		var diag OpenIndexDiag
		prevDiag, prevHook := OpenIndexDiagHook, openSegIOHook
		OpenIndexDiagHook = func(d OpenIndexDiag) { diag = d }
		if delay > 0 {
			openSegIOHook = func(OpenPhase) { time.Sleep(delay) }
		}
		pw := openPoolWorkersOverride
		openPoolWorkersOverride = workers
		b.StartTimer()
		start := time.Now()
		a, err := OpenArchive(ArchiveOptions{Dir: dir, ValueAttrs: []string{"ClusterId"}})
		wall += time.Since(start)
		b.StopTimer()
		openPoolWorkersOverride = pw
		OpenIndexDiagHook, openSegIOHook = prevDiag, prevHook
		if err != nil {
			b.Fatal(err)
		}
		nsegs = len(a.c.shards[0].segs)
		if err := a.Close(); err != nil {
			b.Fatal(err)
		}
		tot.add(diag.Timing)
		tot.Reindex += diag.Timing.Reindex
		if diag.Timing.DirRebuilt != !snap {
			b.Fatalf("DirRebuilt=%v with dirsnap=%v", diag.Timing.DirRebuilt, snap)
		}
		b.StartTimer()
	}
	n := float64(b.N)
	ms := func(d time.Duration) float64 { return float64(d) / n / 1e6 }
	b.ReportMetric(ms(wall), "open-ms")
	b.ReportMetric(ms(tot.MapSegments), "map-ms")
	b.ReportMetric(ms(tot.DirRestore), "dir-ms")
	b.ReportMetric(ms(tot.PublishDict), "dict-ms")
	b.ReportMetric(ms(tot.PublishColumns), "cols-ms")
	b.ReportMetric(ms(tot.LoadSidecars), "sidecars-ms")
	b.ReportMetric(float64(nsegs), "segments")
}

// openBenchArchive is openScaleArchive for a benchmark: n small ads at segSize, closed cleanly.
func openBenchArchive(b *testing.B, n, segSize int) string {
	b.Helper()
	dir := b.TempDir()
	a, err := CreateArchive(ArchiveOptions{Dir: dir, SegmentSize: segSize, ValueAttrs: []string{"ClusterId"}})
	if err != nil {
		b.Fatal(err)
	}
	for i := 0; i < n; i++ {
		ad := classad.New()
		_ = ad.Set("ClusterId", int64(i))
		_ = ad.Set("Owner", "alice")
		_ = ad.Set("CompletionDate", int64(1766900000+i*7))
		if err := a.AppendDeferred(ad); err != nil {
			b.Fatal(err)
		}
	}
	if err := a.Close(); err != nil {
		b.Fatal(err)
	}
	return dir
}

// copyStoreTB is copyStore for any testing.TB.
func copyStoreTB(tb testing.TB, src string) string {
	tb.Helper()
	dst := tb.TempDir()
	err := filepath.WalkDir(src, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(src, p)
		if err != nil {
			return err
		}
		out := filepath.Join(dst, rel)
		if d.IsDir() {
			return os.MkdirAll(out, 0o755)
		}
		data, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		return os.WriteFile(out, data, 0o644)
	})
	if err != nil {
		tb.Fatal(err)
	}
	return dst
}

// removeAllNamed removes every file named name under dir.
func removeAllNamed(dir, name string) error {
	return filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || d.Name() != name {
			return err
		}
		if rmErr := os.Remove(p); rmErr != nil && !errors.Is(rmErr, fs.ErrNotExist) {
			return rmErr
		}
		return nil
	})
}
