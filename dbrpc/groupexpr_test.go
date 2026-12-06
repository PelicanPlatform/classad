package dbrpc

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/PelicanPlatform/classad/collections"
	"github.com/PelicanPlatform/classad/db"
)

// GROUP BY an expression over the wire (opAggregateGroupExpr, opArchiveAggregateGroupExpr).

// groupExprRecord is record i. Mem is an EXPRESSION over Cpus, so a group key reading it
// evaluates only if the server evaluates it in the record.
func groupExprRecord(i int) string {
	return fmt.Sprintf("ClusterId = %d\nOwner = %q\nCpus = %d\nMem = Cpus * 1024\n",
		i, []string{"alice", "bob"}[i%2], 1+i%4)
}

func groupMap(rows []AggRow) map[string]string {
	out := map[string]string{}
	for _, r := range rows {
		out[strings.Join(r.Group, "|")] = strings.Join(r.Values, ",")
	}
	return out
}

func TestGroupExprOverRPC(t *testing.T) {
	c, cleanup := catServerPair(t, ServeOptions{})
	defer cleanup()
	ctx := context.Background()
	if err := c.CreateArchiveTable(ctx, "history", db.ArchiveConfig{SegmentSize: 1 << 12}); err != nil {
		t.Fatal(err)
	}
	if err := c.CreateTable(ctx, "jobs"); err != nil {
		t.Fatal(err)
	}
	tx, err := c.BeginTable(ctx, "jobs")
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 40; i++ {
		if err = tx.NewClassAd(ctx, fmt.Sprint(i), groupExprRecord(i)); err != nil {
			t.Fatal(err)
		}
		if err = c.ArchiveAppend(ctx, "history", groupExprRecord(i)); err != nil {
			t.Fatal(err)
		}
	}
	if err = tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}

	// Owner raw, then Mem/1024 + 1 (Mem is an expression), then a bucketed expression.
	groups := []GroupCol{{Attr: "Owner"}, {Attr: "m", Expr: "Mem / 1024 + 1"}}
	aggs := []AggSpec{{Func: AggCount, Arg: "*"}}
	// alice is even i: Cpus 1 or 3; bob odd i: Cpus 2 or 4; 10 records each.
	want := map[string]string{`"alice"|2`: "10", `"alice"|4`: "10", `"bob"|3`: "10", `"bob"|5`: "10"}

	var stats collections.ScanStats
	for name, run := range map[string]func() ([]AggRow, error){
		"table": func() ([]AggRow, error) { return c.AggregateBucketedTable(ctx, "jobs", "true", groups, aggs) },
		"archive": func() ([]AggRow, error) {
			return c.ArchiveAggregateBucketed(ctx, "history", "true", groups, aggs)
		},
		"archive-stats": func() ([]AggRow, error) {
			return c.ArchiveAggregateStats(ctx, "history", "true", groups, aggs, &stats)
		},
	} {
		rows, runErr := run()
		if runErr != nil {
			t.Fatalf("%s: %v", name, runErr)
		}
		got := groupMap(rows)
		if fmt.Sprint(got) != fmt.Sprint(want) {
			t.Errorf("%s: groups %v, want %v", name, got, want)
		}
		for _, r := range rows {
			if len(r.GroupValues) != 2 || !r.GroupValues[1].IsInteger() {
				t.Errorf("%s: group values %v, want the expression's integer", name, r.GroupValues)
			}
		}
	}
	if stats.Tier != collections.TierScan || stats.RecordsVisited != 40 {
		t.Errorf("archive stats: tier %v visited %d, want the scan over 40 records", stats.Tier, stats.RecordsVisited)
	}

	// Bucketed: Cpus*100 floored to 250-wide buckets: 100 and 200 land in 0, 300 and 400 in 250.
	rows, err := c.AggregateBucketedTable(ctx, "jobs", "true",
		[]GroupCol{{Expr: "Cpus * 100", BucketWidth: 250}}, aggs)
	if err != nil {
		t.Fatal(err)
	}
	if got := groupMap(rows); fmt.Sprint(got) != fmt.Sprint(map[string]string{"0": "20", "250": "20"}) {
		t.Errorf("bucketed expression: %v", got)
	}
}

