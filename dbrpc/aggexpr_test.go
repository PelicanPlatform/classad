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

// An expression as an aggregate's argument over the wire (opAggregateExpr, opArchiveAggregateExpr,
// opInsertSelectExpr).

func aggExprPair(t *testing.T) (*Client, func()) {
	t.Helper()
	c, cleanup := catServerPair(t, ServeOptions{})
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
	return c, cleanup
}

func TestAggExprOverRPC(t *testing.T) {
	c, cleanup := aggExprPair(t)
	defer cleanup()
	ctx := context.Background()
	// alice: even i, Cpus 1 or 3 (10 each); bob: odd i, Cpus 2 or 4. Mem = Cpus * 1024, an
	// expression, so Cpus * Mem / 1024 is Cpus squared: alice 10*(1+9) = 100, bob 10*(4+16) = 200.
	groups := []GroupCol{{Attr: "Owner"}}
	aggs := []AggSpec{
		{Func: AggSum, Expr: "Cpus * Mem / 1024"},
		{Func: AggCount, Arg: "*", Filter: "Cpus * 2 > 4"},
		{Func: AggMax, Arg: "Cpus"},
	}
	want := map[string]string{`"alice"`: "100,10,3", `"bob"`: "200,10,4"}
	var stats collections.ScanStats
	for name, run := range map[string]func() ([]AggRow, error){
		"table":    func() ([]AggRow, error) { return c.AggregateTable(ctx, "jobs", "true", []string{"Owner"}, aggs) },
		"bucketed": func() ([]AggRow, error) { return c.AggregateBucketedTable(ctx, "jobs", "true", groups, aggs) },
		"archive":  func() ([]AggRow, error) { return c.ArchiveAggregateBucketed(ctx, "history", "true", groups, aggs) },
		"archive-stats": func() ([]AggRow, error) {
			return c.ArchiveAggregateStats(ctx, "history", "true", groups, aggs, &stats)
		},
	} {
		rows, err := run()
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if got := groupMap(rows); fmt.Sprint(got) != fmt.Sprint(want) {
			t.Errorf("%s: %v, want %v", name, got, want)
		}
	}
	if stats.Tier == collections.TierUnreported {
		t.Error("archive stats: no tier reported")
	}

	// INSERT ... SELECT with an expression key (the primary key) and an expression argument.
	if err := c.CreateTable(ctx, "rollup"); err != nil {
		t.Fatal(err)
	}
	if err := c.SetPrimaryKey(ctx, "rollup", []string{"Size"}); err != nil {
		t.Fatal(err)
	}
	n, err := c.InsertSelect(ctx, "rollup", "history", "true",
		[]db.GroupCol{{Attr: "Size", Expr: `Cpus > 2 ? "big" : "small"`}},
		[]db.AggSpec{{Func: AggSum, Expr: "Cpus * 10"}}, []string{"Size", "Total"})
	if err != nil {
		t.Fatal(err)
	}
	if n != 2 {
		t.Fatalf("wrote %d rows, want 2", n)
	}
	rows, err := c.AggregateTable(ctx, "rollup", "true", []string{"Size"}, []AggSpec{{Func: AggSum, Arg: "Total"}})
	if err != nil {
		t.Fatal(err)
	}
	// small: Cpus 1 and 2, 10 each: 300; big: 3 and 4: 700.
	if got := groupMap(rows); fmt.Sprint(got) != fmt.Sprint(map[string]string{`"big"`: "700", `"small"`: "300"}) {
		t.Errorf("rollup rows %v", got)
	}
}

