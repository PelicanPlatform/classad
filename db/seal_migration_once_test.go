package db

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/PelicanPlatform/classad/classad"
	"github.com/PelicanPlatform/classad/collections"
)

func onceAd(t *testing.T, i int) *classad.ClassAd {
	t.Helper()
	a, err := classad.ParseOld(fmt.Sprintf(
		"ClusterId = %d\nOwner = \"u%d\"\nClaimId = \"legacy-claim\"\nEnv = \"FOO=%d\"\nSecret = \"s3cret-%d\"",
		i, i%7, i, i))
	if err != nil {
		t.Fatal(err)
	}
	return a
}

// sealOpener opens dir with cfg's options and records what the open's seal migration did.
type sealOpener struct {
	t      *testing.T
	dir    string
	passes []collections.MigrateSealedResult
	n      int
}

func (o *sealOpener) open(cfg Config) *DB {
	o.t.Helper()
	o.n, o.passes = 0, nil
	cfg.Dir, cfg.SegmentSize = o.dir, 1<<16
	cfg.OnSealMigration = func(s int) { o.n += s }
	cfg.OnSealMigrationResult = func(r collections.MigrateSealedResult) { o.passes = append(o.passes, r) }
	d, err := OpenConfig(cfg)
	if err != nil {
		o.t.Fatal(err)
	}
	return d
}

// persistedEnvTable builds a table whose persisted (runtime) policy seals Env, whose store is clean
// under that policy, and which compresses under a trained dictionary -- so a pass that runs again
// rotates it and rewrites every segment, which OnSealMigration then reports.
func persistedEnvTable(t *testing.T) *sealOpener {
	t.Helper()
	o := &sealOpener{t: t, dir: filepath.Join(t.TempDir(), "jobs")}
	// Legacy: written by a build that did not seal, compressed under a trained dictionary.
	c, err := collections.Open(collections.Options{Shards: 2, Dir: o.dir, SegmentSize: 1 << 16, DeltaMax: 16})
	if err != nil {
		t.Fatal(err)
	}
	for i := range 2000 {
		if err = c.Put([]byte(fmt.Sprintf("%d.0", i)), onceAd(t, i)); err != nil {
			t.Fatal(err)
		}
	}
	if _, err = c.RetrainDict(1000); err != nil {
		t.Fatal(err)
	}
	if err = c.Close(); err != nil {
		t.Fatal(err)
	}
	d := o.open(Config{})
	if o.n == 0 {
		t.Fatal("fixture: the first open migrated nothing")
	}
	if len(o.passes) != 1 || !o.passes[0].Complete || o.passes[0].Rewritten != o.n {
		t.Fatalf("first open reported %+v, want one complete pass that rewrote %d segments", o.passes, o.n)
	}
	// A runtime widen, persisted, with enough new records under it for a trained dictionary.
	if err = d.SetEncryptedAttrs([]string{"Env"}); err != nil {
		t.Fatal(err)
	}
	tx := d.Begin()
	for i := 2000; i < 6000; i++ {
		tx.NewClassAd(fmt.Sprintf("%d.0", i), onceAd(t, i))
	}
	if err = tx.Commit(); err != nil {
		t.Fatal(err)
	}
	d.Maintain(MaintainOptions{}) // migrates the widen
	if _, err = d.c.RetrainDict(1000); err != nil {
		t.Fatal(err)
	}
	if err = d.Close(); err != nil {
		t.Fatal(err)
	}
	if !trainedDictOnDisk(t, o.dir) {
		t.Fatal("fixture: no trained dictionary, so a recurring pass would rewrite nothing and pass unseen")
	}
	return o
}

// reopenIdle reopens with cfg n times and fails if any open ran a seal migration or did not end with
// the explicit set want.
func (o *sealOpener) reopenIdle(cfg Config, times int, want ...string) {
	o.t.Helper()
	for i := 1; i <= times; i++ {
		d := o.open(cfg)
		if got := d.EncryptedAttrNames(); strings.Join(got, ",") != strings.Join(want, ",") {
			o.t.Errorf("reopen %d: explicit set %v, want %v", i, got, want)
		}
		if o.n != 0 || len(o.passes) != 0 {
			o.t.Errorf("reopen %d rewrote %d segments (passes %+v): the one-time migration ran again", i, o.n, o.passes)
		}
		if err := d.Close(); err != nil {
			o.t.Fatal(err)
		}
	}
}

