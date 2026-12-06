package vm

import (
	"cmp"
	"math"
	"math/bits"
	"slices"
	"strings"

	"github.com/PelicanPlatform/classad/classad"
)

// SCRIPT BUILT-INS: functions a script can call that a ClassAd expression cannot.
//
// ClassAd's built-in set is the reference engine's, and an expression means the same thing here as
// in every other ClassAd implementation; adding a name to it would fork that. A script is not an
// expression, and some of what a script needs -- the names of an ad's attributes, a sorted list, a
// list grown by one element -- has no ClassAd spelling at all. These live in the script compiler
// for that reason, and a ClassAd expression outside a script still finds none of them: `sort(L)` in
// a query constraint is an unknown function and evaluates to ERROR, exactly as before.
//
// THEIR NAMES ARE RESERVED. A script built-in is resolved when the script compiles, so a function
// registered under the same name afterwards would give the same source two meanings over the life of
// the process. classad.RegisterFunction therefore refuses these names (classad.ScriptBuiltinName),
// and no ClassAd built-in has one, so nothing outside a script answers to them and inside one they
// mean one thing. A script's own `def` is still tried first, as it always was, so a script that
// defined a helper called `sort` keeps calling its helper.
//
// THEY ARE CHARGED FOR THEIR WORK. The step budget is the engine's proxy for time (see step.go), and
// a call is one step. A call that sorts or copies n elements costs more than one step, so each of
// these reports the work it did beyond that -- elements compared, copied or produced, or eight bytes
// of string produced -- and the executor adds it to the charge. A result that would exceed the hard
// cap on a list's length or a string's size ends the run instead, as an exhausted budget does.
//
// THEY ARE ORDINARY STRICT CALLS once compiled: each argument is evaluated, the function sees
// values, and the result is a value. The compiled call carries the function itself (funcInfo.fn),
// so every executor dispatches it through the same path a built-in takes and none of them needs to
// know which table a name came from.
//
// A CALL INSIDE A DELEGATED SUBTREE IS REFUSED. A construct the compiler hands to the tree-walking
// evaluator -- an ad literal, a list literal evaluated against an ad, a lazy built-in -- resolves
// names against the ClassAd built-ins and the registry, where none of these is, and would answer
// ERROR. The refusal is the one a script's own function gets there, for the same reason.

// scriptBuiltin is one entry of the table: its arity and its implementation.
type scriptBuiltin struct {
	name     string // as documented
	min, max int
	fn       scriptFn
}

// scriptFn is a script built-in's implementation: the value, and the work done beyond the one step
// every call is charged, in steps. workOverCap means the result would exceed a hard cap.
type scriptFn func(ev *classad.Evaluator, args []classad.Value) (classad.Value, int)

// workOverCap is the work a call reports when its result would exceed a hard cap. No budget covers
// it, so the run ends as an exhausted budget ends it: it does not finish, and a registered function
// called on it returns ERROR.
const workOverCap = math.MaxInt

// maxScriptValueBytes is the largest value a script may build, by classad.Value.Footprint: eight
// bytes per scalar plus a string's length, counted through nested lists. A variable so a
// test can lower it; nothing else writes it.
//
// IT IS CHECKED WHERE A VALUE IS PRODUCED, not per built-in: on the result of every call -- a
// script built-in or a ClassAd one, so join, split, replace and the rest are covered with strcat
// and append -- of every strcat step, `+=`, list literal and delegated subtree, in every executor.
// Those are the only instructions that make a value rather than move or take apart one already
// made. Footprint counts a list nested in another as often as it appears, so a list built by
// nesting itself -- append(append({}, L), L) doubles the leaves for a constant few steps -- is
// measured as what it prints and ships as.
var maxScriptValueBytes int64 = 16 << 20

// captureWorkLimit bounds the evaluation one capture may do (see captured).
const captureWorkLimit = DefaultStepBudget

