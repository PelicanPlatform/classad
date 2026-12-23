package collections

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
)

// TestQuarantineSegmentsRemovesADuplicate is the use it exists for: a segment duplicated under a new
// file number doubles its records in every read; the application finds the copy with ScanSegments
// and quarantines it, and the store then returns each record once -- with the bytes kept.
func TestQuarantineSegmentsRemovesADuplicate(t *testing.T) {
	opts, n := buildScanArchive(t)
	want := archiveAds(t, opts)
	_, dup := duplicateSealedSegment(t, opts.Dir, true)

	a, oerr := OpenArchive(opts)
	if oerr != nil {
		t.Fatal(oerr)
	}
	doubled := a.Count()
	if err := a.Close(); err != nil {
		t.Fatal(err)
	}
	if doubled <= n {
		t.Fatalf("control: %d records with the copy in place; want more than %d", doubled, n)
	}

	rep, err := QuarantineSegments(opts.Dir, []string{dup}, QuarantineOptions{})
	if err != nil {
		t.Fatalf("QuarantineSegments: %v", err)
	}
	t.Log("\n" + rep.String())
	if len(rep.Segments) != 1 {
		t.Fatalf("moved %d segments; want 1", len(rep.Segments))
	}
	moved := rep.Segments[0]
	qpath := filepath.Join(realDir(t, opts.Dir), quarantineDir, "0", filepath.Base(dup))
	if moved.To != qpath || moved.Moves[0].To != qpath {
		t.Errorf("went to %s; want %s", moved.To, qpath)
	}
	for _, mv := range moved.Moves {
		if _, err := os.Stat(mv.From); !os.IsNotExist(err) {
			t.Errorf("%s still in place: %v", mv.From, err)
		}
		if _, err := os.Stat(mv.To); err != nil {
			t.Errorf("%s not there: %v", mv.To, err)
		}
	}
	// The open with the copy in place gave it a sidecar, which moves with it.
	if len(moved.Moves) < 2 {
		t.Errorf("moves %v: the copy's sidecar did not move with it", moved.Moves)
	}
	if _, err := os.Stat(filepath.Join(opts.Dir, "0", dirSnapName)); !os.IsNotExist(err) {
		t.Errorf("the shard's directory snapshot was not dropped: %v", err)
	}
	diffMultisets(t, "after quarantine", archiveAds(t, opts), want)

	// And back: the duplicates return.
	if _, err := RestoreQuarantined(opts.Dir, []string{qpath}, QuarantineOptions{}); err != nil {
		t.Fatalf("RestoreQuarantined: %v", err)
	}
	a, oerr = OpenArchive(opts)
	if oerr != nil {
		t.Fatal(oerr)
	}
	if got := a.Count(); got != doubled {
		t.Errorf("%d records after the restore; want %d", got, doubled)
	}
	a.Close()
}

