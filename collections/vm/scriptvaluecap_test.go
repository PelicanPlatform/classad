package vm

import (
	"testing"

	"github.com/PelicanPlatform/classad/classad"
)

// THE VALUE CAP IS A BOUND ON WHAT A SCRIPT BUILDS, whichever construct builds it. These are the
// routes round a cap that was applied per built-in and counted only a list's top level.

// lowCap lowers the value cap for one test.
func lowCap(t *testing.T, bytes int64) {
	t.Helper()
	old := maxScriptValueBytes
	maxScriptValueBytes = bytes
	t.Cleanup(func() { maxScriptValueBytes = old })
}

// finishes runs a script with a budget no cap test reaches, reporting whether it finished.
func finishes(t *testing.T, src string) (classad.Value, bool) {
	t.Helper()
	return mustScript(t, src).RunLimited(mustAd(t, `[]`), 1<<40)
}

// TestNestedListGrowthIsCapped: a list literal holding a list twice doubles the leaves per trip for
// a constant few steps, and the top level never grows past two. The cap counts the leaves.
func TestNestedListGrowthIsCapped(t *testing.T) {
	lowCap(t, 1<<12)
	f := compileFunc(t, "def f(n):\n    L = {1}\n    i = 0\n    while i < n:\n        L = {L, L}\n        i += 1\n    return L\n")
	if got := f.Call(ints(20)); !got.IsError() {
		t.Errorf("a list nested to 2^20 leaves under a %d-byte cap was not an error (type %v)", maxScriptValueBytes, got.Type())
	}
	if got := f.Call(ints(4)); !got.IsList() {
		t.Errorf("a list nested to 16 leaves = %s", got)
	}
}

// TestBuiltinGrowthIsCapped: ClassAd built-ins produce values too, and the cap is applied to the
// result of every call, not to a list of script built-ins.
func TestBuiltinGrowthIsCapped(t *testing.T) {
	lowCap(t, 1<<12)
	for _, src := range []string{
		"s = \"x\"\ni = 0\nwhile i < 20:\n    s = join(\"\", s, s)\n    i += 1\nresult = size(s)\n",
		"s = \"x\"\ni = 0\nwhile i < 20:\n    s = replaceAll(\"x\", s, \"xx\")\n    i += 1\nresult = size(s)\n",
		"s = \"a,\"\ni = 0\nwhile i < 9:\n    s = join(\"\", s, s)\n    i += 1\nresult = size(split(s, \",\"))\n",
	} {
		if v, ok := finishes(t, src); ok {
			t.Errorf("%q built past a %d-byte cap and finished with %s", src, maxScriptValueBytes, v)
		}
	}
	// Under the cap, the same constructs finish.
	if v, ok := finishes(t, "s = \"x\"\ni = 0\nwhile i < 8:\n    s = join(\"\", s, s)\n    i += 1\nresult = size(s)\n"); !ok || v.String() != "256" {
		t.Errorf("a 256-byte join = %s, ok=%v", v, ok)
	}
}

// TestBuiltinGrowthIsCappedAtTheRealCap: the same doubling, through join, at the shipped 16 MiB.
func TestBuiltinGrowthIsCappedAtTheRealCap(t *testing.T) {
	if v, ok := finishes(t, "s = \"x\"\ni = 0\nwhile i < 25:\n    s = join(\"\", s, s)\n    i += 1\nresult = size(s)\n"); ok {
		t.Errorf("a %s-byte string, past 16 MiB, finished", v)
	}
}

// TestRegisteredFunctionResultHasNoClock: a list the function returns -- read from its argument,
// lazily, or holding such a list -- must not evaluate anything later under the caller's evaluator.
func TestRegisteredFunctionResultHasNoClock(t *testing.T) {
	arg := []classad.Value{adValue(t, `[L = {CurrentTime, 1}]`)}
	for _, src := range []string{
		"def f(s):\n    return s.L\n",
		"def f(s):\n    return {s.L, 2}[0]\n",
		"def f(s):\n    return {2, s.L}\n",
	} {
		got := compileFunc(t, src).Call(arg)
		// Materialized here with a fresh, clock-on evaluator, as a caller would.
		if s := stringOf(t, got); s != "{ undefined,1 }" && s != "{ 2,{ undefined,1 } }" {
			t.Errorf("%q = %s, want the list with CurrentTime undefined", src, s)
		}
	}
}

// TestWorkChargeCrossesTheBudgetAtTheRightStep: a call whose work alone is under the budget but
// takes the run over it stops there. A budget of exactly the charge finishes; one step less does
// not -- in both forms.
func TestWorkChargeCrossesTheBudgetAtTheRightStep(t *testing.T) {
	const src = "result = sort(MY.L)\n"
	ad := mustAd(t, bigListAd(512))
	sp := mustScript(t, src)
	total := regSteps(sp.RegProgram(), ad)
	if total < 512 {
		t.Fatalf("sort charged %d steps; this test needs a call whose work dominates", total)
	}
	if _, ok := sp.RunLimited(ad, total); !ok {
		t.Errorf("register form: a budget of exactly %d steps did not finish", total)
	}
	if _, ok := sp.RunLimited(ad, total-1); ok {
		t.Errorf("register form: a budget of %d steps finished a run charged %d", total-1, total)
	}
	if _, ok := RunLimited(sp.Program(), ad, total); !ok {
		t.Errorf("stack form: a budget of exactly %d steps did not finish", total)
	}
	if _, ok := RunLimited(sp.Program(), ad, total-1); ok {
		t.Errorf("stack form: a budget of %d steps finished a run charged %d", total-1, total)
	}
}

// TestWorkChargeIsTheSameInEveryForm: the stack, register and optimized register forms charge a
// script of work-reporting calls the same.
func TestWorkChargeIsTheSameInEveryForm(t *testing.T) {
	scope := mustAd(t, `[L = {5, 3, 1, 4, 2, 9, 8}; S = "abcdefghijklmnopqrstuvwxyz0123456789abcdefghijklmnop"; N = [b = 1; a = 2; c = 3]]`)
	for _, src := range []string{
		"result = sort(MY.L)\n",
		"result = strcat(MY.S, MY.S, MY.S, MY.S, 1, MY.S)\n",
		"result = size(attrs(MY.N)) + size(sort(MY.L))\n",
	} {
		sp := mustScript(t, src)
		s, r := stackSteps(sp.Program(), scope), regSteps(sp.RegProgram(), scope)
		if o := regSteps(Optimize(sp.RegProgram(), AllPasses()), scope); s != r || r != o {
			t.Errorf("%q: stack %d, register %d, optimized %d", src, s, r, o)
		}
	}
}

// TestExpressionsAreNotCapped: the cap is the script's. An ordinary expression answers what
// classad.Eval answers, whatever the size.
func TestExpressionsAreNotCapped(t *testing.T) {
	lowCap(t, 16)
	scope := mustAd(t, `[S = "abcdefghijklmnopqrstuvwxyz"]`)
	for _, src := range []string{`join("", S, S)`, `size(split(join(",", S, S, S), ","))`, `{S, S, S}`} {
		e := mustExpr(t, src)
		if got, want := Run(CompileProgram(e), scope), refEval(scope, e); !valuesEqual(got, want) {
			t.Errorf("%s = %s outside a script, classad.Eval %s", src, describe(got), describe(want))
		}
	}
	// The same call in a script is held to it.
	if _, ok := mustScript(t, "result = join(\"\", MY.S, MY.S)\n").RunLimited(scope, 1<<40); ok {
		t.Error("a 52-byte join in a script finished under a 16-byte cap")
	}
}
