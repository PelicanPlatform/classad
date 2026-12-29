package vm

import (
	"slices"
	"strings"

	"github.com/PelicanPlatform/classad/ast"
	"github.com/PelicanPlatform/classad/classad"
)

// Probe is an index-satisfiable constraint extracted from a query: a self-scoped
// attribute -- or a self-scoped nested path, `Res.Mem` (see Path) -- named by Attr and
// related by Op to one or more literal values. Op is one of
// "==","!=","<","<=",">=",">" (a single Val), "!<","!<=","!>","!>=" (a NEGATED ordering
// comparison, which is not the flipped one -- see negOrdering), "in" (a set of Vals: the
// attribute is == to one of them, from an OR-of-equalities or a member() call over a
// constant list), "is"/"isnt" (=?=/=!= exact identity), "prefix" (the attribute's string
// value begins with the single Val, from an anchored regexp -- see regexpPrefixProbe), or
// "present"/"absent" (is/isnt undefined). A store matches Probes against its configured
// indexes to build a candidate set; because the store still re-verifies the full query,
// any Probe the planner omits only costs selectivity, never correctness.
//
// A query that reads CurrentTime has its probes computed with CurrentTime folded to the
// query's pinned time (see Compile), so `CompletionDate > CurrentTime - 86400` yields a
// range probe. Those probes describe only the ads that do not define CurrentTime; HTCondor
// does not store it in job or history ads. ExactProbes reports such a query as inexact,
// since a count computed from the probes alone would be wrong for an ad that does.
type Probe struct {
	Attr string
	Op   string
	Vals []classad.Value
	// Path is the components of a NESTED attribute path (`Res.Mem` -> {"Res","Mem"}), and is
	// nil for a plain attribute. Attr is then the components joined with ".", which is how the
	// query spells it and how an index on it is configured.
	//
	// It is a separate field rather than something a consumer could read off Attr because the
	// two are not the same constraint: an ad may carry an attribute literally NAMED "Res.Mem"
	// (nothing stops a writer setting one), and answering a path probe from that attribute's
	// postings -- or the reverse -- would hand back a candidate set missing records that match.
	// A consumer that cannot resolve a path must therefore decline on Nested() rather than fall
	// through to its flat lookup, which costs selectivity and never correctness.
	Path []string

	// Text is set, and Op is TextOp, for a full-text probe (see TextProbe). Attr is then empty.
	Text *TextProbe
}

// Nested reports whether the probe constrains a nested path (`Res.Mem`) rather than a
// top-level attribute.
func (p Probe) Nested() bool { return len(p.Path) > 0 }

// Probes extracts the query's index-satisfiable conjuncts. It constant-folds the
// source expression (so `Memory > 2048*1024` normalizes), then flattens the
// top-level && spine and classifies each conjunct, pushing `!` into comparisons
// where that is identity under ClassAd three-valued logic. Conjuncts that are not
// a recognizable `Attr OP literal` (or OR-of-equalities on one attr) are omitted.
// The result is memoized and SHARED: callers read it, none may modify it.
func (q *Query) Probes() []Probe {
	if q == nil || q.prog == nil || q.prog.expr == nil {
		return nil
	}
	q.probesOnce.Do(func() { q.probes = q.computeProbes() })
	return q.probes
}

func (q *Query) computeProbes() []Probe {
	pc := q.probeCtx()
	conj := flattenAnd(q.foldedExpr(), nil)
	var out []Probe
	for _, c := range conj {
		if p, ok := pc.probeFrom(c); ok {
			out = append(out, p)
		}
	}
	return out
}

// probeCtx is what probe extraction needs to know about the query beyond the expression
// itself. Today that is only the join aliases, which decide whether `j.Owner` is a nested
// path or the other side of a join (see probeTargetOf).
type probeCtx struct {
	aliases aliasIndex
}

func (q *Query) probeCtx() probeCtx {
	if q == nil || q.prog == nil {
		return probeCtx{}
	}
	return probeCtx{aliases: q.prog.aliases}
}