// TestQuarantineSegmentsKeyedStore: on a keyed store, a duplicated segment set aside leaves every key
// readable through Get and a transaction, once each.
func TestQuarantineSegmentsKeyedStore(t *testing.T) {
	if !mmapSupported {
		t.Skip("persistence is unix-only")
	}
	dir := t.TempDir()
	codec, cerr := NewZSTDCodec(nil)
	if cerr != nil {
		t.Fatal(cerr)
	}
	copts := Options{Dir: dir, Shards: 1, SegmentSize: 1 << 14, Codec: codec}
	c, cerr := Open(copts)
	if cerr != nil {
		t.Fatal(cerr)
	}
	const n = 600
	key := func(i int) []byte { return []byte(fmt.Sprintf("job%05d", i)) }
	for i := range n {
		if err := c.Put(key(i), colsealAd(t, i)); err != nil {
			t.Fatal(err)
		}
	}
	if err := c.Close(); err != nil {
		t.Fatal(err)
	}
	orig, dup := duplicateSealedSegment(t, dir, false)

	// The reader sees both copies, with the same keys and sequences.
	keysIn := map[string]map[string]uint64{}
	if err := ScanSegments(copts, func(seg SegmentInfo, rec *SegmentRecord) error {
		if rec == nil {
			keysIn[seg.Path] = map[string]uint64{}
			return nil
		}
		if rec.Err != nil {
			t.Errorf("%s at %d: %v", seg.Path, rec.Offset, rec.Err)
		}
		if rec.Kind == SegmentAd && !rec.System {
			keysIn[seg.Path][string(rec.Key)] = rec.Seq
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if len(keysIn[orig]) == 0 || fmt.Sprint(keysIn[orig]) != fmt.Sprint(keysIn[dup]) {
		t.Fatalf("original holds %d keys, copy %d; want the same, and some", len(keysIn[orig]), len(keysIn[dup]))
	}

	if _, err := QuarantineSegments(dir, []string{dup}, QuarantineOptions{}); err != nil {
		t.Fatalf("QuarantineSegments: %v", err)
	}
	c, cerr = Open(copts)
	if cerr != nil {
		t.Fatal(cerr)
	}
	defer c.Close()
	if got := c.Len(); got != n {
		t.Errorf("Len = %d; want %d", got, n)
	}
	tx := c.Begin()
	for i := range n {
		want := canonAd(colsealAd(t, i))
		ad, ok := c.Get(key(i))
		if !ok || canonAd(ad) != want {
			t.Fatalf("Get(%s): ok %v", key(i), ok)
		}
		ad, ok = tx.Get(key(i))
		if !ok || canonAd(ad) != want {
			t.Fatalf("Txn.Get(%s): ok %v", key(i), ok)
		}
	}
	seen := 0
	for range c.Scan() {
		seen++
	}
	if seen != n {
		t.Errorf("Scan returned %d ads; want %d", seen, n)
	}
}

// TestQuarantineSegmentsDryRun checks everything and moves nothing, and reports the moves it would
// make exactly.
func TestQuarantineSegmentsDryRun(t *testing.T) {
	opts, _ := buildScanArchive(t)
	_, dup := duplicateSealedSegment(t, opts.Dir, false)
	// A sidecar, so the report has more than the segment to name.
	if err := os.WriteFile(dup+".idx", []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(opts.Dir, "0", dirSnapName), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	before := treeState(t, opts.Dir)
	rep, err := QuarantineSegments(opts.Dir, []string{dup}, QuarantineOptions{DryRun: true})
	if err != nil {
		t.Fatal(err)
	}
	if after := treeState(t, opts.Dir); fmt.Sprint(after) != fmt.Sprint(before) {
		t.Error("a dry run changed the store")
	}
	t.Log("\n" + rep.String())
	rdup := filepath.Join(realDir(t, opts.Dir), "0", filepath.Base(dup))
	q := filepath.Join(realDir(t, opts.Dir), quarantineDir, "0", filepath.Base(dup))
	if len(rep.Segments) != 1 || len(rep.Segments[0].Moves) != 2 ||
		rep.Segments[0].Moves[0] != (QuarantineMove{rdup, q}) ||
		rep.Segments[0].Moves[1] != (QuarantineMove{rdup + ".idx", q + ".idx"}) {
		t.Errorf("report %+v", rep.Segments)
	}
	if len(rep.DroppedSnapshots) != 1 {
		t.Errorf("DroppedSnapshots = %v; want the shard's", rep.DroppedSnapshots)
	}
}

// TestQuarantineSegmentsRefuses: anything that is not a segment Open loads, the write target, a
// shard with a pending rewrite, and a destination already taken are refused, and nothing moves.
func TestQuarantineSegmentsRefuses(t *testing.T) {
	opts, _ := buildScanArchive(t)
	dir := opts.Dir
	shardDir := filepath.Join(dir, "0")
	files, err := shardSegFiles(shardDir)
	if err != nil {
		t.Fatal(err)
	}
	target, ok, err := shardWriteTarget(shardDir)
	if err != nil || !ok {
		t.Fatalf("shardWriteTarget: %q %v %v", target, ok, err)
	}
	var sealed string
	for _, sf := range files {
		if sf.name != target {
			sealed = filepath.Join(shardDir, sf.name)
			break
		}
	}
	outside := filepath.Join(t.TempDir(), "seg-1.d0.dat")
	if err := os.WriteFile(outside, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(shardDir, "seg-9999.d0.dat")
	if err := os.Symlink(sealed, link); err != nil {
		t.Fatal(err)
	}
	nested := filepath.Join(shardDir, "sub")
	if err := os.MkdirAll(nested, 0o755); err != nil {
		t.Fatal(err)
	}
	nestedSeg := filepath.Join(nested, "seg-1.d0.dat")
	if err := os.WriteFile(nestedSeg, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	before := treeState(t, dir)
	cases := []struct {
		name  string
		paths []string
		want  string
		is    error
	}{
		{"outside the store", []string{outside}, "not inside a shard directory", nil},
		{"the store root", []string{filepath.Join(dir, "seg-1.d0.dat")}, "not inside a shard directory", nil},
		{"a nested directory", []string{nestedSeg}, "not inside a shard directory", nil},
		{"a sidecar", []string{sealed + ".idx"}, "not a segment data file", nil},
		{"the snapshot", []string{filepath.Join(shardDir, dirSnapName)}, "not a segment data file", nil},
		{"a marker", []string{filepath.Join(shardDir, "tmp-merge-1.d0.dat.merging")}, "not a segment data file", nil},
		{"a symlink", []string{link}, "not a regular file", nil},
		{"missing", []string{filepath.Join(shardDir, "seg-12345.d0.dat")}, "no such file", nil},
		{"named twice", []string{sealed, sealed}, "named twice", nil},
		{"the write target", []string{sealed, filepath.Join(shardDir, target)}, "", ErrWriteTarget},
	}
	for _, tc := range cases {
		_, err := QuarantineSegments(dir, tc.paths, QuarantineOptions{})
		switch {
		case err == nil:
			t.Errorf("%s: not refused", tc.name)
		case tc.is != nil && !errors.Is(err, tc.is):
			t.Errorf("%s: %v; want %v", tc.name, err, tc.is)
		case tc.want != "" && !strings.Contains(err.Error(), tc.want):
			t.Errorf("%s: %v; want %q", tc.name, err, tc.want)
		}
	}
	if after := treeState(t, dir); fmt.Sprint(after) != fmt.Sprint(before) {
		t.Error("a refused pass changed the store")
	}

	// A destination already taken (an earlier quarantine or repair of the same name).
	qdir := filepath.Join(dir, quarantineDir, "0")
	if err := os.MkdirAll(qdir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(qdir, filepath.Base(sealed)), []byte("older"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := QuarantineSegments(dir, []string{sealed}, QuarantineOptions{}); err == nil ||
		!strings.Contains(err.Error(), "already exists") {
		t.Errorf("a taken destination: %v", err)
	}
	if _, err := os.Stat(sealed); err != nil {
		t.Errorf("the segment moved: %v", err)
	}
	if err := os.Remove(filepath.Join(qdir, filepath.Base(sealed))); err != nil {
		t.Fatal(err)
	}

	// A sidecar at the destination the segment does not have: it would pass for the moved
	// segment's own when the segment is restored beside it.
	staleKidx := filepath.Join(qdir, filepath.Base(sealed)+".kidx")
	if _, err := os.Stat(sealed + ".kidx"); err == nil {
		t.Fatal("fixture: an archive segment has a .kidx")
	}
	if err := os.WriteFile(staleKidx, []byte("other"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := QuarantineSegments(dir, []string{sealed}, QuarantineOptions{DryRun: true}); err == nil ||
		!strings.Contains(err.Error(), "already exists") {
		t.Errorf("a stale sidecar at the destination (dry run): %v", err)
	}
	if _, err := QuarantineSegments(dir, []string{sealed}, QuarantineOptions{}); err == nil ||
		!strings.Contains(err.Error(), "already exists") {
		t.Errorf("a stale sidecar at the destination: %v", err)
	}
	if _, err := os.Stat(sealed); err != nil {
		t.Errorf("the segment moved: %v", err)
	}
	if err := os.Remove(staleKidx); err != nil {
		t.Fatal(err)
	}

	// A pending rewrite.
	marker := filepath.Join(shardDir, "tmp-merge-99.d0.dat"+mergeMarkerSuffix)
	if err := os.WriteFile(marker, []byte(filepath.Base(sealed)+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := QuarantineSegments(dir, []string{sealed}, QuarantineOptions{}); !errors.Is(err, ErrPendingRecovery) {
		t.Errorf("a pending rewrite: %v", err)
	}
	if _, err := os.Stat(sealed); err != nil {
		t.Errorf("the segment moved: %v", err)
	}
}

// TestShardWriteTargetIsOpensActiveSegment: the segment refused as the write target is the one Open
// appends to, including when a merge left a higher-numbered segment holding older records.
func TestShardWriteTargetIsOpensActiveSegment(t *testing.T) {
	opts, _ := buildScanArchive(t)
	shardDir := filepath.Join(opts.Dir, "0")
	check := func(what string) {
		t.Helper()
		target, ok, err := shardWriteTarget(shardDir)
		if err != nil || !ok {
			t.Fatalf("%s: shardWriteTarget: %v %v", what, ok, err)
		}
		a, err := OpenArchive(opts)
		if err != nil {
			t.Fatal(err)
		}
		sh := a.c.shards[0]
		sh.mu.RLock()
		act := ""
		if sh.act != nil {
			act = filepath.Base(sh.act.path)
		} else if len(sh.segs) > 0 {
			act = filepath.Base(sh.segs[len(sh.segs)-1].path) // demoted: the last segment is still the one named
		}
		sh.mu.RUnlock()
		if err := a.Close(); err != nil {
			t.Fatal(err)
		}
		if target != act {
			t.Errorf("%s: write target %s; Open's active segment %s", what, target, act)
		}
	}
	check("as written")
	// A copy of an old segment under the highest number sorts by its records, not its name.
	duplicateSealedSegment(t, opts.Dir, false)
	check("with an old segment under the highest number")
}

// realDir resolves dir's symlinks, as the quarantine report's paths are.
func realDir(t *testing.T, dir string) string {
	t.Helper()
	r, err := resolveDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

// keyedTwoShardStore writes a closed keyed store with two shards and several segments in each.
func keyedTwoShardStore(t *testing.T) (Options, int) {
	t.Helper()
	if !mmapSupported {
		t.Skip("persistence is unix-only")
	}
	codec, err := NewZSTDCodec(nil)
	if err != nil {
		t.Fatal(err)
	}
	opts := Options{Dir: t.TempDir(), Shards: 2, SegmentSize: 1 << 14, Codec: codec}
	c, err := Open(opts)
	if err != nil {
		t.Fatal(err)
	}
	const n = 1200
	for i := range n {
		if perr := c.Put([]byte(fmt.Sprintf("job%05d", i)), colsealAd(t, i)); perr != nil {
			t.Fatal(perr)
		}
	}
	if err := c.Close(); err != nil {
		t.Fatal(err)
	}
	return opts, n
}

// nonTargetSegment returns the lowest-numbered segment file of shardDir that is not its write
// target.
func nonTargetSegment(t *testing.T, shardDir string) string {
	t.Helper()
	target, ok, err := shardWriteTarget(shardDir)
	if err != nil || !ok {
		t.Fatalf("shardWriteTarget(%s): %v %v", shardDir, ok, err)
	}
	files, err := shardSegFiles(shardDir)
	if err != nil {
		t.Fatal(err)
	}
	sort.Slice(files, func(i, j int) bool { return files[i].num < files[j].num })
	for _, sf := range files {
		if sf.name != target {
			return filepath.Join(shardDir, sf.name)
		}
	}
	t.Fatalf("%s: only the write target", shardDir)
	return ""
}

// writeFiles creates each file, and its directory, holding size zero bytes.
func writeFiles(t *testing.T, size int, paths ...string) {
	t.Helper()
	for _, p := range paths {
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, make([]byte, size), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

// TestQuarantineDictlessChecksEveryDestinationFirst: an occupied destination for the second of
// two segments is refused before the first moves, and the dry run refuses it the same way.
func TestQuarantineDictlessChecksEveryDestinationFirst(t *testing.T) {
	if !mmapSupported {
		t.Skip("persistence is unix-only")
	}
	dir := t.TempDir()
	a := filepath.Join(dir, "0", "seg-900.d77.dat")
	b := filepath.Join(dir, "0", "seg-901.d77.dat")
	writeFiles(t, 4096, a, b)
	if err := os.MkdirAll(filepath.Join(dir, quarantineDir, "0"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, quarantineDir, "0", filepath.Base(b)), []byte("earlier"), 0o644); err != nil {
		t.Fatal(err)
	}
	before := treeState(t, dir)
	for _, dry := range []bool{true, false} {
		rep, err := QuarantineDictless(dir, DictlessOptions{DryRun: dry})
		if err == nil || !strings.Contains(err.Error(), "already exists") {
			t.Errorf("dry run %v: %v (report %+v); want the occupied destination refused", dry, err, rep)
		}
	}
	if after := treeState(t, dir); fmt.Sprint(after) != fmt.Sprint(before) {
		t.Error("a refused pass moved something")
	}
}

// TestQuarantineDictlessPartialFailureIsReported: a move that fails after another succeeded
// returns the error with a report naming the segment that moved.
func TestQuarantineDictlessPartialFailureIsReported(t *testing.T) {
	if !mmapSupported {
		t.Skip("persistence is unix-only")
	}
	if os.Geteuid() == 0 {
		t.Skip("root ignores directory modes")
	}
	dir := t.TempDir()
	a := filepath.Join(dir, "0", "seg-900.d77.dat")
	b := filepath.Join(dir, "1", "seg-901.d77.dat")
	writeFiles(t, 4096, a, b)
	q1 := filepath.Join(dir, quarantineDir, "1")
	if err := os.MkdirAll(q1, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(q1, 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(q1, 0o755) })
	rep, err := QuarantineDictless(dir, DictlessOptions{})
	if err == nil {
		t.Fatal("not refused")
	}
	if rep == nil || len(rep.Moved) != 1 || rep.Moved[0].Path != a ||
		rep.Moved[0].Quarantined != filepath.Join(dir, quarantineDir, "0", filepath.Base(a)) {
		t.Fatalf("report %+v with %v; want the shard 0 move", rep, err)
	}
	if _, serr := os.Stat(b); serr != nil {
		t.Errorf("shard 1 segment gone: %v", serr)
	}
}

// TestQuarantineSegmentsPartialFailureIsReported: a failure part way through a multi-segment
// move returns an error and a report naming what did move, and the shard it left has its
// snapshot dropped.
func TestQuarantineSegmentsPartialFailureIsReported(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores directory modes")
	}
	opts, _ := keyedTwoShardStore(t)
	dir := opts.Dir
	s0 := nonTargetSegment(t, filepath.Join(dir, "0"))
	s1 := nonTargetSegment(t, filepath.Join(dir, "1"))
	q1 := filepath.Join(dir, quarantineDir, "1")
	if err := os.MkdirAll(q1, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(q1, 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(q1, 0o755) })
	rep, err := QuarantineSegments(dir, []string{s0, s1}, QuarantineOptions{})
	if err == nil {
		t.Fatal("not refused")
	}
	if rep == nil || len(rep.Segments) != 1 || rep.Segments[0].From != filepath.Join(realDir(t, dir), "0", filepath.Base(s0)) {
		t.Fatalf("report %+v", rep)
	}
	if _, serr := os.Stat(filepath.Join(dir, "0", dirSnapName)); !os.IsNotExist(serr) {
		t.Errorf("shard 0 snapshot kept: %v", serr)
	}
	if _, serr := os.Stat(s1); serr != nil {
		t.Errorf("shard 1 segment gone: %v", serr)
	}
	c, oerr := Open(opts)
	if oerr != nil {
		t.Fatal(oerr)
	}
	if cerr := c.Close(); cerr != nil {
		t.Fatal(cerr)
	}
}

// TestQuarantineRefusesAStaleSidecarAtTheDestination: a .idx or .kidx already at a move's
// destination is refused even when the segment moving has no such sidecar, in both directions.
func TestQuarantineRefusesAStaleSidecarAtTheDestination(t *testing.T) {
	if !mmapSupported {
		t.Skip("persistence is unix-only")
	}
	dir := t.TempDir()
	seg := filepath.Join(dir, "0", "seg-900.d77.dat")
	writeFiles(t, 4096, seg, filepath.Join(dir, quarantineDir, "0", filepath.Base(seg)+".kidx"))
	before := treeState(t, dir)
	for _, dry := range []bool{true, false} {
		if _, err := QuarantineDictless(dir, DictlessOptions{DryRun: dry}); err == nil ||
			!strings.Contains(err.Error(), "already exists") {
			t.Errorf("quarantine, dry run %v: %v", dry, err)
		}
	}
	if after := treeState(t, dir); fmt.Sprint(after) != fmt.Sprint(before) {
		t.Error("a refused quarantine moved something")
	}

	dir = t.TempDir()
	q := filepath.Join(dir, quarantineDir, "0", "seg-900.d0.dat")
	writeFiles(t, 4096, q, filepath.Join(dir, "0", "seg-900.d0.dat.idx"))
	before = treeState(t, dir)
	for _, dry := range []bool{true, false} {
		if _, err := RestoreQuarantined(dir, []string{q}, QuarantineOptions{DryRun: dry}); err == nil ||
			!strings.Contains(err.Error(), "already exists") {
			t.Errorf("restore, dry run %v: %v", dry, err)
		}
	}
	if after := treeState(t, dir); fmt.Sprint(after) != fmt.Sprint(before) {
		t.Error("a refused restore moved something")
	}
}

// TestQuarantineRefusesSymlinkedDirectories: a symlink at quarantine/<n> (here to another shard
// directory, which Open loads), at quarantine/, or at the shard directory a restore goes back
// to is refused before anything moves.
func TestQuarantineRefusesSymlinkedDirectories(t *testing.T) {
	opts, _ := keyedTwoShardStore(t)
	dir := opts.Dir
	// A recovered copy of an old segment of shard 0, under a file number shard 1 does not use.
	src := nonTargetSegment(t, filepath.Join(dir, "0"))
	seg := filepath.Join(dir, "0", "seg-5000.d0.dat")
	b, err := os.ReadFile(src)
	if err != nil {
		t.Fatal(err)
	}
	if werr := os.WriteFile(seg, b, 0o644); werr != nil {
		t.Fatal(werr)
	}
	if merr := os.MkdirAll(filepath.Join(dir, quarantineDir), 0o755); merr != nil {
		t.Fatal(merr)
	}
	if serr := os.Symlink(filepath.Join(dir, "1"), filepath.Join(dir, quarantineDir, "0")); serr != nil {
		t.Fatal(serr)
	}
	for _, dry := range []bool{true, false} {
		if _, qerr := QuarantineSegments(dir, []string{seg}, QuarantineOptions{DryRun: dry}); qerr == nil ||
			!strings.Contains(qerr.Error(), "symlink") {
			t.Errorf("symlinked quarantine/0, dry run %v: %v", dry, qerr)
		}
	}
	if _, serr := os.Stat(filepath.Join(dir, "1", filepath.Base(seg))); serr == nil {
		t.Errorf("%s moved into shard directory 1", filepath.Base(seg))
	}
	if _, serr := os.Stat(seg); serr != nil {
		t.Errorf("%s moved: %v", seg, serr)
	}

	// quarantine/ itself a symlink, for QuarantineDictless.
	dir = t.TempDir()
	writeFiles(t, 4096, filepath.Join(dir, "0", "seg-900.d77.dat"))
	elsewhere := t.TempDir()
	if serr := os.Symlink(elsewhere, filepath.Join(dir, quarantineDir)); serr != nil {
		t.Fatal(serr)
	}
	if _, qerr := QuarantineDictless(dir, DictlessOptions{}); qerr == nil || !strings.Contains(qerr.Error(), "symlink") {
		t.Errorf("symlinked quarantine/: %v", qerr)
	}
	if _, serr := os.Stat(filepath.Join(dir, "0", "seg-900.d77.dat")); serr != nil {
		t.Errorf("segment moved: %v", serr)
	}

	// A restore into a symlinked shard directory.
	dir = t.TempDir()
	q := filepath.Join(dir, quarantineDir, "0", "seg-900.d0.dat")
	writeFiles(t, 4096, q)
	other := filepath.Join(dir, "other")
	if merr := os.MkdirAll(other, 0o755); merr != nil {
		t.Fatal(merr)
	}
	if serr := os.Symlink(other, filepath.Join(dir, "0")); serr != nil {
		t.Fatal(serr)
	}
	if _, rerr := RestoreQuarantined(dir, []string{q}, QuarantineOptions{}); rerr == nil || !strings.Contains(rerr.Error(), "symlink") {
		t.Errorf("restore into a symlinked shard directory: %v", rerr)
	}
	if _, serr := os.Stat(q); serr != nil {
		t.Errorf("quarantined segment moved: %v", serr)
	}
}

// TestRestoreQuarantinedBringsBackARetiredDictionary: while the only segments naming a
// dictionary are under quarantine/, Open retires the dictionary to dicts/attic/. Restoring them
// moves it back into dicts/ first (and a dry run says so), and the store opens with every record.
func TestRestoreQuarantinedBringsBackARetiredDictionary(t *testing.T) {
	if !mmapSupported {
		t.Skip("persistence is unix-only")
	}
	codec, err := NewZSTDCodec(nil)
	if err != nil {
		t.Fatal(err)
	}
	opts := ArchiveOptions{Dir: t.TempDir(), SegmentSize: 1 << 14, Codec: codec, GroupSchemaCount: -1}
	a, err := CreateArchive(opts)
	if err != nil {
		t.Fatal(err)
	}
	mk := func(tag string) func(int) string {
		return func(i int) string {
			return fmt.Sprintf(`[ Owner = "%s_user%d"; Cmd = "/opt/%s/sw%d/bin/run_%d.sh"; Site = "%s_SITE_%d"; Note = "%s%dq%dzz"; ProcId = %d; ClusterId = %d ]`,
				tag, i%17, tag, i%11, i%23, tag, i%7, tag, i*7919, i*104729, i, i/10)
		}
	}
	shape := mk("alpha")
	app := func(lo, hi int) {
		for i := lo; i < hi; i++ {
			if aerr := a.Append(mustParse(t, shape(i))); aerr != nil {
				t.Fatal(aerr)
			}
		}
	}
	app(0, 400)
	if _, rerr := a.RetrainDict(0); rerr != nil {
		t.Fatal(rerr)
	}
	shape = mk("bravo")
	app(400, 800)
	shape = mk("charlie")
	app(800, 1100)
	if _, rerr := a.RetrainDict(0); rerr != nil {
		t.Fatal(rerr)
	}
	app(1100, 1500)
	if cerr := a.Close(); cerr != nil {
		t.Fatal(cerr)
	}
	want := archiveAds(t, opts)

	// Every segment of the lowest trained dictionary, none of them the write target.
	shardDir := filepath.Join(opts.Dir, "0")
	target, _, err := shardWriteTarget(shardDir)
	if err != nil {
		t.Fatal(err)
	}
	files, err := shardSegFiles(shardDir)
	if err != nil {
		t.Fatal(err)
	}
	byDict := map[uint32][]string{}
	for _, sf := range files {
		byDict[sf.dictID] = append(byDict[sf.dictID], sf.name)
	}
	var pick uint32
	for id := range byDict {
		if id != 0 && (pick == 0 || id < pick) {
			pick = id
		}
	}
	if pick == 0 {
		t.Fatal("fixture: no trained dictionary in use")
	}
	var paths []string
	for _, name := range byDict[pick] {
		if name == target {
			t.Fatalf("fixture: dictionary %d is the write target's", pick)
		}
		paths = append(paths, filepath.Join(shardDir, name))
	}
	rep, err := QuarantineSegments(opts.Dir, paths, QuarantineOptions{})
	if err != nil {
		t.Fatal(err)
	}
	b, err := OpenArchive(opts)
	if err != nil {
		t.Fatal(err)
	}
	if cerr := b.Close(); cerr != nil {
		t.Fatal(cerr)
	}
	name := fmt.Sprintf("%d.zst", pick)
	dictFile := filepath.Join(realDir(t, opts.Dir), "dicts", name)
	atticFile := filepath.Join(realDir(t, opts.Dir), "dicts", "attic", name)
	if _, serr := os.Stat(atticFile); serr != nil {
		t.Fatalf("fixture: dictionary %d not retired to the attic: %v", pick, serr)
	}
	if _, serr := os.Stat(dictFile); serr == nil {
		t.Fatalf("fixture: dictionary %d still in dicts/", pick)
	}

	var back []string
	for _, s := range rep.Segments {
		back = append(back, s.To)
	}
	wantMove := []QuarantineMove{{From: atticFile, To: dictFile}}
	before := treeState(t, opts.Dir)
	dry, err := RestoreQuarantined(opts.Dir, back, QuarantineOptions{DryRun: true})
	if err != nil {
		t.Fatalf("dry run: %v", err)
	}
	if fmt.Sprint(dry.Dictionaries) != fmt.Sprint(wantMove) {
		t.Errorf("dry run dictionaries %v; want %v", dry.Dictionaries, wantMove)
	}
	if !strings.Contains(dry.String(), atticFile) {
		t.Errorf("dry run report does not name the dictionary move:\n%s", dry)
	}
	if after := treeState(t, opts.Dir); fmt.Sprint(after) != fmt.Sprint(before) {
		t.Error("a dry run changed the store")
	}
	got, err := RestoreQuarantined(opts.Dir, back, QuarantineOptions{})
	if err != nil {
		t.Fatalf("restore: %v", err)
	}
	if fmt.Sprint(got.Dictionaries) != fmt.Sprint(wantMove) {
		t.Errorf("restore dictionaries %v; want %v", got.Dictionaries, wantMove)
	}
	if _, serr := os.Stat(dictFile); serr != nil {
		t.Errorf("dictionary not back in dicts/: %v", serr)
	}
	c, err := OpenArchive(opts)
	if err != nil {
		t.Fatalf("Open after the restore: %v", err)
	}
	if cerr := c.Close(); cerr != nil {
		t.Fatal(cerr)
	}
	diffMultisets(t, "after quarantine, open, restore", archiveAds(t, opts), want)
}

// TestRestoreQuarantinedRefusesALostDictionary: a restored segment naming a dictionary that is
// in neither dicts/ nor dicts/attic/, with no copy in any segment's trailer, is refused before
// anything moves.
func TestRestoreQuarantinedRefusesALostDictionary(t *testing.T) {
	if !mmapSupported {
		t.Skip("persistence is unix-only")
	}
	dir := t.TempDir()
	q := filepath.Join(dir, quarantineDir, "0", "seg-900.d5.dat")
	writeFiles(t, 4096, q, filepath.Join(dir, "0", "seg-1.d0.dat"))
	before := treeState(t, dir)
	for _, dry := range []bool{true, false} {
		if _, err := RestoreQuarantined(dir, []string{q}, QuarantineOptions{DryRun: dry}); err == nil ||
			!strings.Contains(err.Error(), "dictionary 5") {
			t.Errorf("dry run %v: %v", dry, err)
		}
	}
	if after := treeState(t, dir); fmt.Sprint(after) != fmt.Sprint(before) {
		t.Error("a refused restore moved something")
	}
}
