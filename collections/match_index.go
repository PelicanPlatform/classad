package collections

import (
	"math"
	"sort"
	"strings"
	"sync/atomic"

	"github.com/PelicanPlatform/classad/ast"
	"github.com/PelicanPlatform/classad/classad"
	"github.com/PelicanPlatform/classad/collections/vm"
)

// matchIndexPlan derives an index candidate pre-filter (A2) from the job's
// Requirements: it rewrites Requirements into a predicate over the *slot* --
// TARGET.attr becomes the slot's own attribute, and every target-independent job
// reference is baked to its constant value -- then extracts that predicate's
// index-satisfiable conjuncts and matches them against the collection's configured
// indexes. An empty result means no usable constraint (Match then scans every slot).
//
// It is sound by construction: the rewrite can only ever yield probes on the slot's
// own attributes compared to job constants, and Match re-verifies every candidate
// with the full bilateral MatchClassAd, so a dropped or over-broad probe costs only
// selectivity, never correctness.
func (c *Collection) matchIndexPlan(job *classad.ClassAd, js *jobScope) []usableProbe {
	if !c.spec.Load().any() {
		return nil // no indexes configured: nothing to plan against
	}
	return c.planIndex(c.slotProbes(job, js))
}

// slotProbes rewrites the job's Requirements into a slot-side predicate and extracts
// its index-satisfiable probes: the resource attributes the match filters slots on.
// They drive the candidate pre-filter (matchIndexPlan) when covered by an index, and
// -- recorded as demand even when nothing is indexed -- let SuggestIndexes recommend
// indexing exactly those attributes to speed the match.
func (c *Collection) slotProbes(job *classad.ClassAd, js *jobScope) []vm.Probe {
	reqExpr := jobRequirementsExpr(job)
	if reqExpr == nil {
		return nil
	}
	return vm.Compile(rewriteForSlot(reqExpr, js, nil, false)).Probes()
}

// MatchExplain describes how matchmaking a specific job against this (resource)
// collection would execute: the job's Requirements rewritten over the slot (with the
// job's attributes baked to constants), the index-satisfiable probes that rewrite
// yields, and which of them prune candidates via a configured index.
type MatchExplain struct {
	// HasRequirements is false when the job has no Requirements (it then matches every
	// slot -- a full scan with no pruning).
	HasRequirements bool `json:"hasRequirements"`
	// SlotPredicate is the job's Requirements rewritten over the slot: TARGET.attr
	// becomes the slot's own attribute and every job reference is baked to its value,
	// e.g. `Memory >= 4096 && Arch == "X86_64"`. This is the predicate whose probes
	// drive candidate pruning (the bilateral match still re-verifies every candidate).
	SlotPredicate string `json:"slotPredicate"`
	// Probes are the rewritten predicate's index-satisfiable conjuncts and their index
	// status on the resource collection.
	Probes []ProbeExplain `json:"probes"`
	// IndexUsable is how many probes prune via an index.
	IndexUsable int `json:"indexUsable"`
	// Plan is the access path over the resource slots: "empty" (the request contradicts
	// itself, so no slot can match), "indexed" (visit only candidate slots),
	// "parallel-scan", or "serial-scan" (match every slot).
	Plan        string `json:"plan"`
	Parallelism int    `json:"parallelism"`
	Shards      int    `json:"shards"`
	// TotalResources is the resource (slot) count, the denominator for selectivity.
	TotalResources int `json:"totalResources"`
	// EvalOrder is the top-level && conjuncts in the order the bilateral match evaluates
	// them (after short-circuit reordering), each tagged with its role: an active pruning
	// probe, or a re-check whose selectivity (from the index, when available) drove where
	// it sorts. It makes the ordering transparent -- e.g. an always-true capability flag
	// appears last as a ~99%-true re-check, not a candidate filter.
	EvalOrder []ConjunctExplain `json:"evalOrder,omitempty"`
}

// ConjunctExplain is one top-level && conjunct in the match's evaluation order.
type ConjunctExplain struct {
	// Text is the conjunct rewritten over the slot (job refs baked, TARGET scope dropped).
	Text string `json:"text"`
	// Probed is true when the conjunct is covered by an active index probe -- it prunes
	// the candidate set before the bilateral re-verify.
	Probed bool `json:"probed"`
	// Indexed is true when the conjunct's selectivity is estimable from an index (a
	// superset of Probed: it also covers bare boolean flags, which are estimable via
	// `attr == true` but are not extracted as pushdown probes).
	Indexed bool `json:"indexed"`
	// HasSelectivity reports whether TrueFrac is populated.
	HasSelectivity bool `json:"hasSelectivity"`
	// TrueFrac is the estimated fraction of slots for which the conjunct holds.
	TrueFrac float64 `json:"trueFrac"`
	// ResourceSide is true for a conjunct that came from the MATCH's resource-side filter
	// (WHERE TARGET / NOPREEMPT) rather than the job's Requirements. It is applied to
	// matched candidates as a post-filter, so it re-checks rather than prunes today.
	ResourceSide bool `json:"resourceSide,omitempty"`
}

