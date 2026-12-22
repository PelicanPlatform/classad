package db

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// copyTreeAsCrash copies src to dst as a process killed at this instant would leave it on disk:
// every file present now, nothing that Close would have done.
func copyTreeAsCrash(t *testing.T, src, dst string) {
	t.Helper()
	err := filepath.WalkDir(src, func(p string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(src, p)
		if err != nil {
			return err
		}
		target := filepath.Join(dst, rel)
		if d.IsDir() {
			return os.MkdirAll(target, 0o755)
		}
		b, err := os.ReadFile(p)
		if err != nil {
			if os.IsNotExist(err) {
				return nil
			}
			return err
		}
		return os.WriteFile(target, b, 0o644)
	})
	if err != nil {
		t.Fatal(err)
	}
}

func countSegFiles(t *testing.T, shardDir string) int {
	t.Helper()
	ents, err := os.ReadDir(shardDir)
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, e := range ents {
		if strings.HasPrefix(e.Name(), "seg-") && strings.HasSuffix(e.Name(), ".dat") {
			n++
		}
	}
	return n
}

// TestArchiveRewriteSourceSurvivesRestart: archive maintenance (merge, columnarize, seal migration)
// retires the segments it rewrites, and a source a reader still pins is unlinked only at the
// reader's last unpin. A process that exits first -- killed, or closed with the reader still
// running -- must not reopen with the source loaded beside its replacement.
func TestArchiveRewriteSourceSurvivesRestart(t *testing.T) {
	for _, exit := range []string{"killed", "closed"} {
		t.Run(exit, func(t *testing.T) { testArchiveRewriteRestart(t, exit) })
	}
}

func testArchiveRewriteRestart(t *testing.T, exit string) {
	cfgFor := func(dir string) CatalogConfig {
		return CatalogConfig{Dir: dir, PoolKeys: archTblPool, EncryptedAttrs: []string{"Salary", "SecretNum"}}
	}
	dir := t.TempDir()
	cat, err := OpenCatalogConfig(cfgFor(dir))
	if err != nil {
		t.Fatal(err)
	}
	a, err := cat.CreateArchiveTable("audit", archTblConfig())
	if err != nil {
		t.Fatal(err)
	}
	const n = 1600
	for i := 0; i < n; i++ {
		if err := a.AppendOld(archTblAd(i) + fmt.Sprintf("\nPad = \"%0160d\"", i)); err != nil {
			t.Fatal(err)
		}
	}
	if err := a.Flush(); err != nil {
		t.Fatal(err)
	}

	// htcondordb's defaults for an archive pass, with a size tier scaled to this fixture's
	// 16 KiB segments so the merge has work to do.
	opts := MaintainOptions{HotTopN: 32, SchemaScanHotTopN: 32, ArchiveSchemaScanHotTopN: 32}
	opts.ArchiveMerge.TargetSegmentBytes = 128 << 10

	for life := 0; life < 3; life++ {
		// A query in flight: it holds its snapshot's pins until it finishes.
		q, err := a.Query("true")
		if err != nil {
			t.Fatal(err)
		}
		parked, release, done := make(chan struct{}), make(chan struct{}), make(chan struct{})
		go func() {
			defer close(done)
			first := true
			for range q {
				if first {
					first = false
					close(parked)
					<-release
				}
			}
		}()
		<-parked
		for p := 0; p < 3; p++ {
			a.Maintain(opts)
		}
		if err := a.Flush(); err != nil {
			t.Fatal(err)
		}
		shard := filepath.Join(dir, archivesSubdir, "audit", "0")
		live := a.Stats().Segments
		files := countSegFiles(t, shard)

		// The process exits with the query still running.
		next := t.TempDir()
		if exit == "killed" {
			copyTreeAsCrash(t, dir, next)
			close(release)
			<-done
			_ = cat.Close()
		} else {
			_ = cat.Close()
			copyTreeAsCrash(t, dir, next)
			close(release)
			<-done
		}

		dir = next
		if cat, err = OpenCatalogConfig(cfgFor(dir)); err != nil {
			t.Fatal(err)
		}
		var ok bool
		if a, ok = cat.ArchiveTable("audit"); !ok {
			t.Fatal("archive missing after reopen")
		}
		t.Logf("lifetime %d: %d live segments and %d segment files before the exit; after reopen %d live segments, %d records (appended %d)",
			life, live, files, a.Stats().Segments, a.Count(), n)
		if got := a.Count(); got != n {
			t.Errorf("lifetime %d: reopened archive holds %d records, appended %d", life, got, n)
		}
		seen := map[int64]int{}
		q, err = a.Query("true")
		if err != nil {
			t.Fatal(err)
		}
		for ad := range q {
			id, _ := ad.EvaluateAttrInt("ClusterId")
			seen[id]++
		}
		if len(seen) != n {
			t.Errorf("lifetime %d: query returned %d distinct records, want %d", life, len(seen), n)
		}
		for id, k := range seen {
			if k != 1 {
				t.Errorf("lifetime %d: record %d returned %d times", life, id, k)
				break
			}
		}
	}
	_ = cat.Close()
}
