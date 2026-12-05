package vm

import (
	"errors"
	"math"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/PelicanPlatform/classad/classad"
	"github.com/PelicanPlatform/classad/parser"
)

// THE CONSTRUCTS A SCRIPT COMPILES THAT AN EXPRESSION DELEGATES: a select, strcat, and the script
// built-ins attrs, sort and sqrt. Each was refused in a registered function, because the purity
// gate refuses anything handed to the tree-walking evaluator, and each is a construct an accounting
// report needs: a field of a nested statistics ad, the names in one, a median, a standard deviation.

// stringOf renders a value for comparison with a literal: lists as "{ a,b }", strings quoted, reals
// in the shortest form that reads back ("1.5", "4.0") rather than the unparser's %1.15E.
func stringOf(t *testing.T, v classad.Value) string {
	t.Helper()
	switch {
	case v.IsList():
		els, err := v.ListValue()
		if err != nil {
			t.Fatalf("list %s does not materialize", v)
		}
		parts := make([]string, len(els))
		for i, e := range els {
			parts[i] = stringOf(t, e)
		}
		return "{ " + strings.Join(parts, ",") + " }"
	case v.IsReal():
		r, _ := v.RealValue()
		out := strconv.FormatFloat(r, 'g', -1, 64)
		if !strings.ContainsAny(out, ".eIN") {
			out += ".0"
		}
		return out
	case v.IsString():
		str, _ := v.StringValue()
		return strconv.Quote(str)
	}
	out, ok := v.Unparse()
	if !ok {
		t.Fatalf("%s does not unparse", v)
	}
	return out
}

func adValue(t *testing.T, src string) classad.Value {
	t.Helper()
	return classad.NewClassAdValue(mustAd(t, src))
}

func listOf(t *testing.T, src string) classad.Value {
	t.Helper()
	e, err := parser.ParseExpr(src)
	if err != nil {
		t.Fatal(err)
	}
	return refEval(mustAd(t, `[]`), e)
}

// TestRegisteredFunctionCompilesTheScriptGaps is the reproduction: one module function per
// construct, each of which was refused with ErrReadsAd, compiled and called with argument values.
func TestRegisteredFunctionCompilesTheScriptGaps(t *testing.T) {
	stats := adValue(t, `[OsdfFilesCountTotal = 3; CedarFilesCountTotal = 2; zzOther = 7; CedarSizeBytesTotal = 100]`)
	for _, tc := range []struct {
		name, src string
		args      []classad.Value
		want      string
	}{
		{"select", "def f(s):\n    return s.OsdfFilesCountTotal\n", []classad.Value{stats}, "3"},
		{"select of a missing field", "def f(s):\n    return s.Nope ?: 0\n", []classad.Value{stats}, "0"},
		{"select through a local", "def f(s):\n    t = s\n    return t.CedarFilesCountTotal + 1\n", []classad.Value{stats}, "3"},
		{"select projects a list", "def f(l):\n    return l.A\n", []classad.Value{listOf(t, `{[A = 1], [B = 2], [A = 3]}`)}, "{ 1,undefined,3 }"},
		{"select of undefined", "def f(s):\n    return s.A\n", []classad.Value{classad.NewUndefinedValue()}, "undefined"},
		{"attrs", "def f(s):\n    return attrs(s)\n", []classad.Value{stats},
			`{ "CedarFilesCountTotal","CedarSizeBytesTotal","OsdfFilesCountTotal","zzOther" }`},
		{"attrs drives a loop", "def f(s):\n    n = 0\n    for k in attrs(s):\n        if regexp(\"FilesCountTotal$\", k):\n            n = n + s[k]\n    return n\n",
			[]classad.Value{stats}, "5"},
		{"sort", "def f(l):\n    return sort(l)\n", []classad.Value{listOf(t, `{3, 1.5, 2, -1}`)}, "{ -1,1.5,2,3 }"},
		{"sort strings", "def f(l):\n    return sort(l)\n", []classad.Value{listOf(t, `{"b", "C", "a"}`)}, `{ "a","b","C" }`},
		{"sqrt", "def f(x):\n    return sqrt(x)\n", ints(16), "4.0"},
		{"strcat", "def f(a, b):\n    return strcat(a, \"-\", b)\n", ints(1, 2), `"1-2"`},
		{"strcat stops at undefined", "def f(a, b):\n    return strcat(a, b)\n",
			[]classad.Value{classad.NewUndefinedValue(), classad.NewIntValue(1)}, "undefined"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := compileFunc(t, tc.src)
			if n := len(f.Program().nodes); n != 0 {
				t.Fatalf("%d delegated subtrees in a function that compiled; the purity gate should have refused it", n)
			}
			if got := stringOf(t, f.Call(tc.args)); got != tc.want {
				t.Errorf("got %s, want %s", got, tc.want)
			}
		})
	}
}

