package collections

import (
	"fmt"
	"math/rand"
	"sort"
	"strings"
	"testing"

	"github.com/PelicanPlatform/classad/classad"
	"github.com/PelicanPlatform/classad/collections/vm"
)

// The zone-ordered walks against the serial ones they shortcut. db's differential test compares the
// whole TopK with the old algorithm; these hold each walk to its own contract, which is also where a
// stop condition one segment too eager shows (the test hooks in topk_zoneorder.go).

// zoArchive builds an archive zoned on Ts whose sealed segments overlap, are disjoint, arrive out of
// order, tie heavily near the top and, for some, have no zone for Ts (an expression in one record),
// with an unsealed tail.
func zoArchive(t *testing.T, seed int64, columnar bool) *Archive {
	t.Helper()
	a, err := CreateArchive(ArchiveOptions{Dir: t.TempDir(), SegmentSize: 1 << 14,
		CategoricalAttrs: []string{"Grp"}, ValueAttrs: []string{"Ts"}, ZoneAttrs: []string{"Ts", "X"}})
	if err != nil {
		t.Fatal(err)
	}
	rng := rand.New(rand.NewSource(seed))
	n := 0
	add := func(ts int64, exprOK bool) {
		grp := fmt.Sprintf("g%d", rng.Intn(5))
		if rng.Intn(100) == 0 {
			grp = "rare"
		}
		tsLine := fmt.Sprintf("Ts = %d", ts)
		switch x := rng.Intn(100); {
		case x < 4:
			tsLine = ""
		case x < 7:
			tsLine = fmt.Sprintf("Ts = \"%d\"", ts)
		case exprOK && x < 10:
			tsLine = "Ts = Base + 0"
		}
		ad, perr := classad.ParseOld(fmt.Sprintf("Id = %d\nGrp = %q\nX = %d\nBase = %d\n%s", n, grp, rng.Intn(100), ts, tsLine))
		if perr != nil {
			t.Fatal(perr)
		}
		if aerr := a.Append(ad); aerr != nil {
			t.Fatal(aerr)
		}
		n++
	}
	for i := 0; i < 1500; i++ {
		add(int64(i/3)*2, false) // rising, disjoint segments
	}
	for i := 0; i < 800; i++ {
		add(int64(rng.Intn(1000)), true) // scattered, overlapping
	}
	for i := 0; i < 400; i++ {
		add(-500+int64(rng.Intn(100)), false) // old values appended late
	}
	for i := 0; i < 500; i++ {
		add(1100+int64(rng.Intn(3)), false) // heavy ties at the top
	}
	for i := 0; i < 50; i++ {
		add(int64(rng.Intn(1200)), true) // unsealed tail
	}
	if columnar && !a.BuildAndEnableSchemaScan(4096, 8) {
		t.Fatal("schema scan did not enable")
	}
	return a
}

func zoQuery(t *testing.T, expr string) *vm.Query {
	t.Helper()
	q, err := vm.Parse(expr)
	if err != nil {
		t.Fatal(err)
	}
	return q
}

// zoSerial projects q's matches in serial scan order and returns those with a numeric Ts.
func zoSerial(a *Archive, q *vm.Query, attrs []string) (rows [][]classad.Value) {
	for row := range a.QueryProject(q, attrs) {
		if v, err := row[0].NumberValue(); err != nil || v != v {
			continue
		}
		rows = append(rows, append([]classad.Value(nil), row...))
	}
	return rows
}