// TestAggExprUnsupportedServer: a server without the opcodes refuses, and the client reports
// ErrAggExprUnsupported -- never an answer aggregating Arg.
func TestAggExprUnsupportedServer(t *testing.T) {
	c, cleanup := testPairOps(t, func(o op) bool {
		return o != opAggregateExpr && o != opArchiveAggregateExpr && o != opInsertSelectExpr
	})
	defer cleanup()
	seedStatusMix(t, c)
	ctx := context.Background()
	aggs := []AggSpec{{Func: AggSum, Arg: "Cpus", Expr: "Cpus * 2"}}
	groups := []GroupCol{{Attr: "Owner"}}
	for name, run := range map[string]func() error{
		"table": func() error { _, err := c.Aggregate(ctx, "true", []string{"Owner"}, aggs); return err },
		"bucketed": func() error {
			_, err := c.AggregateBucketed(ctx, "true", groups, aggs)
			return err
		},
		"archive": func() error {
			_, err := c.ArchiveAggregateBucketed(ctx, "history", "true", groups, aggs)
			return err
		},
		"archive-stats": func() error {
			_, err := c.ArchiveAggregateStats(ctx, "history", "true", groups, aggs, nil)
			return err
		},
		"insert-select": func() error {
			_, err := c.InsertSelect(ctx, "t2", DefaultTable, "true", groups, aggs, []string{"Owner", "n"})
			return err
		},
	} {
		if err := run(); !errors.Is(err, ErrAggExprUnsupported) {
			t.Errorf("%s: err %v, want ErrAggExprUnsupported", name, err)
		}
	}
}

// TestAggExprRefusedWithoutTheFeature: a server that advertised its features without FeatAggExpr is
// refused before a round trip.
func TestAggExprRefusedWithoutTheFeature(t *testing.T) {
	var feats []Feature
	for _, f := range serverFeatures {
		if f != FeatAggExpr {
			feats = append(feats, f)
		}
	}
	sent := false
	c, cleanup := testPairOps(t, func(o op) bool {
		if o == opAggregateExpr || o == opArchiveAggregateExpr || o == opInsertSelectExpr {
			sent = true
		}
		return true
	})
	defer cleanup()
	WithPeerSessionAttrs(sessionAttrsFor(feats))(c)
	if c.Supports(FeatAggExpr) != SupportNo {
		t.Fatal("the client does not read the advertisement as a no; the test proves nothing")
	}
	ctx := context.Background()
	aggs := []AggSpec{{Func: AggSum, Expr: "Cpus + 1"}}
	if _, err := c.AggregateBucketed(ctx, "true", nil, aggs); !errors.Is(err, ErrAggExprUnsupported) {
		t.Errorf("aggregate: err = %v, want ErrAggExprUnsupported", err)
	}
	if _, err := c.ArchiveAggregateBucketed(ctx, "history", "true", nil, aggs); !errors.Is(err, ErrAggExprUnsupported) {
		t.Errorf("archive: err = %v, want ErrAggExprUnsupported", err)
	}
	if _, err := c.InsertSelect(ctx, "t2", DefaultTable, "true", []db.GroupCol{{Attr: "Owner"}}, aggs,
		[]string{"Owner", "n"}); !errors.Is(err, ErrAggExprUnsupported) {
		t.Errorf("insert-select: err = %v, want ErrAggExprUnsupported", err)
	}
	if sent {
		t.Error("the request was sent to a server that said it cannot serve it")
	}
}

// TestAggExprPrivateAttr: an argument expression cannot read a private attribute for an
// unprivileged reader; its sum would leak the value.
func TestAggExprPrivateAttr(t *testing.T) {
	c, cleanup := aggExprPair(t)
	defer cleanup()
	ctx := context.Background()
	for _, expr := range []string{`size(_condor_privSecret)`, `MY._condor_privSecret`} {
		aggs := []AggSpec{{Func: AggSum, Expr: expr}}
		if _, err := c.AggregateBucketedTable(ctx, "jobs", "true", nil, aggs); err == nil {
			t.Errorf("table: aggregating %s was not refused", expr)
		}
		if _, err := c.ArchiveAggregateBucketed(ctx, "history", "true", nil, aggs); err == nil {
			t.Errorf("archive: aggregating %s was not refused", expr)
		}
	}
}