// conjunctExplains breaks reqExpr's top-level && spine into per-conjunct explanations in
// evaluation order, each tagged as an active pruning probe or a re-check with its
// index-estimated selectivity. reqExpr is expected already short-circuit-reordered.
func (c *Collection) conjunctExplains(reqExpr ast.Expr, js *jobScope) []ConjunctExplain {
	conj := flattenChain(reqExpr, "&&")
	out := make([]ConjunctExplain, 0, len(conj))
	seen := map[string]bool{}
	for _, cj := range conj {
		ce := ConjunctExplain{Text: classad.FoldConstants(displayRewrite(cj, js)).String()}
		if seen[ce.Text] { // a Requirements that repeats a conjunct shows it once
			continue
		}
		seen[ce.Text] = true
		// Active pushdown probe? (real probeFrom coverage -- what the Probes block lists).
		realPred := c.materializeFinite(rewriteForSlot(cj, js, nil, false))
		if len(c.planIndex(vm.Compile(realPred).Probes())) > 0 {
			ce.Probed = true
		}
		// Selectivity from the index, including bare-boolean flags (synthBoolProbe).
		if frac, ok := c.operandTrueProb(cj, js); ok {
			ce.Indexed = true
			ce.HasSelectivity = true
			ce.TrueFrac = frac
		}
		out = append(out, ce)
	}
	return out
}

// ExplainMatch reports how matchmaking job against this collection would execute: it
// rewrites the job's Requirements over the slot (baking the job's attribute values to
// constants), extracts the index-satisfiable probes, and reports which are covered by a
// configured index and the resulting access path. targetConstraint, if non-empty, is the
// MATCH's resource-side filter (WHERE TARGET, including NOPREEMPT's `State =!= "Claimed"`)
// -- already slot-scoped -- which is melded into the shown predicate, probes, and
// evaluation order so the explanation reflects the full effective slot filter. No I/O
// beyond reading the spec.
func (c *Collection) ExplainMatch(job *classad.ClassAd, targetConstraint string) MatchExplain {
	total := c.Len()
	ex := MatchExplain{Parallelism: c.queryPar, Shards: len(c.shards), TotalResources: total}
	reqExpr := jobRequirementsExpr(job)
	if reqExpr == nil {
		ex.Plan = scanPlanName(c.queryPar) // no Requirements: every slot is a candidate
		c.meldTargetConstraint(&ex, targetConstraint)
		sortEvalOrder(&ex)
		return ex
	}
	ex.HasRequirements = true
	js := jobValues(job)
	// Show the conjuncts in the order the match's job-side verdict evaluates them, so
	// the explanation reflects real evaluation order (cheap, most-decisive conjunct first).
	if ordered := orderedConjunction(reqExpr, c.conjunctOrder(reqExpr, js)); ordered != nil {
		reqExpr = ordered
	}
	// Display: honest, baked, de-duplicated (functions kept, not shown as undefined).
	ex.SlotPredicate = slotDisplayExpr(reqExpr, js)
	// Per-conjunct evaluation order (probe vs re-check + selectivity), so the reordering
	// is transparent -- an always-true indexed flag reads as a late re-check, not a probe.
	ex.EvalOrder = c.conjunctExplains(reqExpr, js)
	// Probes: from the probe rewrite (opaque functions -> undefined, so they drop).
	slotQ := vm.Compile(c.slotMatchExpr(reqExpr, js))
	plan := slotQ.ProbePlan()
	groups, prunable := c.planIndexGroups(plan)
	if frac, ok := c.planFrac(groups); prunable && ok && frac > maxPushdownFrac {
		prunable = false // estimated to barely prune -> a scan is cheaper
	}
	if slotQ.ReadsCurrentTime() {
		prunable = false // see slotMatchPlan
	}
	for _, g := range plan {
		// Report the merged probe's selectivity for every range conjunct folded into it,
		// matching what the planner probes (see ExplainQuery).
		merges := rangeMerges(c.planIndex(g.Probes))
		for _, p := range g.Probes {
			pe := ProbeExplain{Attr: p.Attr, Op: p.Op}
			var up usableProbe
			var isUsable bool
			pe.Indexed, pe.Kind, up, isUsable = c.probeIndexKind(p)
			up = applyMerge(merges, up, &pe)
			if isUsable {
				ex.IndexUsable++
				if cand, covered := c.estimateCandidates(up); covered {
					pe.HasSelectivity = true
					pe.EstCandidates = clampEst(cand, total)
					if total > 0 {
						pe.Selectivity = math.Min(1, cand/float64(total))
					}
				}
			}
			ex.Probes = append(ex.Probes, pe)
		}
	}
	switch {
	case unsatisfiableGroups(groups):
		// The job's Requirements, with its constants baked in, contradict themselves: no
		// slot can ever match, and the negotiator visits none.
		ex.Plan = "empty"
	case prunable:
		ex.Plan = "indexed"
	default:
		ex.Plan = scanPlanName(c.queryPar)
	}
	c.meldTargetConstraint(&ex, targetConstraint)
	sortEvalOrder(&ex)
	return ex
}

// sortEvalOrder presents the effective slot filter in the order work happens: index
// probes prune at candidate generation (shown first, most-eliminating first -- lowest
// true-fraction), then the per-candidate re-checks in their short-circuit order. Without
// this a highly selective pushed-down probe (a NOPREEMPT `State =!= "Claimed"` that cuts
// 90% of slots) would appear last just because it was melded in after the job conjuncts.
func sortEvalOrder(ex *MatchExplain) {
	sort.SliceStable(ex.EvalOrder, func(i, j int) bool {
		a, b := ex.EvalOrder[i], ex.EvalOrder[j]
		if a.Probed != b.Probed {
			return a.Probed // candidate-generation probes first (they prune upfront)
		}
		if a.Probed { // among probes, most-eliminating first; unknown selectivity last
			if a.HasSelectivity != b.HasSelectivity {
				return a.HasSelectivity
			}
			if a.HasSelectivity && a.TrueFrac != b.TrueFrac {
				return a.TrueFrac < b.TrueFrac
			}
		}
		return false // re-checks keep their short-circuit (reorder) order
	})
}

