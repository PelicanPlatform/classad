package collections

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// An archive whose sealing policy is widened after records were appended keeps the newly named
// attribute in the clear -- in its segments, in the columns of segments columnarized before the
// widen, in the compression dictionary trained from those records, and in the zone maps of its
// sidecars. SealMigratePass removes it, a bounded slice per call, across a restart, without
// rewriting anything once done or when the policy narrows.

// sealMigOpts is archEncOpts with the policy before the widen: Salary and RequestMemory are not sealed
// yet. RequestMemory is zoned, so its clear values reach the sidecars' zone maps.
func sealMigOpts(dir string, widened bool) ArchiveOptions {
	o := archEncOpts(dir, true)
	o.ZoneAttrs = []string{"ClusterId", "SecretNum", "RequestMemory"}
	o.EncryptedAttrs = []string{"SecretNum"}
	if widened {
		o.EncryptedAttrs = sealMigWidened
	}
	return o
}

var sealMigWidened = []string{"Salary", "SecretNum", "RequestMemory"}

// sealMigFixture builds an archive of archEncN records whose Salary values are in the clear in every
// stored form: inline segments, interned ones recompressed under a dictionary trained from them, and
// columnarized ones. It returns the archive with the policy not yet widened.
func sealMigFixture(t *testing.T, dir string) *Archive {
	t.Helper()
	a, err := OpenArchive(sealMigOpts(dir, false))
	if err != nil {
		t.Fatal(err)
	}
	archEncAppend(t, a, 0, archEncN/2)
	if _, err = a.RetrainDict(2000); err != nil {
		t.Fatal(err)
	}
	archEncAppend(t, a, archEncN/2, archEncN*3/4)
	if !a.BuildAndEnableSchemaScan(2000, 8) {
		t.Fatal("no columnar schema derived")
	}
	a.c.ColumnarizeSealed()
	if columnarSegmentsForTest(a.c) == 0 {
		t.Fatal("fixture: no columnarized segment")
	}
	archEncAppend(t, a, archEncN*3/4, archEncN)
	if err = a.Flush(); err != nil {
		t.Fatal(err)
	}
	return a
}

