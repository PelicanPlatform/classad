package vm

import (
	"strings"

	"github.com/PelicanPlatform/classad/ast"
	"github.com/PelicanPlatform/classad/classad"
)

// TextProbe is the index-satisfiable part of a full-text conjunct: textMatch(subject, "query")
// over a set of attributes, or textMatchAll("query") over every string attribute.
//
// A Probe carrying one has Op "text" and an EMPTY Attr. The empty Attr is deliberate: every
// consumer that resolves a probe by its attribute name -- zone maps, string dictionaries, the
// columnar paths, demand tracking -- finds no attribute called "" and passes the probe by, so only
// a consumer that knows about text indexes ever acts on one. A text probe is never exact (see
// probeIsExact): its tokens are necessary conditions, and phrase adjacency and negated terms are
// left to re-verification.
type TextProbe struct {
	// Attrs are the attributes searched, in the order the query names them. Nil when All.
	Attrs []string
	// All marks textMatchAll: every non-private string-literal attribute of the ad.
	All bool
	// Exact are tokens every match contains; Prefixes, Suffixes and Substrings are what some token
	// of every match begins with, ends with, or contains (see classad.TextRequirements). Together
	// they are non-empty.
	Exact      []string
	Prefixes   []string
	Suffixes   []string
	Substrings []string
}

// TextOp is the probe operator of a full-text probe.
const TextOp = "text"

// textProbe recognizes textMatch(attr, "q"), textMatch({a, b, ...}, "q") and textMatchAll("q"),
// where the query is a constant string with at least one positive term. Attributes must be plain
// self-scoped references: a nested path or a computed subject is evaluated, never probed.
func (pc probeCtx) textProbe(fc *ast.FunctionCall) (Probe, bool) {
	name := strings.ToLower(fc.Name)
	var tp TextProbe
	var qexpr ast.Expr
	switch {
	case name == "textmatchall" && len(fc.Args) == 1:
		tp.All = true
		qexpr = fc.Args[0]
	case name == "textmatch" && len(fc.Args) == 2:
		qexpr = fc.Args[1]
		subj := unparen(fc.Args[0])
		if l, ok := subj.(*ast.ListLiteral); ok {
			if len(l.Elements) == 0 {
				return Probe{}, false
			}
			for _, el := range l.Elements {
				a, ok := pc.textAttr(el)
				if !ok {
					return Probe{}, false
				}
				tp.Attrs = append(tp.Attrs, a)
			}
		} else {
			a, ok := pc.textAttr(subj)
			if !ok {
				return Probe{}, false
			}
			tp.Attrs = []string{a}
		}
	default:
		return Probe{}, false
	}
	lit, ok := unparen(qexpr).(*ast.StringLiteral)
	if !ok {
		return Probe{}, false
	}
	q := classad.ParseTextQuery(lit.Value)
	r := q.Requirements()
	if r.Empty() {
		return Probe{}, false
	}
	tp.Exact, tp.Prefixes, tp.Suffixes, tp.Substrings = r.Exact, r.Prefixes, r.Suffixes, r.Substrings
	return Probe{Op: TextOp, Vals: []classad.Value{classad.NewStringValue(lit.Value)}, Text: &tp}, true
}

func (pc probeCtx) textAttr(e ast.Expr) (string, bool) {
	t, ok := pc.probeTargetOf(e)
	if !ok || len(t.path) > 0 {
		return "", false
	}
	return t.name, true
}
