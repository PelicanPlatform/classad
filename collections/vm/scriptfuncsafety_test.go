package vm

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/PelicanPlatform/classad/classad"
	"github.com/PelicanPlatform/classad/parser"
)

// WHAT A REGISTERED FUNCTION AND A SCRIPT OWE THE ENGINE BEYOND A RIGHT ANSWER: a charge in
// proportion to the work done, a deterministic value, no panic escaping, and a name that means one
// thing for the life of the process.

// stepsOf runs a script and reports its charge in both forms, failing if they disagree.
func stepsOf(t *testing.T, src, ad string) int {
	t.Helper()
	sp := mustScript(t, src)
	scope := mustAd(t, ad)
	r := regSteps(sp.RegProgram(), scope)
	if !sp.Program().hasStatements {
		if s := stackSteps(sp.Program(), scope); s != r {
			t.Errorf("%q: charged %d in the stack form and %d in the register form", src, s, r)
		}
	}
	return r
}

// bigListAd is an ad holding a list of n integers in L, in descending order.
func bigListAd(n int) string {
	var b strings.Builder
	b.WriteString("[L = {")
	for i := n; i > 0; i-- {
		if i != n {
			b.WriteByte(',')
		}
		fmt.Fprintf(&b, "%d", i)
	}
	b.WriteString("}]")
	return b.String()
}

// TestSortIsChargedForItsWork: sort does n log n comparisons, and the budget is the engine's proxy
// for time, so a sort of n elements costs at least n steps.
func TestSortIsChargedForItsWork(t *testing.T) {
	const n = 4096
	steps := stepsOf(t, "t = sort(MY.L)\nresult = size(t)\n", bigListAd(n))
	if steps < n {
		t.Errorf("sort of %d elements charged %d steps", n, steps)
	}
	// And the budget therefore bounds it.
	sp := mustScript(t, "t = sort(MY.L)\nresult = size(t)\n")
	if _, ok := sp.RunLimited(mustAd(t, bigListAd(n)), n/2); ok {
		t.Errorf("sort of %d elements finished within a budget of %d steps", n, n/2)
	}
}

// TestAttrsIsChargedForItsWork: attrs sorts the names, so it is charged as sort is.
func TestAttrsIsChargedForItsWork(t *testing.T) {
	const n = 2000
	var b strings.Builder
	b.WriteString("[S = [")
	for i := 0; i < n; i++ {
		fmt.Fprintf(&b, "a%d = %d;", i, i)
	}
	b.WriteString("]]")
	if steps := stepsOf(t, "t = attrs(MY.S)\nresult = size(t)\n", b.String()); steps < n {
		t.Errorf("attrs of %d names charged %d steps", n, steps)
	}
}

// TestStrcatIsChargedForItsWork: doubling a string twenty times builds a mebibyte, and was charged
// a few steps per trip. It is now charged by the bytes it produces.
func TestStrcatIsChargedForItsWork(t *testing.T) {
	src := "s = \"x\"\ni = 0\nwhile i < 20:\n    s = strcat(s, s)\n    i += 1\nresult = size(s)\n"
	if steps := stepsOf(t, src, `[]`); steps < (1<<20)/16 {
		t.Errorf("building a %d-byte string charged %d steps", 1<<20, steps)
	}
}

// TestStringGrowthIsCapped: a string longer than the cap stops the run, however large the budget.
func TestStringGrowthIsCapped(t *testing.T) {
	defer func(old int) { maxScriptStringBytes = old }(maxScriptStringBytes)
	maxScriptStringBytes = 1 << 12
	sp := mustScript(t, "s = \"x\"\ni = 0\nwhile i < 20:\n    s = strcat(s, s)\n    i += 1\nresult = size(s)\n")
	if v, ok := sp.RunLimited(mustAd(t, `[]`), 1<<40); ok {
		t.Errorf("a string doubled past a %d-byte cap finished with %s", maxScriptStringBytes, v)
	}
	// Under the cap nothing changes.
	sp = mustScript(t, "s = \"x\"\ni = 0\nwhile i < 10:\n    s = strcat(s, s)\n    i += 1\nresult = size(s)\n")
	if v, ok := sp.RunLimited(mustAd(t, `[]`), 1<<40); !ok || v.String() != "1024" {
		t.Errorf("a 1024-byte string under a %d-byte cap = %s, ok=%v", maxScriptStringBytes, v, ok)
	}
}

