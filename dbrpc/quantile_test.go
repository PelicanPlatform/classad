package dbrpc

import (
	"context"
	"errors"
	"fmt"
	"math"
	"testing"

	"github.com/PelicanPlatform/classad/db"
)

// The distribution aggregates over the wire: MEDIAN, PERCENTILE(x, p), APPROX_*, STDDEV.

func TestQuantilesOverRPC(t *testing.T) {
	c, cleanup := aggExprPair(t)
	defer cleanup()
	ctx := context.Background()
	// alice: Cpus 1 and 3, ten each; bob: 2 and 4. Mem = Cpus * 1024.
	aggs := []AggSpec{
		{Func: AggMedian, Arg: "Cpus"},
		{Func: AggPercentile, Expr: "Mem / 1024", Param: 0.25},
		{Func: AggPercentile, Arg: "Cpus", Param: 0.95},
		{Func: AggStddev, Arg: "Cpus"},
		{Func: AggApproxMedian, Arg: "Cpus"},
		{Func: AggApproxPercentile, Expr: "Cpus * 100", Param: 0},
	}
	sd := fmt.Sprint(math.Sqrt(20.0 / 19)) // ten 1s and ten 3s: variance 20/19
	want := map[string][]string{
		`"alice"`: {"2.0", "1", "3", sd, "3", "100"},
		`"bob"`:   {"3.0", "2", "4", sd, "4", "200"},
	}
	for name, run := range map[string]func() ([]AggRow, error){
		"table": func() ([]AggRow, error) { return c.AggregateTable(ctx, "jobs", "true", []string{"Owner"}, aggs) },
		"archive": func() ([]AggRow, error) {
			return c.ArchiveAggregate(ctx, "history", "true", []string{"Owner"}, aggs)
		},
	} {
		rows, err := run()
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		for _, r := range rows {
			w := want[r.Group[0]]
			for i := range aggs {
				var g, e float64
				fmt.Sscan(r.Values[i], &g)
				fmt.Sscan(w[i], &e)
				tol := 1e-12
				if aggs[i].Func == AggApproxMedian || aggs[i].Func == AggApproxPercentile {
					tol = db.ApproxQuantileRelErr
				}
				if math.Abs(g-e) > tol*math.Abs(e) {
					t.Errorf("%s %s agg %d = %s, want %s", name, r.Group[0], i, r.Values[i], w[i])
				}
			}
		}
	}
}

// TestQuantilesRefusedWithoutTheFeature: a server that advertised its features without
// FeatQuantiles -- one that knows the expression frames but not these functions -- is refused
// before a round trip.
func TestQuantilesRefusedWithoutTheFeature(t *testing.T) {
	var feats []Feature
	for _, f := range serverFeatures {
		if f != FeatQuantiles {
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
	ctx := context.Background()
	aggs := []AggSpec{{Func: AggMedian, Arg: "Cpus"}}
	if _, err := c.Aggregate(ctx, "true", nil, aggs); !errors.Is(err, ErrQuantileUnsupported) {
		t.Errorf("aggregate: err = %v, want ErrQuantileUnsupported", err)
	}
	if _, err := c.ArchiveAggregate(ctx, "history", "true", nil, aggs); !errors.Is(err, ErrQuantileUnsupported) {
		t.Errorf("archive: err = %v, want ErrQuantileUnsupported", err)
	}
	if sent {
		t.Error("the request was sent to a server that said it cannot serve it")
	}
}

// TestQuantileFrame: PERCENTILE's fraction crosses as the spec's one parameter, and a percentile
// without one, or a median with one, is refused.
func TestQuantileFrame(t *testing.T) {
	b := putAggSpecs(nil, []AggSpec{{Func: AggPercentile, Arg: "x", Param: 0.95}, {Func: AggMedian, Arg: "y"}}, aggSpecExpr)
	aggs, ok := readAggSpecs(&reader{b: b}, 1, func([]byte) {}, aggSpecExpr)
	if !ok || len(aggs) != 2 || aggs[0].Param != 0.95 || aggs[1].Param != 0 {
		t.Fatalf("read %+v ok=%v", aggs, ok)
	}
	for name, spec := range map[string][]byte{
		"percentile without its fraction": putU8(putStr(putStr(putStr(putStr(putU8(nil, byte(AggPercentile)), "x"), ""), ""), ""), 0),
		"median with a parameter":         putU64(putU8(putStr(putStr(putStr(putStr(putU8(nil, byte(AggMedian)), "x"), ""), ""), ""), 1), 0),
	} {
		var wrote []byte
		if _, ok := readAggSpecs(&reader{b: append(putI32(nil, 1), spec...)}, 1, func(b []byte) { wrote = b }, aggSpecExpr); ok {
			t.Errorf("%s: accepted", name)
		}
		if _, status, _, _ := respHeader(wrote); status != stErr {
			t.Errorf("%s: status %d, want an error", name, status)
		}
	}
}

// TestQuantileRefusedOnOlderFrames: the older frames have no field for PERCENTILE's fraction, so a
// distribution aggregate on one is refused rather than answered as PERCENTILE(x, 0).
func TestQuantileRefusedOnOlderFrames(t *testing.T) {
	for _, form := range []aggSpecForm{aggSpecFiltered, aggSpecNamed} {
		for _, f := range []AggFunc{AggMedian, AggPercentile, AggApproxMedian, AggApproxPercentile, AggStddev} {
			b := putAggSpecs(nil, []AggSpec{{Func: f, Arg: "x"}}, form)
			var wrote []byte
			if _, ok := readAggSpecs(&reader{b: b}, 1, func(w []byte) { wrote = w }, form); ok {
				t.Errorf("form %d accepted function %d", form, f)
				continue
			}
			if _, status, _, _ := respHeader(wrote); status != stErr {
				t.Errorf("form %d function %d: status %d, want an error", form, f, status)
			}
		}
	}
}
