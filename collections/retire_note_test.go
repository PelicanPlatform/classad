package collections

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"

	"github.com/PelicanPlatform/classad/classad"
)

func notesIn(t *testing.T, shardDir string) []string {
	t.Helper()
	m, err := filepath.Glob(filepath.Join(shardDir, "*"+retireNoteSuffix))
	if err != nil {
		t.Fatal(err)
	}
	return m
}

func markersIn(t *testing.T, shardDir string) []string {
	t.Helper()
	m, err := filepath.Glob(filepath.Join(shardDir, "*"+mergeMarkerSuffix))
	if err != nil {
		t.Fatal(err)
	}
	return m
}

func reopenMergeArchive(t *testing.T, dir string) *Archive {
	t.Helper()
	a, err := OpenArchive(ArchiveOptions{Dir: dir, SegmentSize: 1 << 12})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = a.Close() })
	return a
}

// TestRewritePinnedSourceExit: a rewrite whose source a reader still pins publishes its output and
// defers the source's unlink to the last unpin. A process that exits before that unpin, killed or
// closed, must not find the source live at the next open.
func TestRewritePinnedSourceExit(t *testing.T) {
	if !mmapSupported {
		t.Skip("persistence is unix-only")
	}
	for _, exit := range []string{"killed", "closed"} {
		t.Run(exit, func(t *testing.T) {
			dir := t.TempDir()
			a := buildMergeArchive(t, dir, 500)
			want := allClusterIDs(t, a)
			run := sealedRun(t, a, 3)
			if len(run) < 3 {
				t.Fatalf("need >=3 sealed segments, got %d", len(run))
			}
			pinned := run[1]
			pinnedName := filepath.Base(pinned.path)
			pinned.pin()

			a.c.maintMu.Lock()
			ok := a.c.mergeSegments(a.c.shards[0], run)
			a.c.maintMu.Unlock()
			if !ok {
				t.Fatal("mergeSegments reported failure")
			}
			shardDir := findShardDir(t, dir)
			if _, err := os.Stat(filepath.Join(shardDir, pinnedName)); err != nil {
				t.Fatalf("pinned source unlinked while pinned: %v", err)
			}
			if len(notesIn(t, shardDir)) != 1 {
				t.Fatalf("want one retire note while the source is pinned, have %v", notesIn(t, shardDir))
			}

			var image string
			if exit == "killed" {
				image = copyTree(t, dir)
				pinned.unpin()
				_ = a.Close()
			} else {
				_ = a.Close()
				image = copyTree(t, dir)
				pinned.unpin()
			}

			// The live directory: the unpin unlinked the source and settled the note.
			if _, err := os.Stat(filepath.Join(shardDir, pinnedName)); err == nil {
				t.Errorf("source %s survived its last unpin", pinnedName)
			}
			if n := notesIn(t, shardDir); len(n) != 0 {
				t.Errorf("retire note not removed after the unlink: %v", n)
			}
			if m := markersIn(t, shardDir); len(m) != 0 {
				t.Errorf("merge marker left behind: %v", m)
			}

			// The image the exit left: the next open finishes the retirement.
			a2 := reopenMergeArchive(t, image)
			if got := allClusterIDs(t, a2); !equalIDs(got, want) {
				t.Fatalf("after %s exit: %d records, want %d", exit, len(got), len(want))
			}
			imgShard := findShardDir(t, image)
			if _, err := os.Stat(filepath.Join(imgShard, pinnedName)); err == nil {
				t.Errorf("source %s still on disk after reopen", pinnedName)
			}
			if n := notesIn(t, imgShard); len(n) != 0 {
				t.Errorf("retire note not consumed at open: %v", n)
			}
		})
	}
}

// TestRewriteExitBeforeNote: an exit after the swap is published but before the retire note is
// written finds the merge marker still in place, so recovery unlinks the sources from it.
func TestRewriteExitBeforeNote(t *testing.T) {
	if !mmapSupported {
		t.Skip("persistence is unix-only")
	}
	dir := t.TempDir()
	a := buildMergeArchive(t, dir, 500)
	want := allClusterIDs(t, a)
	run := sealedRun(t, a, 3)
	run[0].pin()
	var image string
	retireNoteHook = func(string) {
		if image == "" {
			image = copyTree(t, dir)
		}
	}
	defer func() { retireNoteHook = nil }()
	a.c.maintMu.Lock()
	ok := a.c.mergeSegments(a.c.shards[0], run)
	a.c.maintMu.Unlock()
	run[0].unpin()
	if !ok || image == "" {
		t.Fatalf("merge ok=%v, image taken=%v", ok, image != "")
	}
	if m := markersIn(t, findShardDir(t, image)); len(m) != 1 {
		t.Fatalf("image should hold the merge marker, has %v", m)
	}
	a2 := reopenMergeArchive(t, image)
	if got := allClusterIDs(t, a2); !equalIDs(got, want) {
		t.Fatalf("%d records after reopen, want %d", len(got), len(want))
	}
}

