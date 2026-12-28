package vm

import (
	"fmt"
	"math/rand"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/PelicanPlatform/classad/ast"
)

// referenceTryDNF is the pairwise form of tryDNF: at every `||` node ask orEqProbe whether the
// node's whole subtree is one OR-of-equalities, and at every `&&` node multiply the operands'
// groups into fresh slices. It defines the plan tryDNF must produce, and costs O(n^2) on a
// chain of n operands, which is why tryDNF no longer works this way.
func (pc probeCtx) referenceTryDNF(e ast.Expr) ([][]ast.Expr, bool) {
	e = unparen(e)
	if b, ok := e.(*ast.BinaryOp); ok {
		switch b.Op {
		case "||":
			if _, ok := pc.orEqProbe(b); ok {
				return [][]ast.Expr{{e}}, true
			}
			l, ok1 := pc.referenceTryDNF(b.Left)
			r, ok2 := pc.referenceTryDNF(b.Right)
			if !ok1 || !ok2 || len(l)+len(r) > maxDNFGroups {
				return nil, false
			}
			return append(l, r...), true
		case "&&":
			l, ok1 := pc.referenceTryDNF(b.Left)
			r, ok2 := pc.referenceTryDNF(b.Right)
			if !ok1 || !ok2 || len(l)*len(r) > maxDNFGroups {
				return nil, false
			}
			out := make([][]ast.Expr, 0, len(l)*len(r))
			for _, ga := range l {
				for _, gb := range r {
					g := make([]ast.Expr, 0, len(ga)+len(gb))
					g = append(g, ga...)
					g = append(g, gb...)
					out = append(out, g)
				}
			}
			return out, true
		}
	}
	return [][]ast.Expr{{e}}, true
}

func (pc probeCtx) referenceDistributeDNF(e ast.Expr) [][]ast.Expr {
	if groups, ok := pc.referenceTryDNF(e); ok {
		return groups
	}
	var out [][]ast.Expr
	for _, d := range flattenOr(e, nil) {
		out = append(out, flattenAnd(d, nil))
	}
	return out
}

// spineLeaf is one random operand. The attributes differ in case and include a path and its
// case-variant, so OR-of-equalities runs form, break, and re-form along a chain.
func spineLeaf(r *rand.Rand) string {
	attrs := []string{"Cpus", "cpus", "Memory", "Owner", "Res.Mem", "res.MEM", "Other"}
	a := attrs[r.Intn(len(attrs))]
	val := fmt.Sprint(r.Intn(10))
	if a == "Owner" || r.Intn(6) == 0 {
		val = fmt.Sprintf("%q", fmt.Sprintf("u%d", r.Intn(6)))
	}
	switch r.Intn(12) {
	case 0:
		return a + " =?= " + val
	case 1:
		return a + " > " + val
	case 2:
		return "!(" + a + " != " + val + ")" // plans as ==
	case 3:
		return a // truthiness
	case 4:
		return "member(" + a + ", {1, 2, 3})"
	case 5:
		return val + " == " + a
	case 6:
		return "(" + a + " == " + val + ")"
	default:
		return a + " == " + val
	}
}

// spineExpr is a random boolean expression of about n operands: flat chains (left-deep, as the
// parser builds them), right-deep chains and balanced splits, with && and || mixed.
func spineExpr(r *rand.Rand, n, depth int) string {
	if n <= 1 || depth > 4 {
		return spineLeaf(r)
	}
	op := " || "
	if r.Intn(3) == 0 {
		op = " && "
	}
	switch r.Intn(4) {
	case 0:
		parts := make([]string, n)
		for i := range parts {
			if r.Intn(8) == 0 {
				parts[i] = "(" + spineExpr(r, 1+r.Intn(4), depth+1) + ")"
			} else {
				parts[i] = spineLeaf(r)
			}
		}
		return strings.Join(parts, op)
	case 1:
		return spineLeaf(r) + op + "(" + spineExpr(r, n-1, depth) + ")"
	default:
		k := 1 + r.Intn(n-1)
		return "(" + spineExpr(r, k, depth+1) + ")" + op + "(" + spineExpr(r, n-k, depth+1) + ")"
	}
}

func chainText(n int, term func(i int) string, op string) string {
	parts := make([]string, n)
	for i := range parts {
		parts[i] = term(i)
	}
	return strings.Join(parts, " "+op+" ")
}

