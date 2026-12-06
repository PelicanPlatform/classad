package collections

import (
	"fmt"
	"sort"
	"strings"
	"testing"

	"github.com/PelicanPlatform/classad/classad"
	"github.com/PelicanPlatform/classad/collections/vm"
)

// EvalExprRows held to the reference: each row equals the expression evaluated over the record as
// the projected scan projects it, under the reader's entitlement, with the provenance counts saying
// which way each block went.

func exprRowsRefProject(t *testing.T, a *Archive, cons string, exprs []string, redact bool) []string {
	q, _ := vm.Parse(cons)
	var attrs []string
	seen := map[string]bool{}
	for _, e := range exprs {
		vq, _ := vm.Parse(e)
		for _, n := range vq.ReadAttrs() {
			if !seen[strings.ToLower(n)] {
				seen[strings.ToLower(n)] = true
				attrs = append(attrs, n)
			}
		}
	}
	proj := a.QueryProject
	if redact {
		proj = a.QueryProjectRedacted
	}
	var out []string
	for vals := range proj(q, attrs) {
		scope := classad.New()
		for i, n := range attrs {
			scope.InsertValue(n, vals[i])
		}
		var p []string
		for _, e := range exprs {
			ex, _ := classad.ParseExpr(e)
			v := ex.Eval(scope)
			p = append(p, fmt.Sprintf("%v:%s", v.Type(), v.String()))
		}
		out = append(out, strings.Join(p, ","))
	}
	sort.Strings(out)
	return out
}

func exprRowsVec(a *Archive, cons string, exprs []string, redact bool, st *ScanStats) ([]string, bool) {
	q, _ := vm.Parse(cons)
	var out []string
	ok := a.EvalExprRows(q, exprs, redact, st, func(r []classad.Value) bool {
		var p []string
		for _, v := range r {
			p = append(p, fmt.Sprintf("%v:%s", v.Type(), v.String()))
		}
		out = append(out, strings.Join(p, ","))
		return true
	})
	sort.Strings(out)
	return out, ok
}

func TestEvalExprRowsEncrypted(t *testing.T) {
	cases := []struct {
		cons  string
		exprs []string
	}{
		{"true", []string{"Salary", "Owner"}},
		{"true", []string{"SecretNum + 1"}},
		{"true", []string{"SecretNum > 7100", "Owner"}},
		{"true", []string{"size(Salary)"}},
		{"SecretNum > 7100", []string{"Owner"}},
		{"true", []string{"isUndefined(SecretNum)"}},
		{"Owner == \"u1\"", []string{"SecretNum ?: 0"}},
	}
	for _, s := range archEncShapes {
		t.Run(s.name, func(t *testing.T) {
			a, _ := archEncFixture(t, s)
			for _, tc := range cases {
				for _, redact := range []bool{false, true} {
					var st ScanStats
					got, ok := exprRowsVec(a, tc.cons, tc.exprs, redact, &st)
					t.Logf("redact=%v %q %v served=%v vb=%d rb=%d exc=%d", redact, tc.cons, tc.exprs, ok, st.ExprBlocksVector, st.ExprBlocksRecord, st.ExprRecordExceptions)
					if !ok {
						continue
					}
					want := exprRowsRefProject(t, a, tc.cons, tc.exprs, redact)
					if strings.Join(got, "\n") != strings.Join(want, "\n") {
						gm := map[string]int{}
						for _, g := range got {
							gm[g]++
						}
						for _, w := range want {
							gm[w]--
						}
						n := 0
						for k, v := range gm {
							if v != 0 && n < 4 {
								t.Errorf("redact=%v %q %v: row %q diff %+d [vb=%d rb=%d exc=%d]", redact, tc.cons, tc.exprs, k, v, st.ExprBlocksVector, st.ExprBlocksRecord, st.ExprRecordExceptions)
								n++
							}
						}
					}
					if redact {
						for _, g := range got {
							if strings.Contains(g, archEncSalary) {
								t.Errorf("redacted reader saw salary: %s", g)
								break
							}
						}
					}
				}
			}
		})
	}
}

