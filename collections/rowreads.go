package collections

import (
	"strings"

	"github.com/PelicanPlatform/classad/ast"
	"github.com/PelicanPlatform/classad/collections/vm"
)

// RowReadAttrs is the set of the row's attributes an expression evaluated over one row reads: the
// unscoped references q.ReadAttrs reports, plus those written MY.X, which name the row's own X.
//
// A caller that evaluates an expression in a scope holding only the attributes it reads -- the
// aggregate engine's per-row scope, EvalExprRows' per-record projection -- binds these. Binding
// ReadAttrs alone left MY.X unbound, so it evaluated to undefined where X was set. TARGET.X and
// PARENT.X are not the row's attributes: with no match target and no parent they are undefined,
// as the reference engine evaluates them, and they are not listed.
//
// Each attribute is listed once, under the first spelling it is read by: attribute names fold case,
// so `Cpus` and `MY.cpus` are one attribute.
func RowReadAttrs(q *vm.Query) []string {
	reads := q.ReadAttrs()
	out := make([]string, 0, len(reads))
	seen := make(map[string]bool, len(reads))
	for _, n := range reads {
		if k := strings.ToLower(n); !seen[k] {
			seen[k] = true
			out = append(out, n)
		}
	}
	return collectMyReads(q.Expr(), seen, out)
}

func collectMyReads(expr ast.Expr, seen map[string]bool, out []string) []string {
	switch v := expr.(type) {
	case nil:
		return out
	case *ast.AttributeReference:
		if k := strings.ToLower(v.Name); v.Scope == ast.MyScope && !seen[k] {
			seen[k] = true
			out = append(out, v.Name)
		}
	case *ast.ParenExpr:
		out = collectMyReads(v.Inner, seen, out)
	case *ast.UnaryOp:
		out = collectMyReads(v.Expr, seen, out)
	case *ast.BinaryOp:
		out = collectMyReads(v.Left, seen, out)
		out = collectMyReads(v.Right, seen, out)
	case *ast.ElvisExpr:
		out = collectMyReads(v.Left, seen, out)
		out = collectMyReads(v.Right, seen, out)
	case *ast.ConditionalExpr:
		out = collectMyReads(v.Condition, seen, out)
		out = collectMyReads(v.TrueExpr, seen, out)
		out = collectMyReads(v.FalseExpr, seen, out)
	case *ast.ListLiteral:
		for _, el := range v.Elements {
			out = collectMyReads(el, seen, out)
		}
	case *ast.FunctionCall:
		for _, a := range v.Args {
			out = collectMyReads(a, seen, out)
		}
	case *ast.SelectExpr:
		out = collectMyReads(v.Record, seen, out)
	case *ast.SubscriptExpr:
		out = collectMyReads(v.Container, seen, out)
		out = collectMyReads(v.Index, seen, out)
	}
	// A record literal's MY is the record itself, not the row: not descended into.
	return out
}