// TestProbePlanSpineMatchesPairwise checks that walking each `||` and `&&` spine once yields
// exactly the DNF groups the pairwise form does -- the same group count, order, and the very
// same leaf nodes -- so every probe, and every EXPLAIN built from them, is unchanged.
func TestProbePlanSpineMatchesPairwise(t *testing.T) {
	var exprs []string
	for _, n := range []int{1, 2, 3, 5, 15, 16, 17, 40, 300} {
		exprs = append(exprs,
			chainText(n, func(i int) string { return fmt.Sprintf("Cpus == %d", i) }, "||"),
			chainText(n, func(i int) string { return fmt.Sprintf("Cpus =?= %d", i) }, "||"),
			chainText(n, func(i int) string { return fmt.Sprintf("%s == %d", []string{"Cpus", "Memory"}[i%2], i) }, "||"),
			chainText(n, func(i int) string { return fmt.Sprintf("%s == %d", []string{"Cpus", "Memory"}[i/3%2], i) }, "||"),
			chainText(n, func(i int) string { return fmt.Sprintf("(Cpus == %d && Owner == \"u%d\")", i, i) }, "||"),
			chainText(n, func(i int) string { return fmt.Sprintf("Cpus != %d", i) }, "&&"),
			`Owner == "u1" && (`+chainText(n, func(i int) string { return fmt.Sprintf("Cpus =?= %d", i) }, "||")+`)`,
		)
	}
	exprs = append(exprs,
		`Cpus == 1 || Cpus == 2 || Memory == 3`,
		`Memory == 3 || Cpus == 1 || Cpus == 2`,
		`(Cpus == 1 || Cpus == 2) || (Cpus == 3 || CPUS == 4)`,
		`Cpus == 1 || (Cpus == 2 || (Cpus == 3 || Memory == 4))`,
		`Res.Mem == 1 || Res.Mem == 2 || res.MEM == 3`,
		`Res.Mem == 1 || Res.Mem == 2 || ResMem == 3`,
		`(a || b) && (c || d) && (e || f) && (g || h)`,             // 16 groups: at the bound
		`(a || b) && (c || d) && (e || f) && (g || h) && (i || j)`, // 32: over it
		`x && (a || b) && y && (c || d || e) && z`,
		`(Cpus == 1 || Memory == 2) && (Owner == "a" || Owner == "b" || Cpus > 3)`,
	)
	r := rand.New(rand.NewSource(1))
	for range 2000 {
		exprs = append(exprs, spineExpr(r, 1+r.Intn(40), 0))
	}
	for _, src := range exprs {
		q, err := Parse(src)
		if err != nil {
			t.Fatalf("parse %q: %v", src, err)
		}
		pc := q.probeCtx()
		e := q.foldedExpr()
		got, want := pc.distributeDNF(e), pc.referenceDistributeDNF(e)
		if msg := sameGroups(got, want); msg != "" {
			t.Errorf("%s:\n%s", src, msg)
		}
	}
}

func sameGroups(got, want [][]ast.Expr) string {
	if len(got) != len(want) {
		return fmt.Sprintf("%d groups, want %d", len(got), len(want))
	}
	for i := range got {
		if len(got[i]) != len(want[i]) {
			return fmt.Sprintf("group %d has %d conjuncts, want %d", i, len(got[i]), len(want[i]))
		}
		for j := range got[i] {
			if got[i][j] != want[i][j] {
				return fmt.Sprintf("group %d conjunct %d is %s, want %s", i, j, got[i][j], want[i][j])
			}
		}
	}
	return ""
}

// leftDeep builds `t(0) op t(1) op ... op t(n-1)` as the parser does, left-associated.
func leftDeep(op string, n int, t func(i int) ast.Expr) ast.Expr {
	e := t(0)
	for i := 1; i < n; i++ {
		e = &ast.BinaryOp{Op: op, Left: e, Right: t(i)}
	}
	return e
}

func cmpLeaf(op, attr string, v int) ast.Expr {
	return &ast.BinaryOp{Op: op, Left: ast.NewAttributeReference(attr, ast.NoScope), Right: &ast.IntegerLiteral{Value: int64(v)}}
}

// TestProbePlanScalesLinearly guards planning time on long chains: four times the operands
// must cost about four times as much, not sixteen.
func TestProbePlanScalesLinearly(t *testing.T) {
	if testing.Short() {
		t.Skip("times planning of 40,000-operand chains")
	}
	shapes := []struct {
		name  string
		build func(n int) ast.Expr
	}{
		{"or-of-==", func(n int) ast.Expr { // one "in" probe
			return leftDeep("||", n, func(i int) ast.Expr { return cmpLeaf("==", "Cpus", i) })
		}},
		{"or-of-=?=", func(n int) ast.Expr {
			return leftDeep("||", n, func(i int) ast.Expr { return cmpLeaf("is", "Cpus", i) })
		}},
		{"or-mixed-attrs", func(n int) ast.Expr {
			return leftDeep("||", n, func(i int) ast.Expr { return cmpLeaf("==", []string{"Cpus", "Memory"}[i%2], i) })
		}},
		{"or-of-and", func(n int) ast.Expr {
			return leftDeep("||", n, func(i int) ast.Expr {
				return &ast.ParenExpr{Inner: &ast.BinaryOp{Op: "&&", Left: cmpLeaf("==", "Cpus", i), Right: cmpLeaf("==", "Memory", i)}}
			})
		}},
		{"and-of-!=", func(n int) ast.Expr {
			return leftDeep("&&", n, func(i int) ast.Expr { return cmpLeaf("!=", "Cpus", i) })
		}},
		{"and-over-or", func(n int) ast.Expr {
			return &ast.BinaryOp{Op: "&&", Left: cmpLeaf("==", "Memory", 1),
				Right: &ast.ParenExpr{Inner: leftDeep("||", n, func(i int) ast.Expr { return cmpLeaf("is", "Cpus", i) })}}
		}},
	}
	const n, factor, maxRatio = 10_000, 4, 10.0 // linear is ~4, quadratic ~16
	plan := func(build func(int) ast.Expr, n int) time.Duration {
		best := time.Duration(1 << 62)
		for range 3 {
			q := Compile(build(n))
			runtime.GC()
			start := time.Now()
			_ = q.ProbePlan()
			_ = q.Probes()
			if d := time.Since(start); d < best {
				best = d
			}
		}
		return best
	}
	for _, s := range shapes {
		t.Run(s.name, func(t *testing.T) {
			small, large := plan(s.build, n), plan(s.build, factor*n)
			ratio := float64(large) / float64(max(small, time.Microsecond))
			t.Logf("%d operands %v, %d operands %v (x%.1f)", n, small, factor*n, large, ratio)
			if ratio > maxRatio {
				t.Errorf("planning %d operands took %.1fx as long as %d (%v vs %v); linear is about %d",
					factor*n, ratio, n, large, small, factor)
			}
		})
	}
}