// TestRegisteredFunctionHasNoClock: a registered function is a function of its arguments, and the
// CurrentTime magic is the wall clock. Inside one, a CurrentTime the argument ad does not define is
// a missing attribute -- UNDEFINED -- however it is reached.
func TestRegisteredFunctionHasNoClock(t *testing.T) {
	noCT := adValue(t, `[X = 1; Y = CurrentTime; Z = {CurrentTime}]`)
	hasCT := adValue(t, `[CurrentTime = 5; Y = CurrentTime]`)
	for _, tc := range []struct {
		src  string
		args []classad.Value
		want string
	}{
		{"def f(s):\n    return s.CurrentTime\n", []classad.Value{noCT}, "undefined"},
		{"def f(s):\n    return s[\"CurrentTime\"]\n", []classad.Value{noCT}, "undefined"},
		{"def f(s, k):\n    return s[k]\n", []classad.Value{noCT, classad.NewStringValue("currenttime")}, "undefined"},
		{"def f(s):\n    return s.Y\n", []classad.Value{noCT}, "undefined"},
		{"def f(s):\n    return s[\"Y\"]\n", []classad.Value{noCT}, "undefined"},
		{"def f(s):\n    return s.Z[0]\n", []classad.Value{noCT}, "undefined"},
		{"def f(s):\n    return sort(s.Z)\n", []classad.Value{noCT}, "error"},
		{"def f(s):\n    return strcat(s.Y)\n", []classad.Value{noCT}, "undefined"},
		// An ad that defines it supplies it, which is a value like any other.
		{"def f(s):\n    return s.CurrentTime\n", []classad.Value{hasCT}, "5"},
		{"def f(s):\n    return s.Y\n", []classad.Value{hasCT}, "5"},
		{"def f(s):\n    return s[\"CurrentTime\"]\n", []classad.Value{hasCT}, "5"},
	} {
		f := compileFunc(t, tc.src)
		if got := stringOf(t, f.Call(tc.args)); got != tc.want {
			t.Errorf("%q = %s, want %s", tc.src, got, tc.want)
		}
	}
}

// TestRegisteredFunctionRecoversACycle: an argument ad can be cyclic, and evaluating one of its
// attributes is then a cycle the evaluator signals by panicking. A call returns ERROR, the value
// the same read gives in an expression, rather than unwinding into the scan that called it.
func TestRegisteredFunctionRecoversACycle(t *testing.T) {
	cyc := []classad.Value{adValue(t, `[A = B; B = A]`)}
	for _, src := range []string{
		"def f(s):\n    return s.A\n",
		"def f(s):\n    return s[\"A\"]\n",
		"def f(s):\n    return strcat(\"x\", s.A)\n",
	} {
		f := compileFunc(t, src)
		var got classad.Value
		func() {
			defer func() {
				if p := recover(); p != nil {
					t.Errorf("%q panicked: %v", src, p)
				}
			}()
			got = f.Call(cyc)
		}()
		if !got.IsError() {
			t.Errorf("%q = %s, want error", src, got)
		}
	}
}

// TestScriptBuiltinNamesAreReserved: a script built-in is resolved when a script compiles, so a
// registration of the same name made later would give the same source two meanings over the life of
// the process. The names are reserved instead, as the ClassAd built-ins are.
func TestScriptBuiltinNamesAreReserved(t *testing.T) {
	for _, name := range ScriptBuiltinNames() {
		err := classad.RegisterFunction(name, 1, 2, func([]classad.Value) classad.Value {
			return classad.NewStringValue("udf")
		})
		if err == nil {
			t.Fatalf("RegisterFunction(%q) succeeded; a script built-in's name must be reserved", name)
		}
		if !errors.Is(err, classad.ErrScriptBuiltinName) {
			t.Errorf("RegisterFunction(%q) = %v, want ErrScriptBuiltinName", name, err)
		}
		if !classad.ScriptBuiltinName(name) || !classad.ScriptBuiltinName(strings.ToUpper(name)) {
			t.Errorf("classad does not reserve %q", name)
		}
		// No ClassAd built-in has the name, so nothing outside a script answers to it.
		if classad.BuiltinFunctionName(name) {
			t.Errorf("%q is a ClassAd built-in and a script built-in", name)
		}
	}
	// The two lists are one list: classad reserves exactly what the script compiler defines.
	if got, want := classad.ScriptBuiltinNames(), ScriptBuiltinNames(); !slices.Equal(got, want) {
		t.Errorf("classad reserves %v, the script compiler defines %v", got, want)
	}
	// A script's own def still takes the name inside that script.
	wants(t, runScript(t, "def sqrt(x):\n    return x + 1\n\nresult = sqrt(3)\n", `[]`), "4")
}

