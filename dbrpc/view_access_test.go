package dbrpc

import (
	"context"
	"testing"
	"time"

	"github.com/PelicanPlatform/classad/db"
)

func accessViewSpec(base string) db.ViewSpec {
	return db.ViewSpec{BaseTable: base, Groups: []db.ViewGroupCol{{Attr: "Owner"}},
		Metrics: []db.ViewMetric{{Func: db.ViewCount, Arg: "*", Alias: "n"}}, Cardinality: 100}
}

// TestTableAccessCreateViewNeedsBaseSelect: CREATE VIEW requires SELECT on the base table, so a
// session that may not read a table cannot summarize it into a view of its own.
func TestTableAccessCreateViewNeedsBaseSelect(t *testing.T) {
	f := newAccessFixture(t)
	c := f.serve(t, ServeOptions{TableAccess: f.rules.get})
	ctx := context.Background()
	wantNotReadable(t, "CreateView", c.CreateView(ctx, "hv", accessViewSpec("hidden")), "hidden")
	if _, ok := f.cat.View("hv"); ok {
		t.Fatal("a view over an unreadable table was created")
	}
	if err := c.CreateView(ctx, "pv", accessViewSpec("pub")); err != nil {
		t.Fatalf("CreateView over a readable table: %v", err)
	}
}

// TestTableAccessViewReadsCheckBase: a read through a view is decided against its base table as
// well as the view, so revoking SELECT on the base closes the view to that session too: query,
// aggregate and watch.
func TestTableAccessViewReadsCheckBase(t *testing.T) {
	f := newAccessFixture(t)
	if err := f.cat.CreateView("pv", accessViewSpec("pub")); err != nil {
		t.Fatal(err)
	}
	c := f.serve(t, ServeOptions{TableAccess: f.rules.get})
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	if _, err := c.QueryTable(ctx, "pv", "true", 0); err != nil {
		t.Fatalf("query through the view while the base is readable: %v", err)
	}
	f.rules.set("pub", TableAccess{Insert: true, Update: true, Delete: true})
	_, err := c.QueryTable(ctx, "pv", "true", 0)
	wantNotReadable(t, "Query through a view", err, "pub")
	_, err = c.AggregateTable(ctx, "pv", "true", nil, []AggSpec{{Func: AggCount, Arg: "*"}})
	wantNotReadable(t, "Aggregate through a view", err, "pub")
	msg, err := streamOutcome(c, func(rid uint64) []byte { return putBytes(putStr(req(rid, opWatch), "pv"), nil) })
	if err != nil {
		t.Fatal(err)
	}
	if want := notReadableMsg("pub", opWatch.String()); msg != want {
		t.Fatalf("Watch through a view: %q, want %q", msg, want)
	}
}

// TestTableAccessDeleteWhereNeedsSelect: DeleteWhere with a constraint reads the rows it tests,
// so it needs SELECT as well as DELETE; with no constraint it needs DELETE alone.
func TestTableAccessDeleteWhereNeedsSelect(t *testing.T) {
	f := newAccessFixture(t)
	c := f.serve(t, ServeOptions{TableAccess: f.rules.get})
	ctx := context.Background()
	_, err := c.DeleteWhereTable(ctx, "hidden", `Owner == "alice"`)
	wantNotReadable(t, "DeleteWhere with a constraint", err, "hidden")
	d, _ := f.cat.Table("hidden")
	if n := len(d.Keys()); n != 2 {
		t.Fatalf("a refused DeleteWhere removed rows: %d left", n)
	}
	for _, all := range []string{"true", " TRUE "} {
		if _, err := c.DeleteWhereTable(ctx, "hidden", all); err != nil {
			t.Fatalf("DeleteWhere %q with DELETE and no SELECT: %v", all, err)
		}
	}
	if n := len(d.Keys()); n != 0 {
		t.Fatalf("DeleteWhere true left %d rows", n)
	}
}