// The seal migration at open is one-time: once a pass has certified the store, later opens skip it.
//
// It was not, for a table whose persisted encryption policy (a runtime SetEncryptedAttrs, restored by
// loadIndexConfig) names more than the configured one. Open certified the store against the
// configured set and narrowed the marker to it; loadIndexConfig then widened the policy back; and the
// migration found a marker covering less than the policy and ran again. With a trained dictionary in
// use it rotated the dictionary and rewrote every segment, on every open.
func TestSealMigrationDoesNotRecurWithAPersistedPolicy(t *testing.T) {
	o := persistedEnvTable(t)
	o.reopenIdle(Config{}, 2, "env")
}

// A configured index on an attribute the persisted policy seals: the open fell back to the configured
// (narrower) set to avoid Open's overlap panic, narrowing the marker, and loadIndexConfig then dropped
// the index and widened back -- every open rewrote every segment. Sealing wins instead, as on an
// archive's open: the index is not built, and the open says so.
func TestSealingWinsOverAConfiguredIndex(t *testing.T) {
	o := persistedEnvTable(t)
	cfg := Config{CategoricalAttrs: []string{"Owner", "Env"}}
	o.reopenIdle(cfg, 3, "env")
	d := o.open(cfg)
	defer d.Close()
	if got := d.SealedIndexes(); len(got) != 1 || got[0] != "Env" {
		t.Errorf("SealedIndexes = %v, want [Env]", got)
	}
	if cat, _ := d.c.IndexedAttrs(); slices.ContainsFunc(cat, func(n string) bool { return strings.EqualFold(n, "Env") }) {
		t.Errorf("categorical indexes %v include the sealed Env", cat)
	}
}

// Configuration widens the persisted policy and never narrows it. An attribute added to the
// configured set was ignored once a runtime set had been persisted, so it was silently never sealed;
// and an empty configured set left the runtime set standing only because the configured one was
// ignored. Added: sealed, with what was stored before migrated once, and no work after.
func TestConfiguredEncryptedAttrsWidenThePersistedPolicy(t *testing.T) {
	o := persistedEnvTable(t)
	cfg := Config{EncryptedAttrs: []string{"Secret"}}
	d := o.open(cfg)
	if got := d.EncryptedAttrNames(); strings.Join(got, ",") != "env,secret" {
		t.Errorf("explicit set %v, want [env secret]", got)
	}
	if len(o.passes) != 1 || !o.passes[0].Complete || o.passes[0].Rewritten == 0 {
		t.Errorf("open adding Secret ran %+v, want one complete pass that rewrote what held it in the clear", o.passes)
	}
	if err := d.Close(); err != nil {
		t.Fatal(err)
	}
	if hits := diskFilesContaining(t, o.dir, "s3cret-"); len(hits) != 0 {
		t.Errorf("Secret still in the clear after the migration, in %v", hits)
	}
	o.reopenIdle(cfg, 2, "env", "secret")
	// Dropping it from configuration does not narrow a policy that has been persisted since.
	o.reopenIdle(Config{}, 1, "env", "secret")
}