// TestExpressionsStillDelegate pins the gate: outside a script nothing changed. A select and strcat
// in an ordinary expression are still delegated subtrees, and a script built-in is an unknown
// function, which is ERROR -- what classad.Eval says.
func TestExpressionsStillDelegate(t *testing.T) {
	for _, src := range []string{`R.A`, `strcat(Owner, "x")`, `sort({2, 1})`, `sqrt(4)`, `attrs(R)`} {
		e, err := parser.ParseExpr(src)
		if err != nil {
			t.Fatal(err)
		}
		p := CompileProgram(e)
		if len(p.nodes) == 0 {
			t.Errorf("%s compiled natively outside a script", src)
		}
	}
	scope := mustAd(t, `[R = [A = 1]]`)
	for _, src := range []string{`sort({2, 1})`, `sqrt(4)`, `attrs(R)`} {
		e, _ := parser.ParseExpr(src)
		if got := Run(CompileProgram(e), scope); !got.IsError() {
			t.Errorf("%s outside a script = %s, want error: a script built-in is not a ClassAd function", src, got)
		}
	}
}

// scriptForms runs one compiled script every way this package can and requires that they agree:
// the register executor, the optimized register executor, the stack interpreter when the script
// has no statement-level control flow, and the charge in both forms.
func scriptForms(t *testing.T, label string, sp *ScriptProgram, scope *classad.ClassAd) classad.Value {
	t.Helper()
	got := RunRegisters(sp.RegProgram(), scope)
	if opt := RunRegisters(Optimize(sp.RegProgram(), AllPasses()), scope); !valuesEqual(got, opt) {
		t.Errorf("%s: optimized %s != unoptimized %s", label, describe(opt), describe(got))
	}
	p := sp.Program()
	if !p.hasStatements {
		ev := classad.NewEvaluator(scope)
		var stack classad.Value
		func() {
			defer classad.RecoverCyclic(&stack)
			stack, _, _, _ = exec(p, ev, make([]classad.Value, 0, 16), DefaultStepBudget)
		}()
		if !valuesEqual(got, stack) {
			t.Errorf("%s: stack %s != register %s", label, describe(stack), describe(got))
		}
		if s, r := stackSteps(p, scope), regSteps(sp.RegProgram(), scope); s != r {
			t.Errorf("%s: charged %d steps in the stack form and %d in the register form", label, s, r)
		}
	}
	return got
}