// selectParityScope has nested ads that chain, project and refer outward, for the select laws.
const selectParityScope = `[Cpus = 4; Self = Self + 1;
 Nested = [A = 1; B = A + 1; C = Cpus; D = Inner.X; Inner = [X = A * 10; Y = Cpus]; E = Missing];
 L = {[A = 1], 2, [A = 3], {[A = 4]}, undefined};
 LL = {Nested, [B = 9]};
 S = "str"; Und = undefined; Err = error]`

// TestSelectParityCorpus: each expression, compiled as a script, agrees with classad.Eval in every
// form, and agrees again when the record is first bound to a local.
func TestSelectParityCorpus(t *testing.T) {
	scope := mustAd(t, selectParityScope)
	for _, src := range []string{
		`Nested.A`, `NESTED.b`, `Nested.C`, `Nested.D`, `Nested.E`, `Nested.Cpus`,
		`Nested.Inner.X`, `Nested.Inner.y`, `Nested.Inner.Cpus`, `Nested.Inner.A`,
		`L.A`, `LL.B`, `LL.Inner.X`, `{[A = 1], [A = 2]}.A`, `{}.A`, `{1, 2}.A`,
		`Und.A`, `Err.A`, `S.A`, `Self.A`, `Missing.A`, `true.A`,
		`[A = 1; B = A + 1].B`, `[X = 1].Cpus`, `[X = 1].Self`, `MY.Nested.B`, `Nested.Self`,
		`Nested.Inner.X + Nested.B`, `L.A[0]`, `(Missing ?: Nested).B`, `(Cpus > 2 ? Nested : LL).B`,
		`Nested["Inner"].X`, `LL[0].Inner.Y`,
	} {
		e, err := parser.ParseExpr(src)
		if err != nil {
			t.Fatalf("%s: %v", src, err)
		}
		want := refEval(scope, e)
		sp, err := NewScript().Result(e).Compile()
		if err != nil {
			t.Fatalf("%s: %v", src, err)
		}
		if got := scriptForms(t, src, sp, scope); !valuesEqual(got, want) {
			t.Errorf("%s: script %s, classad.Eval %s", src, describe(got), describe(want))
		}
		if got := mustScript(t, "zzR = "+src+"\nresult = zzR\n").Run(scope); !valuesEqual(got, want) {
			t.Errorf("%s via a local: %s, classad.Eval %s", src, describe(got), describe(want))
		}
	}
}

// TestStrcatParityCorpus: three-argument strcat over operands that stop the chain, fail without
// stopping it, and fail by cycling, in both positions round the stopper.
func TestStrcatParityCorpus(t *testing.T) {
	scope := mustAd(t, selectParityScope)
	args := []string{`S`, `Cpus`, `1.5`, `true`, `Missing`, `error`, `Self`, `Nested`, `L`, `{}`,
		`Und`, `Nested.B`, `-0.0`, `1e300`, `strcat(Missing, Self)`, `strcat(S, Nested)`}
	for _, a := range args {
		for _, b := range args {
			for _, c := range []string{`Self`, `S`, `Missing`, `Nested`} {
				for _, call := range []string{"strcat(" + a + ", " + b + ", " + c + ")", "strcat(" + c + ", " + a + ", " + b + ")"} {
					e, err := parser.ParseExpr(call)
					if err != nil {
						t.Fatal(err)
					}
					sp, err := NewScript().Result(e).Compile()
					if err != nil {
						t.Fatalf("%s: %v", call, err)
					}
					if got, want := scriptForms(t, call, sp, scope), refEval(scope, e); !valuesEqual(got, want) {
						t.Errorf("%s = %s, classad.Eval %s", call, describe(got), describe(want))
					}
				}
			}
		}
	}
}

// TestStrcatAroundAnInlinedFunction: a function with statements expanded inside the chain, between
// two steps, and the chain inside a loop.
func TestStrcatAroundAnInlinedFunction(t *testing.T) {
	src := "def f(x):\n    if x > 2:\n        return \"big\"\n    return undefined\n\nresult = strcat(\"a\", f(Cpus), f(1), Self)\n"
	want := refEval(mustAd(t, selectParityScope), mustExpr(t, `strcat("a", "big", undefined, Self)`))
	wants(t, runScript(t, src, selectParityScope), want.String())
	sp := mustScript(t, src)
	if opt := RunRegisters(Optimize(sp.RegProgram(), AllPasses()), mustAd(t, selectParityScope)); !valuesEqual(opt, want) {
		t.Errorf("optimized %s want %s", describe(opt), describe(want))
	}
	wants(t, runScript(t, "s = \"\"\nfor k in {1, 2, 3}:\n    s = strcat(s, k, strcat(\"-\", k), \",\")\nresult = s\n", `[]`),
		`"1-1,2-2,3-3,"`)
}