// TestRewriteSourcesRetiredByEveryPath runs each rewrite that replaces a segment with a new file
// while a reader pins every sealed segment, and checks that an exit at that moment leaves a store
// that reopens with each record once.
func TestRewriteSourcesRetiredByEveryPath(t *testing.T) {
	if !mmapSupported {
		t.Skip("persistence is unix-only")
	}
	paths := map[string]func(a *Archive) bool{
		"rewrite": func(a *Archive) bool { return a.Rewrite() > 0 },
		"recode": func(a *Archive) bool {
			c := a.c
			c.maintMu.Lock()
			defer c.maintMu.Unlock()
			return c.recodeSegment(c.shards[0], sealedRun(t, a, 1)[0], c.currentCodec())
		},
		"intern": func(a *Archive) bool {
			before := rewriteCount(t, a)
			a.c.InternSealed()
			return rewriteCount(t, a) != before
		},
	}
	for _, name := range []string{"rewrite", "recode", "intern"} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			a := buildMergeArchive(t, dir, 500)
			want := allClusterIDs(t, a)
			pinned := sealedRun(t, a, 1<<30)
			for _, s := range pinned {
				s.pin()
			}
			if !paths[name](a) {
				t.Skipf("%s rewrote nothing on this fixture", name)
			}
			image := copyTree(t, dir)
			for _, s := range pinned {
				s.unpin()
			}
			_ = a.Close()
			a2 := reopenMergeArchive(t, image)
			if got := allClusterIDs(t, a2); !equalIDs(got, want) {
				t.Fatalf("%d records after reopen, want %d", len(got), len(want))
			}
			if n := notesIn(t, findShardDir(t, image)); len(n) != 0 {
				t.Errorf("retire note not consumed at open: %v", n)
			}
		})
	}
}

// rewriteCount is the set of live segment file names, as a string, so a caller can tell whether
// a pass replaced any file.
func rewriteCount(t *testing.T, a *Archive) string {
	t.Helper()
	sh := a.c.shards[0]
	sh.mu.RLock()
	defer sh.mu.RUnlock()
	var names []string
	for _, s := range sh.segs {
		if s != nil {
			names = append(names, filepath.Base(s.path))
		}
	}
	slices.Sort(names)
	return strings.Join(names, ",")
}

// TestRetentionDropPinnedExit: a retention drop of a pinned segment, followed by an exit, must not
// bring the dropped records back.
func TestRetentionDropPinnedExit(t *testing.T) {
	if !mmapSupported {
		t.Skip("persistence is unix-only")
	}
	dir := t.TempDir()
	a := buildMergeArchive(t, dir, 500)
	oldest := sealedRun(t, a, 1)[0]
	oldest.pin()
	sh := a.c.shards[0]
	var toReap, retired []*segment
	sh.mu.Lock()
	sh.dropSegmentLocked(int(oldest.id), &toReap, &retired)
	sh.mu.Unlock()
	sh.noteRetired(retired)
	want := allClusterIDs(t, a)
	image := copyTree(t, dir)
	oldest.unpin()
	_ = a.Close()
	a2 := reopenMergeArchive(t, image)
	if got := allClusterIDs(t, a2); !equalIDs(got, want) {
		t.Fatalf("%d records after reopen, want %d: the dropped segment came back", len(got), len(want))
	}
}

// TestTruncatePinnedExit: Truncate with a pinned segment, then an exit, reopens empty.
func TestTruncatePinnedExit(t *testing.T) {
	if !mmapSupported {
		t.Skip("persistence is unix-only")
	}
	dir := t.TempDir()
	a := buildMergeArchive(t, dir, 300)
	s := sealedRun(t, a, 1)[0]
	s.pin()
	a.c.Truncate()
	image := copyTree(t, dir)
	s.unpin()
	_ = a.Close()
	a2 := reopenMergeArchive(t, image)
	if n := a2.Count(); n != 0 {
		t.Fatalf("truncated archive reopened with %d records", n)
	}
}