// TestNativeSelectAgreesWithEval checks the select against the evaluator's, in a script with an ad,
// where an attribute the selected ad lacks resolves through the ad the script runs against.
func TestNativeSelectAgreesWithEval(t *testing.T) {
	scope := mustAd(t, `[Cpus = 4; Self = Self + 1; Nested = [A = 1; B = Cpus]; L = {[A = 1], 2, [A = 3]}]`)
	for _, tc := range []struct{ bind, sel string }{
		{"Nested", "A"}, {"Nested", "B"}, {"Nested", "Cpus"}, {"Nested", "Missing"},
		{"L", "A"}, {"Missing", "A"}, {"error", "A"}, {"7", "A"}, {"Self", "A"},
		{"[A = Cpus * 2]", "A"}, {"[X = 1]", "Cpus"}, {"{[A = 1], {[A = 2]}}", "A"},
	} {
		src := "zzR = " + tc.bind + "\nresult = zzR." + tc.sel + "\n"
		sp, err := ParseScript(src)
		if err != nil {
			t.Fatalf("%q: %v", src, err)
		}
		if countOp(sp.RegProgram(), RSelect) != 1 {
			t.Fatalf("%q did not compile to one RSelect; this case is not testing the native select", src)
		}
		got := scriptForms(t, src, sp, scope)
		e, _ := parser.ParseExpr("(" + tc.bind + ")." + tc.sel)
		if want := refEval(scope, e); !valuesEqual(got, want) {
			t.Errorf("%q = %s, classad.Eval %s", src, describe(got), describe(want))
		}
	}
}

// TestNativeSelectCarriesAScriptFunctionCall is the other half of the refusal it used to get: a
// select is compiled, so a call to a script function in its record is expanded like any other.
func TestNativeSelectCarriesAScriptFunctionCall(t *testing.T) {
	got := runScript(t, "def f(v):\n    return v\n\nresult = f(MY.R).A\n", `[R = [A = 9]]`)
	wants(t, got, "9")
}

// TestNativeStrcatAgreesWithEval checks the chain against the evaluator's strcat, including the
// short-circuit: a cyclic argument after the first undefined one is never reached, and one after
// an ad -- which makes the answer ERROR without stopping the evaluation -- is.
func TestNativeStrcatAgreesWithEval(t *testing.T) {
	scope := mustAd(t, `[Cpus = 4; Owner = "alice"; R = 2.5; Self = Self + 1; Ad = [A = 1]; L = {1, Cpus}]`)
	args := []string{`Owner`, `Cpus`, `R`, `true`, `Missing`, `error`, `Self`, `Ad`, `L`, `""`, `"x"`}
	var calls []string
	calls = append(calls, "strcat()")
	for _, a := range args {
		calls = append(calls, "strcat("+a+")")
		for _, b := range args {
			calls = append(calls, "strcat("+a+", "+b+")")
			calls = append(calls, "strcat("+a+", "+b+", Self)")
		}
	}
	calls = append(calls, `strcat(strcat(Owner, Missing), Self)`, `strcat(Owner, strcat(Cpus, "y"), R)`,
		`strcat(Missing ?: "m", Owner)`, `(strcat(Missing, Owner)) ?: "fallback"`)
	for _, call := range calls {
		e, err := parser.ParseExpr(call)
		if err != nil {
			t.Fatalf("%q: %v", call, err)
		}
		sp, err := NewScript().Result(e).Compile()
		if err != nil {
			t.Fatalf("%q: %v", call, err)
		}
		if len(sp.Program().nodes) != 0 {
			t.Fatalf("%q delegated a subtree; this case is not testing the native strcat", call)
		}
		got := scriptForms(t, call, sp, scope)
		if want := refEval(scope, e); !valuesEqual(got, want) {
			t.Errorf("%s = %s, classad.Eval %s", call, describe(got), describe(want))
		}
	}
}

// TestNativeStrcatReadsLocals is the reason to compile it in a script: the arguments are ordinary
// compiled expressions, so they read locals from registers rather than through an overlay.
func TestNativeStrcatReadsLocals(t *testing.T) {
	got := runScript(t, "x = Cpus + 1\ny = \"!\"\nresult = strcat(x, \" cpus\", y)\n", `[Cpus = 3]`)
	wants(t, got, `"4 cpus!"`)
}

