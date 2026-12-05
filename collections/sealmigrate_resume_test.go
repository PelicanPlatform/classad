package collections

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"

	"github.com/PelicanPlatform/classad/classad"
)

// legacyDictStore writes n plaintext keys across shards with delta records on, compressed under a trained
// dictionary, and returns the store reopened with a key and the options it was opened with.
func legacyDictStore(t *testing.T, dir, secret string, shards, n int) (*Collection, Options) {
	t.Helper()
	opts := Options{Shards: shards, Dir: dir, SegmentSize: 1 << 16, DeltaMax: 16}
	pre, err := Open(opts)
	if err != nil {
		t.Fatal(err)
	}
	for i := range n {
		if err = pre.Put([]byte(fmt.Sprintf("%d.0", i)), mustAd(t,
			fmt.Sprintf(`[ClusterId=%d; JobStatus=1; Owner="u%d"; Cmd="/bin/sleep"; ClaimId=%q]`, i, i%7, secret))); err != nil {
			t.Fatal(err)
		}
	}
	if _, err = pre.RetrainDict(1000); err != nil {
		t.Fatal(err)
	}
	if err = pre.Close(); err != nil {
		t.Fatal(err)
	}
	_, opts.DataKey = deriveDataKey(t)
	c, err := Open(opts)
	if err != nil {
		t.Fatal(err)
	}
	return c, opts
}

// liveSegsPerShard counts each shard's non-empty segments.
func liveSegsPerShard(c *Collection) []int {
	out := make([]int, len(c.shards))
	for i, sh := range c.shards {
		sh.mu.RLock()
		for _, s := range sh.segs {
			if s != nil && s.used > 0 {
				out[i]++
			}
		}
		sh.mu.RUnlock()
	}
	return out
}

// A pass that does not finish is resumed by the next, not repeated.
//
// It was repeated. The pass rotates the trained dictionary and rewrites every segment on an older one;
// an incomplete pass wrote no marker, so the next pass rotated again, and every segment the first had
// just rewritten was on a now-older dictionary and a candidate once more. A store with one shard the
// pass could never finish -- a live delta that will not collapse -- rewrote every other shard on every
// open, and logged each time that the one-time migration had completed.
func TestMigrateResumesAnIncompletePassWithoutRedoingIt(t *testing.T) {
	if !mmapSupported {
		t.Skip("persistence is unix-only")
	}
	dir := t.TempDir()
	const secret = "ClaimId-legacy-plaintext-resume"
	c, opts := legacyDictStore(t, dir, secret, 4, 3000)

	// The first pass skips the shard that 0.0 lives in: a commit after the pass's collapse leaves a
	// live delta there, with the post-commit collapse held off.
	skipped := c.shardOf([]byte("0.0"), c.h.Hash([]byte("0.0")))
	sealMigrateHook = func(stage string) {
		if stage != "collapsed" {
			return
		}
		c.collapsing.Store(true)
		p := classad.New()
		p.InsertAttr("JobStatus", int64(2))
		tx := c.Begin()
		tx.PatchAttrs([]byte("0.0"), p, nil)
		tx.Commit()
	}
	first := c.MigrateSealedAttrsWith(MigrateSealedOptions{Workers: 2})
	sealMigrateHook = nil
	c.collapsing.Store(false)
	if first.Complete || first.Rewritten == 0 {
		t.Fatalf("fixture: first pass %+v, want an incomplete pass that rewrote the other shards", first)
	}
	if err := c.Close(); err != nil {
		t.Fatal(err)
	}

	c, err := Open(opts)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	segs := liveSegsPerShard(c)
	second := c.MigrateSealedAttrsWith(MigrateSealedOptions{Workers: 2})
	if !second.Complete {
		t.Fatalf("second pass %+v did not complete", second)
	}
	if !second.Resumed {
		t.Error("the second pass started a migration over instead of resuming the first")
	}
	// Only the skipped shard is owed. Every other shard was rewritten onto the dictionary the first
	// pass rotated to, and holds nothing in the clear.
	if second.Rewritten > segs[skipped] {
		t.Errorf("second pass rewrote %d segments; only the skipped shard's %d were owed (segments per shard %v)",
			second.Rewritten, segs[skipped], segs)
	}
	if hits := diskBytesContaining(t, dir, secret); len(hits) != 0 {
		t.Errorf("plaintext left after the resumed pass, in: %v", hits)
	}
	if ad, ok := c.Get([]byte("0.0")); !ok {
		t.Error("0.0 unreadable after the migration")
	} else if v, _ := ad.EvaluateAttrInt("JobStatus"); v != 2 {
		t.Errorf("0.0 JobStatus = %d, want the patched 2", v)
	}
	for i := range 3000 {
		if _, ok := c.Get([]byte(fmt.Sprintf("%d.0", i))); !ok {
			t.Fatalf("%d.0 unreadable after the migration", i)
		}
	}
	if c.loadSealProgress() != nil {
		t.Error("the progress record outlived the pass that completed the migration")
	}
	if third := c.MigrateSealedAttrsWith(MigrateSealedOptions{}); !third.Complete || third.Examined != 0 {
		t.Errorf("a pass after completion examined %d segments (%+v); the marker should skip it", third.Examined, third)
	}
}