// TestFinishPendingMergesCombinations drives recovery over each combination of merge output and
// sources a marker can be found with.
func TestFinishPendingMergesCombinations(t *testing.T) {
	if !mmapSupported {
		t.Skip("persistence is unix-only")
	}
	type state struct {
		final, staged, sources bool
		// wantSources is whether the sources must still be there after recovery.
		wantSources bool
	}
	cases := map[string]state{
		"output and sources":            {final: true, sources: true, wantSources: false},
		"output only":                   {final: true, sources: false, wantSources: false},
		"staged output and sources":     {staged: true, sources: true, wantSources: false},
		"sources only":                  {sources: true, wantSources: true},
		"staged and final both present": {final: true, staged: true, sources: true, wantSources: false},
	}
	for name, st := range cases {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			a := buildMergeArchive(t, dir, 500)
			want := allClusterIDs(t, a)
			run := sealedRun(t, a, 2)
			var srcNames []string
			for _, s := range run {
				srcNames = append(srcNames, filepath.Base(s.path))
			}
			// Build the real merge output in a scratch copy and carry its file across.
			scratch := copyTree(t, dir)
			_ = a.Close()
			b := reopenMergeArchive(t, scratch)
			brun := sealedRun(t, b, 2)
			b.c.maintMu.Lock()
			ok := b.c.mergeSegments(b.c.shards[0], brun)
			b.c.maintMu.Unlock()
			if !ok {
				t.Fatal("merge failed")
			}
			outName := filepath.Base(b.c.shards[0].segs[brun[0].id].path)
			_ = b.Close()
			shardDir := findShardDir(t, dir)
			outBytes, err := os.ReadFile(filepath.Join(findShardDir(t, scratch), outName))
			if err != nil {
				t.Fatal(err)
			}
			staged := mergeTmpPrefix + strings.TrimPrefix(outName, "seg")
			if st.final {
				if err := os.WriteFile(filepath.Join(shardDir, outName), outBytes, 0o644); err != nil {
					t.Fatal(err)
				}
			}
			if st.staged {
				if err := os.WriteFile(filepath.Join(shardDir, staged), outBytes, 0o644); err != nil {
					t.Fatal(err)
				}
			}
			if !st.sources {
				if st.final || st.staged {
					for _, n := range srcNames {
						_ = os.Remove(filepath.Join(shardDir, n))
					}
				}
			}
			if err := writeFileSync(filepath.Join(shardDir, staged+mergeMarkerSuffix), []byte(strings.Join(srcNames, "\n"))); err != nil {
				t.Fatal(err)
			}
			a2 := reopenMergeArchive(t, dir)
			if got := allClusterIDs(t, a2); !equalIDs(got, want) {
				t.Fatalf("%d records after recovery, want %d", len(got), len(want))
			}
			for _, n := range srcNames {
				_, err := os.Stat(filepath.Join(shardDir, n))
				if present := err == nil; present != st.wantSources {
					t.Errorf("source %s present=%v, want %v", n, present, st.wantSources)
				}
			}
			if m := markersIn(t, shardDir); len(m) != 0 {
				t.Errorf("marker left after recovery: %v", m)
			}
		})
	}
}

