package vm

import (
	"strings"
	"testing"

	"github.com/PelicanPlatform/classad/classad"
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

// vecChargeAgrees runs a script over a batch and requires the vector path to take it, to agree with
// the per-record path value for value, and to bill the batch exactly the per-record charges' sum.
func vecChargeAgrees(t *testing.T, label string, sp *ScriptProgram, src ColumnSource, ad func(int) *classad.ClassAd, n int) {
	t.Helper()
	var scratch VecScratch
	got, ok := sp.VecEval(src, n, &scratch)
	if !ok {
		t.Errorf("%s: declined the vector path", label)
		return
	}
	var want int64
	for i := 0; i < n; i++ {
		if v := sp.Run(ad(i)); !sameValue(got.value(i), v) {
			t.Errorf("%s record %d: vector %s != scalar %s", label, i, got.value(i), v)
		}
		want += int64(regSteps(sp.RegProgram(), ad(i)))
	}
	if scratch.charge != want {
		t.Errorf("%s: vector batch charge %d, per-record charges sum to %d", label, scratch.charge, want)
	}
}

// TestInputChargeOnTheVectorPath: long strings are billed per lane on the vector path rather than
// declining it -- an operator, a call, a constant call, and a predicated arm, where only the lanes
// that ran the arm are billed.
func TestInputChargeOnTheVectorPath(t *testing.T) {
	long := strings.Repeat("p", 150)
	recs := []map[string]string{
		{"S": `"` + long + `1"`, "A": "1"}, {"S": `"short"`, "A": "9"}, {"S": `"` + long + `"`, "A": "3"},
		{"A": "7"}, {"S": `"` + strings.Repeat("q", 70) + `"`, "A": "5"},
	}
	src := newTestSource(recs)
	for _, script := range []string{
		"t = S\nresult = t == \"" + long + "1\"\n",
		"t = S\nresult = size(toUpper(t))\n",
		"result = size(toUpper(\"" + long + "\")) + A\n",
		"x = 0\nif A > 4:\n    x = size(toLower(S))\nresult = x\n",
		"n = 0\ni = 0\nwhile i < A:\n    n += size(S)\n    i += 1\nresult = n\n",
	} {
		vecChargeAgrees(t, script, mustScript(t, script), src, src.ad, len(recs))
	}
}

// TestInputChargeOnFusedListColumns: a list built-in over a list column stays fused in a script and
// bills each lane the list's length plus one, as the per-record path does.
func TestInputChargeOnFusedListColumns(t *testing.T) {
	src := listParityCorpus(t)
	n := len(src.recs)
	for _, script := range []string{
		"t = size(MY.LI)\nresult = t > 1\n",
		"result = member(1, MY.LI)\n",
		"result = MY.LS is undefined\n",
		"result = sum(MY.LR)\n",
	} {
		before := ListFusedCalls.Load()
		vecChargeAgrees(t, script, mustScript(t, script), src, src.ad, n)
		if ListFusedCalls.Load() == before {
			t.Errorf("%q did not take the fused list path", script)
		}
	}
}

// TestInputChargePastTheBudgetDeclines: a record whose input charges could pass its budget is left
// to the per-record path, which ends its run.
func TestInputChargePastTheBudgetDeclines(t *testing.T) {
	src := newTestSource([]map[string]string{{"S": `"` + strings.Repeat("r", 6400) + `"`}})
	sp := mustScript(t, "n = 0\ni = 0\nwhile i < 100:\n    n += size(S)\n    i += 1\nresult = n\n")
	perRecord := regSteps(sp.RegProgram(), src.ad(0))
	if _, ok := sp.VecEval(src, 1, &VecScratch{}); !ok {
		t.Fatalf("the vector path declined a record charged %d against %d", perRecord, DefaultStepBudget)
	}
	if _, ok := execVec(sp.Program(), (&VecScratch{}).evaluator(), src, 1, &VecScratch{}, int64(perRecord/2)); ok {
		t.Errorf("a record charged %d finished on the vector path within a budget of %d", perRecord, perRecord/2)
	}
	if _, ok := sp.RunLimited(src.ad(0), perRecord/2); ok {
		t.Errorf("the per-record path finished a record charged %d within %d", perRecord, perRecord/2)
	}
}

// TestInputChargePastHalfTheShareDeclines: a lane whose input charge passes half its share of the
// budget declines the batch, even where its whole charge would fit: the vector path stops at the
// charge rather than carry on to the end of the program. Below half, the batch is taken.
func TestInputChargePastHalfTheShareDeclines(t *testing.T) {
	src := newTestSource([]map[string]string{{"S": `"` + strings.Repeat("u", 6400) + `"`}})
	sp := mustScript(t, "result = size(toUpper(S))\n")
	total := regSteps(sp.RegProgram(), src.ad(0))
	instrs := regSteps(sp.RegProgram(), mustAd(t, `[S = ""]`))
	if input := total - instrs; input <= total/2 {
		t.Fatalf("the input charge %d of %d is not past half; the test needs a longer string", input, total)
	}
	// The whole charge fits the budget: the per-record path finishes, and so would the vector path's
	// end-of-program check.
	if _, ok := sp.RunLimited(src.ad(0), total); !ok {
		t.Fatalf("the per-record path ran out of a budget of %d, its own charge", total)
	}
	if _, ok := execVec(sp.Program(), (&VecScratch{}).evaluator(), src, 1, &VecScratch{}, int64(total)); ok {
		t.Errorf("a lane charged %d for its input took the vector path on a share of %d", total-instrs, total)
	}
	if _, ok := execVec(sp.Program(), (&VecScratch{}).evaluator(), src, 1, &VecScratch{}, int64(4*total)); !ok {
		t.Errorf("a lane charged %d for its input declined a share of %d", total-instrs, 4*total)
	}
}