// meldTargetConstraint folds the MATCH resource-side filter (WHERE TARGET / NOPREEMPT)
// into the explanation: it appends the constraint to the displayed slot predicate, adds
// its index-satisfiable probes to the probe list (they now narrow the candidate scan --
// the pushdown), and appends its conjuncts to the evaluation order tagged ResourceSide.
// The constraint is already slot-scoped (it filters resource attributes directly), so no
// TARGET rewrite is needed.
func (c *Collection) meldTargetConstraint(ex *MatchExplain, targetConstraint string) {
	if strings.TrimSpace(targetConstraint) == "" {
		return
	}
	q, err := vm.Parse(targetConstraint)
	if err != nil {
		return
	}
	expr := classad.FoldConstants(q.Expr())
	disp := expr.String()
	if ex.SlotPredicate == "" {
		ex.SlotPredicate = disp
	} else {
		ex.SlotPredicate += " && " + disp
	}
	ex.HasRequirements = true
	tot := float64(c.Len())
	total := c.Len()
	// The resource filter's index-satisfiable probes now narrow candidates (pushdown), so
	// they join the probe list and index-usable count.
	for _, p := range q.Probes() {
		pe := ProbeExplain{Attr: p.Attr, Op: p.Op}
		var up usableProbe
		var isUsable bool
		pe.Indexed, pe.Kind, up, isUsable = c.probeIndexKind(p)
		if isUsable {
			ex.IndexUsable++
			if cand, covered := c.estimateCandidates(up); covered {
				pe.HasSelectivity = true
				pe.EstCandidates = clampEst(cand, total)
				if total > 0 {
					pe.Selectivity = math.Min(1, cand/float64(total))
				}
			}
		}
		ex.Probes = append(ex.Probes, pe)
	}
	seen := map[string]bool{}
	for _, ce := range ex.EvalOrder {
		seen[ce.Text] = true
	}
	for _, cj := range flattenChain(expr, "&&") {
		ce := ConjunctExplain{Text: classad.FoldConstants(cj).String(), ResourceSide: true}
		if seen[ce.Text] {
			continue
		}
		seen[ce.Text] = true
		ups := c.planIndex(vm.Compile(cj).Probes())
		if len(ups) > 0 {
			ce.Probed = true
			frac, anyCovered := 1.0, false
			for _, up := range ups {
				if cand, covered := c.estimateCandidates(up); covered {
					anyCovered = true
					frac *= math.Min(1, cand/tot)
				}
			}
			if anyCovered && tot > 0 {
				ce.Indexed = true
				ce.HasSelectivity = true
				ce.TrueFrac = frac
			}
		}
		ex.EvalOrder = append(ex.EvalOrder, ce)
	}
}

func scanPlanName(queryPar int) string {
	if queryPar > 1 {
		return "parallel-scan"
	}
	return "serial-scan"
}

// rewriteForSlot turns the job's Requirements into an equivalent predicate over a
// slot, for index-probe extraction:
//
//   - TARGET.attr -> the slot's own (self-scoped) attribute, so a probe on it maps to
//     the slot index.
//   - MY.attr / unscoped / PARENT.attr (a job reference) -> see slotFrameRef: the
//     job's constant value when it has one; TARGET.attr (the job's attribute, opaque to
//     folding and probes, so its conjunct is dropped) when the value depends on the
//     slot or is a list/record; the slot's own attribute for an unscoped name the job
//     does not define.
//   - literals pass through; arithmetic/negation over baked constants is left for the
//     probe extractor's constant folding.
//
// ifThenElse/ternary/elvis are recursed into (their arguments rewritten) so a guard
// that becomes constant after baking can collapse under constant folding -- e.g. a
// modern WithinResourceLimits' disk term guarded by `catalogs is undefined`. When such
// a guard's reference is an UNSCOPED attribute absent from the job, substituting
// undefined is an approximation (unscoped refs fall through to the slot at eval time);
// rewriteForSlot records it in `assumed` (only inside a control-flow construct, where
// it can actually enable a fold) so slotMatchPlan can add a sound `name isnt undefined`
// exception disjunct. Other function calls keep their (rewritten) arguments; record
// literals and unrecognized nodes become an opaque TARGET reference.
func rewriteForSlot(e ast.Expr, js *jobScope, assumed map[string]bool, inCtrl bool) ast.Expr {
	switch n := e.(type) {
	case *ast.AttributeReference:
		if n.Scope == ast.TargetScope {
			if strings.EqualFold(n.Name, "CurrentTime") {
				// TARGET.CurrentTime is the slot's own CurrentTime, the time when the slot
				// lacks it. The slot-frame form would read CurrentTime, which makes the
				// whole plan decline (slotMatchPlan); kept opaque, only its conjunct drops.
				return &ast.AttributeReference{Name: opaqueSlotRef, Scope: ast.TargetScope}
			}
			return &ast.AttributeReference{Name: n.Name, Scope: ast.NoScope}
		}
		ref, absentUnscoped := slotFrameRef(n, js)
		if absentUnscoped && inCtrl && assumed != nil {
			assumed[n.Name] = true // unscoped + absent inside a guard: assumed undefined
			return &ast.UndefinedLiteral{}
		}
		return ref
	case *ast.BinaryOp:
		return &ast.BinaryOp{Op: n.Op, Left: rewriteForSlot(n.Left, js, assumed, inCtrl), Right: rewriteForSlot(n.Right, js, assumed, inCtrl)}
	case *ast.UnaryOp:
		return &ast.UnaryOp{Op: n.Op, Expr: rewriteForSlot(n.Expr, js, assumed, inCtrl)}
	case *ast.ParenExpr:
		return &ast.ParenExpr{Inner: rewriteForSlot(n.Inner, js, assumed, inCtrl)}
	case *ast.ConditionalExpr:
		return &ast.ConditionalExpr{
			Condition: rewriteForSlot(n.Condition, js, assumed, true),
			TrueExpr:  rewriteForSlot(n.TrueExpr, js, assumed, true),
			FalseExpr: rewriteForSlot(n.FalseExpr, js, assumed, true),
		}
	case *ast.ElvisExpr:
		return &ast.ElvisExpr{
			Left:  rewriteForSlot(n.Left, js, assumed, true),
			Right: rewriteForSlot(n.Right, js, assumed, true),
		}
	case *ast.FunctionCall:
		if strings.EqualFold(n.Name, "textMatchAll") {
			// Searches whichever ad it is evaluated in: the job's here, the slot's after the
			// rewrite, where a slot's text index would answer it. Opaque.
			return &ast.AttributeReference{Name: opaqueSlotRef, Scope: ast.TargetScope}
		}
		// Keep the function (arguments baked) rather than collapsing it to undefined:
		// it yields no index probe on its own, but finite-domain materialization can
		// turn a pure function of one low-cardinality indexed attribute into a
		// membership probe. ifThenElse's arguments are in a control-flow context.
		ctrl := inCtrl || strings.EqualFold(n.Name, "ifThenElse")
		args := make([]ast.Expr, len(n.Args))
		for i := range n.Args {
			args[i] = rewriteForSlot(n.Args[i], js, assumed, ctrl)
		}
		return &ast.FunctionCall{Name: n.Name, Args: args}
	case *ast.SubscriptExpr:
		return &ast.SubscriptExpr{Container: rewriteForSlot(n.Container, js, assumed, inCtrl), Index: rewriteForSlot(n.Index, js, assumed, inCtrl)}
	case *ast.SelectExpr:
		return &ast.SelectExpr{Record: rewriteForSlot(n.Record, js, assumed, inCtrl), Attr: n.Attr}
	case *ast.IntegerLiteral, *ast.RealLiteral, *ast.StringLiteral, *ast.BooleanLiteral,
		*ast.UndefinedLiteral, *ast.ErrorLiteral:
		return e
	case *ast.ListLiteral:
		elems := make([]ast.Expr, len(n.Elements))
		for i := range n.Elements {
			elems[i] = rewriteForSlot(n.Elements[i], js, assumed, inCtrl)
		}
		return &ast.ListLiteral{Elements: elems}
	default:
		// A record literal or unrecognized node: opaque. Not the undefined literal --
		// that is a value, which folding or finite-domain materialization would use.
		return &ast.AttributeReference{Name: opaqueSlotRef, Scope: ast.TargetScope}
	}
}