// ExactProbes returns the query's probes together with whether they are EXACTLY equivalent to the
// query: the top-level expression is a conjunction and EVERY conjunct was recognized as a probe.
//
// Probes and ProbePlan are deliberate OVER-APPROXIMATIONS, built for index pruning where the store
// re-verifies every candidate, so an omitted conjunct only costs selectivity. A consumer that answers
// from the probes ALONE -- a columnar COUNT/MIN/MAX that never re-verifies -- needs the opposite
// guarantee, and using Probes for that silently over-counts: `ProcId >= 5 && ClusterId != ProcId`
// compiles natively and yields ONE probe, because an attribute-to-attribute comparison is not
// `Attr OP literal`, so counting from that probe alone answers `ProcId >= 5` instead of the query.
//
// exact=false means "do not answer from these probes"; they remain a sound candidate filter.
func (q *Query) ExactProbes() (probes []Probe, exact bool) {
	if q == nil || q.prog == nil || q.prog.expr == nil {
		return nil, false
	}
	pc := q.probeCtx()
	conj := flattenAnd(q.foldedExpr(), nil)
	out := make([]Probe, 0, len(conj))
	allExact := true
	for _, c := range conj {
		p, ok := pc.probeFrom(c)
		if !ok {
			return out, false // an unrecognized conjunct: the probe set does not cover the query
		}
		out = append(out, p)
		allExact = allExact && probeIsExact(c, p)
	}
	if !allExact {
		return out, false // every conjunct is probed, but some probe is only a superset of it
	}
	// A pinned CurrentTime was folded into the probes, which is exact only for an ad that
	// does not define CurrentTime.
	return out, len(out) > 0 && !q.prog.foldNow
}

// probeIsExact reports whether probe p, which probeFrom built from conjunct c, holds for exactly
// the records c is TRUE for -- rather than for a superset of them, which is all a candidate filter
// needs. Two recognized shapes are only supersets:
//
//   - identicalMember(attr, {...}) plans as "in", the attribute == one of the values. =?= implies ==,
//     but not conversely: 1.0 == 1 while 1.0 =?= 1 is FALSE, and "A" == "a" while "A" =?= "a" is FALSE.
//   - an OR-of-equalities whose literals mix strings with numbers. `x == 1 || x == "a"` is ERROR, not
//     TRUE, for x = "a", because the first disjunct is ERROR (a string compared with a number) and
//     ERROR || TRUE is ERROR. "in" reads as the union of the equalities, which counts x = "a". With
//     one kind of literal no disjunct can be ERROR where another is TRUE, so the union is exact.
//
// member(attr, {...}) itself is exact: it is TRUE precisely when some element compares == TRUE,
// because the reference skips an element whose comparison is ERROR or UNDEFINED rather than
// propagating it.
func probeIsExact(c ast.Expr, p Probe) bool {
	if p.Op == TextOp {
		// Tokens are necessary conditions; adjacency and negated terms are re-verified.
		return false
	}
	if p.Op == "prefix" {
		// The literal prefix of an anchored pattern is a necessary condition for the match,
		// never a sufficient one: `regexp("^ap40.*gpu", x)` probes "ap40" and the rest of the
		// pattern is left to the re-verification a candidate filter always gets.
		return false
	}
	switch v := unparen(c).(type) {
	case *ast.FunctionCall:
		identical, isMember := isMemberFunc(v.Name)
		return !isMember || !identical
	case *ast.BinaryOp:
		if v.Op != "||" {
			return true
		}
		var str, num bool
		for _, val := range p.Vals {
			if val.IsString() {
				str = true
			} else {
				num = true
			}
		}
		return !str || !num
	}
	return true
}

// ProbeGroup is a conjunction of index probes -- a candidate matches the group when
// it satisfies ALL of them. An empty Probes means the group is unconstrained (that
// disjunct can match anything), so a plan containing one cannot prune.
type ProbeGroup struct {
	Probes []Probe
}

