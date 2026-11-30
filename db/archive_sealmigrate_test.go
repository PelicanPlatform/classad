package db

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/PelicanPlatform/classad/collections"
)

// TestArchiveMaintainSealsWidenedAttr: an archive table whose policy is widened to seal Salary after
// its records were appended -- some recompressed under a dictionary trained from them, some
// columnarized -- holds no clear Salary anywhere under its directory once maintenance has run, and
// its reads still answer: every value for an entitled reader, none for one opening the files with
// no key.
func TestArchiveMaintainSealsWidenedAttr(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	cfg := CatalogConfig{Dir: root, PoolKeys: archTblPool, EncryptedAttrs: []string{"SecretNum"}}
	cat, err := OpenCatalogConfig(cfg)
	if err != nil {
		t.Fatal(err)
	}
	a, err := cat.CreateArchiveTable("history", archTblConfig())
	if err != nil {
		t.Fatal(err)
	}
	const n = 3 * archTblN
	appendRange := func(lo, hi int) {
		for i := lo; i < hi; i++ {
			// The pad gives the dictionary trainer repeated content to find in a fixture this small.
			if aerr := a.AppendOld(archTblAd(i) + fmt.Sprintf("\nPad = \"%0160d\"", i)); aerr != nil {
				t.Fatal(aerr)
			}
		}
	}
	appendRange(0, 2*archTblN)
	if _, err = a.RetrainDict(2000); err != nil {
		t.Fatal(err)
	}
	if !a.BuildAndEnableSchemaScan(2000, 8) {
		t.Fatal("no columnar schema derived")
	}
	appendRange(2*archTblN, n)
	if err = a.SetEncryptedAttrs([]string{"Salary", "SecretNum"}); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 50; i++ {
		a.Maintain(MaintainOptions{})
	}
	if err = a.Flush(); err != nil {
		t.Fatal(err)
	}

	adir := filepath.Join(root, archivesSubdir, "history")
	var raw []byte
	err = filepath.WalkDir(adir, func(p string, d os.DirEntry, err error) error {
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
	inFiles := 0
	for i := 0; i < n; i++ {
		if bytes.Contains(raw, []byte(archTblToken("SALARY", i))) {
			inFiles++
		}
	}
	if inFiles != 0 {
		t.Errorf("after maintenance %d of %d Salary values are in the clear in the archive's files", inFiles, n)
	}

	// The entitled read gets every value.
	seen := 0
	q, err := a.Query(`true`)
	if err != nil {
		t.Fatal(err)
	}
	for ad := range q {
		id, _ := ad.EvaluateAttrInt("ClusterId")
		if v, _ := ad.EvaluateAttrString("Salary"); v != archTblToken("SALARY", int(id)) {
			t.Fatalf("record %d: Salary = %q", id, v)
		}
		seen++
	}
	if seen != n {
		t.Fatalf("entitled read returned %d records, want %d", seen, n)
	}
	if err = cat.Close(); err != nil {
		t.Fatal(err)
	}

	// The files read with no key: a Salary stored in the clear, in a record or a column, reads as
	// the string it is.
	codec, err := collections.NewZSTDCodec(nil)
	if err != nil {
		t.Fatal(err)
	}
	keyless, err := collections.OpenArchive(collections.ArchiveOptions{Dir: adir, SegmentSize: 1 << 14, Codec: codec})
	if err != nil {
		t.Fatal(err)
	}
	defer keyless.Close()
	inClear, rows := 0, 0
	for vals := range keyless.QueryProject(mustVMQuery(t, `true`), []string{"Salary"}) {
		if vals[0].IsString() {
			inClear++
		}
		rows++
	}
	if rows != n {
		t.Fatalf("read %d records from the files with no key, want %d", rows, n)
	}
	if inClear != 0 {
		t.Errorf("%d of %d Salary values read from the files with no key", inClear, n)
	}
}