// opaqueSlotRef names the stand-in rewriteForSlot uses for an expression it cannot
// rewrite: a TARGET reference (the job side in the slot's frame), which constant
// folding and probe extraction leave alone. It is never evaluated.
const opaqueSlotRef = "_opaque_"

// slotMatchExpr rewrites the job's Requirements over the slot and returns the sound
// pushdown predicate: the rewritten predicate OR one `name isnt undefined` disjunct per
// unscoped attribute the rewrite had to assume undefined inside a guard. Including a
// slot where an assumed attribute is actually present keeps the pushdown sound (there
// the approximation may not hold, so the candidate is visited and re-verified); a slot
// where it is absent is covered by the main predicate.
func (c *Collection) slotMatchExpr(reqExpr ast.Expr, js *jobScope) ast.Expr {
	assumed := map[string]bool{}
	pred := rewriteForSlot(reqExpr, js, assumed, false)
	// Finite-domain materialization: turn opaque pure functions of a single
	// low-cardinality categorical attribute into membership probes.
	pred = c.materializeFinite(pred)
	// Deterministic order for a stable plan/explain.
	names := make([]string, 0, len(assumed))
	for name := range assumed {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		exc := &ast.BinaryOp{
			Op:    "isnt",
			Left:  &ast.AttributeReference{Name: name, Scope: ast.NoScope},
			Right: &ast.UndefinedLiteral{},
		}
		pred = &ast.BinaryOp{Op: "||", Left: pred, Right: exc}
	}
	return pred
}

// slotDisplayExpr rewrites the job's Requirements over the slot for a HUMAN-READABLE
// explanation: like rewriteForSlot it maps TARGET.attr to the slot's own attribute and
// bakes the job's constant values, but it PRESERVES functions and control-flow (their
// arguments baked) instead of collapsing them to undefined. So an opaque conjunct reads
// as `HasFileTransfer && stringListIMember("osdf", HasFileTransferPluginMethods)` -- what
// it really is -- rather than `HasFileTransfer && undefined`. It is display-only; probe
// extraction uses slotMatchExpr. Top-level conjuncts are de-duplicated (a Requirements
// that repeats `TARGET.HasSingularity` shows it once).
func slotDisplayExpr(reqExpr ast.Expr, js *jobScope) string {
	folded := classad.FoldConstants(displayRewrite(reqExpr, js))
	conj := dedupConjuncts(folded)
	parts := make([]string, len(conj))
	for i, c := range conj {
		parts[i] = c.String()
	}
	return strings.Join(parts, " && ")
}

