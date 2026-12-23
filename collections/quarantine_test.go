package collections

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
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
