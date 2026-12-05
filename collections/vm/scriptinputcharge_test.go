package vm

import (
	"strings"
	"testing"
)

// CLASSAD'S OWN BUILT-INS AND OPERATORS, IN A SCRIPT, ARE CHARGED FOR THEIR INPUTS. sum walks every
// element and == compares every byte; at one step each, a loop of them over a capped list ran a full
// budget for something like a hundred CPU-minutes.

// longStringAd is an ad whose S is n bytes.
func longStringAd(n int) string { return `[S = "` + strings.Repeat("x", n) + `"]` }

func TestBuiltinsAreChargedForTheirInputs(t *testing.T) {
	const n = 4096
	for _, src := range []string{
		"result = sum(MY.L)\n",
		"result = member(1, MY.L)\n",
		"result = size(join(\",\", MY.L))\n",
		"result = MY.L =?= MY.L\n",
	} {
		if steps := stepsOf(t, src, bigListAd(n)); steps < n {
			t.Errorf("%q over %d elements charged %d steps", src, n, steps)
		}
	}
	const bytes = 1 << 16
	for _, src := range []string{
		"result = size(toUpper(MY.S))\n",
		"result = MY.S == MY.S\n",
		"result = substr(MY.S, 1, 1)\n",
	} {
		if steps := stepsOf(t, src, longStringAd(bytes)); steps < bytes/stringChargeBytes {
			t.Errorf("%q over a %d-byte string charged %d steps", src, bytes, steps)
		}
	}
}

// TestRepeatedBuiltinRunsOutOfBudget: a loop summing a list it built runs out of budget rather than
// running for minutes inside it.
func TestRepeatedBuiltinRunsOutOfBudget(t *testing.T) {
	src := "L = {1}\ni = 0\nwhile i < 16:\n    L += L\n    i += 1\nj = 0\nt = 0\nwhile j < 100:\n    t = sum(L)\n    j += 1\nresult = t\n"
	if v, ok := mustScript(t, src).RunLimited(mustAd(t, `[]`), DefaultStepBudget); ok {
		t.Errorf("100 sums of a %d-element list finished within the default budget with %s", 1<<16, v)
	}
}

// TestExpressionsAreNotChargedForInputs: the charge is the script's.
func TestExpressionsAreNotChargedForInputs(t *testing.T) {
	scope := mustAd(t, bigListAd(4096))
	for _, src := range []string{`sum(L)`, `L =?= L`} {
		p := CompileProgram(mustExpr(t, src))
		if s := stackSteps(p, scope); s > 4 {
			t.Errorf("%s outside a script charged %d steps", src, s)
		}
	}
}

// TestInputChargeAndTheVectorPath: a short string is free, so a script over short strings stays on
// the vector path and its batch charge is the sum of the per-record charges; a long one declines the
// batch to the per-record path.
func TestInputChargeAndTheVectorPath(t *testing.T) {
	src := vecCorpus()
	n := len(src.recs)
	sp := mustScript(t, "t = S\nresult = toUpper(t) == \"USER3\"\n")
	var scratch VecScratch
	got, ok := sp.VecEval(src, n, &scratch)
	if !ok {
		t.Fatal("a script over short strings declined the vector path")
	}
	var want int64
	for i := 0; i < n; i++ {
		if v := sp.Run(src.ad(i)); !sameValue(got.value(i), v) {
			t.Errorf("record %d: vector %s != scalar %s", i, got.value(i), v)
		}
		want += int64(regSteps(sp.RegProgram(), src.ad(i)))
	}
	if scratch.charge != want {
		t.Errorf("vector batch charge %d, per-record charges sum to %d", scratch.charge, want)
	}
	long := newTestSource([]map[string]string{{"S": `"` + strings.Repeat("y", 100) + `"`}, {"S": `"z"`}})
	if _, ok := sp.VecEval(long, 2, &VecScratch{}); ok {
		t.Error("a script comparing a 100-byte string stayed on the vector path, which does not bill its input charge")
	}
}

// TestScriptDoesNotFuseListBuiltins: the fused list-column loops bill a list built-in one step, and a
// script charges it the list's length, so in a script the fusion is not taken; an expression keeps it.
func TestScriptDoesNotFuseListBuiltins(t *testing.T) {
	src := listParityCorpus(t)
	n := len(src.recs)
	before := ListFusedCalls.Load()
	if _, ok := mustScript(t, "result = size(MY.LI)\n").VecEval(src, n, &VecScratch{}); ok {
		t.Error("a script's size() over a list column stayed on the vector path")
	}
	if ListFusedCalls.Load() != before {
		t.Error("a script took the fused list path, which does not bill its input charge")
	}
	if !checkListParity(t, src, "size(LI) > 1") {
		t.Error("an expression's size() over a list column no longer takes the fused path")
	}
}
