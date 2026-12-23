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

// TestScanArchiveSegmentsUnprotectedMaster: an archive of a catalog with no pool keys has its master
// beside it in the clear, and a scan with no pool keys opens its sealed values with it, writing nothing.
func TestScanArchiveSegmentsUnprotectedMaster(t *testing.T) {
	dir := t.TempDir()
	ccfg := CatalogConfig{Dir: dir, EncryptedAttrs: []string{"Salary", "SecretNum"}}
	cat, err := OpenCatalogConfig(ccfg)
	if err != nil {
		t.Fatal(err)
	}
	at, err := cat.CreateArchiveTable("audit", archTblConfig())
	if err != nil {
		t.Fatal(err)
	}
	const n = 50
	for i := range n {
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
	if _, serr := os.Stat(filepath.Join(adir, unprotectedMasterFile)); serr != nil {
		t.Fatalf("fixture: no unprotected master: %v", serr)
	}

	before := dirState(t, dir)
	seen := map[int64]int{}
	err = ScanArchiveSegments(ccfg, "audit", func(seg collections.SegmentInfo, rec *collections.SegmentRecord) error {
		if rec == nil {
			if seg.Err != nil || seg.Damaged {
				t.Errorf("%s: err %v, damage %v", seg.Path, seg.Err, seg.Damage)
			}
			return nil
		}
		if rec.Err != nil {
			t.Errorf("%s at %d: %v", seg.Path, rec.Offset, rec.Err)
			return nil
		}
		id, _ := rec.Ad.EvaluateAttrInt("ClusterId")
		if salary, _ := rec.Ad.EvaluateAttrString("Salary"); salary != archTblToken("SALARY", int(id)) {
			t.Errorf("record %d: Salary %q, not the value written", id, salary)
		}
		seen[id]++
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if after := dirState(t, dir); after != before {
		t.Errorf("the scan changed the database:\nbefore\n%s\nafter\n%s", before, after)
	}
	for i := range n {
		if seen[int64(i)] != 1 {
			t.Errorf("record %d scanned %d times", i, seen[int64(i)])
		}
	}
}

// TestReadCrypto: what readCrypto recovers from a directory, and what it refuses, leaving the
// directory as it found it in every case.
func TestReadCrypto(t *testing.T) {
	cases := []struct {
		name    string
		setup   func(t *testing.T, dir string)
		keys    []KEK
		wantEnc bool
		wantErr bool
	}{
		{name: "no master, no keys", setup: func(*testing.T, string) {}},
		{name: "no master, keys", setup: func(*testing.T, string) {}, keys: archTblPool},
		{
			name: "unprotected master",
			setup: func(t *testing.T, dir string) {
				if _, err := loadOrMintUnprotectedMaster(dir); err != nil {
					t.Fatal(err)
				}
			},
			wantEnc: true,
		},
		{
			name: "unprotected master, keys",
			setup: func(t *testing.T, dir string) {
				if _, err := loadOrMintUnprotectedMaster(dir); err != nil {
					t.Fatal(err)
				}
			},
			keys:    archTblPool,
			wantErr: true,
		},
		{
			name: "undecodable unprotected master",
			setup: func(t *testing.T, dir string) {
				if err := os.WriteFile(filepath.Join(dir, unprotectedMasterFile), []byte("not base64!\n"), 0o600); err != nil {
					t.Fatal(err)
				}
			},
			wantErr: true,
		},
		{
			name: "empty unprotected master",
			setup: func(t *testing.T, dir string) {
				if err := os.WriteFile(filepath.Join(dir, unprotectedMasterFile), nil, 0o600); err != nil {
					t.Fatal(err)
				}
			},
			wantErr: true,
		},
		{
			name: "unreadable unprotected master",
			setup: func(t *testing.T, dir string) {
				if err := os.Mkdir(filepath.Join(dir, unprotectedMasterFile), 0o700); err != nil {
					t.Fatal(err)
				}
			},
			wantErr: true,
		},
		{
			name: "unparseable wrapped master",
			setup: func(t *testing.T, dir string) {
				if err := os.WriteFile(filepath.Join(dir, masterKeysFile), []byte("{"), 0o600); err != nil {
					t.Fatal(err)
				}
			},
			keys:    archTblPool,
			wantErr: true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			tc.setup(t, dir)
			before := dirState(t, dir)
			enc, err := readCrypto(dir, tc.keys)
			if (err != nil) != tc.wantErr {
				t.Fatalf("err = %v; want error %v", err, tc.wantErr)
			}
			if (enc != nil) != tc.wantEnc {
				t.Errorf("crypto = %v; want one %v", enc != nil, tc.wantEnc)
			}
			if enc.protected() {
				t.Error("an unprotected master reported as protected")
			}
			if after := dirState(t, dir); after != before {
				t.Errorf("readCrypto changed the directory:\nbefore\n%s\nafter\n%s", before, after)
			}
			// The daemon's own open refuses the same masters rather than minting over them.
			if tc.wantErr && tc.keys == nil {
				if _, err := loadOrMintUnprotectedMaster(dir); err == nil {
					t.Error("loadOrMintUnprotectedMaster accepted a master readCrypto refused")
				}
				if after := dirState(t, dir); after != before {
					t.Errorf("loadOrMintUnprotectedMaster replaced a master it refused:\nbefore\n%s\nafter\n%s", before, after)
				}
			}
		})
	}
}

// TestArchiveDirRefusals: ArchiveDir, and so ScanArchiveSegments, refuses anything that is not an
// archive table's directory, calling nothing.
func TestArchiveDirRefusals(t *testing.T) {
	dir := t.TempDir()
	for name, content := range map[string][]byte{"noconfig": nil, "badconfig": []byte("{")} {
		adir := filepath.Join(dir, archivesSubdir, name)
		if err := os.MkdirAll(adir, 0o750); err != nil {
			t.Fatal(err)
		}
		if content != nil {
			if err := os.WriteFile(filepath.Join(adir, archiveConfigFile), content, 0o644); err != nil {
				t.Fatal(err)
			}
		}
	}
	cases := []struct {
		cfg  CatalogConfig
		name string
	}{
		{CatalogConfig{}, "audit"},
		{CatalogConfig{Dir: dir}, "../tables"},
		{CatalogConfig{Dir: dir}, "nosuch"},
		{CatalogConfig{Dir: dir}, "noconfig"},
		{CatalogConfig{Dir: dir}, "badconfig"},
	}
	before := dirState(t, dir)
	for _, tc := range cases {
		if d, err := ArchiveDir(tc.cfg, tc.name); err == nil {
			t.Errorf("ArchiveDir(%q, %q) = %s; want an error", tc.cfg.Dir, tc.name, d)
		}
		err := ScanArchiveSegments(tc.cfg, tc.name, func(collections.SegmentInfo, *collections.SegmentRecord) error {
			t.Errorf("ScanArchiveSegments(%q, %q) called fn", tc.cfg.Dir, tc.name)
			return nil
		})
		if err == nil {
			t.Errorf("ScanArchiveSegments(%q, %q) succeeded", tc.cfg.Dir, tc.name)
		}
	}
	if after := dirState(t, dir); after != before {
		t.Errorf("a refusal changed the directory:\nbefore\n%s\nafter\n%s", before, after)
	}
}
