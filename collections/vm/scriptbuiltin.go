package vm

import (
	"cmp"
	"math"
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
// THEY NEVER CHANGE WHAT A NAME ALREADY MEANS. A name the expression language knows -- a built-in
// or a registered function -- is resolved as it always was, before this table is consulted, so a
// process that registers its own `sort` gets its own `sort` inside scripts too and the two never
// disagree. A script's own `def` is tried before either, as it always was, so a script that defined
// a helper called `append` before this table existed keeps calling its helper.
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
	fn       func(ev *classad.Evaluator, args []classad.Value) classad.Value
}

// scriptBuiltins is the table, by folded name.
var scriptBuiltins = map[string]*scriptBuiltin{
	"attrs": {name: "attrs", min: 1, max: 1, fn: builtinAttrs},
	"sort":  {name: "sort", min: 1, max: 1, fn: builtinSort},
	"sqrt":  {name: "sqrt", min: 1, max: 1, fn: builtinSqrt},
}

// lookupScriptBuiltin returns the script built-in a call names, or nil when the name is not one or
// the expression language already gives it a meaning. See the file comment for why the second
// condition is part of the lookup rather than a policy at the call site.
func lookupScriptBuiltin(name string) *scriptBuiltin {
	b := scriptBuiltins[strings.ToLower(name)]
	if b == nil || classad.KnownFunctionName(name) {
		return nil
	}
	return b
}

// ScriptBuiltinNames returns the names of the functions a script can call beyond the ClassAd
// built-ins, sorted. A name the process has registered as a function of its own is still listed:
// the table is fixed, and the registration simply takes precedence where both apply.
func ScriptBuiltinNames() []string {
	out := make([]string, 0, len(scriptBuiltins))
	for _, b := range scriptBuiltins {
		out = append(out, b.name)
	}
	slices.Sort(out)
	return out
}

// applyFunc applies a compiled call. A script built-in carries its implementation; every other call
// is a strict ClassAd function and goes to the reference.
func applyFunc(ev *classad.Evaluator, f funcInfo, args []classad.Value) classad.Value {
	if f.fn != nil {
		return f.fn(ev, args)
	}
	return classad.ApplyFunction(ev, f.name, args)
}

// listElems materializes a list value's elements. ok=false for anything that is not a list.
//
// A lazy list -- one read from an ad -- is evaluated in the scope it captured, which is what every
// list-consuming ClassAd built-in does with one.
func listElems(v classad.Value) ([]classad.Value, bool) {
	if !v.IsList() {
		return nil, false
	}
	els, err := v.ListValue()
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
func builtinAttrs(_ *classad.Evaluator, args []classad.Value) classad.Value {
	v := args[0]
	switch {
	case v.IsUndefined():
		return classad.NewUndefinedValue()
	case !v.IsClassAd():
		return classad.NewErrorValue()
	}
	ad, err := v.ClassAdValue()
	if err != nil || ad == nil {
		return classad.NewErrorValue()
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
	return classad.NewListValue(out)
}

// builtinSqrt is sqrt(x), defined as pow(x, 0.5) value for value -- including pow's treatment of
// UNDEFINED as ERROR, a string as ERROR, and a negative number as NaN. Defining it by an expression
// the reference engine already has is what gives it an oracle.
func builtinSqrt(ev *classad.Evaluator, args []classad.Value) classad.Value {
	return classad.ApplyFunction(ev, "pow", []classad.Value{args[0], classad.NewRealValue(0.5)})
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
// UNDEFINED is UNDEFINED and any other argument that is not a list is ERROR.
func builtinSort(_ *classad.Evaluator, args []classad.Value) classad.Value {
	v := args[0]
	if v.IsUndefined() {
		return classad.NewUndefinedValue()
	}
	els, ok := listElems(v)
	if !ok {
		return classad.NewErrorValue()
	}
	out := append([]classad.Value(nil), els...)
	if len(out) == 0 {
		return classad.NewListValue(out)
	}
	if out[0].IsString() {
		for _, e := range out {
			if !e.IsString() {
				return classad.NewErrorValue()
			}
		}
		slices.SortStableFunc(out, func(a, b classad.Value) int {
			as, _ := a.StringValue()
			bs, _ := b.StringValue()
			return classad.CompareStringsFold(as, bs)
		})
		return classad.NewListValue(out)
	}
	type num struct {
		isInt bool
		i     int64
		r     float64
	}
	nums := make([]num, len(out))
	for k, e := range out {
		switch {
		case e.IsInteger():
			i, _ := e.IntValue()
			nums[k] = num{isInt: true, i: i, r: float64(i)}
		case e.IsBool():
			b, _ := e.BoolValue()
			i := int64(0)
			if b {
				i = 1
			}
			nums[k] = num{isInt: true, i: i, r: float64(i)}
		case e.IsReal():
			r, _ := e.RealValue()
			nums[k] = num{r: r}
		default:
			return classad.NewErrorValue()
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
	return classad.NewListValue(sorted)
}

// strcatStep is one argument of a native strcat: the reference's strcat over the value accumulated
// so far and the next argument. See OpStrcatStep for the chain this is a link of.
//
// It is exact because strcat's result is the concatenation of each argument's string form with the
// first UNDEFINED or ERROR winning, and acc is either a string -- every argument so far had one --
// or that winning UNDEFINED or ERROR, which strcat(acc, arg) keeps.
func strcatStep(ev *classad.Evaluator, acc, arg classad.Value) classad.Value {
	return classad.ApplyFunction(ev, "strcat", []classad.Value{acc, arg})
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