func displayRewrite(e ast.Expr, js *jobScope) ast.Expr {
	switch n := e.(type) {
	case *ast.AttributeReference:
		if n.Scope == ast.TargetScope {
			return &ast.AttributeReference{Name: n.Name, Scope: ast.NoScope}
		}
		ref, _ := slotFrameRef(n, js)
		return ref
	case *ast.BinaryOp:
		return &ast.BinaryOp{Op: n.Op, Left: displayRewrite(n.Left, js), Right: displayRewrite(n.Right, js)}
	case *ast.UnaryOp:
		return &ast.UnaryOp{Op: n.Op, Expr: displayRewrite(n.Expr, js)}
	case *ast.ParenExpr:
		return &ast.ParenExpr{Inner: displayRewrite(n.Inner, js)}
	case *ast.ConditionalExpr:
		return &ast.ConditionalExpr{Condition: displayRewrite(n.Condition, js), TrueExpr: displayRewrite(n.TrueExpr, js), FalseExpr: displayRewrite(n.FalseExpr, js)}
	case *ast.ElvisExpr:
		return &ast.ElvisExpr{Left: displayRewrite(n.Left, js), Right: displayRewrite(n.Right, js)}
	case *ast.FunctionCall:
		args := make([]ast.Expr, len(n.Args))
		for i := range n.Args {
			args[i] = displayRewrite(n.Args[i], js)
		}
		return &ast.FunctionCall{Name: n.Name, Args: args}
	case *ast.SubscriptExpr:
		return &ast.SubscriptExpr{Container: displayRewrite(n.Container, js), Index: displayRewrite(n.Index, js)}
	case *ast.SelectExpr:
		return &ast.SelectExpr{Record: displayRewrite(n.Record, js), Attr: n.Attr}
	default:
		return e
	}
}

// dedupConjuncts flattens the top-level && spine and drops later conjuncts equal (by
// unparsed text) to an earlier one, preserving first-seen order.
func dedupConjuncts(e ast.Expr) []ast.Expr {
	var out []ast.Expr
	seen := map[string]bool{}
	var walk func(ast.Expr)
	walk = func(x ast.Expr) {
		if p, ok := x.(*ast.ParenExpr); ok {
			walk(p.Inner)
			return
		}
		if b, ok := x.(*ast.BinaryOp); ok && b.Op == "&&" {
			walk(b.Left)
			walk(b.Right)
			return
		}
		if s := x.String(); !seen[s] {
			seen[s] = true
			out = append(out, x)
		}
	}
	walk(e)
	return out
}

// impureFuncs are functions whose value is not a pure function of their arguments
// (nondeterministic or context-dependent), so finite-domain materialization -- which
// evaluates an expression over an attribute's known values -- must not touch them.
var impureFuncs = map[string]bool{"random": true, "time": true, "eval": true, "unparse": true, "textmatchall": true}

// maxMaterializeCard bounds how many distinct values an attribute may have to be worth
// materializing a predicate over (evaluate the predicate once per value).
const maxMaterializeCard = 256

// isPureExpr reports whether e uses only pure functions, so evaluating it over a finite
// set of attribute values is deterministic and sound.
func isPureExpr(e ast.Expr) bool {
	pure := true
	var walk func(ast.Expr)
	walk = func(x ast.Expr) {
		if !pure || x == nil {
			return
		}
		switch n := x.(type) {
		case *ast.FunctionCall:
			if impureFuncs[strings.ToLower(n.Name)] {
				pure = false
				return
			}
			for _, a := range n.Args {
				walk(a)
			}
		case *ast.BinaryOp:
			walk(n.Left)
			walk(n.Right)
		case *ast.UnaryOp:
			walk(n.Expr)
		case *ast.ParenExpr:
			walk(n.Inner)
		case *ast.ConditionalExpr:
			walk(n.Condition)
			walk(n.TrueExpr)
			walk(n.FalseExpr)
		case *ast.ElvisExpr:
			walk(n.Left)
			walk(n.Right)
		case *ast.SubscriptExpr:
			walk(n.Container)
			walk(n.Index)
		case *ast.SelectExpr:
			walk(n.Record)
		}
	}
	walk(e)
	return pure
}

// distinctCatValues returns up to max distinct exact-case values of a categorically
// indexed attribute across the live segment indexes, or nil if the attribute is not
// categorically indexed or has more than max distinct values (too many to materialize).
func (c *Collection) distinctCatValues(attr string, limit int) []string {
	spec := c.spec.Load()
	if spec == nil {
		return nil
	}
	var id uint32
	var ok bool
	if spec.inline {
		id, ok = spec.nameToID[strings.ToLower(attr)]
	} else {
		id, ok = c.intern.LookupID(attr)
	}
	if !ok {
		return nil
	}
	if _, isCat := spec.cat[id]; !isCat {
		return nil
	}
	seen := map[string]bool{}
	var out []string
	add := func(v string) bool {
		if !seen[v] {
			seen[v] = true
			out = append(out, v)
		}
		return len(out) <= limit
	}
	for _, sh := range c.shards {
		_, wins := sh.snapshot()
		for _, w := range wins {
			si := w.seg.readIdx()
			if si == nil {
				continue
			}
			if !si.catCanonicalValues(id, add) {
				releaseWindows(wins)
				return nil
			}
		}
		releaseWindows(wins)
	}
	return out
}

// catCanonicalValues emits each distinct canonical spelling of categorical attribute id:
// the canonical form of every case-uniform bucket (from post + exactCase) plus every
// mixed-case exact spelling (from exact). Mirrors what the sidecar's exact-case run stores.
func (si *segIndex) catCanonicalValues(id uint32, add func(string) bool) bool {
	cp := si.cat[id]
	if cp == nil {
		return true
	}
	for f := range cp.post {
		if ec, has := cp.exactCase[f]; has {
			v := f
			if ec != "" {
				v = ec
			}
			if !add(v) {
				return false
			}
		}
	}
	for e := range cp.exact {
		if !add(e) {
			return false
		}
	}
	return true
}

// catValueCount returns the number of records spelling categorical attribute id exactly
// key. It reuses exactBitmap's case-uniform/mixed-case resolution, so it agrees with an
// equality probe on the same spelling by construction.
func (si *segIndex) catValueCount(id uint32, key string) (uint64, bool) {
	cp := si.cat[id]
	if cp == nil {
		return 0, false
	}
	bm := cp.exactBitmap(key)
	if bm == nil {
		return 0, false
	}
	return bm.GetCardinality(), true
}

