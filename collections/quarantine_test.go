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
	if err := os.Remove(marker); err != nil {
		t.Fatal(err)
	}

	// A pending retire: Open would delete the files the note names before loading.
	note := filepath.Join(shardDir, "seg-999.d0.dat"+retireNoteSuffix)
	if err := os.WriteFile(note, []byte(filepath.Base(sealed)+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := QuarantineSegments(dir, []string{sealed}, QuarantineOptions{}); !errors.Is(err, ErrPendingRecovery) {
		t.Errorf("a pending retire: %v", err)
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

// testRestoreWithATrailerCopy: two quarantined copies of carrier, a segment under dictionary 1
// that carries a copy of it, are restored into a store holding no dictionary at all -- the
// second copy finding the dictionary already accounted for -- and Open loads them.
func testRestoreWithATrailerCopy(t *testing.T, carrier string) {
	b, err := os.ReadFile(carrier)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	if merr := os.MkdirAll(filepath.Join(dir, "0"), 0o755); merr != nil {
		t.Fatal(merr)
	}
	names := []string{"seg-900.d1.dat", "seg-901.d1.dat"}
	var qs []string
	for _, name := range names {
		q := filepath.Join(dir, quarantineDir, "0", name)
		writeFiles(t, 0, q)
		if werr := os.WriteFile(q, b, 0o644); werr != nil {
			t.Fatal(werr)
		}
		qs = append(qs, q)
	}
	before := treeState(t, dir)
	dry, err := RestoreQuarantined(dir, qs, QuarantineOptions{DryRun: true})
	if err != nil || len(dry.Segments) != 2 || len(dry.Dictionaries) != 0 {
		t.Fatalf("dry run: %v, report %+v", err, dry)
	}
	if after := treeState(t, dir); fmt.Sprint(after) != fmt.Sprint(before) {
		t.Error("a dry run changed the store")
	}
	rep, err := RestoreQuarantined(dir, qs, QuarantineOptions{})
	if err != nil || len(rep.Segments) != 2 || len(rep.Dictionaries) != 0 {
		t.Fatalf("restore: %v, report %+v", err, rep)
	}
	for _, name := range names {
		if _, serr := os.Stat(filepath.Join(dir, "0", name)); serr != nil {
			t.Errorf("%s not restored: %v", name, serr)
		}
	}
	c, err := Open(Options{Dir: dir, Shards: 1, SegmentSize: 1 << 20})
	if err != nil {
		t.Fatalf("Open after the restore: %v", err)
	}
	n := c.Len()
	if cerr := c.Close(); cerr != nil {
		t.Fatal(cerr)
	}
	if n == 0 {
		t.Error("Open after the restore holds nothing")
	}
	if _, serr := os.Stat(filepath.Join(dir, "dicts", "1.zst")); serr != nil {
		t.Errorf("Open did not write the dictionary back from the trailer: %v", serr)
	}
}

// TestQuarantineSegmentsRefusesBadArguments: a store that is not a directory, a path whose
// directory does not exist or whose name is not a segment's, an unreadable shard directory, and a
// quarantine/ that is a file are refused, and nothing changes. No segments is an empty report.
func TestQuarantineSegmentsRefusesBadArguments(t *testing.T) {
	if !mmapSupported {
		t.Skip("persistence is unix-only")
	}
	dir := t.TempDir()
	seg := filepath.Join(dir, "0", "seg-1.d0.dat")
	writeFiles(t, 4096, seg, filepath.Join(dir, "0", "seg-2.d0.dat"))
	file := filepath.Join(t.TempDir(), "file")
	writeFiles(t, 0, file)
	before := treeState(t, dir)
	cases := []struct {
		name  string
		dir   string
		paths []string
	}{
		{"a missing store", filepath.Join(dir, "missing"), []string{seg}},
		{"a store that is a file", file, []string{seg}},
		{"a missing directory", dir, []string{filepath.Join(dir, "0", "nosuch", "seg-1.d0.dat")}},
		{"an unparsable segment name", dir, []string{filepath.Join(dir, "0", "seg-x.d0.dat")}},
	}
	for _, tc := range cases {
		for _, dry := range []bool{true, false} {
			if rep, err := QuarantineSegments(tc.dir, tc.paths, QuarantineOptions{DryRun: dry}); err == nil {
				t.Errorf("%s, dry run %v: not refused (report %+v)", tc.name, dry, rep)
			}
		}
	}
	rep, err := QuarantineSegments(dir, nil, QuarantineOptions{})
	if err != nil || rep == nil || len(rep.Segments) != 0 || rep.Dir != realDir(t, dir) {
		t.Errorf("no segments: %+v, %v; want an empty report", rep, err)
	}
	if after := treeState(t, dir); fmt.Sprint(after) != fmt.Sprint(before) {
		t.Error("a refused or empty pass changed the store")
	}

	// quarantine/ a regular file.
	qfile := filepath.Join(dir, quarantineDir)
	writeFiles(t, 0, qfile)
	if _, err := QuarantineSegments(dir, []string{seg}, QuarantineOptions{}); err == nil ||
		!strings.Contains(err.Error(), "not a directory") {
		t.Errorf("quarantine/ a file: %v", err)
	}
	if _, serr := os.Stat(seg); serr != nil {
		t.Errorf("the segment moved: %v", serr)
	}
	if rerr := os.Remove(qfile); rerr != nil {
		t.Fatal(rerr)
	}

	if os.Geteuid() == 0 {
		return // root reads any directory
	}
	// The shard directory can be searched but not listed: the write target cannot be named.
	shardDir := filepath.Join(dir, "0")
	before = treeState(t, dir)
	if cerr := os.Chmod(shardDir, 0o300); cerr != nil {
		t.Fatal(cerr)
	}
	t.Cleanup(func() { _ = os.Chmod(shardDir, 0o755) })
	if _, err := QuarantineSegments(dir, []string{seg}, QuarantineOptions{}); !errors.Is(err, os.ErrPermission) {
		t.Errorf("an unlistable shard directory: %v", err)
	}
	if cerr := os.Chmod(shardDir, 0o755); cerr != nil {
		t.Fatal(cerr)
	}
	if after := treeState(t, dir); fmt.Sprint(after) != fmt.Sprint(before) {
		t.Error("a refused pass changed the store")
	}
}

// TestQuarantineSegmentsTakesAnUnmappableFile: a segment file that will not map is never the
// write target -- Open fails on it rather than appending to it -- even under the highest file
// number, so it can be set aside, and the segment that does map is refused as the target.
func TestQuarantineSegmentsTakesAnUnmappableFile(t *testing.T) {
	if !mmapSupported {
		t.Skip("persistence is unix-only")
	}
	dir := t.TempDir()
	mapped := filepath.Join(dir, "0", "seg-1.d0.dat")
	writeFiles(t, 4096, mapped)
	unmappable := filepath.Join(dir, "0", "seg-5.d0.dat")
	writeFiles(t, 0, unmappable)
	if _, err := QuarantineSegments(dir, []string{mapped}, QuarantineOptions{}); !errors.Is(err, ErrWriteTarget) {
		t.Errorf("the only segment that maps: %v; want ErrWriteTarget", err)
	}
	rep, err := QuarantineSegments(dir, []string{unmappable}, QuarantineOptions{})
	if err != nil || len(rep.Segments) != 1 {
		t.Fatalf("the unmappable file: %v, report %+v", err, rep)
	}
	if _, serr := os.Stat(filepath.Join(dir, quarantineDir, "0", "seg-5.d0.dat")); serr != nil {
		t.Errorf("not quarantined: %v", serr)
	}
}

// TestRestoreQuarantinedRefuses: every path RestoreQuarantined does not take is refused before
// anything moves, in a dry run as in a real one.
func TestRestoreQuarantinedRefuses(t *testing.T) {
	if !mmapSupported {
		t.Skip("persistence is unix-only")
	}
	dir := t.TempDir()
	q := func(shard, name string) string { return filepath.Join(dir, quarantineDir, shard, name) }
	good := q("0", "seg-5.d0.dat")
	writeFiles(t, 4096,
		filepath.Join(dir, "0", "seg-900.d0.dat"),
		good,
		q("0", "seg-5.d1.dat"),
		q("0", "seg-900.d3.dat"),
		q("0", "seg-6.d0.dat.idx"),
		q("0", "seg-10.d4.dat"),
		q("7", "seg-8.d0.dat"),
		filepath.Join(dir, "elsewhere", "seg-9.d0.dat"),
		filepath.Join(dir, "dicts"), // a file: no dictionary can be looked up
	)
	if err := os.MkdirAll(q("0", "seg-7.d0.dat"), 0o755); err != nil {
		t.Fatal(err)
	}
	before := treeState(t, dir)
	cases := []struct {
		name  string
		dir   string
		paths []string
		want  string
		is    error
	}{
		{"a missing store", filepath.Join(dir, "missing"), []string{good}, "", os.ErrNotExist},
		{"a missing directory", dir, []string{q("0", "nosuch/seg-1.d0.dat")}, "", os.ErrNotExist},
		{"outside quarantine/", dir, []string{filepath.Join(dir, "elsewhere", "seg-9.d0.dat")}, "is not inside", nil},
		{"a shard's own segment", dir, []string{filepath.Join(dir, "0", "seg-900.d0.dat")}, "is not inside", nil},
		{"no shard to go back to", dir, []string{q("7", "seg-8.d0.dat")}, "no shard directory", nil},
		{"a sidecar", dir, []string{q("0", "seg-6.d0.dat.idx")}, "not a segment data file", nil},
		{"missing", dir, []string{q("0", "seg-77.d0.dat")}, "", os.ErrNotExist},
		{"a directory", dir, []string{q("0", "seg-7.d0.dat")}, "not a regular file", nil},
		{"named twice", dir, []string{good, good}, "named twice", nil},
		{"a file number the shard holds", dir, []string{q("0", "seg-900.d3.dat")}, "same file number", nil},
		{"two with one file number", dir, []string{good, q("0", "seg-5.d1.dat")}, "same file number", nil},
		{"dicts/ unreadable", dir, []string{q("0", "seg-10.d4.dat")}, "not a directory", nil},
	}
	for _, tc := range cases {
		for _, dry := range []bool{true, false} {
			_, err := RestoreQuarantined(tc.dir, tc.paths, QuarantineOptions{DryRun: dry})
			switch {
			case err == nil:
				t.Errorf("%s, dry run %v: not refused", tc.name, dry)
			case tc.is != nil && !errors.Is(err, tc.is):
				t.Errorf("%s, dry run %v: %v; want %v", tc.name, dry, err, tc.is)
			case tc.want != "" && !strings.Contains(err.Error(), tc.want):
				t.Errorf("%s, dry run %v: %v; want %q", tc.name, dry, err, tc.want)
			}
		}
	}
	rep, err := RestoreQuarantined(dir, nil, QuarantineOptions{})
	if err != nil || rep == nil || !rep.Restore || len(rep.Segments) != 0 {
		t.Errorf("nothing to restore: %+v, %v; want an empty report", rep, err)
	}
	if after := treeState(t, dir); fmt.Sprint(after) != fmt.Sprint(before) {
		t.Error("a refused restore changed the store")
	}

	marker := filepath.Join(dir, "0", "tmp-merge-99.d0.dat"+mergeMarkerSuffix)
	writeFiles(t, 0, marker)
	before = treeState(t, dir)
	if _, err := RestoreQuarantined(dir, []string{good}, QuarantineOptions{}); !errors.Is(err, ErrPendingRecovery) {
		t.Errorf("a pending rewrite: %v", err)
	}
	if after := treeState(t, dir); fmt.Sprint(after) != fmt.Sprint(before) {
		t.Error("a refused restore changed the store")
	}
	if err := os.Remove(marker); err != nil {
		t.Fatal(err)
	}
	note := filepath.Join(dir, "0", "seg-999.d0.dat"+retireNoteSuffix)
	writeFiles(t, 0, note)
	before = treeState(t, dir)
	if _, err := RestoreQuarantined(dir, []string{good}, QuarantineOptions{}); !errors.Is(err, ErrPendingRecovery) {
		t.Errorf("a pending retire: %v", err)
	}
	if after := treeState(t, dir); fmt.Sprint(after) != fmt.Sprint(before) {
		t.Error("a refused restore changed the store")
	}
	if rerr := os.Remove(note); rerr != nil {
		t.Fatal(rerr)
	}
	before = treeState(t, dir)

	if os.Geteuid() == 0 {
		return // root reads any directory
	}
	shardDir := filepath.Join(dir, "0")
	if cerr := os.Chmod(shardDir, 0o300); cerr != nil {
		t.Fatal(cerr)
	}
	t.Cleanup(func() { _ = os.Chmod(shardDir, 0o755) })
	if _, err := RestoreQuarantined(dir, []string{good}, QuarantineOptions{}); !errors.Is(err, os.ErrPermission) {
		t.Errorf("an unlistable shard directory: %v", err)
	}
	if cerr := os.Chmod(shardDir, 0o755); cerr != nil {
		t.Fatal(cerr)
	}
	if after := treeState(t, dir); fmt.Sprint(after) != fmt.Sprint(before) {
		t.Error("a refused restore changed the store")
	}
}

// TestQuarantineSegmentsMkdirFailureIsReported: when quarantine/<shard>/ cannot be created for a
// later segment, the error comes with the report of the segment already moved, whose shard has
// its snapshot dropped; the later shard is untouched.
func TestQuarantineSegmentsMkdirFailureIsReported(t *testing.T) {
	if !mmapSupported {
		t.Skip("persistence is unix-only")
	}
	if os.Geteuid() == 0 {
		t.Skip("root ignores directory modes")
	}
	dir := t.TempDir()
	var segs []string
	for _, shard := range []string{"0", "1"} {
		// Two empty segments: the higher-numbered is the write target, and the other may go.
		seg := filepath.Join(dir, shard, "seg-1.d0.dat")
		writeFiles(t, 4096, seg, filepath.Join(dir, shard, "seg-2.d0.dat"))
		writeFiles(t, 8, filepath.Join(dir, shard, dirSnapName))
		segs = append(segs, seg)
	}
	qroot := filepath.Join(dir, quarantineDir)
	if err := os.MkdirAll(filepath.Join(qroot, "0"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(qroot, 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(qroot, 0o755) })
	rep, err := QuarantineSegments(dir, segs, QuarantineOptions{})
	if err == nil {
		t.Fatal("not refused")
	}
	rdir := realDir(t, dir)
	if rep == nil || len(rep.Segments) != 1 || rep.Segments[0].From != filepath.Join(rdir, "0", "seg-1.d0.dat") ||
		fmt.Sprint(rep.DroppedSnapshots) != fmt.Sprint([]string{filepath.Join(rdir, "0", dirSnapName)}) {
		t.Fatalf("report %+v with %v; want shard 0's move and snapshot", rep, err)
	}
	if _, serr := os.Stat(filepath.Join(qroot, "0", "seg-1.d0.dat")); serr != nil {
		t.Errorf("shard 0's segment not in quarantine/: %v", serr)
	}
	for _, p := range []string{segs[1], filepath.Join(dir, "1", dirSnapName)} {
		if _, serr := os.Stat(p); serr != nil {
			t.Errorf("%s gone: %v", p, serr)
		}
	}
	if _, serr := os.Stat(filepath.Join(qroot, "1")); !os.IsNotExist(serr) {
		t.Errorf("quarantine/1 exists: %v", serr)
	}
}

// TestRestoreQuarantinedPartialFailureIsReported: a segment that cannot go back into its shard
// directory, after another went back, returns the error with the report of the move made; the
// segment that failed stays in quarantine/, and the snapshot that cannot be dropped is reported.
func TestRestoreQuarantinedPartialFailureIsReported(t *testing.T) {
	if !mmapSupported {
		t.Skip("persistence is unix-only")
	}
	if os.Geteuid() == 0 {
		t.Skip("root ignores directory modes")
	}
	dir := t.TempDir()
	q0 := filepath.Join(dir, quarantineDir, "0", "seg-5.d0.dat")
	q1 := filepath.Join(dir, quarantineDir, "1", "seg-5.d0.dat")
	writeFiles(t, 4096, q0, q1)
	writeFiles(t, 8, filepath.Join(dir, "0", dirSnapName), filepath.Join(dir, "1", dirSnapName))
	shard1 := filepath.Join(dir, "1")
	if err := os.Chmod(shard1, 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(shard1, 0o755) })
	rep, err := RestoreQuarantined(dir, []string{q0, q1}, QuarantineOptions{})
	if err == nil {
		t.Fatal("not refused")
	}
	rdir := realDir(t, dir)
	if rep == nil || len(rep.Segments) != 1 || rep.Segments[0].To != filepath.Join(rdir, "0", "seg-5.d0.dat") {
		t.Fatalf("report %+v with %v; want shard 0's restore", rep, err)
	}
	if fmt.Sprint(rep.DroppedSnapshots) != fmt.Sprint([]string{filepath.Join(rdir, "0", dirSnapName)}) {
		t.Errorf("dropped %v; want shard 0's snapshot", rep.DroppedSnapshots)
	}
	if !strings.Contains(err.Error(), filepath.Join(rdir, "1", dirSnapName)) {
		t.Errorf("the snapshot that could not be dropped is not reported: %v", err)
	}
	for _, p := range []string{filepath.Join(dir, "0", "seg-5.d0.dat"), q1, filepath.Join(dir, "1", dirSnapName)} {
		if _, serr := os.Stat(p); serr != nil {
			t.Errorf("%s: %v", p, serr)
		}
	}
}

// TestRestoreQuarantinedDictionaryMoveFailure: a retired dictionary that cannot be moved back
// stops the restore before any segment moves, and the dry run, which moves nothing, plans it.
func TestRestoreQuarantinedDictionaryMoveFailure(t *testing.T) {
	if !mmapSupported {
		t.Skip("persistence is unix-only")
	}
	if os.Geteuid() == 0 {
		t.Skip("root ignores directory modes")
	}
	dir := t.TempDir()
	q := filepath.Join(dir, quarantineDir, "0", "seg-5.d4.dat")
	attic := filepath.Join(dir, "dicts", "attic", "4.zst")
	writeFiles(t, 4096, q, attic)
	if err := os.MkdirAll(filepath.Join(dir, "0"), 0o755); err != nil {
		t.Fatal(err)
	}
	dicts := filepath.Join(dir, "dicts")
	if err := os.Chmod(dicts, 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dicts, 0o755) })
	before := treeState(t, dir)
	dry, err := RestoreQuarantined(dir, []string{q}, QuarantineOptions{DryRun: true})
	if err != nil || len(dry.Dictionaries) != 1 || len(dry.Segments) != 1 {
		t.Fatalf("dry run: %v, report %+v", err, dry)
	}
	rep, err := RestoreQuarantined(dir, []string{q}, QuarantineOptions{})
	if err == nil || rep == nil || len(rep.Dictionaries) != 0 || len(rep.Segments) != 0 {
		t.Fatalf("restore: %v, report %+v; want the dictionary move refused and nothing moved", err, rep)
	}
	if after := treeState(t, dir); fmt.Sprint(after) != fmt.Sprint(before) {
		t.Error("a failed restore changed the store")
	}
}

// TestCheckRealDir: a directory passes; a symlink to one, a file, and a missing path do not,
// unless a missing path is allowed.
func TestCheckRealDir(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "file")
	writeFiles(t, 0, file)
	link := filepath.Join(dir, "link")
	if err := os.Symlink(dir, link); err != nil {
		t.Fatal(err)
	}
	missing := filepath.Join(dir, "missing")
	for _, tc := range []struct {
		p           string
		mayBeAbsent bool
		ok          bool
	}{
		{dir, false, true},
		{missing, true, true},
		{missing, false, false},
		{link, true, false},
		{file, true, false},
		{filepath.Join(file, "under"), true, false}, // ENOTDIR is not absence
	} {
		if err := checkRealDir(tc.p, tc.mayBeAbsent); (err == nil) != tc.ok {
			t.Errorf("checkRealDir(%s, %v) = %v; want ok %v", tc.p, tc.mayBeAbsent, err, tc.ok)
		}
	}
}