// sealMigSalaryOnDisk counts the records whose Salary token is stored in the clear: in any file under
// dir as raw bytes (dictionaries, attic, backups, sidecars, trailers) or in any stored record read back
// decompressed and reassembled from its columns, which is where a compressed clear value shows.
func sealMigSalaryOnDisk(t *testing.T, a *Archive, dir string, n int) (files, records int) {
	t.Helper()
	a.c.waitColSeal()
	var raw []byte
	err := filepath.WalkDir(dir, func(p string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		b, rerr := os.ReadFile(p)
		if rerr != nil {
			if os.IsNotExist(rerr) {
				return nil // a reap landed mid-walk
			}
			return rerr
		}
		raw = append(raw, b...)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	var recs []byte
	for _, sh := range a.c.shards {
		sh.mu.RLock()
		segs := append([]*segment(nil), sh.segs...)
		sh.mu.RUnlock()
		for _, seg := range segs {
			if seg == nil {
				continue
			}
			for off := 0; off < seg.used; {
				total := recTotalLen(seg.data, uint32(off))
				if total == 0 {
					break
				}
				if !recIsMarker(seg.data, uint32(off)) {
					w, err := a.c.recordWireIn(seg, seg.data, uint32(off), nil)
					if err != nil {
						t.Fatalf("segment %d record at %d: %v", seg.id, off, err)
					}
					recs = append(recs, w...)
				}
				off += int(total)
			}
		}
	}
	for i := 0; i < n; i++ {
		tok := []byte(archEncToken(archEncSalary, i))
		if bytes.Contains(raw, tok) {
			files++
		}
		if bytes.Contains(recs, tok) {
			records++
		}
	}
	return files, records
}

// sealMigZoned reports how many sealed segments carry a zone for attr, in memory and in their sidecar
// files on disk.
func sealMigZoned(t *testing.T, a *Archive, dir, attr string) (mem, disk int) {
	t.Helper()
	id, ok := a.c.intern.LookupID(attr)
	if !ok {
		return 0, 0
	}
	for _, sh := range a.c.shards {
		sh.mu.RLock()
		for _, seg := range sh.segs {
			if seg != nil {
				if _, has := seg.zones[id]; has {
					mem++
				}
			}
		}
		sh.mu.RUnlock()
	}
	err := filepath.WalkDir(dir, func(p string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() || !strings.HasSuffix(p, ".idx") {
			return err
		}
		b, rerr := os.ReadFile(p)
		if rerr != nil {
			return nil //nolint:nilerr // a reap landed mid-walk
		}
		sc := parseSidecar(b)
		if !sc.ok || len(sc.zone) == 0 {
			return nil
		}
		if z, st := parseZoneBlob(sc.zone, a.c.intern.LookupID); st == zoneBlobOK {
			if _, has := z[id]; has {
				disk++
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return mem, disk
}

// sealMigRun runs passes until one reports Done, checking each against the budget, and returns the
// passes taken and the segments examined in all.
func sealMigRun(t *testing.T, a *Archive, opts SealMigrateOptions, maxPasses int) (passes, examined int) {
	t.Helper()
	for passes < maxPasses {
		r := a.SealMigratePass(opts)
		passes++
		examined += r.Examined
		if opts.MaxSegments > 0 && r.Examined > opts.MaxSegments {
			t.Fatalf("pass %d examined %d segments, budget %d", passes, r.Examined, opts.MaxSegments)
		}
		if r.Failed > 0 {
			t.Fatalf("pass %d: %d rewrites failed", passes, r.Failed)
		}
		if r.Done {
			return passes, examined
		}
	}
	t.Fatalf("not done after %d passes", maxPasses)
	return passes, examined
}

// sealMigCheckReads: an entitled read returns every record with its Salary and RequestMemory, and a
// keyless one withholds both.
func sealMigCheckReads(t *testing.T, a *Archive, n int) {
	t.Helper()
	got := 0
	for ad := range a.Query(mustQuery(t, `ClusterId >= 0`)) {
		id, _ := ad.EvaluateAttrInt("ClusterId")
		if v, _ := ad.EvaluateAttrString("Salary"); v != archEncSecret(archEncSalary, int(id)) {
			t.Fatalf("record %d: Salary = %q; ad %s; segments %s", id, v, ad.MarshalOld(), sealMigDescribe(a))
		}
		if v, _ := ad.EvaluateAttrInt("RequestMemory"); v != 1024+id {
			t.Fatalf("record %d: RequestMemory = %d", id, v)
		}
		got++
	}
	if got != n {
		t.Fatalf("entitled read returned %d records, want %d", got, n)
	}
	if c := countSeq(a.Query(mustQuery(t, `Salary == "`+archEncSecret(archEncSalary, 7)+`"`))); c != 1 {
		t.Fatalf("entitled Salary equality matched %d, want 1", c)
	}
	if c := countSeq(a.Query(mustQuery(t, `RequestMemory > 1300`))); c != n-277 {
		t.Fatalf("entitled RequestMemory range matched %d, want %d", c, n-277)
	}
	if c := countSeq(a.QueryLimitRedacted(mustQuery(t, `Salary is undefined && RequestMemory is undefined`), 0)); c != n {
		t.Fatalf("keyless read saw a widened attribute in %d of %d records", n-c, n)
	}
}

// TestArchiveSealMigrateScrubsWidenedAttr: after the widen, passes of at most three segments each
// leave no clear Salary anywhere under the archive directory and no zone of RequestMemory, and reads
// still answer correctly.
func TestArchiveSealMigrateScrubsWidenedAttr(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	a := sealMigFixture(t, dir)
	defer a.Close()
	files, records := sealMigSalaryOnDisk(t, a, dir, archEncN)
	if files == 0 || records == 0 {
		t.Fatalf("fixture: Salary in the clear in %d files-wise and %d record-wise; the test checks nothing", files, records)
	}
	if mem, disk := sealMigZoned(t, a, dir, "RequestMemory"); mem == 0 || disk == 0 {
		t.Fatalf("fixture: RequestMemory zoned in %d segments, %d sidecars", mem, disk)
	}
	if err := a.SetEncryptedAttrs(sealMigWidened); err != nil {
		t.Fatal(err)
	}
	opts := SealMigrateOptions{MaxSegments: 3}
	if r := a.SealMigratePass(opts); r.Done || r.Examined != 3 {
		t.Fatalf("first pass = %+v, want 3 examined and not done", r)
	}
	// A retrain between passes samples records the migration has not reached yet. The dictionary
	// it trains postdates the migration's start, so nothing deletes it at the end: it must not
	// hold their clear values in the first place.
	if _, err := a.RetrainDict(2000); err != nil {
		t.Fatal(err)
	}
	passes, _ := sealMigRun(t, a, opts, 200)
	if passes < 2 {
		t.Fatalf("done in %d passes of 3 segments: the fixture is too small to show the bound", passes)
	}
	if err := a.Flush(); err != nil {
		t.Fatal(err)
	}
	if files, records := sealMigSalaryOnDisk(t, a, dir, archEncN); files != 0 || records != 0 {
		t.Fatalf("after the migration Salary is in the clear for %d records in files, %d in records", files, records)
	}
	if mem, disk := sealMigZoned(t, a, dir, "RequestMemory"); mem != 0 || disk != 0 {
		t.Fatalf("after the migration RequestMemory is zoned in %d segments, %d sidecars", mem, disk)
	}
	if _, err := os.Stat(filepath.Join(dir, sealProgressFile)); !os.IsNotExist(err) {
		t.Fatalf("progress file left after the migration finished: %v", err)
	}
	sealMigCheckReads(t, a, archEncN)
}

// TestArchiveSealMigrateResumesAfterRestart: a migration interrupted by a restart resumes from its
// progress file -- the verified segments are not read again and no second dictionary rotation runs --
// and finishes clean.
func TestArchiveSealMigrateResumesAfterRestart(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	a := sealMigFixture(t, dir)
	if err := a.SetEncryptedAttrs(sealMigWidened); err != nil {
		t.Fatal(err)
	}
	a.c.waitColSeal()
	segs := 0
	for _, sh := range a.c.shards {
		sh.mu.RLock()
		for _, s := range sh.segs {
			if s != nil && s.used > 0 {
				segs++
			}
		}
		sh.mu.RUnlock()
	}
	r := a.SealMigratePass(SealMigrateOptions{MaxSegments: 2})
	if r.Done || r.Examined != 2 {
		t.Fatalf("first pass = %+v, want 2 examined and not done", r)
	}
	prog := a.c.loadSealProgress()
	if prog == nil || len(prog.Verified) != 2 || prog.RetiredBelow == 0 {
		t.Fatalf("progress after one pass = %+v", prog)
	}
	a.c.dicts.mu.Lock()
	nextBefore := a.c.dicts.next
	a.c.dicts.mu.Unlock()
	if err := a.Close(); err != nil {
		t.Fatal(err)
	}

	a, err := OpenArchive(sealMigOpts(dir, true))
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	_, examined := sealMigRun(t, a, SealMigrateOptions{MaxSegments: 2}, 200)
	// Every segment once, plus the active segment, which the first run left open and the reopen
	// sealed as its last segment.
	if total := 2 + examined; total > segs+1 {
		t.Fatalf("examined %d segments in all for %d segments: verified ones were read again", total, segs)
	}
	a.c.dicts.mu.Lock()
	nextAfter := a.c.dicts.next
	a.c.dicts.mu.Unlock()
	if nextAfter != nextBefore {
		t.Fatalf("dictionary ids went %d -> %d across the restart: the migration rotated again", nextBefore, nextAfter)
	}
	if err = a.Flush(); err != nil {
		t.Fatal(err)
	}
	if files, records := sealMigSalaryOnDisk(t, a, dir, archEncN); files != 0 || records != 0 {
		t.Fatalf("after the resumed migration Salary is in the clear for %d records in files, %d in records", files, records)
	}
	sealMigCheckReads(t, a, archEncN)
}

// TestArchiveSealMigrateNoThrash: once done, a pass reads nothing -- after a reopen, under the same
// policy set again, and under a narrower one. Widening back after records were appended under the
// narrower policy runs the migration again, and it finishes clean.
func TestArchiveSealMigrateNoThrash(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	a := sealMigFixture(t, dir)
	if err := a.SetEncryptedAttrs(sealMigWidened); err != nil {
		t.Fatal(err)
	}
	sealMigRun(t, a, SealMigrateOptions{}, 50)
	idle := func(what string) {
		t.Helper()
		if r := a.SealMigratePass(SealMigrateOptions{}); !r.Done || r.Examined != 0 || r.Rewritten != 0 {
			t.Fatalf("%s: pass = %+v, want done with nothing read", what, r)
		}
	}
	idle("after the migration")
	if err := a.Close(); err != nil {
		t.Fatal(err)
	}
	a, err := OpenArchive(sealMigOpts(dir, true))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { a.Close() }()
	idle("after a reopen")
	if err = a.SetEncryptedAttrs(sealMigWidened); err != nil {
		t.Fatal(err)
	}
	idle("the same policy set again")
	if err = a.SetEncryptedAttrs([]string{"SecretNum", "RequestMemory"}); err != nil {
		t.Fatal(err)
	}
	idle("a narrower policy")
	if !a.c.sealMigrationDone() {
		t.Fatal("the marker was not narrowed to the current policy")
	}

	// Records appended while Salary is not sealed hold it in the clear; widening back must not take
	// the old marker as covering them.
	archEncAppend(t, a, archEncN, archEncN+40)
	if err = a.SetEncryptedAttrs(sealMigWidened); err != nil {
		t.Fatal(err)
	}
	if r := a.SealMigratePass(SealMigrateOptions{}); r.Done && r.Examined == 0 {
		t.Fatal("widening back was taken as already migrated")
	}
	sealMigRun(t, a, SealMigrateOptions{}, 50)
	if err = a.Flush(); err != nil {
		t.Fatal(err)
	}
	if files, records := sealMigSalaryOnDisk(t, a, dir, archEncN+40); files != 0 || records != 0 {
		t.Fatalf("after widening back Salary is in the clear for %d records in files, %d in records", files, records)
	}
	idle("after the second migration")

	// The same with no pass between the narrowing and the widen back: the marker itself must have
	// been narrowed when the policy was.
	if err = a.SetEncryptedAttrs([]string{"SecretNum", "RequestMemory"}); err != nil {
		t.Fatal(err)
	}
	archEncAppend(t, a, archEncN+40, archEncN+60)
	if err = a.SetEncryptedAttrs(sealMigWidened); err != nil {
		t.Fatal(err)
	}
	if r := a.SealMigratePass(SealMigrateOptions{}); r.Done && r.Examined == 0 {
		t.Fatal("widening back with no pass in between was taken as already migrated")
	}
	sealMigRun(t, a, SealMigrateOptions{}, 50)
	if err = a.Flush(); err != nil {
		t.Fatal(err)
	}
	if files, records := sealMigSalaryOnDisk(t, a, dir, archEncN+60); files != 0 || records != 0 {
		t.Fatalf("after the third migration Salary is in the clear for %d records in files, %d in records", files, records)
	}
}

// sealMigBigAd is archEncAd with a pad that does not compress, so a few hundred records fill segments
// large enough to carry a copy of a trained dictionary in their trailers.
func sealMigBigAd(i int) string {
	var pad strings.Builder
	for k := 0; pad.Len() < 3000; k++ {
		pad.WriteString(archEncToken("PAD", i*1000+k))
	}
	return strings.Replace(archEncAd(i), fmt.Sprintf(`Pad="%0160d"`, i), fmt.Sprintf(`Pad=%q`, pad.String()), 1)
}

// TestArchiveSealMigrateDropsCarriedDictCopies: a copy of a dictionary trained before the widen rides
// in segment trailers (dictreplica.go), and the replica census keeps placing copies while any segment
// still needs that dictionary -- including into segments the migration has already rewritten. When
// the migration finishes, no file under the archive holds the old dictionary's bytes.
func TestArchiveSealMigrateDropsCarriedDictCopies(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	o := sealMigOpts(dir, false)
	o.SegmentSize = 1 << 20
	a, err := OpenArchive(o)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { a.Close() }()
	appendBig := func(lo, hi int) {
		for i := lo; i < hi; i++ {
			if aerr := a.Append(mustAd(t, sealMigBigAd(i))); aerr != nil {
				t.Fatal(aerr)
			}
		}
	}
	appendBig(0, 300)
	if _, err = a.RetrainDict(2000); err != nil {
		t.Fatal(err)
	}
	appendBig(300, 2400)
	a.EnsureDictReplicas()
	if err = a.Flush(); err != nil {
		t.Fatal(err)
	}
	old, err := os.ReadFile(filepath.Join(dir, "dicts", "1.zst"))
	if err != nil {
		t.Fatal(err)
	}
	// From the entropy tables after the header, not the content: the content is sampled records,
	// and an incompressible pad stored as zstd literals would match it in the segments themselves.
	probe := old[8:72]
	carriers := func() (n int) {
		_ = filepath.WalkDir(dir, func(p string, d os.DirEntry, err error) error {
			if err != nil || d.IsDir() || !strings.HasSuffix(p, ".dat") {
				return nil //nolint:nilerr // a reap landed mid-walk
			}
			if b, rerr := os.ReadFile(p); rerr == nil && bytes.Contains(b, probe) {
				n++
			}
			return nil
		})
		return n
	}
	if carriers() == 0 {
		t.Fatalf("fixture: no segment carries a copy of the %d-byte dictionary", len(old))
	}
	if err = a.SetEncryptedAttrs(sealMigWidened); err != nil {
		t.Fatal(err)
	}
	// The first pass rotates the dictionary. Segments sealed after it are clean and have room in
	// their trailers (a rewritten segment is sized exactly and has none), so as the migration
	// rewrites the old carriers the census tops the old dictionary's copies up into them.
	if r := a.SealMigratePass(SealMigrateOptions{MaxSegments: 1}); r.Done {
		t.Fatal("done after one pass")
	}
	appendBig(2400, 3600)
	spilled := false
	for passes := 0; ; passes++ {
		if passes > 200 {
			t.Fatal("not done after 200 passes")
		}
		r := a.SealMigratePass(SealMigrateOptions{MaxSegments: 1})
		if r.Done {
			break
		}
		a.EnsureDictReplicas()
		for _, sh := range a.c.shards {
			sh.mu.RLock()
			for _, s := range sh.segs {
				if s != nil && s.codec == a.c.currentCodec() && segCarriesDictBelow(s, 2) {
					spilled = true
				}
			}
			sh.mu.RUnlock()
		}
	}
	if !spilled {
		t.Fatal("fixture: the census never put a copy of the old dictionary in a segment sealed after the widen")
	}
	if n := carriers(); n != 0 {
		t.Fatalf("%d segment files still hold the old dictionary's bytes", n)
	}
	err = filepath.WalkDir(dir, func(p string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		if b, rerr := os.ReadFile(p); rerr == nil && bytes.Contains(b, probe) {
			t.Errorf("%s holds the old dictionary's bytes", p)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

// TestArchiveSealMigrateNarrowedMidway: narrowing the policy while a migration is under way keeps its
// progress -- no second dictionary rotation, no segment read twice -- and it finishes clean for what
// the narrower policy still seals.
func TestArchiveSealMigrateNarrowedMidway(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	a := sealMigFixture(t, dir)
	defer a.Close()
	if err := a.SetEncryptedAttrs(sealMigWidened); err != nil {
		t.Fatal(err)
	}
	if r := a.SealMigratePass(SealMigrateOptions{MaxSegments: 2}); r.Done {
		t.Fatal("done after one pass")
	}
	before := a.c.loadSealProgress()
	a.c.dicts.mu.Lock()
	nextBefore := a.c.dicts.next
	a.c.dicts.mu.Unlock()
	if err := a.SetEncryptedAttrs([]string{"Salary", "SecretNum"}); err != nil {
		t.Fatal(err)
	}
	if r := a.SealMigratePass(SealMigrateOptions{MaxSegments: 1}); r.Done {
		t.Fatal("done right after the narrowing")
	}
	after := a.c.loadSealProgress()
	if after == nil || after.RetiredBelow != before.RetiredBelow || len(after.Verified) <= len(before.Verified) {
		t.Fatalf("progress across the narrowing: %+v -> %+v", before, after)
	}
	sealMigRun(t, a, SealMigrateOptions{MaxSegments: 2}, 200)
	a.c.dicts.mu.Lock()
	nextAfter := a.c.dicts.next
	a.c.dicts.mu.Unlock()
	if nextAfter != nextBefore {
		t.Fatalf("dictionary ids went %d -> %d: the narrowing restarted the migration", nextBefore, nextAfter)
	}
	if err := a.Flush(); err != nil {
		t.Fatal(err)
	}
	if files, records := sealMigSalaryOnDisk(t, a, dir, archEncN); files != 0 || records != 0 {
		t.Fatalf("Salary in the clear for %d records in files, %d in records", files, records)
	}
}

// TestArchiveSealMigrateCertifies: computedTrusted is false after a widen until the migration
// completes, true once it has, and true at the next open from the marker alone, before any pass. An
// existing archive with records and no marker -- written before it had a key, say -- is untrusted at
// open and certified by its first complete pass.
func TestArchiveSealMigrateCertifies(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	a := sealMigFixture(t, dir)
	// Opened empty, so every record it holds was encoded under the policy it opened with.
	if !a.c.computedTrusted() {
		t.Fatal("an archive opened empty and never widened is not trusted")
	}
	if err := a.Close(); err != nil {
		t.Fatal(err)
	}
	// Reopened with records and no marker: nothing vouches for them until a pass has read them.
	a, err := OpenArchive(sealMigOpts(dir, false))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { a.Close() }()
	if a.c.computedTrusted() {
		t.Fatal("an archive with records and no marker is trusted at open")
	}
	sealMigRun(t, a, SealMigrateOptions{}, 50)
	if !a.c.computedTrusted() {
		t.Fatal("not trusted after the first complete pass")
	}
	if err = a.SetEncryptedAttrs(sealMigWidened); err != nil {
		t.Fatal(err)
	}
	if a.c.computedTrusted() {
		t.Fatal("trusted right after a widen")
	}
	if r := a.SealMigratePass(SealMigrateOptions{MaxSegments: 2}); r.Done {
		t.Fatal("done after one pass")
	}
	if a.c.computedTrusted() {
		t.Fatal("trusted with the migration only part way")
	}
	// Restart mid-migration: the marker names the old policy, so the open does not certify.
	if err = a.Close(); err != nil {
		t.Fatal(err)
	}
	if a, err = OpenArchive(sealMigOpts(dir, true)); err != nil {
		t.Fatal(err)
	}
	if a.c.computedTrusted() {
		t.Fatal("trusted at open with the migration unfinished")
	}
	sealMigRun(t, a, SealMigrateOptions{MaxSegments: 2}, 200)
	if !a.c.computedTrusted() {
		t.Fatal("not trusted after the migration finished")
	}
	if err = a.Close(); err != nil {
		t.Fatal(err)
	}
	if a, err = OpenArchive(sealMigOpts(dir, true)); err != nil {
		t.Fatal(err)
	}
	if !a.c.computedTrusted() {
		t.Fatal("a reopened migrated archive is not trusted before any pass")
	}
	// A narrower policy at open is covered by the marker too.
	if err = a.Close(); err != nil {
		t.Fatal(err)
	}
	o := sealMigOpts(dir, true)
	o.EncryptedAttrs = []string{"SecretNum"}
	if a, err = OpenArchive(o); err != nil {
		t.Fatal(err)
	}
	if !a.c.computedTrusted() {
		t.Fatal("a reopen under a narrower policy is not trusted")
	}
	if !a.c.sealMigrationDone() {
		t.Fatal("the marker was not narrowed to the policy the archive opened with")
	}
}

// sealMigSegNames returns the progress names of the live sealed segments, and how many of them are
// not columnar.
func sealMigSegNames(a *Archive) (names map[string]bool, rowForm int) {
	names = map[string]bool{}
	for i, sh := range a.c.shards {
		sh.mu.RLock()
		for _, seg := range sh.segs {
			if seg == nil || seg == sh.act || seg.used == 0 {
				continue
			}
			names[sealProgName(i, seg)] = true
			if !seg.columnarized() {
				rowForm++
			}
		}
		sh.mu.RUnlock()
	}
	return names, rowForm
}

// TestArchiveSealMigrateKeepsColumnarForm: the segments the migration rewrites come back columnar,
// built from the resealed records, so the plaintext check still finds nothing.
func TestArchiveSealMigrateKeepsColumnarForm(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	a := sealMigFixture(t, dir)
	defer a.Close()
	a.c.waitColSeal()
	if _, row := sealMigSegNames(a); row != 0 {
		t.Fatalf("fixture: %d sealed segments in row form before the migration", row)
	}
	if err := a.SetEncryptedAttrs(sealMigWidened); err != nil {
		t.Fatal(err)
	}
	sealMigRun(t, a, SealMigrateOptions{MaxSegments: 3}, 200)
	names, row := sealMigSegNames(a)
	if row != 0 {
		t.Fatalf("%d of %d sealed segments are in row form after the migration rewrote them", row, len(names))
	}
	if err := a.Flush(); err != nil {
		t.Fatal(err)
	}
	if files, records := sealMigSalaryOnDisk(t, a, dir, archEncN); files != 0 || records != 0 {
		t.Fatalf("Salary in the clear for %d records in files, %d in records", files, records)
	}
	sealMigCheckReads(t, a, archEncN)
}

// TestArchiveSealMigrateCountsMergeOutput: a merge during a migration re-encodes its sources under the
// current policy and codec, so its output is recorded as verified and the migration does not read it
// back. A merge whose build a policy change overlapped records nothing.
func TestArchiveSealMigrateCountsMergeOutput(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	a := sealMigFixture(t, dir)
	defer a.Close()
	if err := a.SetEncryptedAttrs(sealMigWidened); err != nil {
		t.Fatal(err)
	}
	if r := a.SealMigratePass(SealMigrateOptions{MaxSegments: 1}); r.Done {
		t.Fatal("done after one pass")
	}
	a.c.waitColSeal()
	before, _ := sealMigSegNames(a)
	if a.MergePass(MergeOptions{TargetSegments: 2, TriggerSegments: 2, MinMergeBytes: 1, KeepRecent: 1}) == 0 {
		t.Fatal("fixture: nothing merged")
	}
	after, _ := sealMigSegNames(a)
	prog := a.c.loadSealProgress()
	verified := map[string]bool{}
	for _, n := range prog.Verified {
		verified[n] = true
	}
	merged := 0
	for n := range after {
		if !before[n] {
			merged++
			if !verified[n] {
				t.Errorf("merge output %s is not recorded as verified", n)
			}
		}
	}
	if merged == 0 {
		t.Fatal("fixture: the merge produced no new segment")
	}
	// The rest of the migration reads none of them.
	_, examined := sealMigRun(t, a, SealMigrateOptions{MaxSegments: 2}, 200)
	if examined > len(after)-merged+1 {
		t.Fatalf("examined %d segments after the merge; %d were merge outputs already verified", examined, merged)
	}
	if err := a.Flush(); err != nil {
		t.Fatal(err)
	}
	if files, records := sealMigSalaryOnDisk(t, a, dir, archEncN); files != 0 || records != 0 {
		t.Fatalf("Salary in the clear for %d records in files, %d in records", files, records)
	}

	// A policy change between the capture and the note: nothing recorded.
	if err := a.SetEncryptedAttrs([]string{"SecretNum"}); err != nil {
		t.Fatal(err)
	}
	var seg *segment
	sh := a.c.shards[0]
	sh.mu.RLock()
	for _, s := range sh.segs {
		if s != nil && s != sh.act && s.used > 0 {
			seg = s
		}
	}
	sh.mu.RUnlock()
	a.c.saveSealProgress(&sealProgress{Version: sealProgressVersion, Stamp: a.c.sealMigrationStamp(), RetiredBelow: 1})
	a.c.maintMu.Lock()
	defer a.c.maintMu.Unlock()
	cp := a.c.captureSealRewrite()
	// Narrow and widen back: the stamp is the same as at the capture, the build is not.
	if err := a.SetEncryptedAttrs(nil); err != nil {
		t.Fatal(err)
	}
	if err := a.SetEncryptedAttrs([]string{"SecretNum"}); err != nil {
		t.Fatal(err)
	}
	if a.c.noteSealVerifiedRewrite(sh, seg, cp) {
		t.Fatal("an output whose build a narrowing and widen-back overlapped was recorded as verified")
	}
	// The narrowing narrowed the record too, so the widen back starts a migration of its own.
	if got := a.c.loadSealProgress(); got == nil || got.Stamp == a.c.sealMigrationStamp() {
		t.Fatal("the progress record still names the policy a narrowing and widen-back overlapped")
	}
	a.c.saveSealProgress(&sealProgress{Version: sealProgressVersion, Stamp: a.c.sealMigrationStamp(), RetiredBelow: 1})
	cp = a.c.captureSealRewrite()
	if !a.c.noteSealVerifiedRewrite(sh, seg, cp) {
		t.Fatal("an output built under one policy throughout was not recorded")
	}
}

// sealMigDescribe lists the live segments: name, form, records.
func sealMigDescribe(a *Archive) string {
	var b strings.Builder
	for i, sh := range a.c.shards {
		sh.mu.RLock()
		for _, seg := range sh.segs {
			if seg == nil {
				continue
			}
			fmt.Fprintf(&b, "[%s used=%d col=%v act=%v] ", sealProgName(i, seg), seg.used, seg.columnarized(), seg == sh.act)
		}
		sh.mu.RUnlock()
	}
	return b.String()
}

// TestColumnarizeRefusesAPolicyChangedMidBuild: a widen landing between the columnar build's read of
// the policy and its canonicalization of the records must not lose the widened attribute. The block
// sees the re-sealed canonical node and leaves it out; the remnant pass, deciding by the snapshot, used
// to strip the clear literal as moved -- the value was then on disk nowhere. The build now refuses.
func TestColumnarizeRefusesAPolicyChangedMidBuild(t *testing.T) {
	dir := t.TempDir()
	a, err := OpenArchive(sealMigOpts(dir, false))
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	archEncAppend(t, a, 0, archEncN)
	if _, err = a.RetrainDict(2000); err != nil { // interns the sealed segments
		t.Fatal(err)
	}
	quiesceColSeal(a.c)
	widened := false
	colBuildPolicyHook = func(c *Collection) {
		if c == a.c && !widened {
			widened = true
			if err := a.SetEncryptedAttrs(sealMigWidened); err != nil {
				t.Error(err)
			}
		}
	}
	defer func() { colBuildPolicyHook = nil }()
	a.BuildAndEnableSchemaScan(2000, 8)
	a.c.ColumnarizeSealed()
	if !widened {
		t.Fatal("fixture: no columnar build ran")
	}
	colBuildPolicyHook = nil
	lost := 0
	for ad := range a.Query(mustQuery(t, `ClusterId >= 0`)) {
		id, _ := ad.EvaluateAttrInt("ClusterId")
		if v, _ := ad.EvaluateAttrString("Salary"); v != archEncSecret(archEncSalary, int(id)) {
			lost++
		}
	}
	if lost != 0 {
		t.Fatalf("%d of %d records lost Salary to a build the widen overlapped", lost, archEncN)
	}
}