// TestAggExprFrameRefusals: the expression frame refuses parameters and an unknown function rather
// than answering them undefined, as the older frames do.
func TestAggExprFrameRefusals(t *testing.T) {
	for name, spec := range map[string][]byte{
		"param":    putU8(putStr(putStr(putStr(putStr(putU8(nil, byte(AggSum)), "x"), ""), ""), "x+1"), 1),
		"function": putU8(putStr(putStr(putStr(putStr(putU8(nil, 200), "x"), ""), ""), "x+1"), 0),
	} {
		var wrote []byte
		r := &reader{b: append(putI32(nil, 1), spec...)}
		if _, ok := readAggSpecs(r, 1, func(b []byte) { wrote = b }, aggSpecExpr); ok {
			t.Errorf("%s: accepted", name)
		}
		_, status, _, _ := respHeader(wrote)
		if status != stErr {
			t.Errorf("%s: status %d, want an error naming the refusal", name, status)
		}
	}
	// And a well-formed spec reads its expression.
	r := &reader{b: append(putI32(nil, 1), putU8(putStr(putStr(putStr(putStr(putU8(nil, byte(AggSum)), "x"), ""), ""), "x+1"), 0)...)}
	aggs, ok := readAggSpecs(r, 1, func([]byte) {}, aggSpecExpr)
	if !ok || len(aggs) != 1 || aggs[0].Expr != "x+1" {
		t.Errorf("read %+v ok=%v", aggs, ok)
	}
}

func TestAggExprTrailerAndShape(t *testing.T) {
	in := collections.ScanStats{Tier: collections.TierVector, ExprBlocksVector: 7, ExprBlocksRecord: 2,
		ExprRecordExceptions: 3, ExprRowRecords: 11}
	out := readScanStats(&reader{b: putScanStats(nil, in)})
	if out.Tier != in.Tier || out.ExprBlocksVector != 7 || out.ExprBlocksRecord != 2 ||
		out.ExprRecordExceptions != 3 || out.ExprRowRecords != 11 {
		t.Errorf("trailer round trip: %+v", out)
	}
	// A trailer from a server that predates the counts leaves them zero.
	short := putScanStats(nil, in)
	short = short[:len(short)-16]
	if old := readScanStats(&reader{b: short}); old.ExprBlocksVector != 0 || old.Tier != in.Tier {
		t.Errorf("short trailer: %+v", old)
	}
	if got := aggShape([]AggSpec{{Func: AggSum, Expr: "Cpus * 2"}}); !strings.Contains(got, "cpus * ?") {
		t.Errorf("aggShape = %q", got)
	}
}

// TestAggExprFrameRefusesList: a list-valued aggregate needs a bound this frame has no field for.
func TestAggExprFrameRefusesList(t *testing.T) {
	spec := putU8(putStr(putStr(putStr(putStr(putU8(nil, byte(db.AggList)), "x"), ""), ""), ""), 0)
	var wrote []byte
	if _, ok := readAggSpecs(&reader{b: append(putI32(nil, 1), spec...)}, 1, func(b []byte) { wrote = b }, aggSpecExpr); ok {
		t.Fatal("the expression frame accepted LIST")
	}
	if _, status, _, _ := respHeader(wrote); status != stErr {
		t.Errorf("status %d, want an error", status)
	}
}

// TestAggScopedPrivateName: a name spelled as a scoped reference to a private attribute is refused
// for an unprivileged reader, as an argument and as a group column.
func TestAggScopedPrivateName(t *testing.T) {
	c, cleanup := aggExprPair(t)
	defer cleanup()
	ctx := context.Background()
	for name, run := range map[string]func() error{
		"arg": func() error {
			_, err := c.ArchiveAggregate(ctx, "history", "true", nil, []AggSpec{{Func: AggCountDistinct, Arg: "MY._condor_privSecret"}})
			return err
		},
		"group": func() error {
			_, err := c.ArchiveAggregate(ctx, "history", "true", []string{"MY._condor_privSecret"}, []AggSpec{{Func: AggCount, Arg: "*"}})
			return err
		},
		"table arg": func() error {
			_, err := c.AggregateTable(ctx, "jobs", "true", nil, []AggSpec{{Func: AggMax, Arg: "TARGET._condor_privSecret"}})
			return err
		},
	} {
		if err := run(); err == nil || !strings.Contains(err.Error(), "private") {
			t.Errorf("%s: err %v, want a refusal naming the private attribute", name, err)
		}
	}
}