// ProbePlan describes the query's index-satisfiable structure as a disjunction of
// conjunctive groups (DNF over the top-level `||` spine): a candidate satisfies the
// plan when it satisfies every probe of ANY group. A purely conjunctive query is a
// single group -- identical to Probes(). A disjunctive query like `(A && B) || C`
// yields one group per disjunct, which the planner executes as a union of
// intersections. Because each group is an over-approximation of its disjunct and the
// store re-verifies, the union is a sound candidate superset; a group with no probes
// makes the plan un-prunable (the caller then full-scans).
//
// The result is computed once and shared by every caller, which must not modify it.
func (q *Query) ProbePlan() []ProbeGroup {
	if q == nil || q.prog == nil || q.prog.expr == nil {
		return nil
	}
	q.planOnce.Do(func() { q.plan = q.computeProbePlan() })
	return q.plan
}

func (q *Query) computeProbePlan() []ProbeGroup {
	pc := q.probeCtx()
	exprGroups := pc.distributeDNF(q.foldedExpr())
	groups := make([]ProbeGroup, 0, len(exprGroups))
	for _, g := range exprGroups {
		var probes []Probe
		for _, c := range g {
			if p, ok := pc.probeFrom(c); ok {
				probes = append(probes, p)
			}
		}
		groups = append(groups, ProbeGroup{Probes: probes})
	}
	return groups
}

// maxDNFGroups bounds disjunctive-normal-form expansion so a predicate with many
// nested ORs (whose full DNF is a cross-product) cannot explode. Above it, distributeDNF
// falls back to top-level-only splitting (nested ORs then stay unprobed -- sound, just
// less selective).
const maxDNFGroups = 16

// distributeDNF turns a boolean predicate into disjunctive normal form -- a slice of
// conjunctive groups (each an AND-list of leaf expressions) whose union is the
// predicate -- distributing nested ORs (`A && (B || C)` -> `(A && B) || (A && C)`) up
// to maxDNFGroups. Beyond the bound it falls back to splitting only the top-level OR
// spine, leaving nested ORs intact.
func (pc probeCtx) distributeDNF(e ast.Expr) [][]ast.Expr {
	if groups, ok := pc.tryDNF(e); ok {
		return groups
	}
	var out [][]ast.Expr
	for _, d := range flattenOr(e, nil) {
		out = append(out, flattenAnd(d, nil))
	}
	return out
}

// tryDNF recursively builds the bounded DNF: OR concatenates disjunct groups, AND takes
// the cross-product of its operands' groups. ok is false if the group count would
// exceed maxDNFGroups.
//
// Every group slice it returns has a backing array of its own, so a caller may append
// to one without disturbing another.
func (pc probeCtx) tryDNF(e ast.Expr) ([][]ast.Expr, bool) {
	e = unparen(e)
	if b, ok := e.(*ast.BinaryOp); ok {
		switch b.Op {
		case "||":
			groups, t, ok := pc.orDNF(b)
			if !ok {
				return nil, false
			}
			return t.groups(groups), true
		case "&&":
			return pc.andDNF(b)
		}
	}
	return [][]ast.Expr{{e}}, true
}

// orTerm is what orDNF knows about one node of an `||` spine besides its groups.
type orTerm struct {
	expr ast.Expr // the node, parentheses removed
	// eq is set when the node is `Attr == literal`, or an `||` of those all on one
	// attribute: an OR-of-equalities that probeFrom plans as one `in` probe. on is then
	// the probe of its first disjunct, which names that attribute.
	eq bool
	on Probe
}

// groups returns the node's DNF groups: one group holding the node itself when it is an
// OR-of-equalities, which stays a leaf rather than becoming a group per value, and
// otherwise the groups orDNF built for it.
func (t orTerm) groups(built [][]ast.Expr) [][]ast.Expr {
	if t.eq {
		return [][]ast.Expr{{t.expr}}
	}
	return built
}