// TestGroupExprUnsupportedServer: a server without the opcodes refuses, and the client reports
// ErrGroupExprUnsupported -- never an answer grouped by Attr.
func TestGroupExprUnsupportedServer(t *testing.T) {
	c, cleanup := testPairOps(t, func(o op) bool {
		return o != opAggregateGroupExpr && o != opArchiveAggregateGroupExpr
	})
	defer cleanup()
	seedStatusMix(t, c)
	ctx := context.Background()
	groups := []GroupCol{{Attr: "Owner", Expr: "Cpus + 1"}}
	aggs := []AggSpec{{Func: AggCount, Arg: "*"}}

	if _, err := c.AggregateBucketed(ctx, "true", []GroupCol{{Attr: "Owner"}}, aggs); err != nil {
		t.Fatalf("a group by attribute must still reach the old server: %v", err)
	}
	for name, run := range map[string]func() ([]AggRow, error){
		"table":         func() ([]AggRow, error) { return c.AggregateBucketed(ctx, "true", groups, aggs) },
		"archive":       func() ([]AggRow, error) { return c.ArchiveAggregateBucketed(ctx, "history", "true", groups, aggs) },
		"archive-stats": func() ([]AggRow, error) { return c.ArchiveAggregateStats(ctx, "history", "true", groups, aggs, nil) },
	} {
		rows, err := run()
		if !errors.Is(err, ErrGroupExprUnsupported) {
			t.Errorf("%s: rows %v err %v, want ErrGroupExprUnsupported", name, rows, err)
		}
	}
}

// TestGroupExprRefusedWithoutTheFeature: a server that advertised its features without
// FeatGroupExpr is refused before a round trip.
func TestGroupExprRefusedWithoutTheFeature(t *testing.T) {
	var feats []Feature
	for _, f := range serverFeatures {
		if f != FeatGroupExpr {
			feats = append(feats, f)
		}
	}
	sent := false
	c, cleanup := testPairOps(t, func(o op) bool {
		if o == opAggregateGroupExpr || o == opArchiveAggregateGroupExpr {
			sent = true
		}
		return true
	})
	defer cleanup()
	WithPeerSessionAttrs(sessionAttrsFor(feats))(c)
	if c.Supports(FeatGroupExpr) != SupportNo {
		t.Fatal("the client does not read the advertisement as a no; the test proves nothing")
	}
	_, err := c.AggregateBucketed(context.Background(), "true",
		[]GroupCol{{Expr: "Cpus + 1"}}, []AggSpec{{Func: AggCount, Arg: "*"}})
	if !errors.Is(err, ErrGroupExprUnsupported) {
		t.Errorf("err = %v, want ErrGroupExprUnsupported", err)
	}
	if sent {
		t.Error("the request was sent to a server that said it cannot serve it")
	}
}

// TestGroupExprPrivateAttr: a group expression cannot read a private attribute for an
// unprivileged reader, scoped or not; its groups would leak the value.
func TestGroupExprPrivateAttr(t *testing.T) {
	c, cleanup := catServerPair(t, ServeOptions{})
	defer cleanup()
	ctx := context.Background()
	if err := c.CreateArchiveTable(ctx, "history", db.ArchiveConfig{}); err != nil {
		t.Fatal(err)
	}
	if err := c.CreateTable(ctx, "jobs"); err != nil {
		t.Fatal(err)
	}
	for _, expr := range []string{`_condor_privSecret == "x"`, `MY._condor_privSecret`, `size(_condor_privSecret)`} {
		g := []GroupCol{{Expr: expr}}
		aggs := []AggSpec{{Func: AggCount, Arg: "*"}}
		if _, err := c.AggregateBucketedTable(ctx, "jobs", "true", g, aggs); err == nil {
			t.Errorf("table: grouping by %s was not refused", expr)
		}
		if _, err := c.ArchiveAggregateBucketed(ctx, "history", "true", g, aggs); err == nil {
			t.Errorf("archive: grouping by %s was not refused", expr)
		}
	}
}

func TestGroupExprShape(t *testing.T) {
	got := groupShape([]GroupCol{{Attr: "Owner"}, {Expr: "RequestMemory + 1", BucketWidth: 60}})
	if got != "owner, (requestmemory + ?)/60" {
		t.Errorf("groupShape = %q", got)
	}
}

func TestGroupExprRefusedOnFramesWithoutIt(t *testing.T) {
	// INSERT ... SELECT carries a group expression on opInsertSelectExpr; a server without it
	// refuses rather than grouping by Attr.
	c, cleanup := testPairOps(t, func(o op) bool { return o != opInsertSelectExpr })
	defer cleanup()
	ctx := context.Background()
	g := []db.GroupCol{{Attr: "Owner", Expr: "Cpus + 1"}}
	if _, err := c.InsertSelect(ctx, "t2", DefaultTable, "true", g,
		[]db.AggSpec{{Func: AggCount, Arg: "*"}}, []string{"Owner", "n"}); !errors.Is(err, ErrAggExprUnsupported) {
		t.Errorf("InsertSelect: err = %v, want ErrAggExprUnsupported", err)
	}
	if err := refuseJoinAggSpec(db.JoinAggSpec{GroupCols: g}); err == nil {
		t.Error("a join aggregate with GroupCol.Expr was not refused")
	}
}