// TestAttrsOrderIsTheNamesOrder pins attrs()'s order against every way an ad comes to hold its
// attributes in some other one: written in an order, inserted in another, and nested -- a view,
// whose attribute list is the order it was written in.
func TestAttrsOrderIsTheNamesOrder(t *testing.T) {
	want := `{ "a","B","c","Zed" }`
	written := mustAd(t, `[Zed = 1; c = 2; B = 3; a = 4]`)
	inserted := classad.New()
	for _, n := range []string{"c", "a", "Zed", "B"} {
		inserted.InsertAttr(n, 1)
	}
	outer := mustAd(t, `[S = [Zed = 1; c = 2; B = 3; a = 4]]`)
	nested := outer.EvaluateAttr("S")
	f := compileFunc(t, "def f(s):\n    return attrs(s)\n")
	for name, v := range map[string]classad.Value{
		"written": classad.NewClassAdValue(written), "inserted": classad.NewClassAdValue(inserted), "nested": nested,
	} {
		if got := stringOf(t, f.Call([]classad.Value{v})); got != want {
			t.Errorf("%s: attrs = %s, want %s", name, got, want)
		}
	}
	for _, tc := range []struct {
		arg  classad.Value
		want string
	}{
		{classad.NewUndefinedValue(), "undefined"},
		{classad.NewErrorValue(), "error"},
		{classad.NewIntValue(1), "error"},
		{listOf(t, `{[A = 1]}`), "error"},
		{adValue(t, `[]`), "{  }"},
	} {
		if got := stringOf(t, f.Call([]classad.Value{tc.arg})); got != tc.want {
			t.Errorf("attrs(%s) = %s, want %s", tc.arg, got, tc.want)
		}
	}
}

// TestAttrsInAScript reads the subject ad's nested ad, which is the shape a policy script takes.
func TestAttrsInAScript(t *testing.T) {
	got := runScript(t, "n = 0\nfor k in attrs(MY.Stats):\n    n += MY.Stats[k]\nresult = n\n",
		`[Stats = [b = 2; a = 1; c = 4]]`)
	wants(t, got, "7")
}

// TestSortSemantics pins every rule sort() states, one case each.
func TestSortSemantics(t *testing.T) {
	f := compileFunc(t, "def f(l):\n    return sort(l)\n")
	for _, tc := range []struct{ arg, want string }{
		{`{}`, `{  }`},
		{`{3, 1, 2}`, `{ 1,2,3 }`},
		{`{2.5, 1, -0.5}`, `{ -0.5,1,2.5 }`},
		// Stable, and each element keeps its own type: 1 and 1.0 and true compare equal.
		{`{1.0, 1, true}`, `{ 1.0,1,true }`},
		{`{true, 1.0, 1}`, `{ true,1.0,1 }`},
		{`{false, -1, 0.5}`, `{ -1,false,0.5 }`},
		// Two integers compare exactly, past where a real would round them together.
		{`{9007199254740993, 9007199254740992}`, `{ 9007199254740992,9007199254740993 }`},
		// Strings compare case-insensitively, and stably.
		{`{"b", "A", "a", "B"}`, `{ "A","a","b","B" }`},
		{`{"x"}`, `{ "x" }`},
		// Everything else is ERROR.
		{`{1, "a"}`, "error"},
		{`{"a", 1}`, "error"},
		{`{1, undefined}`, "error"},
		{`{1, error}`, "error"},
		{`{{1}}`, "error"},
		{`{[A = 1]}`, "error"},
		{`undefined`, "undefined"},
		{`error`, "error"},
		{`3`, "error"},
		{`"abc"`, "error"},
	} {
		if got := stringOf(t, f.Call([]classad.Value{listOf(t, tc.arg)})); got != tc.want {
			t.Errorf("sort(%s) = %s, want %s", tc.arg, got, tc.want)
		}
	}
	// NaN orders before every other number.
	nan := classad.NewRealValue(math.NaN())
	got := f.Call([]classad.Value{classad.NewListValue([]classad.Value{classad.NewIntValue(2), nan, classad.NewIntValue(-5)})})
	els, err := got.ListValue()
	if err != nil || len(els) != 3 {
		t.Fatalf("sort with a NaN = %s", got)
	}
	if r, _ := els[0].RealValue(); r == r {
		t.Errorf("sort with a NaN = %s, want the NaN first", got)
	}
}