// A persisted set naming an attribute the persisted index set also indexes was refused whole by
// loadIndexConfig, and still is: the open falls back to the configured set alone.
func TestOpenIgnoresAPersistedPolicyNamingAPersistedIndex(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, indexConfigFile),
		[]byte(`{"categorical":["Env"],"encrypted":["env"]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	pol := openSealingFor(Config{Dir: dir, EncryptedAttrs: []string{"Secret"}, CategoricalAttrs: []string{"Env"}})
	if strings.Join(pol.encrypted, ",") != "Secret" || strings.Join(pol.categorical, ",") != "Env" {
		t.Fatalf("policy %+v, want the configured set alone and the Env index kept", pol)
	}
	pol = openSealingFor(Config{Dir: dir, CategoricalAttrs: []string{"Secret.Path", "Owner"}, EncryptedAttrs: []string{"Secret"}})
	if strings.Join(pol.categorical, ",") != "Owner" || strings.Join(pol.sealedIndexes, ",") != "Secret.Path" {
		t.Fatalf("policy %+v, want the path index on a sealed root left out", pol)
	}
}

// diskFilesContaining lists the files under dir whose bytes contain needle.
func diskFilesContaining(t *testing.T, dir, needle string) []string {
	t.Helper()
	var hits []string
	_ = filepath.WalkDir(dir, func(path string, e os.DirEntry, err error) error {
		if err != nil || e.IsDir() {
			return nil
		}
		if b, rerr := os.ReadFile(path); rerr == nil && strings.Contains(string(b), needle) {
			hits = append(hits, path)
		}
		return nil
	})
	return hits
}

// trainedDictOnDisk reports whether dir holds a trained compression dictionary (any id but 0).
func trainedDictOnDisk(t *testing.T, dir string) bool {
	t.Helper()
	ents, err := os.ReadDir(filepath.Join(dir, "dicts"))
	if err != nil {
		return false
	}
	for _, e := range ents {
		if !e.IsDir() && strings.HasSuffix(e.Name(), ".zst") && e.Name() != "0.zst" {
			return true
		}
	}
	return false
}

// A table whose open runs long -- a seal migration rewriting it -- must not hold the archives back. The
// catalog opened every table and only then every archive, so a five-minute jobs migration delayed three
// archives that each needed twenty seconds, and the start took the sum.
func TestCatalogOpensArchivesWhileATableIsStillOpening(t *testing.T) {
	root := t.TempDir()
	cat, err := OpenCatalog(root)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := cat.CreateTable("jobs"); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"history", "epoch_history", "job_metrics"} {
		if _, err := cat.CreateArchiveTable(name, ArchiveConfig{}); err != nil {
			t.Fatal(err)
		}
	}
	if err := cat.Close(); err != nil {
		t.Fatal(err)
	}

	archivesOpen := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once
	var mu sync.Mutex
	opened := map[string]bool{}
	catalogOpenHook = func(kind, name string) {
		if kind == "table" && name == "jobs" {
			<-release // held until every archive has opened, or the test gives up
		}
	}
	defer func() { catalogOpenHook = nil }()
	done := make(chan error, 1)
	go func() {
		c, err := OpenCatalogConfig(CatalogConfig{Dir: root, OnOpenStep: func(kind, name string, _ time.Duration) {
			if kind != "archive" {
				return
			}
			mu.Lock()
			opened[name] = true
			all := len(opened) == 3
			mu.Unlock()
			if all {
				once.Do(func() { close(archivesOpen) })
			}
		}})
		if err == nil {
			err = c.Close()
		}
		done <- err
	}()
	select {
	case <-archivesOpen:
	case <-time.After(30 * time.Second):
		mu.Lock()
		got := len(opened)
		mu.Unlock()
		t.Errorf("only %d of 3 archives opened while the jobs table's open was held: they wait on it", got)
	}
	close(release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

// Once one entry fails to open, the catalog does not start the ones still queued: it would only close
// them again, after waiting out every one of them.
func TestCatalogSkipsQueuedOpensAfterAFailure(t *testing.T) {
	root := t.TempDir()
	cat, err := OpenCatalog(root)
	if err != nil {
		t.Fatal(err)
	}
	const archives = 3 * catalogOpenMax
	for i := range archives {
		if _, err = cat.CreateArchiveTable(fmt.Sprintf("a%02d", i), ArchiveConfig{}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err = cat.CreateTable("aaa"); err != nil {
		t.Fatal(err)
	}
	if err = cat.Close(); err != nil {
		t.Fatal(err)
	}
	// A dictionary file that is not one: the table's open fails.
	if err = os.MkdirAll(filepath.Join(root, "tables", "aaa", "dicts"), 0o750); err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(filepath.Join(root, "tables", "aaa", "dicts", "1.zst"), []byte("not a dictionary"), 0o600); err != nil {
		t.Fatal(err)
	}

	failed := make(chan struct{})
	var mu sync.Mutex
	started := 0
	catalogOpenHook = func(kind, _ string) {
		if kind == "archive" {
			mu.Lock()
			started++
			mu.Unlock()
			<-failed // every archive that got a slot waits for the table to have failed
		}
	}
	defer func() { catalogOpenHook = nil }()
	_, err = OpenCatalogConfig(CatalogConfig{Dir: root, OnOpenStep: func(kind, name string, _ time.Duration) {
		if kind == "table" && name == "aaa" {
			close(failed)
		}
	}})
	if err == nil || !strings.Contains(err.Error(), `"aaa"`) {
		t.Fatalf("open error %v, want the table aaa's", err)
	}
	if errors.Is(err, errOpenSkipped) {
		t.Errorf("the error reported is a skipped entry's: %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if started >= archives {
		t.Errorf("all %d archives were opened after the table failed; the queued ones should be skipped", archives)
	}
}