// orDNF is tryDNF for an `||` node. It visits each node of the spine once, deciding
// bottom-up whether the node is an OR-of-equalities on one attribute (see orTerm).
// Asking orEqProbe that at every node would flatten the node's whole subtree each time,
// which on a left-deep chain of n disjuncts costs O(n^2).
//
// The result is the one the top-down rule gives: a node that is an OR-of-equalities is
// a single leaf; any other node concatenates its operands' groups, and fails beyond
// maxDNFGroups. When the node is an OR-of-equalities its groups are nil; t.groups
// supplies them.
func (pc probeCtx) orDNF(b *ast.BinaryOp) ([][]ast.Expr, orTerm, bool) {
	lg, lt, ok := pc.orOperandDNF(b.Left)
	if !ok {
		return nil, orTerm{}, false
	}
	rg, rt, ok := pc.orOperandDNF(b.Right)
	if !ok {
		return nil, orTerm{}, false
	}
	// orEqProbe compares every disjunct's attribute with the first one's. sameProbeAttr
	// is an equivalence (case-folded equality, component by component), so comparing the
	// first disjunct of each operand says the same.
	if lt.eq && rt.eq && sameProbeAttr(lt.on, rt.on) {
		return nil, orTerm{expr: b, eq: true, on: lt.on}, true
	}
	l, r := lt.groups(lg), rt.groups(rg)
	if len(l)+len(r) > maxDNFGroups {
		return nil, orTerm{}, false
	}
	return append(l, r...), orTerm{expr: b}, true
}

// orOperandDNF is orDNF for one operand of an `||` node, which may itself be one.
func (pc probeCtx) orOperandDNF(e ast.Expr) ([][]ast.Expr, orTerm, bool) {
	e = unparen(e)
	if b, ok := e.(*ast.BinaryOp); ok && b.Op == "||" {
		return pc.orDNF(b)
	}
	if p, ok := pc.probeFrom(e); ok && p.Op == "==" && len(p.Vals) == 1 {
		return nil, orTerm{expr: e, eq: true, on: p}, true
	}
	g, ok := pc.tryDNF(e)
	return g, orTerm{expr: e}, ok
}

// andDNF is tryDNF for an `&&` node. It takes the cross-product over the node's whole
// `&&` spine at once, in spine order, which gives the groups -- and their order -- that
// nesting the products pairwise does. Each operand has at least one group, so a product
// over part of the spine never exceeds the product over all of it, and the bound is hit
// exactly when the pairwise products would hit it.
//
// Multiplying pairwise copies the left operand's conjuncts into a fresh group at every
// node, which on a left-deep chain of n conjuncts costs O(n^2). Here an operand with one
// group is appended to the groups in place, and only an operand with two or more groups
// -- at most log2(maxDNFGroups) of them can pass the bound -- copies the groups so far.
func (pc probeCtx) andDNF(b *ast.BinaryOp) ([][]ast.Expr, bool) {
	var acc [][]ast.Expr
	for i, c := range flattenAnd(b, nil) {
		g, ok := pc.tryDNF(c)
		if !ok || len(acc)*len(g) > maxDNFGroups {
			return nil, false
		}
		switch {
		case i == 0:
			acc = g
		case len(g) == 1:
			for j := range acc {
				acc[j] = append(acc[j], g[0]...)
			}
		default:
			out := make([][]ast.Expr, 0, len(acc)*len(g))
			for _, ga := range acc {
				for _, gb := range g {
					ng := make([]ast.Expr, 0, len(ga)+len(gb))
					ng = append(ng, ga...)
					ng = append(ng, gb...)
					out = append(out, ng)
				}
			}
			acc = out
		}
	}
	return acc, true
}

// flattenAnd collects the top-level `&&` conjuncts of e (unwrapping parentheses).
func flattenAnd(e ast.Expr, acc []ast.Expr) []ast.Expr {
	e = unparen(e)
	if b, ok := e.(*ast.BinaryOp); ok && b.Op == "&&" {
		acc = flattenAnd(b.Left, acc)
		acc = flattenAnd(b.Right, acc)
		return acc
	}
	return append(acc, e)
}

