package db

import (
	"testing"
)

// TestTextIndexPersists checks a runtime text index on a mutable table survives a restart and
// still answers textMatch, and that the private-attribute gate does not treat textMatchAll as a
// dynamic reference: it reads no private attribute.
func TestTextIndexPersists(t *testing.T) {
	dir := t.TempDir()
	d, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	tx := d.Begin()
	if !tx.NewClassAdOld("1", `HoldReason = "memory limit exceeded"`) || !tx.NewClassAdOld("2", `HoldReason = "disk quota"`) {
		t.Fatal("NewClassAdOld refused a record")
	}
	if err = tx.Commit(); err != nil {
		t.Fatal(err)
	}
	changed, err := d.AddTextIndex([]string{"HoldReason"})
	if !changed || err != nil {
		t.Fatalf("AddTextIndex = %v, %v", changed, err)
	}
	d.Reindex()
	d.Close()

	d, err = Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	if got := d.TextIndexes(); len(got) != 1 || got[0][0] != "HoldReason" {
		t.Fatalf("text indexes after reopen = %v", got)
	}
	rows, err := d.Query(`textMatch(HoldReason, "memory")`)
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for range rows {
		n++
	}
	if n != 1 {
		t.Errorf("textMatch after reopen = %d rows, want 1", n)
	}
	if _, dynamic := ConstraintRefs(`textMatchAll("x")`); dynamic {
		t.Error("textMatchAll reported as a dynamic reference")
	}
}

// TestArchiveTableTextIndex covers the archive table's add, list and drop, and their persistence.
func TestArchiveTableTextIndex(t *testing.T) {
	dir := t.TempDir()
	cat, err := OpenCatalog(dir)
	if err != nil {
		t.Fatal(err)
	}
	a, err := cat.CreateArchiveTable("history", ArchiveConfig{SegmentSize: 4096})
	if err != nil {
		t.Fatal(err)
	}
	if err = a.AppendOld(`HoldReason = "disk quota"`); err != nil {
		t.Fatal(err)
	}
	if changed, aerr := a.AddTextIndex([]string{"HoldReason"}); !changed || aerr != nil {
		t.Fatalf("AddTextIndex = %v, %v", changed, aerr)
	}
	if changed, aerr := a.AddTextIndex([]string{"Cmd", "Args"}); !changed || aerr != nil {
		t.Fatalf("AddTextIndex = %v, %v", changed, aerr)
	}
	if !a.DropTextIndex([]string{"Args", "Cmd"}) || a.DropTextIndex([]string{"Args", "Cmd"}) {
		t.Error("DropTextIndex did not drop exactly once")
	}
	cat.Close()
	cat, err = OpenCatalog(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer cat.Close()
	a, ok := cat.ArchiveTable("history")
	if !ok {
		t.Fatal("archive missing after reopen")
	}
	if got := a.TextIndexes(); len(got) != 1 || got[0][0] != "HoldReason" {
		t.Errorf("text indexes after reopen = %v", got)
	}

	d, err := Open("")
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	if _, aerr := d.AddTextIndex([]string{"*"}); aerr != nil {
		t.Fatal(aerr)
	}
	if !d.DropTextIndex([]string{"*"}) || d.DropTextIndex([]string{"*"}) {
		t.Error("DB.DropTextIndex did not drop exactly once")
	}
}
