package dbrpc

import (
	"errors"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"

	"github.com/PelicanPlatform/classad/ast"
	"github.com/PelicanPlatform/classad/classad"
	"github.com/PelicanPlatform/classad/parser"
)

// Row-level security expressions are built as syntax trees, never by pasting text: a policy and
// a request's constraint are each parsed on their own, combined as nodes, and printed by
// printExpr, whose output the store parses back to the same tree. A constraint that is not one
// complete expression on its own is refused rather than combined.

// parseOne parses text as one complete expression, the way the store parses a constraint.
func parseOne(text string) (ast.Expr, error) {
	if strings.TrimSpace(text) == "" {
		return nil, errors.New("an empty expression")
	}
	return parser.ParseExpr(text)
}

func falseExpr() ast.Expr { return &ast.BooleanLiteral{Value: false} }

func isFalse(e ast.Expr) bool {
	b, ok := e.(*ast.BooleanLiteral)
	return ok && !b.Value
}

// andExpr is a && b, short-circuiting a false side; nil stands for "no condition".
func andExpr(a, b ast.Expr) ast.Expr {
	switch {
	case a == nil:
		return b
	case b == nil:
		return a
	case isFalse(a) || isFalse(b):
		return falseExpr()
	}
	return &ast.BinaryOp{Op: "&&", Left: &ast.ParenExpr{Inner: a}, Right: &ast.ParenExpr{Inner: b}}
}

// isTrueExpr is (e) =?= true: exactly boolean true, whatever e evaluates to.
func isTrueExpr(e ast.Expr) ast.Expr {
	return &ast.BinaryOp{Op: "=?=", Left: &ast.ParenExpr{Inner: e}, Right: &ast.BooleanLiteral{Value: true}}
}

// conjoinWhere is policy && constraint, each parsed on its own. An empty or match-all constraint
// leaves the policy alone. The error refuses a constraint that is not one complete expression;
// the combined text is parsed back and checked to be exactly the two, so nothing in the
// constraint can reach outside its own operand.
func conjoinWhere(policy, constraint string) (string, error) {
	c := strings.TrimSpace(constraint)
	if c == "" || unconstrained(c) {
		return policy, nil
	}
	if policy == rowFalse {
		// Still refuse a constraint the store would refuse, so the answer does not depend on
		// whether the session is held to policies.
		if _, err := parseOne(c); err != nil {
			return "", fmt.Errorf("bad constraint %q: %w", c, err)
		}
		return rowFalse, nil
	}
	pAST, err := parseOne(policy)
	if err != nil {
		return "", fmt.Errorf("row-level security expression does not parse: %w", err)
	}
	cAST, err := parseOne(c)
	if err != nil {
		return "", fmt.Errorf("bad constraint %q: %w", c, err)
	}
	// The constraint is kept as the client wrote it -- reprinting it could change it (a real too
	// large for a float64 parses as +Inf, which has no literal) -- and the combined text is parsed
	// back and checked to be exactly the policy and that constraint.
	combined := "(" + printExpr(pAST) + ") && (" + c + ")"
	back, err := parseOne(combined)
	if err != nil {
		return "", fmt.Errorf("bad constraint %q: %w", c, err)
	}
	b, ok := unparen(back).(*ast.BinaryOp)
	if !ok || b.Op != "&&" || unparen(b.Left).String() != unparen(pAST).String() ||
		unparen(b.Right).String() != unparen(cAST).String() {
		return "", fmt.Errorf("bad constraint %q: it does not combine with the session's row-level security as one expression", c)
	}
	return combined, nil
}

func unparen(e ast.Expr) ast.Expr {
	for {
		p, ok := e.(*ast.ParenExpr)
		if !ok {
			return e
		}
		e = p.Inner
	}
}

// --- attributes a policy reads ---