// checkCutoff compares TopKOrderCutoff with TopKOrderThreshold over every query, direction and k.
func checkCutoff(t *testing.T, a *Archive, exprs []string) (diffs []string, skipped int) {
	t.Helper()
	for _, expr := range exprs {
		var q *vm.Query
		if expr != "" {
			q = zoQuery(t, expr)
		}
		all := zoSerial(a, func() *vm.Query {
			if q == nil {
				return zoQuery(t, "true")
			}
			return q
		}(), []string{"Ts"})
		for _, desc := range []bool{true, false} {
			for _, k := range []int{1, 3, 20, len(all), len(all) + 1} {
				if k <= 0 {
					continue
				}
				oth, oseen, ook := a.TopKOrderThreshold(q, "Ts", desc, k, nil)
				var st ScanStats
				nth, nseen, nok := a.TopKOrderCutoff(q, "Ts", desc, k, &st)
				skipped += st.SegmentsOrderSkipped
				tag := fmt.Sprintf("%q desc=%v k=%d", expr, desc, k)
				switch {
				case ook && oseen > k:
					if !nok || nseen <= k || nth != oth {
						diffs = append(diffs, fmt.Sprintf("%s: cutoff %v seen %d ok %v, threshold %v seen %d", tag, nth, nseen, nok, oth, oseen))
					}
				case ook:
					if !nok || nseen != oseen {
						diffs = append(diffs, fmt.Sprintf("%s: seen %d ok %v, threshold seen %d", tag, nseen, nok, oseen))
					}
				}
				if st.SegmentsTotal != st.SegmentsPruned+st.SegmentsScanned+st.SegmentsOrderSkipped {
					diffs = append(diffs, fmt.Sprintf("%s: segment counts do not add up: %+v", tag, st))
				}
			}
		}
	}
	return diffs, skipped
}

// zoRow is a row of the walk with its scan position.
type zoRow struct {
	v   float64
	pos ScanPos
	row []classad.Value
}

// zoBetter orders rows as db's top-K does: by value, then earlier position.
func zoBetter(a, b zoRow, desc bool) bool {
	if a.v != b.v {
		if desc {
			return a.v > b.v
		}
		return a.v < b.v
	}
	return a.pos.Before(b.pos)
}

// zoWalkTopK is the best k of the zone-ordered walk, kept in a sorted slice, stopping where db does.
func zoWalkTopK(t *testing.T, a *Archive, q *vm.Query, attrs []string, desc bool, k int, st *ScanStats) [][]classad.Value {
	t.Helper()
	var best []zoRow
	ok := a.QueryProjectZoneOrdered(q, attrs, "Ts", desc, false, st,
		func(b ZoneBound) bool {
			if len(best) < k {
				return true
			}
			// A better bound, or the same one at an earlier position, can beat the worst kept.
			return zoBetter(zoRow{v: b.Bound, pos: b.First}, best[len(best)-1], desc)
		},
		func(pos ScanPos, row []classad.Value) bool {
			v, err := row[0].NumberValue()
			if err != nil || v != v {
				return true
			}
			r := zoRow{v: v, pos: pos, row: append([]classad.Value(nil), row...)}
			i := sort.Search(len(best), func(i int) bool { return zoBetter(r, best[i], desc) })
			best = append(best, zoRow{})
			copy(best[i+1:], best[i:])
			best[i] = r
			if len(best) > k {
				best = best[:k]
			}
			return true
		})
	if !ok {
		t.Fatal("the zone-ordered walk declined")
	}
	out := make([][]classad.Value, len(best))
	for i, r := range best {
		out[i] = r.row
	}
	return out
}

func zoRowsKey(rows [][]classad.Value) string {
	var b strings.Builder
	for _, r := range rows {
		for _, v := range r {
			b.WriteString(v.String())
			b.WriteByte('|')
		}
		b.WriteByte('\n')
	}
	return b.String()
}