// FuzzSortIsAnOrderedPermutation checks sort() against ClassAd's own operators rather than against
// a second sort: whenever it returns a list, the list holds the same elements (by =?=, counted) and
// each adjacent pair satisfies `<=`. When it does not return a list the input had to be one it
// refuses.
func FuzzSortIsAnOrderedPermutation(f *testing.F) {
	for _, s := range []string{`{3, 1, 2}`, `{"b", "A"}`, `{1.5, true, -2}`, `{}`, `{1, "a"}`,
		`{9007199254740993, 9007199254740992.0, 9007199254740992}`, `{"", "a", "A", ""}`} {
		f.Add(s)
	}
	scope := classad.New()
	f.Fuzz(func(t *testing.T, src string) {
		e, err := parser.ParseExpr(src)
		if err != nil || e == nil {
			return
		}
		in := refEval(scope, e)
		if !in.IsList() {
			return
		}
		out := builtinSort(nil, []classad.Value{in})
		ins, _ := in.ListValue()
		if !out.IsList() {
			if !out.IsError() {
				t.Fatalf("sort(%s) = %s, neither a list nor error", src, out)
			}
			return
		}
		outs, _ := out.ListValue()
		if len(outs) != len(ins) {
			t.Fatalf("sort(%s) changed the length: %s", src, out)
		}
		ev := classad.NewEvaluator(nil)
		used := make([]bool, len(ins))
		for _, o := range outs {
			found := false
			for k, x := range ins {
				if same, _ := ev.ApplyBinaryOp(opIs, o, x).BoolValue(); !used[k] && same {
					used[k], found = true, true
					break
				}
			}
			if !found {
				t.Fatalf("sort(%s) = %s holds %s, which the input did not", src, out, o)
			}
		}
		for k := 1; k < len(outs); k++ {
			a, b := outs[k-1], outs[k]
			if ar, err := a.RealValue(); err == nil && ar != ar {
				continue // NaN orders first by sort's own rule; `<=` gives it no order
			}
			if le := ev.ApplyBinaryOp("<=", a, b); !isTrue(le) {
				t.Fatalf("sort(%s) = %s: %s then %s, and %s <= %s is %s", src, out, a, b, a, b, le)
			}
		}
	})
}

// TestSqrtIsPow pins sqrt's definition over values that exercise pow's rules, through the script
// path so the compiled call is what is checked.
func TestSqrtIsPow(t *testing.T) {
	scope := mustAd(t, `[]`)
	for _, x := range []string{`16`, `2`, `0`, `-4`, `2.25`, `true`, `undefined`, `error`, `"9"`, `{4}`, `9223372036854775807`} {
		e, _ := parser.ParseExpr("sqrt(" + x + ")")
		sp, err := NewScript().Result(e).Compile()
		if err != nil {
			t.Fatal(err)
		}
		got := scriptForms(t, x, sp, scope)
		ref, _ := parser.ParseExpr("pow(" + x + ", 0.5)")
		if want := refEval(scope, ref); !valuesEqual(got, want) {
			t.Errorf("sqrt(%s) = %s, pow(%s, 0.5) = %s", x, describe(got), x, describe(want))
		}
	}
}

// TestScriptBuiltinArityIsACompileError: checkable at compile time, so checked there, with a
// position.
func TestScriptBuiltinArityIsACompileError(t *testing.T) {
	_, err := ParseScript("x = 1\nresult = sort(x, x)\n")
	var se *ScriptSyntaxError
	if !errors.As(err, &se) {
		t.Fatalf("err = %v, want a positioned refusal", err)
	}
	if se.Line != 2 || !strings.Contains(se.Msg, "sort takes 1") {
		t.Errorf("refusal %d:%d %q", se.Line, se.Column, se.Msg)
	}
}