// policyAttrs appends to out the attributes of the row e reads (unscoped or MY.), folded and
// without duplicates.
func policyAttrs(e ast.Expr, out []string) []string {
	add := func(name string) []string {
		n := strings.ToLower(name)
		if !slices.Contains(out, n) {
			out = append(out, n)
		}
		return out
	}
	switch x := e.(type) {
	case *ast.AttributeReference:
		switch {
		case x.Scope == ast.NoScope && scopeName(x.Name):
			// MY, TARGET or PARENT as a value: the whole row or another ad, not one attribute
			// the guard can name, so the guard admits nothing (unguardable).
			out = add(unguardable)
		case x.Scope == ast.NoScope || x.Scope == ast.MyScope:
			out = add(x.Name)
		default:
			out = add(unguardable) // a reference outside the row
		}
	case *ast.ParenExpr:
		out = policyAttrs(x.Inner, out)
	case *ast.UnaryOp:
		out = policyAttrs(x.Expr, out)
	case *ast.BinaryOp:
		out = policyAttrs(x.Right, policyAttrs(x.Left, out))
	case *ast.ConditionalExpr:
		out = policyAttrs(x.FalseExpr, policyAttrs(x.TrueExpr, policyAttrs(x.Condition, out)))
	case *ast.ElvisExpr:
		out = policyAttrs(x.Right, policyAttrs(x.Left, out))
	case *ast.SelectExpr:
		// (MY).A is the row's attribute A; a select on anything else reads into the value of
		// the attributes beneath it, which the guard checks.
		if r, ok := unparen(x.Record).(*ast.AttributeReference); ok && r.Scope == ast.NoScope && strings.EqualFold(r.Name, "MY") {
			out = add(x.Attr)
		} else {
			out = policyAttrs(x.Record, out)
		}
	case *ast.SubscriptExpr:
		out = policyAttrs(x.Index, policyAttrs(x.Container, out))
	case *ast.ListLiteral:
		for _, el := range x.Elements {
			out = policyAttrs(el, out)
		}
	case *ast.RecordLiteral:
		out = policyAttrs(x.ClassAd, out)
	case *ast.ClassAd:
		for _, a := range x.Attributes {
			out = policyAttrs(a.Value, out)
		}
	case *ast.FunctionCall:
		for _, a := range x.Args {
			out = policyAttrs(a, out)
		}
	}
	return out
}

// literalPattern matches the unparsed text of a literal value: a string, a number, a boolean,
// undefined or error, or a list of those. Anything else -- an expression over other attributes,
// a function call, a record -- does not match.
const literalScalar = `"([^"\\]|\\.)*"|\(?-?[0-9][0-9.eE+-]*\)?|true|false|undefined|error`

var literalPattern = `^(` + literalScalar + `|\{\s*((` + literalScalar + `)(\s*,\s*(` + literalScalar + `))*)?\s*\})$`

// literalGuard is the condition that every attribute in attrs is absent or holds a literal value.
// Policies are evaluated with it, so a row whose policy attribute is an expression -- whose value
// may depend on the clock, on other attributes, or on what the session may decrypt -- is
// admitted by no policy.
func literalGuard(attrs []string) ast.Expr {
	if slices.Contains(attrs, unguardable) {
		return falseExpr()
	}
	var g ast.Expr
	for _, a := range attrs {
		ref := func() ast.Expr {
			return &ast.FunctionCall{Name: "unparse", Args: []ast.Expr{ast.NewAttributeReference(a, ast.NoScope)}}
		}
		one := &ast.BinaryOp{Op: "||",
			Left: &ast.FunctionCall{Name: "isUndefined", Args: []ast.Expr{ref()}},
			Right: &ast.FunctionCall{Name: "regexp", Args: []ast.Expr{
				&ast.StringLiteral{Value: literalPattern}, ref()}}}
		g = andExpr(g, one)
	}
	return g
}

// nonLiteralAttr reports the first attribute among attrs that ad holds as something other than a
// literal value (literalPattern), or "".
func nonLiteralAttr(ad *classad.ClassAd, attrs []string) string {
	if ad == nil {
		return ""
	}
	for _, a := range attrs {
		e, ok := ad.Lookup(a)
		if !ok || e == nil {
			continue
		}
		if !literalNode(e.AST()) {
			return a
		}
	}
	return ""
}

