package db

import (
	"fmt"
	"hash/crc32"
	"io/fs"
	"os"
	"path/filepath"
	"testing"

	"github.com/PelicanPlatform/classad/collections"
)

// dirState records every file under dir with its mode, size, modification time and contents.
func dirState(t *testing.T, dir string) string {
	t.Helper()
	out := ""
	err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		fi, err := d.Info()
		if err != nil {
			return err
		}
		sum := uint32(0)
		if fi.Mode().IsRegular() {
			b, rerr := os.ReadFile(p)
			if rerr != nil {
				return rerr
			}
			sum = crc32.ChecksumIEEE(b)
		}
		out += fmt.Sprintf("%s %v %d %d %08x\n", p, fi.Mode(), fi.Size(), fi.ModTime().UnixNano(), sum)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// copySealedArchiveSegment copies the lowest-numbered sealed segment of the archive at dir to the
// shard's next file number, returning the original's path and the copy's.
func copySealedArchiveSegment(t *testing.T, dir string) (orig, dup string) {
	t.Helper()
	shardDir := filepath.Join(dir, "0")
	names, err := filepath.Glob(filepath.Join(shardDir, "seg-*.dat"))
	if err != nil {
		t.Fatal(err)
	}
	var lo, hi uint64
	var pick string
	var pickDict uint32
	for _, p := range names {
		var n uint64
		var d uint32
		if _, serr := fmt.Sscanf(filepath.Base(p), "seg-%d.d%d.dat", &n, &d); serr != nil {
			continue
		}
		hi = max(hi, n)
		if _, serr := os.Stat(p + ".idx"); serr != nil {
			continue // not sealed
		}
		if pick == "" || n < lo {
			pick, pickDict, lo = p, d, n
		}
	}
	if pick == "" {
		t.Fatal("fixture: no sealed segment")
	}
	b, err := os.ReadFile(pick)
	if err != nil {
		t.Fatal(err)
	}
	dup = filepath.Join(shardDir, fmt.Sprintf("seg-%d.d%d.dat", hi+1, pickDict))
	if err := os.WriteFile(dup, b, 0o644); err != nil {
		t.Fatal(err)
	}
	return pick, dup
}

// TestScanArchiveSegmentsQuarantinesACopy: with the catalog closed, the db entry points read an
// encrypted archive's segments with its sealed values opened -- writing nothing -- show a copied
// segment as a second segment holding the same records, and name the directory the copy is
// quarantined from; the reopened catalog then returns each record once.
func TestScanArchiveSegmentsQuarantinesACopy(t *testing.T) {
	dir := t.TempDir()
	ccfg := CatalogConfig{Dir: dir, PoolKeys: archTblPool, EncryptedAttrs: []string{"Salary", "SecretNum"}}
	cat := archTblCatalog(t, dir)
	at, err := cat.CreateArchiveTable("audit", archTblConfig())
	if err != nil {
		t.Fatal(err)
	}
	for i := range archTblN {
		if aerr := at.Append(mustAd(t, archTblAd(i))); aerr != nil {
			t.Fatal(aerr)
		}
	}
	if cerr := cat.Close(); cerr != nil {
		t.Fatal(cerr)
	}
	adir, err := ArchiveDir(ccfg, "audit")
	if err != nil {
		t.Fatal(err)
	}
	if adir != filepath.Join(dir, archivesSubdir, "audit") {
		t.Fatalf("ArchiveDir = %s", adir)
	}
	orig, dup := copySealedArchiveSegment(t, adir)

	before := dirState(t, dir)
	perSeg := map[string]map[int64]int{}
	total := 0
	err = ScanArchiveSegments(ccfg, "audit", func(seg collections.SegmentInfo, rec *collections.SegmentRecord) error {
		if rec == nil {
			if seg.Err != nil || seg.Damaged {
				t.Errorf("%s: err %v, damage %v", seg.Path, seg.Err, seg.Damage)
			}
			perSeg[seg.Path] = map[int64]int{}
			return nil
		}
		if rec.Err != nil {
			t.Errorf("%s at %d: %v", seg.Path, rec.Offset, rec.Err)
			return nil
		}
		id, ok := rec.Ad.EvaluateAttrInt("ClusterId")
		if !ok {
			t.Errorf("%s at %d: no ClusterId", seg.Path, rec.Offset)
			return nil
		}
		salary, _ := rec.Ad.EvaluateAttrString("Salary")
		claim, _ := rec.Ad.EvaluateAttrString("ClaimId")
		if salary != archTblToken("SALARY", int(id)) || claim != archTblToken("CLAIM", int(id)) {
			t.Errorf("record %d: Salary %q ClaimId %q, not the values written", id, salary, claim)
		}
		perSeg[seg.Path][id]++
		total++
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if after := dirState(t, dir); after != before {
		t.Errorf("the scan changed the database:\nbefore\n%s\nafter\n%s", before, after)
	}
	o, d := perSeg[orig], perSeg[dup]
	if len(o) == 0 || fmt.Sprint(o) != fmt.Sprint(d) {
		t.Fatalf("original holds %d records, copy %d; want the same, and some", len(o), len(d))
	}
	if total != archTblN+len(d) {
		t.Errorf("%d records scanned; want %d", total, archTblN+len(d))
	}

	rep, err := collections.QuarantineSegments(adir, []string{dup}, collections.QuarantineOptions{})
	if err != nil {
		t.Fatalf("QuarantineSegments: %v", err)
	}
	t.Log("\n" + rep.String())

	cat = archTblCatalog(t, dir)
	defer cat.Close()
	at, ok := cat.ArchiveTable("audit")
	if !ok {
		t.Fatal("the archive is gone after the quarantine")
	}
	if n := at.Count(); n != archTblN {
		t.Errorf("Count = %d; want %d", n, archTblN)
	}
	rows, err := at.Query("true")
	if err != nil {
		t.Fatal(err)
	}
	seen := map[int64]int{}
	for ad := range rows {
		id, _ := ad.EvaluateAttrInt("ClusterId")
		seen[id]++
		if salary, _ := ad.EvaluateAttrString("Salary"); salary != archTblToken("SALARY", int(id)) {
			t.Errorf("record %d after reopen: Salary %q", id, salary)
		}
	}
	for i := range archTblN {
		if seen[int64(i)] != 1 {
			t.Errorf("record %d returned %d times", i, seen[int64(i)])
		}
	}
}

// TestScanArchiveSegmentsRefusesWithoutTheKey: a master on file that no given pool key opens -- or
// none given -- is an error, not a scan whose sealed values silently read as undefined.
func TestScanArchiveSegmentsRefusesWithoutTheKey(t *testing.T) {
	dir := t.TempDir()
	cat := archTblCatalog(t, dir)
	at, err := cat.CreateArchiveTable("audit", archTblConfig())
	if err != nil {
		t.Fatal(err)
	}
	if aerr := at.Append(mustAd(t, archTblAd(1))); aerr != nil {
		t.Fatal(aerr)
	}
	if cerr := cat.Close(); cerr != nil {
		t.Fatal(cerr)
	}
	wrong := []KEK{{ID: "OTHER", Material: []byte("some-other-pool-key-material-entirely")}}
	for _, keys := range [][]KEK{wrong, nil} {
		err = ScanArchiveSegments(CatalogConfig{Dir: dir, PoolKeys: keys}, "audit",
			func(collections.SegmentInfo, *collections.SegmentRecord) error { return nil })
		if err == nil {
			t.Errorf("a scan with pool keys %v succeeded over a master none of them opens", keys)
		}
	}
	if _, err := ArchiveDir(CatalogConfig{Dir: dir}, "nosuch"); err == nil {
		t.Error("ArchiveDir of a missing archive succeeded")
	}
	if _, err := ArchiveDir(CatalogConfig{Dir: dir}, "../tables"); err == nil {
		t.Error("ArchiveDir of an invalid name succeeded")
	}
}