// TestScriptBuiltinInADelegatedSubtreeIsRefused: the tree-walker does not know the name, so a call
// in a construct it evaluates would be ERROR. Refused, as a script function's call is.
func TestScriptBuiltinInADelegatedSubtreeIsRefused(t *testing.T) {
	for _, src := range []string{"result = {sort(MY.L)}\n", "result = [a = sqrt(4)]\n", "result = eval(sqrt(4))\n"} {
		msg := refuses(t, src)
		if !strings.Contains(msg, "evaluated against the ad") {
			t.Errorf("%q: refusal %q does not explain the delegated call", src, msg)
		}
	}
}

// TestScriptBuiltinYieldsToARegisteredName: a registered function keeps its own meaning inside a
// script, so a script and an expression never disagree about a name.
func TestScriptBuiltinYieldsToARegisteredName(t *testing.T) {
	const name = "sqrt"
	if classad.KnownFunctionName(name) {
		t.Skip("sqrt is already registered in this process")
	}
	if lookupScriptBuiltin(name) == nil {
		t.Fatal("sqrt is not a script built-in; this test is not testing what it says")
	}
	// A script's own def is tried first, as it always was.
	got := runScript(t, "def sqrt(x):\n    return x + 1\n\nresult = sqrt(3)\n", `[]`)
	wants(t, got, "4")
	if !slices.Contains(ScriptBuiltinNames(), "sqrt") {
		t.Errorf("ScriptBuiltinNames() = %v lacks sqrt", ScriptBuiltinNames())
	}
}

func isTrue(v classad.Value) bool {
	b, err := v.BoolValue()
	return err == nil && b
}

// TestVectorPathForTheScriptGaps says which path each construct takes over a batch, so a parity
// result over these shapes is known to be a result of the path it claims. sqrt runs on the vector
// path; strcat and a select decline the batch to the per-record path, which the vector executor's
// contract allows -- a select produces from an ad, which a vector cannot hold, and strcat's
// short-circuit has no vector lowering yet. Both answers still agree per record.
func TestVectorPathForTheScriptGaps(t *testing.T) {
	src := vecCorpus()
	n := len(src.recs)
	for _, tc := range []struct {
		script string
		vector bool
	}{
		{"t = A\nresult = sqrt(t)\n", true},
		{"t = A\nresult = strcat(t, S)\n", false},
		{"t = MY.R\nresult = t.X\n", false},
	} {
		sp := mustScript(t, tc.script)
		var scratch VecScratch
		got, ok := sp.VecEval(src, n, &scratch)
		if ok != tc.vector {
			t.Errorf("%q: vector path ok=%v, want %v", tc.script, ok, tc.vector)
			continue
		}
		if !ok {
			continue
		}
		for i := 0; i < n; i++ {
			if want := sp.Run(src.ad(i)); !sameValue(got.value(i), want) {
				t.Errorf("%q record %d: vector %s != scalar %s", tc.script, i, got.value(i), want)
			}
		}
	}
}

// TestScriptGapsAreSafeToCallConcurrently: a registered function is called from the parallel scan,
// so one compiled function -- and here one argument ad, shared on purpose -- is called from several
// goroutines at once. Run under -race.
func TestScriptGapsAreSafeToCallConcurrently(t *testing.T) {
	f := compileFunc(t, "def f(s):\n    n = 0\n    for k in sort(attrs(s)):\n        n = n + s[k]\n    return strcat(n, \"/\", s.a, \"/\", sqrt(n))\n")
	arg := []classad.Value{adValue(t, `[c = 3; a = 1; b = 5]`)}
	want := stringOf(t, f.Call(arg))
	var wg sync.WaitGroup
	errs := make(chan string, 8)
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 200; i++ {
				v := f.Call(arg)
				if s, _ := v.StringValue(); strconv.Quote(s) != want {
					errs <- s
					return
				}
			}
		}()
	}
	wg.Wait()
	close(errs)
	for e := range errs {
		t.Errorf("concurrent call = %q, want %s", e, want)
	}
}