// TestQuarantineSidecarMoveFailureIsReported: a sidecar that will not move after its segment did
// returns the error with a report naming exactly the moves made, and the shard's snapshot is
// dropped. Renaming each reported move back undoes it; RestoreQuarantined refuses, since the
// sidecar left behind sits where the restored segment's would go.
func TestQuarantineSidecarMoveFailureIsReported(t *testing.T) {
	if !mmapSupported {
		t.Skip("persistence is unix-only")
	}
	dir := realDir(t, t.TempDir())
	seg := filepath.Join(dir, "0", "seg-1.d0.dat")
	writeFiles(t, 4096, seg, filepath.Join(dir, "0", "seg-2.d0.dat"))
	writeFiles(t, 8, seg+".idx", filepath.Join(dir, "0", dirSnapName))
	files := func() map[string]string {
		out := map[string]string{}
		for p, st := range treeState(t, dir) {
			if !strings.HasPrefix(st, "true ") && filepath.Base(p) != dirSnapName {
				out[strings.TrimPrefix(p, dir)] = st[strings.LastIndex(st, " "):]
			}
		}
		return out
	}
	before := files()
	failed := errors.New("injected sidecar rename failure")
	sidecarRenameFailHook = func(path string) error {
		if path == seg+".idx" {
			return failed
		}
		return nil
	}
	rep, err := QuarantineSegments(dir, []string{seg}, QuarantineOptions{})
	sidecarRenameFailHook = nil
	if !errors.Is(err, failed) {
		t.Fatalf("err %v; want the injected failure", err)
	}
	q := filepath.Join(dir, quarantineDir, "0", "seg-1.d0.dat")
	if rep == nil || len(rep.Segments) != 1 || fmt.Sprint(rep.Segments[0].Moves) != fmt.Sprint([]QuarantineMove{{From: seg, To: q}}) {
		t.Fatalf("report %+v; want the segment's move alone", rep)
	}
	if fmt.Sprint(rep.DroppedSnapshots) != fmt.Sprint([]string{filepath.Join(dir, "0", dirSnapName)}) {
		t.Errorf("dropped %v; want the shard's snapshot", rep.DroppedSnapshots)
	}
	if _, rerr := RestoreQuarantined(dir, []string{q}, QuarantineOptions{}); rerr == nil ||
		!strings.Contains(rerr.Error(), "already exists") {
		t.Errorf("restore beside the stranded sidecar: %v", rerr)
	}
	for _, mv := range rep.Segments[0].Moves {
		if rerr := os.Rename(mv.To, mv.From); rerr != nil {
			t.Fatal(rerr)
		}
	}
	if after := files(); fmt.Sprint(after) != fmt.Sprint(before) {
		t.Errorf("undoing the reported moves left\n%v\nwant\n%v", after, before)
	}
}