// flattenOr collects the top-level `||` disjuncts of e (unwrapping parentheses).
func flattenOr(e ast.Expr, acc []ast.Expr) []ast.Expr {
	e = unparen(e)
	if b, ok := e.(*ast.BinaryOp); ok && b.Op == "||" {
		acc = flattenOr(b.Left, acc)
		acc = flattenOr(b.Right, acc)
		return acc
	}
	return append(acc, e)
}

func unparen(e ast.Expr) ast.Expr {
	for {
		p, ok := e.(*ast.ParenExpr)
		if !ok || p.Inner == nil {
			return e
		}
		e = p.Inner
	}
}

// negFlip maps a comparison operator to the operator its NEGATION is equivalent to -- for the
// equality pair only. `!(x == c)` is `x != c` and `!(x != c)` is `x == c` for every value of x:
// the two forms are UNDEFINED or ERROR together (an absent value, a string against a number), and
// wherever both are defined they are exact complements -- a NaN is != c and is not == c, so even
// there negation and flip agree. That last part is where the ordering operators part company.
//
// THE FOUR ORDERING OPERATORS ARE DELIBERATELY ABSENT. `!(x <= c)` is NOT `x > c`. Every
// comparison with a NaN is false, so a stored NaN makes `x <= c` FALSE and `!(x <= c)` TRUE while
// `x > c` is FALSE. Flipping the operator loses exactly the NaN records: an undercount wherever a
// consumer answers from the probe, and -- because zone pruning gates the row scan -- a whole
// segment silently dropped from the scan itself. They get their own operator spelling instead
// (negOrdering), which every consumer that cannot honour the difference refuses by default.
var negFlip = map[string]string{"==": "!=", "!=": "=="}

// negOrdering spells the negation of an ordering comparison as a probe operator of its own,
// rather than as the flipped comparison it is not (see negFlip).
//
// A consumer may act on one of these only if it either evaluates the comparison on the stored
// value and negates the RESULT -- which gets NaN right for free and costs nothing -- or has
// PROVEN that the values it reasons about hold no NaN. Everything else (every index posting
// lookup, every string-dictionary prune, every estimate) must decline it, which the op-string
// switches do by default. The negated form is still a necessary condition for its conjunct, so
// declining only costs selectivity.
var negOrdering = map[string]string{"<": "!<", "<=": "!<=", ">": "!>", ">=": "!>="}

// operandFlip maps a comparison to the operator that holds when its operands are
// swapped (e.g. `5 < Memory` is `Memory > 5`).
var operandFlip = map[string]string{
	"==": "==", "!=": "!=", "<": ">", "<=": ">=", ">": "<", ">=": "<=",
	"is": "is", "isnt": "isnt", // =?= / =!= are symmetric
	// The negated orderings swap the same way: `!(5 < Memory)` is `!(Memory > 5)`.
	"!<": "!>", "!<=": "!>=", "!>": "!<", "!>=": "!<=",
}

// ProbeOf returns the index probe a single (already slot-rewritten) expression yields,
// or ok=false if it is not a recognizable Attr-OP-literal / presence / OR-of-equalities.
// Callers use it to tell an already-probeable leaf from an opaque one (e.g. before
// finite-domain materialization).
//
// It carries no join aliases, so `a.b` reads as a select into a nested record. The expression
// a caller hands it is one leaf of a predicate already rewritten into a single ad's frame,
// where that is what a select means.
func ProbeOf(e ast.Expr) (Probe, bool) { return probeCtx{}.probeFrom(e) }