func exprRowsTailAd(i int) string {
	var b strings.Builder
	fmt.Fprintf(&b, "ClusterId = %d\nY = %d\nOwner = \"u%d\"\n", i, i%13, i%3)
	switch {
	case i < 1500:
		// sparse X, a few expressions per block
		if i%20 == 0 {
			if i%60 == 0 {
				b.WriteString("X = Y * 2\n")
			} else {
				fmt.Fprintf(&b, "X = %d\n", i%7)
			}
		}
	case i < 3000:
		// dense-ish expressions: exceed the per-block budget
		if i%5 == 0 {
			b.WriteString("X = Y + 100\n")
		}
	}
	if i%23 == 0 {
		b.WriteString("Lst = { 1, 2 }\n")
	} else if i%29 == 0 {
		b.WriteString("Lst = 7\n")
	}
	if i%31 == 0 {
		fmt.Fprintf(&b, "Nd = [ A = %d ]\n", i%4)
	}
	if i%37 == 0 {
		b.WriteString("Ex = undefined\n")
	} else if i%41 == 0 {
		b.WriteString("Ex = error\n")
	} else if i%43 == 0 {
		b.WriteString("Ex = \"s\"\n")
	}
	return b.String()
}

func exprRowsTail(t *testing.T, a *Archive, cons string, exprs []string, st *ScanStats) ([]string, bool) {
	q, err := vm.Parse(cons)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	ok := a.EvalExprRows(q, exprs, false, st, func(r []classad.Value) bool {
		var p []string
		for _, v := range r {
			p = append(p, fmt.Sprintf("%v:%s", v.Type(), v.String()))
		}
		out = append(out, strings.Join(p, ","))
		return true
	})
	sort.Strings(out)
	return out, ok
}

func exprRowsWholeAdRef(t *testing.T, ads []*classad.ClassAd, cons string, exprs []string) []string {
	c, _ := classad.ParseExpr(cons)
	var out []string
	for _, ad := range ads {
		if b, err := c.Eval(ad).BoolValue(); err != nil || !b {
			continue
		}
		var p []string
		for _, e := range exprs {
			ex, err := classad.ParseExpr(e)
			if err != nil {
				t.Fatal(err)
			}
			// as the reference scan does: project each attribute read, evaluated, into a scope
			scope := classad.New()
			vq, _ := vm.Parse(e)
			for _, name := range vq.ReadAttrs() {
				v := ad.EvaluateAttr(name)
				scope.InsertValue(name, v)
			}
			v := ex.Eval(scope)
			p = append(p, fmt.Sprintf("%v:%s", v.Type(), v.String()))
		}
		out = append(out, strings.Join(p, ","))
	}
	sort.Strings(out)
	return out
}

func TestEvalExprRowsTailLoader(t *testing.T) {
	dir := t.TempDir()
	a, err := OpenArchive(ArchiveOptions{Dir: dir, SegmentSize: 1 << 15})
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	var ads []*classad.ClassAd
	for i := 0; i < 4000; i++ {
		ad, err := classad.ParseOld(exprRowsTailAd(i))
		if err != nil {
			t.Fatal(err)
		}
		if err := a.Append(ad); err != nil {
			t.Fatal(err)
		}
		ads = append(ads, ad)
	}
	if !a.BuildAndEnableSchemaScan(4000, 8) {
		t.Fatal("no schema")
	}
	for a.c.ColumnarizeSealed() > 0 {
	}
	t.Logf("columnarized segments: %d", columnarSegmentsForTest(a.c))
	cases := []struct {
		cons  string
		exprs []string
	}{
		{"Y >= 0", []string{"X", "X + 1", "isUndefined(X)", "X ?: -1"}},
		{"true", []string{"Lst", "Lst + 1", "isUndefined(Lst)"}},
		{"true", []string{"Nd", "isUndefined(Nd)"}},
		{"true", []string{"Ex", "isError(Ex)", "Ex ?: 5", "Ex =?= undefined"}},
		{"X isnt undefined", []string{"X", "Y"}},
		{"X > 3", []string{"X * 2", "Owner"}},
		{"Y < 3", []string{"Owner", "X", "Lst", "Nd", "Ex"}},
	}
	for _, tc := range cases {
		var st ScanStats
		got, ok := exprRowsTail(t, a, tc.cons, tc.exprs, &st)
		if !ok {
			t.Fatalf("%v: declined", tc)
		}
		want := exprRowsWholeAdRef(t, ads, tc.cons, tc.exprs)
		// The scan counts describe the pass, so a caller's trailer is not a blank tier 5.
		if st.Tier != TierVector || st.RowsMatched != len(got) || st.RecordsVisited == 0 || st.SegmentsScanned == 0 {
			t.Errorf("%q %v: stats %+v for %d rows", tc.cons, tc.exprs, st, len(got))
		}
		if st.ExprBlocksVector == 0 {
			t.Errorf("%q %v: nothing vectorized: %+v", tc.cons, tc.exprs, st)
		}
		// X is an expression on a few records of the first 1500 (exceptions inside a vector
		// block) and on 1 in 5 of the next 1500 (past the budget: the block evaluates per record).
		if tc.cons == "Y >= 0" && (st.ExprRecordExceptions == 0 || st.ExprBlocksRecord == 0) {
			t.Errorf("%q %v: the exception path or the budget did not run: %+v", tc.cons, tc.exprs, st)
		}
		t.Logf("%q %v: vb=%d rb=%d exc=%d rr=%d rows=%d/%d", tc.cons, tc.exprs, st.ExprBlocksVector, st.ExprBlocksRecord, st.ExprRecordExceptions, st.ExprRowRecords, len(got), len(want))
		if strings.Join(got, "\n") != strings.Join(want, "\n") {
			gm := map[string]int{}
			for _, g := range got {
				gm[g]++
			}
			for _, w := range want {
				gm[w]--
			}
			n := 0
			for k, v := range gm {
				if v != 0 && n < 8 {
					t.Errorf("%q %v: row %q count diff %+d (vector minus reference)", tc.cons, tc.exprs, k, v)
					n++
				}
			}
		}
	}
}