// A narrowing rewrites a migration's progress record to the narrower policy, so that a widen back does
// not resume a migration whose dictionaries were trained while the set was narrower.
func TestNarrowingNarrowsTheMigrationRecord(t *testing.T) {
	if !mmapSupported {
		t.Skip("persistence is unix-only")
	}
	dir := t.TempDir()
	_, dataKey := deriveDataKey(t)
	c, err := Open(Options{Shards: 1, Dir: dir, SegmentSize: 1 << 16, DataKey: dataKey, EncryptedAttrs: []string{"Env"}})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	wide := c.sealMigrationStamp()
	c.saveSealProgress(&sealProgress{Version: sealProgressVersion, Stamp: wide, RetiredBelow: 3})
	if err := c.SetEncryptedAttrs(nil); err != nil {
		t.Fatal(err)
	}
	if got := c.loadSealProgress(); got == nil || got.Stamp != c.sealMigrationStamp() || got.RetiredBelow != 3 {
		t.Fatalf("record after the narrowing: %+v, want the narrower stamp and the same bound", got)
	}
	if err := c.SetEncryptedAttrs([]string{"Env"}); err != nil {
		t.Fatal(err)
	}
	if _, _, _, resumed := c.sealMigrationDict(wide); resumed {
		t.Error("a widen back resumed the migration recorded for the wider set before the narrowing")
	}
}

// The pass reports its progress through OpenProgressHook when asked, so a start that spends minutes in
// it is not silent: segments examined over the collection's total, ending at the total.
func TestMigrateReportsOpenProgress(t *testing.T) {
	if !mmapSupported {
		t.Skip("persistence is unix-only")
	}
	dir := t.TempDir()
	c, _ := legacyDictStore(t, dir, "ClaimId-legacy-plaintext-progress", 4, 3000)
	defer c.Close()

	var mu sync.Mutex
	var got []OpenProgress
	prevHook, prevEvery := OpenProgressHook, openProgressInterval
	OpenProgressHook = func(p OpenProgress) {
		if p.Phase != OpenSealMigrate {
			return // the opens below report their own phases
		}
		mu.Lock()
		got = append(got, p)
		mu.Unlock()
	}
	openProgressInterval = 0 // every step, so the test sees the count advance
	defer func() { OpenProgressHook, openProgressInterval = prevHook, prevEvery }()

	if r := c.MigrateSealedAttrsWith(MigrateSealedOptions{}); r.Rewritten == 0 {
		t.Fatal("fixture: the unreported pass rewrote nothing")
	}
	mu.Lock()
	if len(got) != 0 {
		t.Errorf("a pass not asked to report called the hook %d times", len(got))
	}
	mu.Unlock()

	// A fresh legacy store for the reporting pass.
	dir2 := t.TempDir()
	c2, _ := legacyDictStore(t, dir2, "ClaimId-legacy-plaintext-progress", 4, 3000)
	defer c2.Close()
	total := slices.Max([]int{1, sumInts(liveSegsPerShard(c2))})
	r := c2.MigrateSealedAttrsWith(MigrateSealedOptions{ReportProgress: true, Workers: 2})
	if r.Rewritten == 0 {
		t.Fatal("fixture: the pass rewrote nothing")
	}
	mu.Lock()
	defer mu.Unlock()
	if len(got) == 0 {
		t.Fatal("no progress reported")
	}
	last := got[len(got)-1]
	for i, p := range got {
		if p.Phase != OpenSealMigrate || p.Dir != dir2 || p.Total != total {
			t.Fatalf("report %d = %+v, want phase %q, dir %q, total %d", i, p, OpenSealMigrate, dir2, total)
		}
		if i > 0 && p.Done < got[i-1].Done {
			t.Fatalf("done went backwards: %d then %d", got[i-1].Done, p.Done)
		}
	}
	if last.Done != total {
		t.Errorf("last report done=%d, want the total %d", last.Done, total)
	}
}