// probeFrom classifies a single conjunct into a Probe.
func (pc probeCtx) probeFrom(c ast.Expr) (Probe, bool) {
	c = unparen(c)
	// !X -> handle the negatable forms: a flipped comparison, a negated presence
	// test (!(attr is undefined) is presence), or !isUndefined(attr) (presence).
	if u, ok := c.(*ast.UnaryOp); ok && u.Op == "!" {
		inner := unparen(u.Expr)
		if fc, ok := inner.(*ast.FunctionCall); ok {
			return pc.undefinedFuncProbe(fc, true)
		}
		if b, ok := inner.(*ast.BinaryOp); ok {
			if fl, ok := negFlip[b.Op]; ok {
				return pc.cmpProbe(fl, b.Left, b.Right)
			}
			// A negated ordering comparison keeps the negation in its operator rather than
			// flipping it away: the two are not the same predicate over a NaN (see negOrdering).
			if nf, ok := negOrdering[b.Op]; ok {
				return pc.cmpProbe(nf, b.Left, b.Right)
			}
			if b.Op == "is" || b.Op == "isnt" {
				if t, ok := pc.refVsUndefined(b.Left, b.Right); ok {
					if b.Op == "is" { // !(attr is undefined) -> present
						return t.probe("present", nil), true
					}
					return t.probe("absent", nil), true // !(attr isnt undefined) -> absent
				}
			}
		}
		// !attr -> a falsy truthiness test on a bare attribute (or path).
		if t, ok := pc.probeTargetOf(inner); ok {
			return t.probe("untruthy", nil), true
		}
		return Probe{}, false
	}
	// isUndefined(attr) is a presence probe (matches when attr is absent/undefined);
	// member(attr, {constants}) is set membership.
	if fc, ok := c.(*ast.FunctionCall); ok {
		if p, ok := pc.memberProbe(fc); ok {
			return p, true
		}
		if p, ok := pc.regexpPrefixProbe(fc); ok {
			return p, true
		}
		if p, ok := pc.textProbe(fc); ok {
			return p, true
		}
		return pc.undefinedFuncProbe(fc, false)
	}
	// A bare attribute reference (`HAS_CVMFS`) or path is a truthiness test. Only a categorical
	// index can answer it soundly (its exception set catches non-boolean values, so the
	// candidate set stays a superset the store re-verifies); catUsable maps it to == true.
	if t, ok := pc.probeTargetOf(c); ok {
		return t.probe("truthy", nil), true
	}
	b, ok := c.(*ast.BinaryOp)
	if !ok {
		return Probe{}, false
	}
	switch b.Op {
	case "==", "!=", "<", "<=", ">", ">=":
		return pc.cmpProbe(b.Op, b.Left, b.Right)
	case "is":
		// `attr =?= undefined` is a presence probe (matches when attr is absent /
		// evaluates undefined); the index answers it from its posted set.
		if t, ok := pc.refVsUndefined(b.Left, b.Right); ok {
			return t.probe("absent", nil), true
		}
		// `attr =?= literal` is exact (case-sensitive) identity: the "is" op reads the
		// index's exact-case postings (categorical) or the value posting (numeric, a
		// superset the store re-verifies).
		return pc.cmpProbe("is", b.Left, b.Right)
	case "isnt":
		// `attr =!= undefined` is a presence probe (matches when attr is defined).
		if t, ok := pc.refVsUndefined(b.Left, b.Right); ok {
			return t.probe("present", nil), true
		}
		// `attr =!= literal` = everything but the exact-case matches. Indexable for
		// categoricals via the exact-case postings (all-but-exact); for values it is
		// dropped in valUsable (int/real type-strictness makes the folded != path drop
		// records =!= should keep), falling back to a scan.
		return pc.cmpProbe("isnt", b.Left, b.Right)
	case "||":
		return pc.orEqProbe(b)
	}
	return Probe{}, false
}