func literalNode(n ast.Expr) bool {
	switch x := unparen(n).(type) {
	case *ast.StringLiteral, *ast.IntegerLiteral, *ast.RealLiteral, *ast.BooleanLiteral,
		*ast.UndefinedLiteral, *ast.ErrorLiteral:
		return true
	case *ast.UnaryOp:
		switch unparen(x.Expr).(type) {
		case *ast.IntegerLiteral, *ast.RealLiteral:
			return x.Op == "-" || x.Op == "+"
		}
	case *ast.ListLiteral:
		for _, el := range x.Elements {
			if _, isList := unparen(el).(*ast.ListLiteral); isList || !literalNode(el) {
				return false
			}
		}
		return true
	}
	return false
}

// --- printing ---

// printExpr renders an expression as text the store parses back to the same expression. The
// AST's own String is a debug form: among other things it prints a real with no fraction as an
// integer.
func printExpr(n ast.Expr) string {
	switch x := n.(type) {
	case *ast.RealLiteral:
		if math.IsInf(x.Value, 0) || math.IsNaN(x.Value) {
			// No literal spells it. A policy holding one cannot be stored (the embedder refuses
			// it); printed here, it reads as error, which admits nothing.
			return "error"
		}
		s := strconv.FormatFloat(x.Value, 'g', -1, 64)
		if !strings.ContainsAny(s, ".eE") {
			s += ".0"
		}
		return s
	case *ast.ParenExpr:
		switch x.Inner.(type) {
		case *ast.ParenExpr, *ast.UnaryOp, *ast.BinaryOp, *ast.ConditionalExpr, *ast.ElvisExpr:
			return printExpr(x.Inner) // already parenthesized
		}
		return "(" + printExpr(x.Inner) + ")"
	case *ast.UnaryOp:
		return "(" + x.Op + printExpr(x.Expr) + ")"
	case *ast.BinaryOp:
		return "(" + printExpr(x.Left) + " " + x.Op + " " + printExpr(x.Right) + ")"
	case *ast.ConditionalExpr:
		return "(" + printExpr(x.Condition) + " ? " + printExpr(x.TrueExpr) + " : " + printExpr(x.FalseExpr) + ")"
	case *ast.ElvisExpr:
		return "(" + printExpr(x.Left) + " ?: " + printExpr(x.Right) + ")"
	case *ast.SelectExpr:
		sep := "."
		switch x.Record.(type) {
		case *ast.IntegerLiteral, *ast.RealLiteral:
			sep = " ."
		}
		return printExpr(x.Record) + sep + ast.QuoteAttributeName(x.Attr)
	case *ast.SubscriptExpr:
		return printExpr(x.Container) + "[" + printExpr(x.Index) + "]"
	case *ast.ListLiteral:
		parts := make([]string, len(x.Elements))
		for i, el := range x.Elements {
			parts[i] = printExpr(el)
		}
		return "{" + strings.Join(parts, ", ") + "}"
	case *ast.RecordLiteral:
		return printExpr(x.ClassAd)
	case *ast.ClassAd:
		parts := make([]string, len(x.Attributes))
		for i, a := range x.Attributes {
			parts[i] = ast.QuoteAttributeName(a.Name) + " = " + printExpr(a.Value)
		}
		return "[" + strings.Join(parts, "; ") + "]"
	case *ast.FunctionCall:
		parts := make([]string, len(x.Args))
		for i, a := range x.Args {
			parts[i] = printExpr(a)
		}
		return x.Name + "(" + strings.Join(parts, ", ") + ")"
	case nil:
		return ""
	}
	return n.String()
}

// unguardable stands, in policyAttrs' answer, for a construct that reads no single row
// attribute the literal guard could check (MY as a value, a reference outside the row). It is no
// attribute name a row can have.
const unguardable = "\x00"

// scopeName reports whether name is one of the scope names, which as a bare reference evaluate to
// a whole ad rather than an attribute of the row.
func scopeName(name string) bool {
	switch strings.ToUpper(name) {
	case "MY", "TARGET", "PARENT":
		return true
	}
	return false
}