// checkWalk compares the zone-ordered walk's best k with the serial projection's matches,
// stable-sorted by Ts, first k.
func checkWalk(t *testing.T, a *Archive, exprs []string) (diffs []string, skipped int) {
	t.Helper()
	attrs := []string{"Ts", "Id", "Grp"}
	for _, expr := range exprs {
		q := zoQuery(t, expr)
		all := zoSerial(a, q, attrs)
		for _, desc := range []bool{true, false} {
			ref := append([][]classad.Value(nil), all...)
			sort.SliceStable(ref, func(i, j int) bool {
				x, _ := ref[i][0].NumberValue()
				y, _ := ref[j][0].NumberValue()
				if desc {
					return x > y
				}
				return x < y
			})
			for _, k := range []int{1, 3, 20, len(all), len(all) + 1} {
				if k <= 0 {
					continue
				}
				var st ScanStats
				got := zoWalkTopK(t, a, q, attrs, desc, k, &st)
				skipped += st.SegmentsOrderSkipped
				want := ref
				if len(want) > k {
					want = want[:k]
				}
				if g, w := zoRowsKey(got), zoRowsKey(want); g != w {
					diffs = append(diffs, fmt.Sprintf("%q desc=%v k=%d:\n got  %q\n want %q", expr, desc, k, g, w))
				}
				if st.SegmentsTotal != st.SegmentsPruned+st.SegmentsScanned+st.SegmentsOrderSkipped {
					diffs = append(diffs, fmt.Sprintf("%q desc=%v k=%d: segment counts do not add up: %+v", expr, desc, k, st))
				}
			}
		}
	}
	return diffs, skipped
}

var (
	zoCutoffExprs = []string{"", "X < 50", "X == 7", "Ts >= 300", "Ts < 900 && X > 10"}
	zoWalkExprs   = []string{"true", `Grp == "g1"`, `Grp == "rare"`, `Grp == "g2" || Grp == "g3"`,
		`Grp == "g0" && Ts >= 300`, `strcmp(Grp, "g2") < 0`, "X < 50", `Grp == "none"`}
)

func reportDiffs(t *testing.T, diffs []string) {
	t.Helper()
	for i, d := range diffs {
		if i == 10 {
			t.Errorf("... and %d more", len(diffs)-10)
			return
		}
		t.Error(d)
	}
}

// TestTopKOrderCutoffMatchesThreshold: the zone-ordered cutoff finds TopKOrderThreshold's cutoff,
// and an exact count wherever that count is k or less.
func TestTopKOrderCutoffMatchesThreshold(t *testing.T) {
	for _, seed := range []int64{1, 2, 3} {
		a := zoArchive(t, seed, true)
		diffs, skipped := checkCutoff(t, a, zoCutoffExprs)
		reportDiffs(t, diffs)
		if skipped == 0 {
			t.Errorf("seed %d: the cutoff never stopped early; the comparison shows nothing about the stop", seed)
		}
	}
}

// TestQueryProjectZoneOrderedMatchesSerial: the zone-ordered walk's best k is the serial scan's,
// row for row, ties included.
func TestQueryProjectZoneOrderedMatchesSerial(t *testing.T) {
	for _, seed := range []int64{1, 2, 3} {
		for _, columnar := range []bool{false, true} {
			a := zoArchive(t, seed, columnar)
			diffs, skipped := checkWalk(t, a, zoWalkExprs)
			reportDiffs(t, diffs)
			if skipped == 0 {
				t.Errorf("seed %d: the walk never stopped early; the comparison shows nothing about the stop", seed)
			}
		}
	}
}

// TestZoneOrderStopOneEarlyIsCaught breaks each walk's stop condition -- stop one segment before it
// says to -- and requires the comparisons above to notice.
func TestZoneOrderStopOneEarlyIsCaught(t *testing.T) {
	a := zoArchive(t, 1, true)
	t.Run("cutoff", func(t *testing.T) {
		topKCutoffStopEarly = true
		defer func() { topKCutoffStopEarly = false }()
		if diffs, _ := checkCutoff(t, a, zoCutoffExprs); len(diffs) == 0 {
			t.Error("a cutoff that stops one segment early went unnoticed")
		} else {
			t.Logf("%d differences, e.g. %s", len(diffs), diffs[0])
		}
	})
	t.Run("walk", func(t *testing.T) {
		zoneOrderedStopEarly = true
		defer func() { zoneOrderedStopEarly = false }()
		if diffs, _ := checkWalk(t, a, zoWalkExprs); len(diffs) == 0 {
			t.Error("a walk that stops one segment early went unnoticed")
		} else {
			t.Logf("%d differences, e.g. %s", len(diffs), strings.SplitN(diffs[0], "\n", 2)[0])
		}
	})
}