// captured is a list a script built, with every lazy list inside it evaluated -- data read from the
// ad, held by reference until now -- and the work that took. A list holding a lazy list has a
// Footprint of the lazy list's source, not of what it evaluates to, so a script that nests one in a
// list of its own could otherwise build a value far past the cap while measuring under it; and
// whoever printed, sent or read that value would evaluate the lazy part once per copy. Capturing at
// the point a script builds the list makes the value's footprint exact and puts the evaluation on
// this run's budget. Exceeding captureWorkLimit or the value cap ends the run (workOverCap).
//
// Only a list the script BUILDS is captured: a lazy list merely passed through -- bound to a local,
// returned -- is not expanded.
func captured(ev *classad.Evaluator, v classad.Value) (classad.Value, int) {
	if !v.IsList() {
		return v, 0
	}
	out, work, ok := ev.Capture(v, captureWorkLimit, maxScriptValueBytes)
	if !ok {
		return classad.NewErrorValue(), workOverCap
	}
	return out, int(work)
}

// capWork is workOverCap when v is larger than a script may build, and 0 otherwise.
func capWork(v classad.Value) int {
	if (v.IsString() || v.IsList()) && v.Footprint() > maxScriptValueBytes {
		return workOverCap
	}
	return 0
}

// produced applies the cap to a value an instruction produced along with the work it reported.
func produced(v classad.Value, work int) (classad.Value, int) {
	if capWork(v) != 0 {
		return classad.NewErrorValue(), workOverCap
	}
	return v, work
}

// chargeWork adds a call's work to steps, reporting false when that exhausts budget.
func chargeWork(steps, work, budget int) (int, bool) {
	if work <= 0 {
		return steps, true
	}
	if work > budget-steps {
		return budget + 1, false
	}
	return steps + work, true
}

// addWork adds two charges, saturating at workOverCap.
func addWork(a, b int) int {
	if a > workOverCap-b {
		return workOverCap
	}
	return a + b
}

// sortWork is the work of sorting n items: n times the comparisons per item, log2 n.
func sortWork(n int) int { return n * bits.Len(uint(n)) }

// scriptBuiltins is the table, by folded name.
var scriptBuiltins = map[string]*scriptBuiltin{
	"append": {name: "append", min: 2, max: 2, fn: builtinAppend},
	"attrs":  {name: "attrs", min: 1, max: 1, fn: builtinAttrs},
	"concat": {name: "concat", min: 2, max: 2, fn: builtinConcat},
	"sort":   {name: "sort", min: 1, max: 1, fn: builtinSort},
	"sqrt":   {name: "sqrt", min: 1, max: 1, fn: builtinSqrt},
}

// lookupScriptBuiltin returns the script built-in a call names, or nil.
func lookupScriptBuiltin(name string) *scriptBuiltin {
	return scriptBuiltins[strings.ToLower(name)]
}

// ScriptBuiltinNames returns the names of the functions a script can call beyond the ClassAd
// built-ins, sorted. classad reserves exactly these (classad.ScriptBuiltinNames).
func ScriptBuiltinNames() []string {
	out := make([]string, 0, len(scriptBuiltins))
	for _, b := range scriptBuiltins {
		out = append(out, b.name)
	}
	slices.Sort(out)
	return out
}

// applyFunc applies a compiled call, returning its value and the work it did beyond its one step. A
// script built-in carries its implementation; every other call is a strict ClassAd function, goes to
// the reference, and is charged its one step.
func applyFunc(ev *classad.Evaluator, f funcInfo, args []classad.Value) (classad.Value, int) {
	if f.fn != nil {
		return produced(f.fn(ev, args))
	}
	if f.script && f.name == "split" {
		if v, work, ok := scriptSplit(args); ok {
			return v, work
		}
	}
	v := classad.ApplyFunction(ev, f.name, args)
	if !f.script {
		return v, 0
	}
	return produced(v, inputsWork(args))
}

// defaultSplitDelims is split's delimiter set when none is given: comma plus whitespace.
const defaultSplitDelims = ", \t\r\n\v\f"