// cmpProbe builds a probe from `Attr OP literal` or `literal OP Attr`, where Attr is a
// self-scoped reference or a path (see probeTargetOf).
func (pc probeCtx) cmpProbe(op string, left, right ast.Expr) (Probe, bool) {
	if t, ok := pc.probeTargetOf(left); ok {
		if v, ok := literalVal(right); ok {
			return t.probe(op, []classad.Value{v}), true
		}
	}
	if t, ok := pc.probeTargetOf(right); ok {
		if v, ok := literalVal(left); ok {
			return t.probe(operandFlip[op], []classad.Value{v}), true
		}
	}
	return Probe{}, false
}

// orEqProbe builds a set-membership probe from a `||`-chain in which every
// disjunct is `SameAttr == literal`.
func (pc probeCtx) orEqProbe(b *ast.BinaryOp) (Probe, bool) {
	disj := flattenOr(b, nil)
	var on Probe
	have := false
	vals := make([]classad.Value, 0, len(disj))
	for _, d := range disj {
		p, ok := pc.probeFrom(d)
		if !ok || p.Op != "==" || len(p.Vals) != 1 {
			return Probe{}, false
		}
		if !have {
			on, have = p, true
		} else if !sameProbeAttr(on, p) {
			return Probe{}, false
		}
		vals = append(vals, p.Vals[0])
	}
	if !have {
		return Probe{}, false
	}
	return Probe{Attr: on.Attr, Op: "in", Vals: vals, Path: on.Path}, true
}

// sameProbeAttr reports whether two probes constrain the same attribute. The names alone do
// not say: a path probe on `Res.Mem` and a probe on an attribute literally NAMED "Res.Mem"
// spell Attr identically, and so would a path {"a.b","c"} and a path {"a","b.c"} if a writer
// ever used a dotted attribute name. So the shape is compared component by component, and an
// OR over two different attributes stays unprobed rather than folding into one "in".
func sameProbeAttr(a, b Probe) bool {
	if len(a.Path) != len(b.Path) {
		return false
	}
	for i := range a.Path {
		if !strings.EqualFold(a.Path[i], b.Path[i]) {
			return false
		}
	}
	return strings.EqualFold(a.Attr, b.Attr)
}

// memberProbe builds a set-membership probe from member(attr, {c1, c2, ...}) or
// identicalMember(attr, {...}) over a self-scoped attribute and a list of constants.
//
// member is TRUE exactly when attr == some element is TRUE, which is what "in" means. An
// UNDEFINED or ERROR element is never == to anything, so it is dropped without changing the
// set. identicalMember is TRUE only where member is (=?= implies ==), so "in" is a sound
// superset for it -- except that =?= does find an UNDEFINED or ERROR element, which "in" cannot
// say (identicalMember(attr, {undefined}) holds where attr is absent), so such a list is not
// probed at all. ExactProbes knows the identicalMember probe is only a superset (probeIsExact).
//
// A list with no element left (`member(attr, {})`) can never be TRUE, but it is not probed:
// an empty "in" is not a shape the probe consumers are written for, and declining costs only
// selectivity.
func (pc probeCtx) memberProbe(fc *ast.FunctionCall) (Probe, bool) {
	identical, ok := isMemberFunc(fc.Name)
	if !ok || len(fc.Args) != 2 {
		return Probe{}, false
	}
	t, ok := pc.probeTargetOf(fc.Args[0])
	if !ok {
		return Probe{}, false
	}
	elems, ok := constListOf(fc.Args[1])
	if !ok {
		return Probe{}, false
	}
	vals := make([]classad.Value, 0, len(elems))
	for _, v := range elems {
		if v.IsUndefined() || v.IsError() {
			if identical {
				return Probe{}, false
			}
			continue
		}
		vals = append(vals, v)
	}
	if len(vals) == 0 {
		return Probe{}, false
	}
	return t.probe("in", vals), true
}

// probeTarget is the attribute a probe constrains: a top-level attribute, or a nested path.
type probeTarget struct {
	name string   // as the query spells it; a path is its components joined with "."
	path []string // nil for a top-level attribute, the components for a path
}

// probe builds a probe on this target. vals may be nil (a presence or truthiness probe).
func (t probeTarget) probe(op string, vals []classad.Value) Probe {
	return Probe{Attr: t.name, Op: op, Vals: vals, Path: t.path}
}