// TestFinishPendingRetires: recovery deletes what a note names, with its sidecars, and nothing a
// note could name by mistake.
func TestFinishPendingRetires(t *testing.T) {
	dir := t.TempDir()
	write := func(name string) {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("seg-3.d0.dat")
	write("seg-3.d0.dat.idx")
	write("seg-4.d0.dat")
	write("keep.txt")
	write("seg-5.d0.dat")
	outside := filepath.Join(t.TempDir(), "seg-9.d0.dat")
	if err := os.WriteFile(outside, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	note := strings.Join([]string{"seg-3.d0.dat", "seg-7.d0.dat", "keep.txt", "../" + filepath.Base(filepath.Dir(outside)) + "/seg-9.d0.dat", "seg-4.d0.datx", ""}, "\n")
	if err := writeFileSync(filepath.Join(dir, "seg-3.d0.dat"+retireNoteSuffix), []byte(note)); err != nil {
		t.Fatal(err)
	}
	if skip, _, err := finishPendingRetires(dir); err != nil || len(skip) != 0 {
		t.Fatalf("finishPendingRetires: skip %v, err %v", skip, err)
	}
	for name, want := range map[string]bool{
		"seg-3.d0.dat": false, "seg-3.d0.dat.idx": false, "seg-4.d0.dat": true, "keep.txt": true, "seg-5.d0.dat": true,
		"seg-3.d0.dat" + retireNoteSuffix: false,
	} {
		_, err := os.Stat(filepath.Join(dir, name))
		if got := err == nil; got != want {
			t.Errorf("%s present=%v, want %v", name, got, want)
		}
	}
	if _, err := os.Stat(outside); err != nil {
		t.Errorf("a note reached outside its directory: %v", err)
	}
}

// failUnlink makes unlinkRetired fail for exactly the paths in fail, until the returned function
// (also registered as cleanup) is called.
func failUnlink(t *testing.T, fail ...string) func() {
	t.Helper()
	return failRetire(t, func(op, p string) error {
		if op == "remove" && slices.Contains(fail, p) {
			return syscall.EPERM
		}
		return nil
	})
}

// failRetire installs h as retireFailHook until the returned function (also registered as cleanup)
// is called.
func failRetire(t *testing.T, h func(op, path string) error) func() {
	t.Helper()
	retireFailHook.Store(&h)
	off := func() { retireFailHook.Store(nil) }
	t.Cleanup(off)
	return off
}

// failNthSync makes the nth syncRetireDir of dir (counting from 1) fail with EIO.
func failNthSync(t *testing.T, dir string, nth int) func() {
	t.Helper()
	var calls atomic.Int32
	return failRetire(t, func(op, p string) error {
		if op == "sync" && p == dir && int(calls.Add(1)) == nth {
			return syscall.EIO
		}
		return nil
	})
}

// TestTruncateUnlinkFailureKeepsNote: a truncated segment no reader pins is reaped at once; when
// its unlink fails the file stays, and the note naming it must stay too, so the next open finishes
// the deletion.
func TestTruncateUnlinkFailureKeepsNote(t *testing.T) {
	if !mmapSupported {
		t.Skip("persistence is unix-only")
	}
	dir := t.TempDir()
	a := buildMergeArchive(t, dir, 300)
	s := sealedRun(t, a, 1)[0]
	off := failUnlink(t, s.path)
	a.c.Truncate()
	off()
	shardDir := findShardDir(t, dir)
	if _, err := os.Stat(s.path); err != nil {
		t.Fatalf("the failed unlink removed the file: %v", err)
	}
	if n := notesIn(t, shardDir); len(n) != 1 {
		t.Fatalf("want one retire note naming the surviving file, have %v", n)
	}
	_ = a.Close()
	a2 := reopenMergeArchive(t, dir)
	if n := a2.Count(); n != 0 {
		t.Fatalf("truncated archive reopened with %d records", n)
	}
	if _, err := os.Stat(s.path); err == nil {
		t.Errorf("%s still on disk after reopen", filepath.Base(s.path))
	}
	if n := notesIn(t, shardDir); len(n) != 0 {
		t.Errorf("retire note not consumed at open: %v", n)
	}
}

// TestMergeSourceUnlinkFailureKeepsNote: a merge source whose unlink fails survives the merge
// whose marker is removed; the retire note that replaces the marker must name it until the next
// open deletes it.
func TestMergeSourceUnlinkFailureKeepsNote(t *testing.T) {
	if !mmapSupported {
		t.Skip("persistence is unix-only")
	}
	dir := t.TempDir()
	a := buildMergeArchive(t, dir, 500)
	want := allClusterIDs(t, a)
	run := sealedRun(t, a, 3)
	if len(run) < 3 {
		t.Fatalf("need >=3 sealed segments, got %d", len(run))
	}
	stuck := run[1].path
	off := failUnlink(t, stuck)
	a.c.maintMu.Lock()
	ok := a.c.mergeSegments(a.c.shards[0], run)
	a.c.maintMu.Unlock()
	off()
	if !ok {
		t.Fatal("merge did not run")
	}
	shardDir := findShardDir(t, dir)
	if m := markersIn(t, shardDir); len(m) != 0 {
		t.Fatalf("merge marker left: %v", m)
	}
	if n := notesIn(t, shardDir); len(n) != 1 {
		t.Fatalf("want one retire note naming %s, have %v", filepath.Base(stuck), n)
	}
	_ = a.Close()
	a2 := reopenMergeArchive(t, dir)
	if got := allClusterIDs(t, a2); !equalIDs(got, want) {
		t.Fatalf("%d records after reopen, want %d", len(got), len(want))
	}
	if _, err := os.Stat(stuck); err == nil {
		t.Errorf("%s still on disk after reopen", filepath.Base(stuck))
	}
}

// truncatedImageWithNote truncates an archive while a reader pins its write target (the segment
// with the highest file number) and returns a copy of the store taken before the unpin: one note
// naming that segment, whose file is still on disk.
func truncatedImageWithNote(t *testing.T) (image, shardDir, note, named string) {
	t.Helper()
	dir := t.TempDir()
	a := buildMergeArchive(t, dir, 300)
	sh := a.c.shards[0]
	sh.mu.RLock()
	act := sh.act
	sh.mu.RUnlock()
	act.pin()
	a.c.Truncate()
	image = copyTree(t, dir)
	act.unpin()
	_ = a.Close()
	shardDir = findShardDir(t, image)
	notes := notesIn(t, shardDir)
	if len(notes) != 1 {
		t.Fatalf("want one retire note in the image, have %v", notes)
	}
	return image, shardDir, notes[0], filepath.Join(shardDir, filepath.Base(act.path))
}

// appendMarked appends n records with ClusterId 10000.. and checks the archive holds exactly them.
func appendMarked(t *testing.T, a *Archive, n int) {
	t.Helper()
	for i := 0; i < n; i++ {
		ad, _ := classad.ParseOld(fmt.Sprintf("ClusterId = %d\nPad = %q", 10000+i, strings.Repeat("m", 60)))
		if err := a.Append(ad); err != nil {
			t.Fatal(err)
		}
	}
	if c := a.Count(); c != n {
		t.Fatalf("archive holds %d records, want %d", c, n)
	}
}

// TestRetireNoteSurvivingOpenBlocksNumberReuse: an open that deletes a note's files but cannot
// remove the note itself leaves the note for the next open. Segments created in between must not
// take a number the note names, or that next open deletes them.
func TestRetireNoteSurvivingOpenBlocksNumberReuse(t *testing.T) {
	if !mmapSupported {
		t.Skip("persistence is unix-only")
	}
	image, _, note, named := truncatedImageWithNote(t)
	off := failUnlink(t, note)
	b := reopenMergeArchive(t, image)
	off()
	if _, err := os.Stat(note); err != nil {
		t.Fatalf("note removed despite the failed unlink: %v", err)
	}
	if _, err := os.Stat(named); err == nil {
		t.Fatalf("%s not deleted at open", filepath.Base(named))
	}
	const n = 400
	appendMarked(t, b, n)
	if _, err := os.Stat(named); err == nil {
		t.Fatalf("a new segment took %s, which the surviving note names", filepath.Base(named))
	}
	_ = b.Close()

	c := reopenMergeArchive(t, image)
	if got := c.Count(); got != n {
		t.Fatalf("second open holds %d records, want %d", got, n)
	}
	if _, err := os.Stat(note); err == nil {
		t.Error("note not consumed at the second open")
	}
}

// TestRetireNoteSurvivingOpenSkipsNamedFile: a file a note names that the open cannot delete is
// not loaded, its number is not reused, and the next open deletes it.
func TestRetireNoteSurvivingOpenSkipsNamedFile(t *testing.T) {
	if !mmapSupported {
		t.Skip("persistence is unix-only")
	}
	image, _, note, named := truncatedImageWithNote(t)
	off := failUnlink(t, named)
	b := reopenMergeArchive(t, image)
	off()
	if _, err := os.Stat(named); err != nil {
		t.Fatalf("%s gone despite the failed unlink: %v", filepath.Base(named), err)
	}
	if got := b.Count(); got != 0 {
		t.Fatalf("truncated archive reopened with %d records: the retired file was loaded", got)
	}
	if _, err := os.Stat(note); err != nil {
		t.Fatalf("note removed while a file it names is still on disk: %v", err)
	}
	const n = 400
	appendMarked(t, b, n)
	_ = b.Close()

	c := reopenMergeArchive(t, image)
	if got := c.Count(); got != n {
		t.Fatalf("second open holds %d records, want %d", got, n)
	}
	if _, err := os.Stat(named); err == nil {
		t.Errorf("%s still on disk after the second open", filepath.Base(named))
	}
}

// TestRewriteMarkerSyncFailureAborts: a rewrite whose marker cannot be made durable must not rename
// its output into place. It aborts with the sources untouched and no marker left.
func TestRewriteMarkerSyncFailureAborts(t *testing.T) {
	if !mmapSupported {
		t.Skip("persistence is unix-only")
	}
	dir := t.TempDir()
	a := buildMergeArchive(t, dir, 500)
	want := allClusterIDs(t, a)
	run := sealedRun(t, a, 3)
	shardDir := findShardDir(t, dir)
	before := rewriteCount(t, a)
	off := failNthSync(t, shardDir, 1)
	a.c.maintMu.Lock()
	ok := a.c.mergeSegments(a.c.shards[0], run)
	a.c.maintMu.Unlock()
	off()
	if ok {
		t.Fatal("merge reported success although its marker was not durable")
	}
	if m := markersIn(t, shardDir); len(m) != 0 {
		t.Errorf("marker left after the abort: %v", m)
	}
	if after := rewriteCount(t, a); after != before {
		t.Errorf("segments changed by an aborted merge: %s -> %s", before, after)
	}
	for _, s := range run {
		if _, err := os.Stat(s.path); err != nil {
			t.Errorf("source %s gone after the abort: %v", filepath.Base(s.path), err)
		}
	}
	_ = a.Close()
	a2 := reopenMergeArchive(t, dir)
	if got := allClusterIDs(t, a2); !equalIDs(got, want) {
		t.Fatalf("%d records after reopen, want %d", len(got), len(want))
	}
}

// TestRewriteNoteFailureKeepsMarker: when the retire note for a pinned source cannot be made
// durable, or the directory sync before the marker's removal fails, the merge marker stays, so an
// exit before the source's deferred unlink still finds the source retired at the next open.
func TestRewriteNoteFailureKeepsMarker(t *testing.T) {
	if !mmapSupported {
		t.Skip("persistence is unix-only")
	}
	cases := map[string]struct {
		fail     func(t *testing.T, shardDir string) func()
		wantNote bool
	}{
		"note write": {fail: func(t *testing.T, _ string) func() {
			return failRetire(t, func(op, p string) error {
				if op == "write" && strings.HasSuffix(p, retireNoteSuffix) {
					return syscall.ENOSPC
				}
				return nil
			})
		}},
		// The syncs of a pinned merge, in order: the marker's, the note's, the one before the
		// marker's removal.
		"note sync":           {fail: func(t *testing.T, d string) func() { return failNthSync(t, d, 2) }, wantNote: true},
		"marker-removal sync": {fail: func(t *testing.T, d string) func() { return failNthSync(t, d, 3) }, wantNote: true},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			a := buildMergeArchive(t, dir, 500)
			want := allClusterIDs(t, a)
			run := sealedRun(t, a, 3)
			if len(run) < 3 {
				t.Fatalf("need >=3 sealed segments, got %d", len(run))
			}
			pinned := run[1]
			pinnedName := filepath.Base(pinned.path)
			pinned.pin()
			shardDir := findShardDir(t, dir)
			off := tc.fail(t, shardDir)
			a.c.maintMu.Lock()
			ok := a.c.mergeSegments(a.c.shards[0], run)
			a.c.maintMu.Unlock()
			off()
			if !ok {
				t.Fatal("mergeSegments reported failure")
			}
			if m := markersIn(t, shardDir); len(m) != 1 {
				t.Fatalf("want the merge marker kept, have %v", m)
			}
			if n := notesIn(t, shardDir); (len(n) == 1) != tc.wantNote {
				t.Fatalf("retire notes %v, want one: %v", n, tc.wantNote)
			}

			image := copyTree(t, dir)
			pinned.unpin()
			_ = a.Close()
			if _, err := os.Stat(filepath.Join(shardDir, pinnedName)); err == nil {
				t.Errorf("source %s survived its last unpin", pinnedName)
			}

			for _, d := range []string{image, dir} {
				a2 := reopenMergeArchive(t, d)
				if got := allClusterIDs(t, a2); !equalIDs(got, want) {
					t.Fatalf("%s: %d records after reopen, want %d", d, len(got), len(want))
				}
				sd := findShardDir(t, d)
				if _, err := os.Stat(filepath.Join(sd, pinnedName)); err == nil {
					t.Errorf("%s: source %s still on disk after reopen", d, pinnedName)
				}
				if m := markersIn(t, sd); len(m) != 0 {
					t.Errorf("%s: marker not consumed at open: %v", d, m)
				}
				if n := notesIn(t, sd); len(n) != 0 {
					t.Errorf("%s: retire note not consumed at open: %v", d, n)
				}
				_ = a2.Close()
			}
		})
	}
}