// scriptSplit is classad's split in a script, with the value cap checked as the tokens are counted:
// the list's footprint grows by each token's as the string is scanned, and a list that would pass
// maxScriptValueBytes ends the run before any of it is built. Checking the finished list instead let
// one split of an 8 MiB string allocate hundreds of MiB of elements first. ok=false for arguments
// that are not one or two strings, which classad answers (an ERROR) as before.
//
// The tokens are classad's (splitTokens restates splitDelimited), and the list is built only once
// it is known to fit, with its exact length.
func scriptSplit(args []classad.Value) (classad.Value, int, bool) {
	if len(args) < 1 || len(args) > 2 {
		return classad.Value{}, 0, false
	}
	str, err := args[0].StringValue()
	if err != nil {
		return classad.Value{}, 0, false
	}
	delim := defaultSplitDelims
	if len(args) == 2 {
		if delim, err = args[1].StringValue(); err != nil {
			return classad.Value{}, 0, false
		}
	}
	n, size := 0, int64(8) // a list's footprint: eight, plus each element's
	if !splitTokens(str, delim, func(tok string) bool {
		n++
		size += 8 + int64(len(tok))
		return size <= maxScriptValueBytes
	}) {
		return classad.NewErrorValue(), workOverCap, true
	}
	out := make([]classad.Value, 0, n)
	splitTokens(str, delim, func(tok string) bool {
		out = append(out, classad.NewStringValue(tok))
		return true
	})
	return classad.NewListValue(out), inputsWork(args), true
}

// splitTokens hands emit each token classad's split makes of str, in order, stopping when emit
// returns false; it reports whether it reached the end. A byte is a delimiter if it is in delim, a
// soft one if it is whitespace and a hard one otherwise. A run of content is one token, and a run of
// delimiters makes (hard delimiters in the run - 1) empty ones.
func splitTokens(str, delim string, emit func(string) bool) bool {
	isDelim := func(b byte) bool { return strings.IndexByte(delim, b) >= 0 }
	for i := 0; i < len(str); {
		if !isDelim(str[i]) {
			start := i
			for i < len(str) && !isDelim(str[i]) {
				i++
			}
			if !emit(str[start:i]) {
				return false
			}
			continue
		}
		hard := 0
		for i < len(str) && isDelim(str[i]) {
			switch str[i] {
			case ' ', '\t', '\n', '\v', '\f', '\r':
			default:
				hard++
			}
			i++
		}
		for k := 0; k < hard-1; k++ {
			if !emit("") {
				return false
			}
		}
	}
	return true
}

// listElems materializes a list value's elements. ok=false for anything that is not a list.
//
// A lazy list -- one read from an ad -- is evaluated in the scope it captured, as part of ev's
// evaluation, which is what every list-consuming ClassAd built-in does with one.
func listElems(ev *classad.Evaluator, v classad.Value) ([]classad.Value, bool) {
	if !v.IsList() {
		return nil, false
	}
	els, err := ev.ListElements(v)
	return els, err == nil
}

// builtinAttrs is attrs(ad): the names of the ad's own attributes, as strings, as the ad spells
// them, ordered by name compared case-insensitively.
//
// THE ORDER IS A FUNCTION OF THE NAMES ALONE. An ad does not keep one order: one parsed from text
// holds its attributes in the order written, one built by inserting holds them in insertion order,
// and one that crossed the wire holds them in whatever order the sender serialized. A script that
// iterates attrs() and stops early, or builds a list from it, would otherwise give a different
// answer for the same ad depending on how it arrived. Sorting here rather than trusting
// GetAttributes' order is deliberate: a nested ad is a view whose attribute list is the order it was
// written in, not a sorted one.
//
// The names folded with strings.ToLower are distinct -- ClassAd names are case-insensitive, so an ad
// cannot hold two that fold alike -- so the order is total and needs no tiebreak.
//
// UNDEFINED is UNDEFINED, ERROR is ERROR, and anything that is not an ad is ERROR. Only the ad's own
// attributes are listed; a name it would resolve through a parent scope is not one of them.
//
// Charged as sorting the names.
func builtinAttrs(_ *classad.Evaluator, args []classad.Value) (classad.Value, int) {
	v := args[0]
	switch {
	case v.IsUndefined():
		return classad.NewUndefinedValue(), 0
	case !v.IsClassAd():
		return classad.NewErrorValue(), 0
	}
	ad, err := v.ClassAdValue()
	if err != nil || ad == nil {
		return classad.NewErrorValue(), 0
	}
	names := ad.GetAttributes()
	type keyed struct{ fold, name string }
	ks := make([]keyed, len(names))
	for i, n := range names {
		ks[i] = keyed{strings.ToLower(n), n}
	}
	slices.SortFunc(ks, func(a, b keyed) int { return strings.Compare(a.fold, b.fold) })
	out := make([]classad.Value, len(ks))
	for i, k := range ks {
		out[i] = classad.NewStringValue(k.name)
	}
	return classad.NewListValue(out), sortWork(len(ks))
}