func sumInts(xs []int) int {
	n := 0
	for _, x := range xs {
		n += x
	}
	return n
}

// A pass whose old dictionaries could not all be deleted has not finished: a dictionary is its samples,
// and one trained before the migration may hold plaintext. The marker was written anyway, so whatever
// kept it -- a scan pinning a segment that used it, an unlink that failed -- kept it behind a marker
// that skips every later pass. The pass now stays incomplete, and the next one resumes and deletes it.
func TestMigrateStaysIncompleteWhileAnOldDictionaryRemains(t *testing.T) {
	if !mmapSupported {
		t.Skip("persistence is unix-only")
	}
	if os.Geteuid() == 0 {
		t.Skip("root ignores the directory mode this test relies on")
	}
	dir := t.TempDir()
	c, _ := legacyDictStore(t, dir, "ClaimId-legacy-plaintext-dictleft", 2, 3000)
	defer c.Close()
	dicts := filepath.Join(dir, "dicts")
	var once sync.Once
	sealMigrateHook = func(stage string) {
		if stage == "resealed" {
			// The replacement is registered by now; from here nothing under dicts/ can be unlinked.
			once.Do(func() {
				if err := os.Chmod(dicts, 0o500); err != nil {
					t.Error(err)
				}
			})
		}
	}
	first := c.MigrateSealedAttrsWith(MigrateSealedOptions{Workers: 1})
	sealMigrateHook = nil
	if err := os.Chmod(dicts, 0o750); err != nil {
		t.Fatal(err)
	}
	if first.Rewritten == 0 {
		t.Fatal("fixture: the pass rewrote nothing")
	}
	if maxDictIDIn(dicts) == 0 {
		t.Fatal("fixture: the old dictionary was deleted, so this proves nothing")
	}
	if first.Complete || c.sealMigrationDone() {
		t.Fatalf("pass %+v wrote the marker with a pre-migration dictionary still on disk", first)
	}
	prog := c.loadSealProgress()
	if prog == nil || prog.RetiredBelow == 0 {
		t.Fatalf("progress record %+v: the next pass could not resume", prog)
	}

	second := c.MigrateSealedAttrsWith(MigrateSealedOptions{Workers: 1})
	if !second.Complete || !second.Resumed || second.Rewritten != 0 {
		t.Errorf("second pass %+v, want a resumed pass that completes without rewriting", second)
	}
	for _, d := range []string{dicts, filepath.Join(dicts, "attic"), filepath.Join(dicts, dictBackupDir)} {
		entries, _ := os.ReadDir(d)
		for _, e := range entries {
			var id uint32
			if _, err := fmt.Sscanf(e.Name(), "%d", &id); err == nil && id != 0 && id < prog.RetiredBelow {
				t.Errorf("%s/%s outlived the migration that retired it", d, e.Name())
			}
		}
	}
}

// Dictionary ids are issued above every id on disk, attic and backup included, and above a resumed
// migration's bound. An id was reissued once only dicts/ held a higher one: after a rotation whose
// training failed and a prune, a migration resuming with bound B rotated to a clean dictionary under
// an id below B, retired it in the same pass, and could never finish.
func TestDictionaryIdsAreNotReissuedBelowTheMigrationBound(t *testing.T) {
	if !mmapSupported {
		t.Skip("persistence is unix-only")
	}
	dir := t.TempDir()
	c, opts := legacyDictStore(t, dir, "ClaimId-legacy-plaintext-idreuse", 2, 3000)
	if err := c.Close(); err != nil {
		t.Fatal(err)
	}
	attic := filepath.Join(dir, "dicts", "attic")
	if err := os.MkdirAll(attic, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(attic, "40.zst"), []byte("retired"), 0o600); err != nil {
		t.Fatal(err)
	}
	c, err := Open(opts)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if c.dicts.next <= 40 {
		t.Errorf("next dictionary id %d reissues the attic's 40", c.dicts.next)
	}

	// A migration under way with a bound above every id this store has issued.
	const bound = 60
	c.saveSealProgress(&sealProgress{Version: sealProgressVersion, Stamp: c.sealMigrationStamp(), RetiredBelow: bound})
	r := c.MigrateSealedAttrsWith(MigrateSealedOptions{Workers: 2})
	if !r.Complete || !r.Resumed {
		t.Fatalf("pass %+v, want a resumed pass that completes", r)
	}
	if id, ok := c.dicts.idFor(c.currentCodec()); !ok || (id != 0 && id < bound) {
		t.Errorf("the pass writes under dictionary %d, below the bound %d it retires", id, bound)
	}
}
