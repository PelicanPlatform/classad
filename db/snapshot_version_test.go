package db

import (
	"bytes"
	"strings"
	"testing"

	"github.com/PelicanPlatform/classad/classad"
)

// TestSnapshotWriteVersionPin: a catalog pinned to version 1 writes version-1 table snapshots --
// through Catalog.Snapshot and a table's own Snapshot alike, for tables opened before and after the
// pin -- which this build still restores; unpinned, it writes version 2 again.
func TestSnapshotWriteVersionPin(t *testing.T) {
	cat, err := OpenCatalog("")
	if err != nil {
		t.Fatal(err)
	}
	defer cat.Close()
	before, err := cat.CreateTable("before")
	if err != nil {
		t.Fatal(err)
	}
	ad := classad.New()
	ad.InsertAttrString("Owner", "alice")
	if err = before.Put("1.0", ad); err != nil {
		t.Fatal(err)
	}
	if err = cat.SetSnapshotWriteVersion(SnapshotFormatV1); err != nil {
		t.Fatal(err)
	}
	after, err := cat.CreateTable("after")
	if err != nil {
		t.Fatal(err)
	}
	if err = after.Put("2.0", ad); err != nil {
		t.Fatal(err)
	}
	formats := func(b []byte) (v1, v2 int) {
		return bytes.Count(b, snapMagicV1), bytes.Count(b, snapMagic)
	}
	var catBuf bytes.Buffer
	if err = cat.Snapshot(&catBuf); err != nil {
		t.Fatal(err)
	}
	if v1, v2 := formats(catBuf.Bytes()); v1 != 2 || v2 != 0 {
		t.Errorf("pinned catalog snapshot holds %d version-1 and %d version-2 tables, want 2 and 0", v1, v2)
	}
	for _, d := range []*DB{before, after} {
		var b bytes.Buffer
		if err = d.Snapshot(&b); err != nil {
			t.Fatal(err)
		}
		if !bytes.HasPrefix(b.Bytes(), snapMagicV1) {
			t.Errorf("a table of a pinned catalog wrote %q", b.Bytes()[:8])
		}
	}
	dst, err := OpenCatalog("")
	if err != nil {
		t.Fatal(err)
	}
	defer dst.Close()
	if err = dst.Restore(bytes.NewReader(catBuf.Bytes())); err != nil {
		t.Fatalf("restoring a pinned catalog snapshot: %v", err)
	}
	if d, ok := dst.Table("after"); !ok {
		t.Error("no table after restore")
	} else if got, ok := d.LookupClassAd("2.0"); !ok {
		t.Error("no ad after restore")
	} else if o, _ := got.EvaluateAttrString("Owner"); o != "alice" {
		t.Errorf("Owner = %q", o)
	}

	if err = cat.SetSnapshotWriteVersion(0); err != nil {
		t.Fatal(err)
	}
	catBuf.Reset()
	if err = cat.Snapshot(&catBuf); err != nil {
		t.Fatal(err)
	}
	if v1, v2 := formats(catBuf.Bytes()); v1 != 0 || v2 != 2 {
		t.Errorf("unpinned catalog snapshot holds %d version-1 and %d version-2 tables, want 0 and 2", v1, v2)
	}
	if err = cat.SetSnapshotWriteVersion(3); err == nil {
		t.Error("a format this build cannot write was accepted")
	}

	// A DB opened on its own has its own setting.
	solo, err := Open("")
	if err != nil {
		t.Fatal(err)
	}
	defer solo.Close()
	if err = solo.SetSnapshotWriteVersion(SnapshotFormatV1); err != nil {
		t.Fatal(err)
	}
	var b bytes.Buffer
	if err = solo.Snapshot(&b); err != nil {
		t.Fatal(err)
	}
	if !bytes.HasPrefix(b.Bytes(), snapMagicV1) {
		t.Errorf("a pinned DB wrote %q", b.Bytes()[:8])
	}
}

// TestSnapshotNewerFormatRefused: a snapshot in a format newer than this build reads is refused as
// that, not as "not a snapshot", and leaves the store as it was.
func TestSnapshotNewerFormatRefused(t *testing.T) {
	d, err := Open("")
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	ad := classad.New()
	ad.InsertAttr("A", 1)
	if err = d.Put("keep", ad); err != nil {
		t.Fatal(err)
	}
	var b bytes.Buffer
	if err = d.Snapshot(&b); err != nil {
		t.Fatal(err)
	}
	newer := append([]byte(nil), b.Bytes()...)
	newer[len(snapMagicPrefix)] = '3'
	err = d.Restore(bytes.NewReader(newer))
	if err == nil || !strings.Contains(err.Error(), "newer than this build supports") {
		t.Fatalf("restoring format 3 = %v, want a newer-format refusal", err)
	}
	if _, ok := d.LookupClassAd("keep"); !ok {
		t.Error("a refused restore changed the store")
	}
	if err = d.Restore(bytes.NewReader([]byte("NOTASNAPSHOT"))); err == nil || !strings.Contains(err.Error(), "bad magic") {
		t.Errorf("restoring garbage = %v, want bad magic", err)
	}
}