// materializeFinite walks the boolean tree of a slot predicate and replaces each opaque
// leaf that is a pure function of a single low-cardinality categorical attribute with an
// equivalent membership disjunction (attr == v1 || ...), by evaluating the leaf over the
// attribute's distinct values. This turns e.g. versionGE(split(CondorVersion)[1], "25.0")
// into an indexable `CondorVersion in {passing versions}`. It is sound: the function is
// pure, so evaluating over the complete indexed value set is an equivalence for the
// indexed prefix, and the store re-verifies every candidate regardless.
func (c *Collection) materializeFinite(e ast.Expr) ast.Expr {
	switch n := e.(type) {
	case *ast.ParenExpr:
		return &ast.ParenExpr{Inner: c.materializeFinite(n.Inner)}
	case *ast.BinaryOp:
		if n.Op == "&&" || n.Op == "||" {
			return &ast.BinaryOp{Op: n.Op, Left: c.materializeFinite(n.Left), Right: c.materializeFinite(n.Right)}
		}
		return c.tryMaterializeLeaf(e)
	case *ast.UnaryOp:
		if n.Op == "!" {
			return &ast.UnaryOp{Op: "!", Expr: c.materializeFinite(n.Expr)}
		}
		return c.tryMaterializeLeaf(e)
	default:
		return c.tryMaterializeLeaf(e)
	}
}

func (c *Collection) tryMaterializeLeaf(leaf ast.Expr) ast.Expr {
	// Already a usable index probe (e.g. Arch == "X86_64", Disk >= 4096)? Leave it.
	if p, ok := vm.ProbeOf(leaf); ok {
		if len(c.planIndex([]vm.Probe{p})) > 0 {
			return leaf
		}
	}
	// Materialization folds an OPAQUE function of a categorical into a membership probe;
	// a leaf with no function call (a bare boolean flag, a plain comparison) has nothing
	// to fold, and enumerating an attribute's domain over it would only risk a too-narrow
	// probe (e.g. a bare bool over a boolean-posted categorical). Leave those alone -- the
	// probe extractor / bare-boolean estimator handle them directly.
	if !containsFunctionCall(leaf) {
		return leaf
	}
	if !isPureExpr(leaf) {
		return leaf
	}
	// A leaf that still reads the job (a target-dependent attribute or an opaque
	// stand-in) has no value from the slot attribute alone.
	if refersToJob(leaf) {
		return leaf
	}
	refs := vm.SelfRefs(leaf)
	if len(refs) != 1 {
		return leaf // needs exactly one slot attribute's domain
	}
	attr := refs[0]
	values := c.distinctCatValues(attr, maxMaterializeCard)
	if values == nil {
		return leaf // not categorically indexed, or too many values
	}
	passingFolded := map[string]bool{}
	var passing []string
	for _, v := range values {
		ad := classad.New()
		insertCatValue(ad, attr, v) // typed insert so boolean "true"/"false" evaluate correctly
		// Truthy, not just TRUE: && and || read a nonzero number as TRUE, so a leaf that
		// yields 5 for this value still satisfies the predicate around it.
		if b, ok := truthOf(ad.EvaluateExpr(leaf)); ok && b {
			if f := strings.ToLower(v); !passingFolded[f] {
				passingFolded[f] = true
				passing = append(passing, f)
			}
		}
	}
	m := membershipExpr(attr, passing)
	// The membership is undefined on a slot without the attribute, but the leaf need not
	// be: `ifThenElse(isUndefined(V), true, ...)` is TRUE there, and its negation is TRUE
	// where the leaf is FALSE. Carry the leaf's value on such a slot into the probe form.
	absentRef := &ast.AttributeReference{Name: attr, Scope: ast.NoScope}
	switch b, ok := truthOf(classad.New().EvaluateExpr(leaf)); {
	case ok && b:
		return &ast.BinaryOp{Op: "||", Left: m, Right: &ast.BinaryOp{Op: "is", Left: absentRef, Right: &ast.UndefinedLiteral{}}}
	case ok:
		return &ast.BinaryOp{Op: "&&", Left: &ast.BinaryOp{Op: "isnt", Left: absentRef, Right: &ast.UndefinedLiteral{}}, Right: m}
	}
	return m
}

// truthOf is how && and || read v: a boolean, or a number (nonzero is TRUE). ok is false
// for undefined, error and every other type.
func truthOf(v classad.Value) (b, ok bool) {
	switch {
	case v.IsBool():
		b, err := v.BoolValue()
		return b, err == nil
	case v.IsInteger():
		i, err := v.IntValue()
		return i != 0, err == nil
	case v.IsReal():
		r, err := v.RealValue()
		return r != 0, err == nil
	}
	return false, false
}

// insertCatValue inserts a categorical index value into ad for materialization,
// preserving boolean type: a value posted as "true"/"false" (how indexRecord keys a
// boolean attribute) is inserted as a bool so the folded function evaluates on the real
// value; everything else is a string.
func insertCatValue(ad *classad.ClassAd, attr, v string) {
	switch v {
	case "true":
		ad.InsertAttrBool(attr, true)
	case "false":
		ad.InsertAttrBool(attr, false)
	default:
		ad.InsertAttrString(attr, v)
	}
}

