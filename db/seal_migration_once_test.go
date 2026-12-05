package db

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/PelicanPlatform/classad/classad"
	"github.com/PelicanPlatform/classad/collections"
)

// The seal migration at open is one-time: once a pass has certified the store, later opens skip it.
//
// It was not, for a table whose persisted encryption policy (a runtime SetEncryptedAttrs, restored by
// loadIndexConfig) names more than the configured one. Open certified the store against the
// configured set and narrowed the marker to it; loadIndexConfig then widened the policy back; and the
// migration found a marker covering less than the policy and ran again. With a trained dictionary in
// use it rotated the dictionary and rewrote every segment, on every open.
func TestSealMigrationDoesNotRecurWithAPersistedPolicy(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "jobs")
	ad := func(i int) *classad.ClassAd {
		a, err := classad.ParseOld(fmt.Sprintf("ClusterId = %d\nOwner = \"u%d\"\nClaimId = \"legacy-claim\"\nEnv = \"FOO=%d\"",
			i, i%7, i))
		if err != nil {
			t.Fatal(err)
		}
		return a
	}
	// Legacy: written by a build that did not seal, compressed under a trained dictionary.
	c, err := collections.Open(collections.Options{Shards: 2, Dir: dir, SegmentSize: 1 << 16, DeltaMax: 16})
	if err != nil {
		t.Fatal(err)
	}
	for i := range 2000 {
		if err := c.Put([]byte(fmt.Sprintf("%d.0", i)), ad(i)); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := c.RetrainDict(1000); err != nil {
		t.Fatal(err)
	}
	if err := c.Close(); err != nil {
		t.Fatal(err)
	}

	var passes []collections.MigrateSealedResult
	open := func() (*DB, int) {
		t.Helper()
		n := 0
		passes = nil
		d, err := OpenConfig(Config{Dir: dir, SegmentSize: 1 << 16, OnSealMigration: func(s int) { n += s },
			OnSealMigrationResult: func(r collections.MigrateSealedResult) { passes = append(passes, r) }})
		if err != nil {
			t.Fatal(err)
		}
		return d, n
	}
	d, n := open()
	if n == 0 {
		t.Fatal("fixture: the first open migrated nothing")
	}
	if len(passes) != 1 || !passes[0].Complete || passes[0].Rewritten != n {
		t.Fatalf("first open reported %+v, want one complete pass that rewrote %d segments", passes, n)
	}
	// A runtime widen, persisted, with enough new records under it for a trained dictionary.
	if err := d.SetEncryptedAttrs([]string{"Env"}); err != nil {
		t.Fatal(err)
	}
	tx := d.Begin()
	for i := 2000; i < 6000; i++ {
		tx.NewClassAd(fmt.Sprintf("%d.0", i), ad(i))
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	d.Maintain(MaintainOptions{}) // migrates the widen
	if _, err := d.c.RetrainDict(1000); err != nil {
		t.Fatal(err)
	}
	if err := d.Close(); err != nil {
		t.Fatal(err)
	}
	if !trainedDictOnDisk(t, dir) {
		t.Fatal("fixture: no trained dictionary, so a recurring pass would rewrite nothing and pass unseen")
	}

	for i := 1; i <= 2; i++ {
		d, n := open()
		if got := d.EncryptedAttrNames(); len(got) != 1 || got[0] != "env" {
			t.Errorf("open %d: explicit set %v, want [env]", i, got)
		}
		if n != 0 || len(passes) != 0 {
			t.Errorf("open %d rewrote %d segments (passes %+v): the one-time migration ran again", i, n, passes)
		}
		if err := d.Close(); err != nil {
			t.Fatal(err)
		}
	}
}

// A persisted set naming an indexed attribute is refused by loadIndexConfig, so the open must not use
// it either: Open would panic on the overlap.
func TestOpenIgnoresAPersistedPolicyNamingAnIndexedAttribute(t *testing.T) {
	dir := t.TempDir()
	d, err := OpenConfig(Config{Dir: dir, CategoricalAttrs: []string{"Owner"}})
	if err != nil {
		t.Fatal(err)
	}
	if err = d.SetEncryptedAttrs([]string{"Env"}); err != nil {
		t.Fatal(err)
	}
	if err = d.Close(); err != nil {
		t.Fatal(err)
	}
	cfg := Config{Dir: dir, CategoricalAttrs: []string{"Owner"}}
	if got := openEncryptedAttrs(cfg); len(got) != 1 || got[0] != "env" {
		t.Fatalf("openEncryptedAttrs = %v, want the persisted [env]", got)
	}
	cfg.CategoricalAttrs = []string{"Env.Path"}
	if got := openEncryptedAttrs(cfg); len(got) != 0 {
		t.Fatalf("openEncryptedAttrs = %v with Env's root indexed, want the configured (empty) set", got)
	}
	d, err = OpenConfig(cfg)
	if err != nil {
		t.Fatal(err)
	}
	_ = d.Close()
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