// probeTargetOf returns the attribute an expression probes: a self-scoped (unscoped or MY)
// attribute reference — the only references an index over the current ad can satisfy — or a
// SELECT chain rooted at one, `Res.Mem`, which an index on that path can satisfy.
//
// A chain rooted at a join ALIAS is deliberately NOT one: `j.Owner` is the other side of a
// join, an ad this collection's index says nothing about, and probing its own `j.Owner` path
// for it would hand back a candidate set filtered on a constraint the query never made. The
// aliases are the ones the program was compiled with; with none declared every select is a
// select into a nested record, which is what the compiler assumes about it too.
func (pc probeCtx) probeTargetOf(e ast.Expr) (probeTarget, bool) {
	switch v := unparen(e).(type) {
	case *ast.AttributeReference:
		if v.Scope == ast.NoScope || v.Scope == ast.MyScope {
			return probeTarget{name: v.Name}, true
		}
	case *ast.SelectExpr:
		return pc.selectTarget(v)
	}
	return probeTarget{}, false
}

// selectTarget turns a select chain into a path target. `a.b.c` parses as
// Select(Select(a, b), c), so the components come off root-last and are reversed.
func (pc probeCtx) selectTarget(sel *ast.SelectExpr) (probeTarget, bool) {
	comps := []string{sel.Attr}
	cur := unparen(sel.Record)
	for {
		s, ok := cur.(*ast.SelectExpr)
		if !ok {
			break
		}
		comps = append(comps, s.Attr)
		cur = unparen(s.Record)
	}
	root, ok := cur.(*ast.AttributeReference)
	if !ok || (root.Scope != ast.NoScope && root.Scope != ast.MyScope) {
		return probeTarget{}, false
	}
	if _, isAlias := pc.aliases[strings.ToLower(root.Name)]; isAlias {
		return probeTarget{}, false
	}
	comps = append(comps, root.Name)
	slices.Reverse(comps)
	return probeTarget{name: strings.Join(comps, "."), path: comps}, true
}

// refVsUndefined recognizes `attr is/isnt undefined` in either operand order,
// returning the self-scoped attribute (or path) it tests.
func (pc probeCtx) refVsUndefined(left, right ast.Expr) (probeTarget, bool) {
	if isUndefinedLit(right) {
		return pc.probeTargetOf(left)
	}
	if isUndefinedLit(left) {
		return pc.probeTargetOf(right)
	}
	return probeTarget{}, false
}

func isUndefinedLit(e ast.Expr) bool {
	_, ok := unparen(e).(*ast.UndefinedLiteral)
	return ok
}

// undefinedFuncProbe classifies isUndefined(attr) as a presence probe: bare it is
// "absent" (true when attr is undefined); negated (!isUndefined(attr)) it is
// "present". Any other function is not an index probe.
func (pc probeCtx) undefinedFuncProbe(fc *ast.FunctionCall, negated bool) (Probe, bool) {
	if !strings.EqualFold(fc.Name, "isUndefined") || len(fc.Args) != 1 {
		return Probe{}, false
	}
	t, ok := pc.probeTargetOf(fc.Args[0])
	if !ok {
		return Probe{}, false
	}
	op := "absent"
	if negated {
		op = "present"
	}
	return t.probe(op, nil), true
}

// literalVal converts a literal AST node to a classad.Value. Undefined/error
// literals are intentionally not index values.
func literalVal(e ast.Expr) (classad.Value, bool) {
	switch v := unparen(e).(type) {
	case *ast.IntegerLiteral:
		return classad.NewIntValue(v.Value), true
	case *ast.RealLiteral:
		return classad.NewRealValue(v.Value), true
	case *ast.StringLiteral:
		return classad.NewStringValue(v.Value), true
	case *ast.BooleanLiteral:
		return classad.NewBoolValue(v.Value), true
	}
	return classad.Value{}, false
}
