package collections

import (
	"os"
	"testing"
)

// columnarRewriteFixture is an archive whose every sealed segment is columnar-native (the enable
// pass converts the first ones, the seal-time worker the rest), zoned on CompletionDate.
func columnarRewriteFixture(t *testing.T, dir string) (*Archive, ArchiveOptions) {
	t.Helper()
	opts := ArchiveOptions{Dir: dir, SegmentSize: 1 << 14, GroupSchemaCount: -1, ZoneAttrs: []string{"CompletionDate"}}
	a, err := CreateArchive(opts)
	if err != nil {
		t.Fatal(err)
	}
	for i := range 1000 {
		if err := a.Append(colsealAd(t, i)); err != nil {
			t.Fatal(err)
		}
	}
	if !a.BuildAndEnableSchemaScan(4096, 8) {
		t.Fatal("schema scan did not enable")
	}
	for i := 1000; i < 3000; i++ {
		if err := a.Append(colsealAd(t, i)); err != nil {
			t.Fatal(err)
		}
	}
	a.c.waitColSeal()
	if sealed, col := colsealCensus(a.c); sealed < 8 || col != sealed {
		t.Fatalf("setup: %d of %d sealed segments columnar", col, sealed)
	}
	return a, opts
}

// requireColumnar fails unless every sealed segment of c is columnar-native, carries its zone map,
// and has a sidecar file on disk -- the three things a rewrite that fell back to row form, or skipped
// the sidecar, would lose without any read going wrong.
func requireColumnar(t *testing.T, what string, c *Collection) {
	t.Helper()
	sealed, col, noZone, noSidecar := 0, 0, 0, 0
	for _, sh := range c.shards {
		sh.mu.RLock()
		for _, seg := range sh.segs {
			if seg == nil || seg == sh.act || seg.used == 0 {
				continue
			}
			sealed++
			if seg.columnarized() {
				col++
			}
			if seg.zones == nil {
				noZone++
			}
			if p := snapshotPath(seg); p != "" {
				if _, err := os.Stat(p); err != nil {
					noSidecar++
				}
			}
		}
		sh.mu.RUnlock()
	}
	if col != sealed {
		t.Errorf("%s: %d of %d sealed segments columnar", what, col, sealed)
	}
	if noZone != 0 {
		t.Errorf("%s: %d sealed segments without a zone map", what, noZone)
	}
	if noSidecar != 0 {
		t.Errorf("%s: %d sealed segments without a sidecar file", what, noSidecar)
	}
}

// TestRewritesKeepColumnarForm runs every path that rewrites a sealed archive segment over a
// columnar-native archive and requires the result to still be columnar-native, zoned and indexed,
// with every read unchanged -- live and after a reopen. A rewrite that reads records whole and
// writes them whole (merge, retention trim, Rewrite) used to emit row form, undoing seal-time
// columnarization on exactly the segments maintenance touches.
func TestRewritesKeepColumnarForm(t *testing.T) {
	t.Parallel()
	if !mmapSupported {
		t.Skip("persistence is unix-only")
	}
	t.Run("merge", func(t *testing.T) {
		t.Parallel()
		a, opts := columnarRewriteFixture(t, t.TempDir())
		want := colsealReadsOf(t, a.c)
		before := a.c.Stats().Segments
		if n := a.MergePass(MergeOptions{TargetSegments: 3, TriggerSegments: 3, MinMergeBytes: 1, KeepRecent: 1}); n == 0 {
			t.Fatal("no merges ran")
		}
		if after := a.c.Stats().Segments; after >= before {
			t.Fatalf("segments %d -> %d", before, after)
		}
		requireColumnar(t, "merged", a.c)
		colsealDiffReads(t, "merged", want, colsealReadsOf(t, a.c))
		if err := a.Close(); err != nil {
			t.Fatal(err)
		}
		r, err := OpenArchive(opts)
		if err != nil {
			t.Fatal(err)
		}
		defer r.Close()
		requireColumnar(t, "merged, reopened", r.c)
		colsealDiffReads(t, "merged, reopened", want, colsealReadsOf(t, r.c))
	})
	t.Run("trim", func(t *testing.T) {
		t.Parallel()
		a, _ := columnarRewriteFixture(t, t.TempDir())
		defer a.Close()
		sh := a.c.shards[0]
		seg := sealedRun(t, a, 3)[2]
		lo, hi := seg.zones[mustAttrID(t, a.c, "CompletionDate")].Min, seg.zones[mustAttrID(t, a.c, "CompletionDate")].Max
		total := a.Count()
		a.c.maintMu.Lock()
		dropped, ok := a.c.trimSegmentToCutoff(sh, seg, "CompletionDate", (lo+hi)/2)
		a.c.maintMu.Unlock()
		if !ok || dropped == 0 {
			t.Fatalf("trim did not run: dropped=%d ok=%v", dropped, ok)
		}
		requireColumnar(t, "trimmed", a.c)
		if got := len(readAll(t, a.c, "true")); got != total-dropped {
			t.Errorf("after the trim %d records read, want %d", got, total-dropped)
		}
	})
	t.Run("rewrite", func(t *testing.T) {
		t.Parallel()
		a, _ := columnarRewriteFixture(t, t.TempDir())
		defer a.Close()
		want := colsealReadsOf(t, a.c)
		a.Rewrite()
		a.c.waitColSeal()
		requireColumnar(t, "rewritten", a.c)
		colsealDiffReads(t, "rewritten", want, colsealReadsOf(t, a.c))
	})
	t.Run("retrain and upgrade", func(t *testing.T) {
		t.Parallel()
		a, _ := columnarRewriteFixture(t, t.TempDir())
		defer a.Close()
		want := colsealReadsOf(t, a.c)
		if _, err := a.RetrainDict(2000); err != nil {
			t.Fatal(err)
		}
		a.UpgradeCodecPass(UpgradeOptions{MinGainFrac: 1e-9})
		a.c.waitColSeal()
		requireColumnar(t, "retrained + upgraded", a.c)
		colsealDiffReads(t, "retrained + upgraded", want, colsealReadsOf(t, a.c))
	})
}

func mustAttrID(t *testing.T, c *Collection, name string) uint32 {
	t.Helper()
	id, ok := c.intern.LookupID(name)
	if !ok {
		t.Fatalf("no intern id for %s", name)
	}
	return id
}
