package db

import (
	"iter"
	"math"
	"strings"

	"github.com/PelicanPlatform/classad/classad"
	"github.com/PelicanPlatform/classad/collections"
	"github.com/PelicanPlatform/classad/collections/vm"
)

// The vectorized columnar rung: a grouped (or ungrouped) aggregate whose group keys, arguments or
// filters are EXPRESSIONS, or attributes and filters the attribute-reading columnar rungs cannot
// serve, answered by evaluating every one of them with the vectorized executor over the columnar
// blocks (collections.Collection.EvalExprRows) and reducing the resulting rows in the reference
// engine.
//
// The reduction is the reference scan's own -- aggregateValues, fed one row per matching record --
// so every aggregate the scan answers is answered here with the scan's semantics, COUNT(DISTINCT),
// user-defined aggregates and the type rules of SUM/MIN/MAX included, and nothing can drift between
// the two. Only the evaluation differs: the scan reassembles every matching record and evaluates
// each expression per row, this evaluates each expression a column block at a time and reassembles
// a record only for the cells the executor cannot produce (see EvalExprRows).

// ExprRowsSource is a table that can evaluate expressions over its matching records a column block
// at a time. Both table kinds back onto collections.Collection.EvalExprRows.
type ExprRowsSource interface {
	// EvalExprRows calls yield with the values of exprs for each record matching constraint, or
	// returns ok=false, before any yield, when it cannot.
	EvalExprRows(constraint string, exprs []string, redact bool, stats *collections.ScanStats,
		yield func([]classad.Value) bool) bool
}

// EvalExprRows evaluates exprs over the archive's records matching constraint (see ExprRowsSource).
func (t *ArchiveTable) EvalExprRows(constraint string, exprs []string, redact bool, stats *collections.ScanStats,
	yield func([]classad.Value) bool) bool {
	q, ok := exprRowsQuery(constraint)
	if !ok {
		return false
	}
	return t.a.EvalExprRows(q, exprs, redact, stats, yield)
}

// EvalExprRows evaluates exprs over the table's records matching constraint (see ExprRowsSource).
func (db *DB) EvalExprRows(constraint string, exprs []string, redact bool, stats *collections.ScanStats,
	yield func([]classad.Value) bool) bool {
	q, ok := exprRowsQuery(constraint)
	if !ok {
		return false
	}
	return db.c.EvalExprRows(q, exprs, redact, stats, yield)
}

// exprRowsQuery parses a constraint for the vector rung. A match-all constraint, including the
// empty one, is `true`, as it is to every columnar rung.
func exprRowsQuery(constraint string) (*vm.Query, bool) {
	if IsMatchAll(constraint) {
		constraint = "true"
	}
	q, err := vm.Parse(constraint)
	if err != nil {
		return nil, false
	}
	return q, true
}

// GroupedFromVectors answers req from src's columns with the vectorized executor, or ok=false when
// src cannot (no columnar state, a chained table, an entitlement it cannot honour), in which case
// the caller scans. err is the reduce engine's, for a request no rung can serve.
//
// Served: any group columns and aggregates the reference scan serves, each group key, argument and
// FILTER an attribute or an expression. Every distinct expression text is evaluated once per record
// however many aggregates name it.
func GroupedFromVectors(src ExprRowsSource, req AggRequest, redact bool, stats *collections.ScanStats,
	stop func() bool) ([]AggRow, bool, error) {
	var exprs []string
	at := map[string]int{}
	col := func(text string) int {
		if j, ok := at[text]; ok {
			return j
		}
		j := len(exprs)
		at[text] = j
		exprs = append(exprs, text)
		return j
	}
	// A list-valued aggregate needs the bound only the join aggregate's frame carries; the scan
	// refuses it (AggregateValues), and so must this rung rather than answer it with nothing.
	for _, a := range req.Aggs {
		if a.Func == AggList {
			return nil, false, nil
		}
	}
	groups := make([]GroupCol, len(req.GroupCols))
	groupCol := make([]int, len(req.GroupCols))
	for i, g := range req.GroupCols {
		text := g.Expr
		if text == "" {
			// Attr is an attribute NAME on every rung, never an expression: `Stats.A` names
			// an attribute of that spelling. A name the expression parser would read as
			// something else declines to the scan, which reads it as a name.
			if !plainAttrName(g.Attr) {
				return nil, false, nil
			}
			text = g.Attr
		}
		groupCol[i] = col(text)
		groups[i] = GroupCol{Attr: text, BucketWidth: g.BucketWidth}
	}
	aggs := make([]AggSpec, len(req.Aggs))
	aggCol := make([]int, len(req.Aggs))
	filterCol := make([]int, len(req.Aggs))
	for i, a := range req.Aggs {
		aggs[i] = a
		aggs[i].Expr, aggs[i].Filter = "", ""
		aggCol[i], filterCol[i] = -1, -1
		switch {
		case a.Expr != "":
			aggCol[i] = col(a.Expr)
			// Arg is only consulted for "*"; an expression argument is never that.
			if aggs[i].Arg == "*" || aggs[i].Arg == "" {
				aggs[i].Arg = a.Expr
			}
		case a.Arg != "*" && a.Arg != "":
			if !plainAttrName(a.Arg) {
				return nil, false, nil // a name, not an expression: see the group columns above
			}
			aggCol[i] = col(a.Arg)
		}
		if a.Filter != "" {
			filterCol[i] = col(a.Filter)
		}
	}
	// MIN/MAX over a NaN decline, as they do on the grouped columnar rung (minMaxDeclinesNaN): the
	// reference seeds from the first contributing value and NaN loses every comparison, so its
	// answer depends on the order records are visited in, which this pass does not share.
	var nanCols []int
	for i, a := range req.Aggs {
		if (a.Func == AggMin || a.Func == AggMax) && aggCol[i] >= 0 {
			nanCols = append(nanCols, aggCol[i])
		}
	}
	sawNaN := false
	// Rows are reduced as they arrive. The engine's sequence is the pass itself, so a decline --
	// which EvalExprRows reports before its first row -- leaves the engine with nothing, and the
	// result is discarded.
	served := false
	seq := iter.Seq[[]classad.Value](func(yield func([]classad.Value) bool) {
		served = src.EvalExprRows(req.Constraint, exprs, redact, stats, func(row []classad.Value) bool {
			if stop != nil && stop() {
				return false
			}
			for _, j := range nanCols {
				if isNaNValue(row[j]) {
					sawNaN = true
					return false
				}
			}
			return yield(row)
		})
	})
	rows, err := aggregateValues(seq, nil, groups, aggs, groupCol, aggCol, nil, 0, filterCol)
	if !served || sawNaN {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	return rows, true, nil
}

// isNaNValue reports whether v is a real NaN.
func isNaNValue(v classad.Value) bool {
	if !v.IsReal() {
		return false
	}
	f, err := v.RealValue()
	return err == nil && math.IsNaN(f)
}

// plainAttrName reports whether name, read as a ClassAd expression, is exactly a reference to the
// attribute of that name: an identifier that is not a keyword or a scope.
func plainAttrName(name string) bool {
	if name == "" {
		return false
	}
	for i := 0; i < len(name); i++ {
		c := name[i]
		switch {
		case c == '_', c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z':
		case c >= '0' && c <= '9' && i > 0:
		default:
			return false
		}
	}
	switch strings.ToLower(name) {
	case "true", "false", "undefined", "error", "is", "isnt", "my", "target", "parent":
		return false
	}
	return true
}