// builtinSqrt is sqrt(x), defined as pow(x, 0.5) value for value -- including pow's treatment of
// UNDEFINED as ERROR, a string as ERROR, and a negative number as NaN. Defining it by an expression
// the reference engine already has is what gives it an oracle.
func builtinSqrt(ev *classad.Evaluator, args []classad.Value) (classad.Value, int) {
	return classad.ApplyFunction(ev, "pow", []classad.Value{args[0], classad.NewRealValue(0.5)}), 0
}

// builtinSort is sort(list): the list's elements in ascending order.
//
// TWO KINDS OF LIST SORT, and nothing else does:
//
//   - every element a NUMBER -- an integer, a real, or a boolean, which ClassAd arithmetic and
//     comparison treat as 0 or 1 -- ordered numerically by EXACT value, so an integer and a real
//     compare without rounding the integer and the order is total. NaN orders before every other
//     number. Adjacent elements of the result therefore always satisfy ClassAd's `<=`, which
//     compares an integer and a real after converting the integer, so it may call two elements
//     equal that this order does not.
//   - every element a STRING, ordered as ClassAd's `<` orders strings: case-insensitively.
//
// Anything else is ERROR: a list mixing numbers and strings, or holding an UNDEFINED, an ERROR, a
// list or an ad. `<` gives none of those an order, and a sort that dropped them would change the
// list's length behind the caller's back. Filter first.
//
// THE SORT IS STABLE, so elements that compare equal -- 1 and 1.0, true and 1, "a" and "A" -- keep
// the order they had, and each element keeps its own value and type. The empty list sorts to itself.
// UNDEFINED is UNDEFINED and any other argument that is not a list is ERROR. Charged n log n.
func builtinSort(ev *classad.Evaluator, args []classad.Value) (classad.Value, int) {
	v := args[0]
	if v.IsUndefined() {
		return classad.NewUndefinedValue(), 0
	}
	els, ok := listElems(ev, v)
	if !ok {
		return classad.NewErrorValue(), 0
	}
	out := append([]classad.Value(nil), els...)
	if len(out) == 0 {
		return classad.NewListValue(out), 0
	}
	if out[0].IsString() {
		// The strings are read once, up front: a sort compares each element many times, and an
		// element that is not a string is an answer, not a comparison.
		strs := make([]string, len(out))
		for k, e := range out {
			s, err := e.StringValue()
			if err != nil {
				return classad.NewErrorValue(), 0
			}
			strs[k] = s
		}
		idx := make([]int, len(out))
		for k := range idx {
			idx[k] = k
		}
		slices.SortStableFunc(idx, func(a, b int) int { return classad.CompareStringsFold(strs[a], strs[b]) })
		sorted := make([]classad.Value, len(out))
		for k, j := range idx {
			sorted[k] = out[j]
		}
		return classad.NewListValue(sorted), sortWork(len(sorted))
	}
	type num struct {
		isInt bool
		i     int64
		r     float64
	}
	nums := make([]num, len(out))
	for k, e := range out {
		var err error
		switch {
		case e.IsInteger():
			var i int64
			i, err = e.IntValue()
			nums[k] = num{isInt: true, i: i, r: float64(i)}
		case e.IsBool():
			var b bool
			b, err = e.BoolValue()
			i := int64(0)
			if b {
				i = 1
			}
			nums[k] = num{isInt: true, i: i, r: float64(i)}
		case e.IsReal():
			var r float64
			r, err = e.RealValue()
			nums[k] = num{r: r}
		default:
			return classad.NewErrorValue(), 0
		}
		if err != nil {
			return classad.NewErrorValue(), 0
		}
	}
	idx := make([]int, len(out))
	for k := range idx {
		idx[k] = k
	}
	slices.SortStableFunc(idx, func(a, b int) int {
		x, y := nums[a], nums[b]
		switch {
		case x.isInt && y.isInt:
			return cmp.Compare(x.i, y.i)
		case x.isInt:
			return cmpIntReal(x.i, y.r)
		case y.isInt:
			return -cmpIntReal(y.i, x.r)
		}
		return cmp.Compare(x.r, y.r)
	})
	sorted := make([]classad.Value, len(out))
	for k, j := range idx {
		sorted[k] = out[j]
	}
	return classad.NewListValue(sorted), sortWork(len(sorted))
}