// TestRewriteDiscardedWhenTruncatedMidCommit: a Truncate that lands after a rewrite has written its
// marker, but before the swap, discards the output and the marker, so the next open is empty.
func TestRewriteDiscardedWhenTruncatedMidCommit(t *testing.T) {
	if !mmapSupported {
		t.Skip("persistence is unix-only")
	}
	dir := t.TempDir()
	a := buildMergeArchive(t, dir, 500)
	run := sealedRun(t, a, 3)
	shardDir := findShardDir(t, dir)
	var truncated atomic.Bool
	failRetire(t, func(op, p string) error {
		if op == "sync" && p == shardDir && truncated.CompareAndSwap(false, true) {
			a.c.Truncate() // the marker exists; the output is not yet renamed
		}
		return nil
	})
	a.c.maintMu.Lock()
	ok := a.c.mergeSegments(a.c.shards[0], run)
	a.c.maintMu.Unlock()
	if !truncated.Load() {
		t.Fatal("the merge never reached its marker sync")
	}
	if ok {
		t.Fatal("merge published over a Truncate")
	}
	if m := markersIn(t, shardDir); len(m) != 0 {
		t.Errorf("marker left after the discard: %v", m)
	}
	if n := a.Count(); n != 0 {
		t.Errorf("truncated archive holds %d records", n)
	}
	_ = a.Close()
	a2 := reopenMergeArchive(t, dir)
	if n := a2.Count(); n != 0 {
		t.Fatalf("truncated archive reopened with %d records", n)
	}
}