// TestEvalExprRowsRedactedPrivate: a reader not entitled to private attributes never sees one
// through an expression, whether or not the attribute is a column.
func TestEvalExprRowsRedactedPrivate(t *testing.T) {
	a, err := OpenArchive(ArchiveOptions{Dir: t.TempDir(), SegmentSize: 1 << 15})
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	for i := 0; i < 3000; i++ {
		ad, err := classad.ParseOld(fmt.Sprintf("ClusterId = %d\nClaimId = \"secret%d\"\nY = %d\n", i, i%2, i%5))
		if err != nil {
			t.Fatal(err)
		}
		if err := a.Append(ad); err != nil {
			t.Fatal(err)
		}
	}
	if !a.BuildAndEnableSchemaScan(4000, 8) {
		t.Fatal("no schema")
	}
	for _, exprs := range [][]string{{"ClaimId"}, {"size(ClaimId)"}, {"Y", "MY.ClaimId"}} {
		got, ok := exprRowsVec(a, "true", exprs, true, nil)
		for _, g := range got {
			if strings.Contains(g, "secret") || strings.Contains(g, "Integer:7") {
				t.Fatalf("%v: a redacted reader saw a private value: %s", exprs, g)
			}
		}
		// Declined, scoped or not: MY.ClaimId is the row's ClaimId.
		if ok {
			t.Errorf("%v: served a redacted reader an expression over a private attribute; the scan withholds it", exprs)
		}
		// Entitled, the same expression is served.
		if _, ok := exprRowsVec(a, "true", exprs, false, nil); !ok {
			t.Errorf("%v: declined an entitled reader", exprs)
		}
	}
}

// TestEvalExprRowsMyScope: MY.X is the row's X, as a vector and record by record, whether or not
// X is read unscoped too; TARGET.X has no target and is undefined.
func TestEvalExprRowsMyScope(t *testing.T) {
	a, err := OpenArchive(ArchiveOptions{Dir: t.TempDir(), SegmentSize: 1 << 15})
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	for i := 0; i < 3000; i++ {
		ad, err := classad.ParseOld(exprRowsTailAd(i))
		if err != nil {
			t.Fatal(err)
		}
		if err := a.Append(ad); err != nil {
			t.Fatal(err)
		}
	}
	if !a.BuildAndEnableSchemaScan(4000, 8) {
		t.Fatal("no schema")
	}
	q, _ := vm.Parse("MY.Y >= 0")
	n := 0
	for _, exprs := range [][]string{{"MY.Y * 2", "MY.X ?: -1", "TARGET.Y"}, {"MY.Y * 2", "MY.X ?: -1", "TARGET.Y", "Y * 2", "X ?: -1"}} {
		var st ScanStats
		a.EvalExprRows(q, exprs, false, &st, func(r []classad.Value) bool {
			n++
			if !r[2].IsUndefined() {
				t.Fatalf("TARGET.Y = %v, want undefined", r[2])
			}
			y, err := r[0].IntValue()
			if err != nil || y < 0 || y > 24 || y%2 != 0 {
				t.Fatalf("MY.Y * 2 = %v", r[0])
			}
			if len(r) > 3 && (r[0].String() != r[3].String() || r[1].String() != r[4].String()) {
				t.Fatalf("MY.Y*2=%v Y*2=%v, MY.X=%v X=%v", r[0], r[3], r[1], r[4])
			}
			return true
		})
		if st.ExprBlocksVector == 0 {
			t.Errorf("%v: MY.X did not vectorize: %+v", exprs, st)
		}
	}
	if n != 6000 {
		t.Errorf("%d rows, want 6000", n)
	}
}