// strcatStep is one argument of a native strcat: the reference's strcat over the value accumulated
// so far and the next argument. See OpStrcatStep for the chain this is a link of.
//
// It is exact because strcat's result is the concatenation of each argument's string form with the
// first UNDEFINED or ERROR winning, and acc is either a string -- every argument so far had one --
// or that winning UNDEFINED or ERROR, which strcat(acc, arg) keeps.
//
// It is charged one step per eight bytes of the string it produces, and a string past
// maxScriptValueBytes ends the run: the chain copies the accumulated string at every step, and
// `s = strcat(s, s)` doubles one per trip.
func strcatStep(ev *classad.Evaluator, acc, arg classad.Value) (classad.Value, int) {
	v := classad.ApplyFunction(ev, "strcat", []classad.Value{acc, arg})
	if !v.IsString() {
		return v, 0
	}
	str, err := v.StringValue()
	if err != nil {
		return v, 0
	}
	return produced(v, len(str)/8)
}

// cmpIntReal compares an integer with a real by their exact values. A NaN real orders first.
func cmpIntReal(i int64, r float64) int {
	switch {
	case r != r:
		return 1
	case r >= 0x1p63:
		return -1
	case r < -0x1p63:
		return 1
	}
	t := math.Trunc(r)
	if ti := int64(t); i != ti {
		return cmp.Compare(i, ti)
	}
	return cmp.Compare(t, r)
}

// LIST GROWTH. ClassAd has no way to make a list longer: `list + list` is ERROR in the reference
// engine, and `+` keeps that meaning everywhere, a script included. A script accumulating values --
// an aggregate's state, above all -- grows a list with these two functions, or with `+=` on a
// list-valued local, which concatenates (see addAssign).
//
// Both build a new, eager list and leave their arguments alone: a list value is shared freely, so
// growing one in place would change it for every holder.

// builtinAppend is append(list, v): list with v added as its last element. v may be any value,
// UNDEFINED and ERROR included, exactly as an element of a list literal may: append({a, b}, v) is
// {a, b, v}. A list argument that is UNDEFINED is UNDEFINED; one that is ERROR or not a list is
// ERROR.
//
// Charged the elements it produces, len(list)+1, so growing a list one append at a time is charged
// the quadratic copying it does. A result past maxScriptValueBytes ends the run (applyFunc).
func builtinAppend(ev *classad.Evaluator, args []classad.Value) (classad.Value, int) {
	l, v := args[0], args[1]
	if l.IsUndefined() {
		return classad.NewUndefinedValue(), 0
	}
	els, ok := listElems(ev, l)
	if !ok {
		return classad.NewErrorValue(), 0
	}
	out := make([]classad.Value, len(els), len(els)+1)
	copy(out, els)
	res, w := captured(ev, classad.NewListValue(append(out, v)))
	return res, addWork(len(out)+1, w)
}

// builtinConcat is concat(a, b): a's elements followed by b's. ERROR if either argument is ERROR,
// then UNDEFINED if either is UNDEFINED, then ERROR unless both are lists.
//
// Charged the elements it produces; a result past maxScriptValueBytes ends the run.
func builtinConcat(ev *classad.Evaluator, args []classad.Value) (classad.Value, int) {
	return concatValues(ev, args[0], args[1])
}