func TestRewriteSourcesMovedLocked(t *testing.T) {
	segs := []*segment{{id: 0}, {id: 1}, {id: 2}}
	sh := &shard{segs: slices.Clone(segs), act: segs[2]}
	for name, tc := range map[string]struct {
		srcs []*segment
		want bool
	}{
		"in place":             {srcs: segs[:2], want: false},
		"source is the target": {srcs: segs[1:], want: true},
		"slot past the end":    {srcs: []*segment{{id: 7}}, want: true},
		"slot taken":           {srcs: []*segment{{id: 1}}, want: true},
	} {
		if got := rewriteSourcesMovedLocked(sh, tc.srcs); got != tc.want {
			t.Errorf("%s: moved = %v, want %v", name, got, tc.want)
		}
	}
}

// TestPinnedSourceUnlinkFailureKeepsNote: a pinned merge source whose deferred unlink fails at its
// last unpin keeps the note naming it, and the next open deletes it.
func TestPinnedSourceUnlinkFailureKeepsNote(t *testing.T) {
	if !mmapSupported {
		t.Skip("persistence is unix-only")
	}
	dir := t.TempDir()
	a := buildMergeArchive(t, dir, 500)
	want := allClusterIDs(t, a)
	run := sealedRun(t, a, 3)
	pinned := run[1]
	pinned.pin()
	a.c.maintMu.Lock()
	ok := a.c.mergeSegments(a.c.shards[0], run)
	a.c.maintMu.Unlock()
	if !ok {
		t.Fatal("mergeSegments reported failure")
	}
	shardDir := findShardDir(t, dir)
	off := failUnlink(t, pinned.path)
	pinned.unpin()
	off()
	if _, err := os.Stat(pinned.path); err != nil {
		t.Fatalf("the failed unlink removed the file: %v", err)
	}
	if n := notesIn(t, shardDir); len(n) != 1 {
		t.Fatalf("want the note kept while %s is on disk, have %v", filepath.Base(pinned.path), n)
	}
	_ = a.Close()
	a2 := reopenMergeArchive(t, dir)
	if got := allClusterIDs(t, a2); !equalIDs(got, want) {
		t.Fatalf("%d records after reopen, want %d", len(got), len(want))
	}
	if _, err := os.Stat(pinned.path); err == nil {
		t.Errorf("%s still on disk after reopen", filepath.Base(pinned.path))
	}
	if n := notesIn(t, shardDir); len(n) != 0 {
		t.Errorf("retire note not consumed at open: %v", n)
	}
}

