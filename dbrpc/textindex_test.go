package dbrpc

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/PelicanPlatform/classad/db"
)

func textRecord(i int) string {
	reasons := []string{
		"Job has gone over memory limit of 2048 megabytes.",
		"disk quota exceeded",
		"Transfer input files failure: connection refused",
	}
	owners := []string{"alice", "bob"}
	s := fmt.Sprintf("ClusterId = %d\nHoldReason = %q\nCmd = \"/home/%s/run.sh\"\nArgs = \"--input data_%d.csv\"",
		i, reasons[i%len(reasons)], owners[i%len(owners)], i%5)
	if i%4 == 0 {
		s += "\nClaimId = \"secretword\""
	}
	return s
}

// TestTextIndexOverRPC configures text indexes through the admin actions on a mutable table and an
// archive, and checks queries through textMatch and textMatchAll come back right, the diagnostics
// list the indexes, and a drop removes them.
func TestTextIndexOverRPC(t *testing.T) {
	c, cleanup := catServerPair(t, ServeOptions{Privileged: true})
	defer cleanup()
	ctx := context.Background()
	if err := c.CreateTable(ctx, "jobs"); err != nil {
		t.Fatal(err)
	}
	if err := c.CreateArchiveTable(ctx, "history", db.ArchiveConfig{SegmentSize: 1 << 12}); err != nil {
		t.Fatal(err)
	}
	tx, err := c.BeginTable(ctx, "jobs")
	if err != nil {
		t.Fatal(err)
	}
	const n = 60
	for i := 0; i < n; i++ {
		if err = tx.NewClassAd(ctx, fmt.Sprint(i), textRecord(i)); err != nil {
			t.Fatal(err)
		}
		if err = c.ArchiveAppend(ctx, "history", textRecord(i)); err != nil {
			t.Fatal(err)
		}
	}
	if err = tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	for _, table := range []string{"jobs", "history"} {
		for _, args := range [][]string{{"HoldReason"}, {"Cmd", "Args"}, {"*"}} {
			msg, err := c.AdminTable(ctx, table, "index.add.text", args...)
			if err != nil || !strings.Contains(msg, "changed") {
				t.Fatalf("%s: index.add.text %v = %q, %v", table, args, msg, err)
			}
		}
		if _, err := c.AdminTable(ctx, table, "index.add.text", "*", "Cmd"); err == nil {
			t.Errorf("%s: index.add.text accepted * mixed with an attribute", table)
		}
		if _, err := c.AdminTable(ctx, table, "index.add.text"); err == nil {
			t.Errorf("%s: index.add.text accepted no attributes", table)
		}
		d, err := c.DiagnosticsTable(ctx, table)
		if err != nil {
			t.Fatal(err)
		}
		if len(d.TextIndexes) != 3 {
			t.Errorf("%s: diagnostics text indexes = %v", table, d.TextIndexes)
		}
	}
	queries := []struct {
		expr string
		want int
	}{
		{`textMatch(HoldReason, "memory")`, n / 3},
		{`textMatch(HoldReason, "mem* limit")`, n / 3},
		{`textMatch({Cmd, Args}, "alice data_0")`, n / 10},
		{`textMatchAll("refused bob")`, n / 6},
		{`textMatchAll("secretword")`, 0},
		{`textMatch(HoldReason, "quota") && ClusterId < 30`, 10},
	}
	run := func(table, expr string) int {
		var rows []string
		var err error
		if table == "history" {
			rows, err = c.ArchiveQuery(ctx, table, expr, 0)
		} else {
			rows, err = c.QueryTable(ctx, table, expr, 0)
		}
		if err != nil {
			t.Fatalf("%s: %s: %v", table, expr, err)
		}
		return len(rows)
	}
	for _, table := range []string{"jobs", "history"} {
		for _, q := range queries {
			if got := run(table, q.expr); got != q.want {
				t.Errorf("%s: %s = %d rows, want %d", table, q.expr, got, q.want)
			}
		}
		msg, err := c.AdminTable(ctx, table, "index.drop.text", "args", "CMD")
		if err != nil || !strings.Contains(msg, "changed") {
			t.Errorf("%s: index.drop.text = %q, %v", table, msg, err)
		}
		d, err := c.DiagnosticsTable(ctx, table)
		if err != nil {
			t.Fatal(err)
		}
		if len(d.TextIndexes) != 2 {
			t.Errorf("%s: after drop, text indexes = %v", table, d.TextIndexes)
		}
		// Still right without the index: it scans.
		if got := run(table, `textMatch({Cmd, Args}, "alice data_0")`); got != n/10 {
			t.Errorf("%s: after drop, %d rows", table, got)
		}
	}
}

// TestArchiveTextIndexPersists checks an archive's runtime text index comes back after a reopen.
func TestArchiveTextIndexPersists(t *testing.T) {
	dir := t.TempDir()
	cat, err := db.OpenCatalog(dir)
	if err != nil {
		t.Fatal(err)
	}
	a, err := cat.CreateArchiveTable("history", db.ArchiveConfig{SegmentSize: 1 << 12})
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 40; i++ {
		if err = a.AppendOld(textRecord(i)); err != nil {
			t.Fatal(err)
		}
	}
	if _, err = archiveAdmin(a, "index.add.text", []string{"*"}, db.MaintainOptions{}); err != nil {
		t.Fatal(err)
	}
	cat.Close()
	cat, err = db.OpenCatalog(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer cat.Close()
	a, ok := cat.ArchiveTable("history")
	if !ok {
		t.Fatal("archive missing after reopen")
	}
	if got := a.TextIndexes(); len(got) != 1 || got[0][0] != "*" {
		t.Errorf("text indexes after reopen = %v", got)
	}
}
