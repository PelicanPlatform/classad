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