func concatValues(ev *classad.Evaluator, a, b classad.Value) (classad.Value, int) {
	switch {
	case a.IsError() || b.IsError():
		return classad.NewErrorValue(), 0
	case a.IsUndefined() || b.IsUndefined():
		return classad.NewUndefinedValue(), 0
	}
	as, okA := listElems(ev, a)
	bs, okB := listElems(ev, b)
	if !okA || !okB {
		return classad.NewErrorValue(), 0
	}
	n := len(as) + len(bs)
	out := make([]classad.Value, 0, n)
	res, w := captured(ev, classad.NewListValue(append(append(out, as...), bs...)))
	return res, addWork(n, w)
}

// opAddAssign is the operator `x += e` compiles to: `+`, except that a list on the left
// concatenates. It is an operator string rather than an opcode because it is a binary operator in
// every respect the compiler and the executors care about -- two operands, one value, one charged
// step -- and differs from `+` only in the value it computes for one pair of operand types.
const opAddAssign = "+="

// addAssign is the value of `x += e`, given x and e.
//
// THE ONE EXCEPTION TO `x += e` BEING `x = x + e`: when x is a list, the value is concat(x, e).
// For every other left operand it is `+`, unchanged. And because concat answers as `+` does for
// every right operand that is not a list -- UNDEFINED for UNDEFINED, ERROR for ERROR or a scalar --
// the two differ for exactly one pair of operand types: a list added to a list, which `+` calls
// ERROR and this concatenates. The type of x is known only per record, so the decision is made here,
// on the value, and not by the compiler.
//
// The work it reports is concat's on a list -- the elements produced -- and nothing otherwise.
func addAssign(ev *classad.Evaluator, x, e classad.Value) (classad.Value, int) {
	if x.IsList() {
		return concatValues(ev, x, e)
	}
	return ev.ApplyBinaryOp("+", x, e), 0
}

// applyBinop applies a compiled binary operator, returning its value and the work it did beyond its
// one step: the reference's operator, which does none, or addAssign for `+=`.
//
// `+=` builds a value, so its result is held to the value cap; no other operator can build one
// larger than its operands.
func applyBinop(ev *classad.Evaluator, op string, l, r classad.Value) (classad.Value, int) {
	if op == opAddAssign {
		return produced(addAssign(ev, l, r))
	}
	return ev.ApplyBinaryOp(op, l, r), 0
}

// INPUT CHARGES FOR CLASSAD'S OWN OPERATIONS IN A SCRIPT. A ClassAd built-in or operator over a list
// or a long string does work in proportion to it -- sum walks every element, == compares every byte
// -- for the one step its instruction is charged, so a loop of them over a capped list ran a full
// budget for something like a hundred CPU-minutes. In a script each such call and operator is also
// charged for its inputs: a list operand's length plus one, a string operand's length in 64-byte
// units. Both are functions of the operand's value alone, so the vector executor bills the same
// amount per lane (see VecScratch.chargeLane), reading a string lane's length and a list column's
// per-record bounds. An ordinary expression is never charged this way: it answers what
// classad.Eval answers.

// stringChargeBytes is how many bytes of a string operand cost one step.
const stringChargeBytes = 64

// inputWork is the input charge for one operand.
func inputWork(v classad.Value) int {
	switch {
	case v.IsString():
		if s, err := v.StringValue(); err == nil {
			return len(s) / stringChargeBytes
		}
	case v.IsList():
		return v.ListLen() + 1
	}
	return 0
}

// inputsWork is the input charge for a call's or an operator's operands, saturating.
func inputsWork(args []classad.Value) int {
	w := 0
	for _, a := range args {
		w = addWork(w, inputWork(a))
	}
	return w
}

// cellWork is inputWork for element i of a vector, which is never a list.
func cellWork(v *Vec, i int) int64 {
	if v.Mask || (rawSupported && v.Raw != nil) {
		return 0
	}
	if st, _, str := v.Cell(i); st == VsString {
		return int64(len(str) / stringChargeBytes)
	}
	return 0
}

// hasChargedString reports whether any of the first n elements of v is a string that inputWork
// charges for.
func hasChargedString(v *Vec, n int) bool {
	if v.Mask || (rawSupported && v.Raw != nil) {
		return false
	}
	if v.Const {
		n = min(n, 1)
	}
	for i := 0; i < n; i++ {
		if st, _, str := v.Cell(i); st == VsString && len(str) >= stringChargeBytes {
			return true
		}
	}
	return false
}