// containsFunctionCall reports whether e contains a function call anywhere -- the only
// thing finite-domain materialization can fold (a bare ref or plain comparison has none).
func containsFunctionCall(e ast.Expr) bool {
	found := false
	var walk func(ast.Expr)
	walk = func(x ast.Expr) {
		if found || x == nil {
			return
		}
		switch n := x.(type) {
		case *ast.FunctionCall:
			found = true
		case *ast.ParenExpr:
			walk(n.Inner)
		case *ast.UnaryOp:
			walk(n.Expr)
		case *ast.BinaryOp:
			walk(n.Left)
			walk(n.Right)
		case *ast.SubscriptExpr:
			walk(n.Container)
			walk(n.Index)
		case *ast.SelectExpr:
			walk(n.Record)
		case *ast.ConditionalExpr:
			walk(n.Condition)
			walk(n.TrueExpr)
			walk(n.FalseExpr)
		case *ast.ElvisExpr:
			walk(n.Left)
			walk(n.Right)
		}
	}
	walk(e)
	return found
}

// membershipExpr builds `attr == v1 || attr == v2 || ...` (folds to an `in` probe), or
// the literal false when no value passes.
func membershipExpr(attr string, values []string) ast.Expr {
	if len(values) == 0 {
		return &ast.BooleanLiteral{Value: false}
	}
	sort.Strings(values) // deterministic
	var e ast.Expr
	for _, v := range values {
		eq := &ast.BinaryOp{Op: "==", Left: &ast.AttributeReference{Name: attr, Scope: ast.NoScope}, Right: &ast.StringLiteral{Value: v}}
		if e == nil {
			e = eq
		} else {
			e = &ast.BinaryOp{Op: "||", Left: e, Right: eq}
		}
	}
	return e
}

// slotMatchPlan builds the DNF index plan for matching job against this collection: the
// slot predicate (with undefined-guard exceptions) compiled to a probe plan and matched
// to the configured indexes. prunable is false when some disjunct is unconstrained (the
// caller then full-scans / re-verifies every slot).
func (c *Collection) slotMatchPlan(job *classad.ClassAd, js *jobScope) (groups [][]usableProbe, prunable bool) {
	reqExpr := jobRequirementsExpr(job)
	if reqExpr == nil {
		return nil, false
	}
	q := vm.Compile(c.slotMatchExpr(reqExpr, js))
	if q.ReadsCurrentTime() {
		// The probes assume a slot does not define CurrentTime, and a slot may.
		return nil, false
	}
	plan := q.ProbePlan()
	groups, prunable = c.planIndexGroups(plan)
	if frac, ok := c.planFrac(groups); prunable && ok && frac > maxPushdownFrac {
		// The estimated candidate union is nearly the whole set -- the index would
		// visit almost every slot, so the bilateral match saves little over a plain
		// scan while paying the bitmap build. Scan instead.
		return nil, false
	}
	return groups, prunable
}

// maxPushdownFrac is the estimated candidate-union fraction above which the pushdown is
// not worth its overhead (the plan barely prunes), so the caller full-scans instead.
const maxPushdownFrac = 0.95

// planFrac estimates the fraction of records the DNF groups' candidate union visits: a
// group's fraction is its probes' selectivities combined by conjunctSelectivity, and the
// union is 1 - prod(1 - group_frac). estimable is false when any probe lacks a selectivity
// estimate (e.g. the segment indexes aren't built yet) -- the caller must then NOT gate,
// since it cannot tell whether the pushdown prunes.
func (c *Collection) planFrac(groups [][]usableProbe) (frac float64, estimable bool) {
	return c.planFracScoped(groups, nil)
}

// planFracScoped is planFrac for a read scoped by zs: candidates are estimated over the segments
// the read walks -- a segment its zone maps rule out is never read, so its candidates are not the
// read's -- and divided, as always, by the whole store's count. The denominator stays the store's
// deliberately: once zone pruning has narrowed a read to a few segments, an index walk and a scan
// of them read the same records, so the gate's verdict hardly moves the cost there, while a
// denominator of the surviving records would flip such reads from indexed to scan and make a
// probe's selectivity a share of a different set of segments for every query. With nothing ruled
// out the estimate is exactly planFrac's.
func (c *Collection) planFracScoped(groups [][]usableProbe, zs *zoneScope) (frac float64, estimable bool) {
	if c.Len() <= 0 {
		return 0, false
	}
	// Every probe of every group is estimated in one walk over the segments (estimateCandidatesMany),
	// not one walk per probe.
	var flat []usableProbe
	for _, g := range groups {
		flat = append(flat, g...)
	}
	cands := make([]float64, len(flat))
	covs := make([]bool, len(flat))
	c.estimateCandidatesMany(flat, cands, covs, zs)
	total := float64(c.Len())
	prodComplement := 1.0
	sel := make([]float64, 0, 8)
	k := 0
	for _, g := range groups {
		sel = sel[:0]
		for range g {
			cand, covered := cands[k], covs[k]
			k++
			if !covered {
				return 0, false // no stats: don't gate (default to pushing down)
			}
			sel = append(sel, math.Min(1, cand/total))
		}
		prodComplement *= 1 - conjunctSelectivity(sel)
	}
	return 1 - prodComplement, true
}