// TestRotateLastResortDropPinnedExit: retention's last-resort step drops whole segments by value.
// A reader pinning them defers the unlinks; an exit before the unpin must not bring them back.
func TestRotateLastResortDropPinnedExit(t *testing.T) {
	if !mmapSupported {
		t.Skip("persistence is unix-only")
	}
	dir := t.TempDir()
	a, err := CreateArchive(ArchiveOptions{
		Dir:         dir,
		SegmentSize: 1 << 14,
		ZoneAttrs:   []string{"T"},
		Retention:   Retention{EvictByAttr: "T"},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	appendEra(t, a, newEra, 1000)
	pinned := sealedRun(t, a, 1<<30)
	for _, s := range pinned {
		s.pin()
	}
	// A ceiling below any segment: the plan cannot credit enough by value (it counts record bytes,
	// not framing), so steps 1 and 2 take nothing and step 3 drops every sealed segment.
	a.SetRetention(Retention{EvictByAttr: "T", MaxBytes: 1})
	dropped, err := a.Rotate(0)
	if err != nil {
		t.Fatal(err)
	}
	if dropped == 0 {
		t.Fatal("nothing dropped")
	}
	want := a.Count()
	image := copyTree(t, dir)
	for _, s := range pinned {
		s.unpin()
	}
	a2 := reopenMergeArchive(t, image)
	if got := a2.Count(); got != want {
		t.Fatalf("%d records after reopen, want %d: dropped segments came back", got, want)
	}
	if n := notesIn(t, findShardDir(t, image)); len(n) != 0 {
		t.Errorf("retire note not consumed at open: %v", n)
	}
}

// TestFsckReportsRetireNote: Fsck lists a retire note as a stray, saying what the next open does.
func TestFsckReportsRetireNote(t *testing.T) {
	if !mmapSupported {
		t.Skip("persistence is unix-only")
	}
	image, _, note, _ := truncatedImageWithNote(t)
	r, err := Fsck(image)
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range r.Strays {
		if s.Path == note {
			if !strings.Contains(s.Why, "retire note") {
				t.Errorf("stray %s: %q", note, s.Why)
			}
			return
		}
	}
	t.Fatalf("Fsck did not list %s among strays %v", note, r.Strays)
}

// TestUnreadableRetireNoteFailsOpen: a note that cannot be read names files nobody can know, so the
// open fails rather than loading segments the note might retire.
func TestUnreadableRetireNoteFailsOpen(t *testing.T) {
	if !mmapSupported {
		t.Skip("persistence is unix-only")
	}
	dir := t.TempDir()
	a := buildMergeArchive(t, dir, 300)
	_ = a.Close()
	note := filepath.Join(findShardDir(t, dir), "seg-1.d0.dat"+retireNoteSuffix)
	if err := os.Symlink(filepath.Join(t.TempDir(), "missing"), note); err != nil {
		t.Fatal(err)
	}
	b, err := OpenArchive(ArchiveOptions{Dir: dir, SegmentSize: 1 << 12})
	if err == nil {
		_ = b.Close()
		t.Fatal("open succeeded over an unreadable retire note")
	}
	if !strings.Contains(err.Error(), "read retire note") {
		t.Errorf("open error does not name the note: %v", err)
	}
}

func TestFinishPendingRetiresMissingDir(t *testing.T) {
	skip, maxNamed, err := finishPendingRetires(filepath.Join(t.TempDir(), "absent"))
	if skip != nil || maxNamed != 0 || err != nil {
		t.Errorf("finishPendingRetires on a missing dir = %v, %d, %v", skip, maxNamed, err)
	}
}

func TestIsSegFileName(t *testing.T) {
	for name, want := range map[string]bool{
		"seg-3.d0.dat":      true,
		"seg-12.d7.dat":     true,
		"":                  false,
		"seg-3.d0.idx":      false,
		"sub/seg-3.d0.dat":  false,
		`sub\seg-3.d0.dat`:  false,
		"segment.dat":       false, // the pattern does not match
		"seg-x.d0.dat":      false,
		"seg-3.d0.dat.dat":  false, // trailing text the pattern does not consume
		"seg-03.d0.dat":     false, // not the canonical spelling of its number
		"seg-3.d0.dat.kidx": false,
	} {
		if got := isSegFileName(name); got != want {
			t.Errorf("isSegFileName(%q) = %v, want %v", name, got, want)
		}
	}
}

// TestNoteRetiredWritesNothingWhenNothingIsOnDisk: an in-memory shard, and segments with no file,
// need no note.
func TestNoteRetiredWritesNothingWhenNothingIsOnDisk(t *testing.T) {
	if !(&shard{}).noteRetired([]*segment{{path: "seg-1.d0.dat"}}) {
		t.Error("in-memory shard: noteRetired reported failure")
	}
	dir := t.TempDir()
	sh := &shard{segDir: dir}
	if !sh.noteRetired([]*segment{nil, {path: filepath.Join(dir, "seg-1.d0.dat")}, {persistent: true}}) {
		t.Error("noteRetired reported failure")
	}
	if n := notesIn(t, dir); len(n) != 0 {
		t.Errorf("note written for segments with no file: %v", n)
	}
}