// conjunctSelectivity combines per-probe selectivities into one for the conjunction,
// damping the independence assumption rather than taking the raw product.
//
// Multiplying is right only if the attributes are independent, and in the ads this store
// holds they emphatically are not: a slot's Memory, Cpus, and Disk scale together with the
// machine, Arch and OpSys are near-constant within a pool, and a job's RequestMemory and
// RequestCpus move together. The raw product therefore compounds an error once per extra
// conjunct -- `Memory >= 4096 && Cpus >= 8 && Disk >= 100000` reads as 0.1% selective when
// the three conditions largely pick out the same big machines and the truth is nearer 5%.
// Underestimating that badly is what makes the pushdown gate (maxPushdownFrac) believe an
// index will prune when it will not.
//
// So: sort ascending and damp each successive term by a square root -- s1 * s2^(1/2) *
// s3^(1/4) * s4^(1/8), the most selective probe counting in full. It interpolates between
// full independence and full correlation (where the answer would be s1 alone), needs no
// multi-column statistics, and is monotone: adding a conjunct never raises the estimate.
// The same exponential-backoff form SQL Server adopted in 2014 for the same reason.
//
// This is an estimate used only to ORDER work and to decide scan-vs-pushdown; it never
// changes a result. sel is reordered in place.
func conjunctSelectivity(sel []float64) float64 {
	switch len(sel) {
	case 0:
		return 1
	case 1:
		return sel[0]
	}
	sort.Float64s(sel)
	frac, exp := 1.0, 1.0
	for _, s := range sel {
		frac *= math.Pow(s, exp)
		exp /= 2
		if exp < minDampExp {
			break // the remaining terms cannot move the estimate materially
		}
	}
	return frac
}

// minDampExp stops the backoff once a conjunct's exponent makes it a no-op: at 1/64 even a
// selectivity of 0.001 contributes a factor of 0.9. Bounds the loop on a wide conjunction.
const minDampExp = 1.0 / 64

// valueToLiteral converts a scalar classad.Value to its literal AST node, or nil for
// undefined/error/list/nested-ad values (which cannot serve as an index constant).
func valueToLiteral(v classad.Value) ast.Expr {
	switch {
	case v.IsBool():
		b, _ := v.BoolValue() //nolint:errcheck // guarded by the type check above
		return &ast.BooleanLiteral{Value: b}
	case v.IsInteger():
		i, _ := v.IntValue() //nolint:errcheck // guarded by the type check above
		return &ast.IntegerLiteral{Value: i}
	case v.IsReal():
		f, _ := v.RealValue() //nolint:errcheck // guarded by the type check above
		return &ast.RealLiteral{Value: f}
	case v.IsString():
		s, _ := v.StringValue() //nolint:errcheck // guarded by the type check above
		return &ast.StringLiteral{Value: s}
	}
	return nil
}

// indexedMatches matches only the candidate slots the pre-filter selected, fanning
// out across shards when the worker budget allows. Each candidate is fully matched
// with MatchClassAd (plus the wire-native reject), so the index only narrows which
// slots are visited -- correctness is unchanged from a full scan.
//
// No zone pruning: only an append-only collection keeps zone maps, and a matchmaking
// collection of slots is mutable.
func (c *Collection) indexedMatches(job *classad.ClassAd, groups [][]usableProbe, jp *jobPlan, deferMat bool) []rankedMatch {
	shards := c.shards

	W := 0
	jobText := job.StringWithPrivate()
	if _, err := classad.Parse(jobText); err == nil && c.qsem != nil && len(shards) >= 2 {
		want := c.queryPar
		if want > len(shards) {
			want = len(shards)
		}
		W = tryAcquire(c.qsem, want)
	}
	if W < 2 {
		for i := 0; i < W; i++ {
			<-c.qsem
		}
		orig := job.GetTarget()
		defer job.SetTarget(orig)
		mw := newMatchWorker(job, c, jp, deferMat)
		var out []rankedMatch
		for _, sh := range shards {
			c.scanShardCandidatesGroups(sh, groups, sealedUseFor(mw.keyless), func(w []byte, dict *segDictHandle) bool {
				if iw, ok := c.matchInline(mw, dict, w); ok {
					c.matchCandidate(iw, mw, &out)
				}
				return true
			})
		}
		return out
	}
	defer func() {
		for i := 0; i < W; i++ {
			<-c.qsem
		}
	}()

	// Per SHARD, not per worker -- see the same change in taskMatches. Stolen work made the
	// order of the match set depend on which worker happened to take which shard, and on how
	// many workers were acquired at all.
	perShard := make([][]rankedMatch, len(shards))
	var next int64
	var wg workerGroup
	for i := 0; i < W; i++ {
		wg.Go(func() {
			jobCopy, _ := classad.Parse(jobText) //nolint:errcheck // validated above
			mw := newMatchWorker(jobCopy, c, jp, deferMat)
			for {
				idx := int(atomic.AddInt64(&next, 1)) - 1
				if idx >= len(shards) {
					break
				}
				var local []rankedMatch
				c.scanShardCandidatesGroups(shards[idx], groups, sealedUseFor(mw.keyless), func(w []byte, dict *segDictHandle) bool {
					if iw, ok := c.matchInline(mw, dict, w); ok {
						c.matchCandidate(iw, mw, &local)
					}
					return true
				})
				perShard[idx] = local
			}
		})
	}
	wg.Wait()
	wg.rethrow()
	var out []rankedMatch
	for _, ls := range perShard {
		out = append(out, ls...)
	}
	return out
}

// overSelectivityGate reports whether an estimable plan is above the pushdown cost gate.
func overSelectivityGate(c *Collection, groups [][]usableProbe, zs *zoneScope) bool {
	frac, ok := c.planFracScoped(groups, zs)
	return ok && frac > maxPushdownFrac
}

// clampEst caps a reported candidate estimate at the collection's live count.
//
// The estimate is summed over segment indexes, which cover every record the index visits --
// including versions later superseded and not yet compacted away. That is the right quantity
// for ORDERING probes, since the index really does visit them, but it is not a number of ads:
// on a table with churn it exceeds the live count, and reporting "~157455 of 135814" reads as
// impossible rather than as "expect no pruning". Selectivity is already clamped the same way,
// so this only stops the two halves of one line disagreeing.
func clampEst(cand float64, total int) int64 {
	n := int64(cand + 0.5)
	if total > 0 && n > int64(total) {
		return int64(total)
	}
	return n
}
