package vm

import (
	"strings"
	"testing"

	"github.com/PelicanPlatform/classad/classad"
	"github.com/PelicanPlatform/classad/parser"
)

// LIST GROWTH: append, concat, and `+=` on a list-valued local. `+` itself is unchanged -- a list
// plus a list is ERROR in the reference engine and stays ERROR here -- so `x += e` and `x = x + e`
// differ in exactly one case, which the desugaring law below asserts rather than skips.

// growthOperands are the operands the desugaring law runs over: every kind of value, including the
// lists that make the exception and the lazy lists an ad holds.
var growthOperands = []string{
	`1`, `2.5`, `true`, `"s"`, `undefined`, `error`, `Cpus`, `Missing`, `Self`,
	`{}`, `{1, 2}`, `{Cpus, "x"}`, `MY.L`, `{undefined}`, `[A = 1]`,
}

const growthScope = `[Cpus = 4; L = {7, Cpus}; Self = Self + 1]`

// TestAddAssignDesugaringLaw is O5's desugaring equivalence for `+=`, with its one documented
// exception honoured rather than skipped: where x and e are both lists, `x += e` is concat(x, e) and
// `x = x + e` is ERROR. Everywhere else the two scripts agree value for value, and both agree in
// every executor scriptForms knows.
func TestAddAssignDesugaringLaw(t *testing.T) {
	scope := mustAd(t, growthScope)
	exceptions := 0
	for _, x := range growthOperands {
		for _, e := range growthOperands {
			aug := mustScript(t, "zzX = "+x+"\nzzE = "+e+"\nzzX += zzE\nresult = zzX\n")
			plain := mustScript(t, "zzX = "+x+"\nzzE = "+e+"\nzzX = zzX + zzE\nresult = zzX\n")
			label := x + " += " + e
			got := scriptForms(t, label, aug, scope)
			want := scriptForms(t, label+" (as +)", plain, scope)

			xv := refEval(scope, mustExpr(t, x))
			ev := refEval(scope, mustExpr(t, e))
			if xv.IsList() && ev.IsList() {
				exceptions++
				if !want.IsError() {
					t.Errorf("%s: x + e = %s; the reference's list + list is no longer ERROR", label, describe(want))
				}
				xs, _ := xv.ListValue()
				es, _ := ev.ListValue()
				cat := classad.NewListValue(append(append([]classad.Value{}, xs...), es...))
				if !valuesEqual(got, cat) {
					t.Errorf("%s = %s, want the concatenation %s", label, describe(got), describe(cat))
				}
				continue
			}
			if !valuesEqual(got, want) {
				t.Errorf("%s = %s, but x = x + e gives %s, and the two may differ only for two lists",
					label, describe(got), describe(want))
			}
		}
	}
	if exceptions == 0 {
		t.Fatal("no operand pair was two lists, so the exception was never exercised")
	}
}

// TestAddAssignOnAListGrowsIt is the shape an aggregate's state takes.
func TestAddAssignOnAListGrowsIt(t *testing.T) {
	f := compileFunc(t, "def f(n):\n    s = {}\n    i = 0\n    while i < n:\n        s += {i * i}\n        i += 1\n    return s\n")
	if got := stringOf(t, f.Call(ints(4))); got != "{ 0,1,4,9 }" {
		t.Errorf("got %s", got)
	}
	// And in a script with an ad, over a list attribute.
	wants(t, runScript(t, "s = MY.L\ns += {3}\nresult = size(s)\n", `[L = {1, 2}]`), "3")
}

// TestAppendAndConcatAgreeWithListLiterals is the reduction law for the two functions: each has an
// expression equivalent, a list literal, and classad.Eval is its oracle.
func TestAppendAndConcatAgreeWithListLiterals(t *testing.T) {
	scope := mustAd(t, growthScope)
	elems := []string{`1`, `Cpus`, `"x"`, `undefined`, `error`, `{2}`, `[A = 1]`, `Missing`}
	for _, a := range elems {
		for _, b := range elems {
			for _, tc := range []struct{ call, lit string }{
				{"append({" + a + "}, " + b + ")", "{" + a + ", " + b + "}"},
				{"append({}, " + a + ")", "{" + a + "}"},
				{"concat({" + a + "}, {" + b + ", " + a + "})", "{" + a + ", " + b + ", " + a + "}"},
				{"concat({}, {" + b + "})", "{" + b + "}"},
			} {
				sp, err := NewScript().Result(mustExpr(t, tc.call)).Compile()
				if err != nil {
					t.Fatalf("%s: %v", tc.call, err)
				}
				got := scriptForms(t, tc.call, sp, scope)
				if want := refEval(scope, mustExpr(t, tc.lit)); !valuesEqual(got, want) {
					t.Errorf("%s = %s, %s = %s", tc.call, describe(got), tc.lit, describe(want))
				}
			}
		}
	}
}

// TestAppendAndConcatSemantics pins the rules for arguments that are not lists.
func TestAppendAndConcatSemantics(t *testing.T) {
	scope := mustAd(t, growthScope)
	for _, tc := range []struct{ call, want string }{
		{`append(undefined, 1)`, "undefined"},
		{`append(error, 1)`, "error"},
		{`append(3, 1)`, "error"},
		{`append("ab", 1)`, "error"},
		{`append(MY.L, 1)`, "{ 7,4,1 }"},
		{`concat(undefined, {1})`, "undefined"},
		{`concat({1}, undefined)`, "undefined"},
		{`concat(error, undefined)`, "error"},
		{`concat(undefined, error)`, "error"},
		{`concat({1}, 2)`, "error"},
		{`concat(1, {2})`, "error"},
		{`concat(MY.L, MY.L)`, "{ 7,4,7,4 }"},
	} {
		sp, err := NewScript().Result(mustExpr(t, tc.call)).Compile()
		if err != nil {
			t.Fatalf("%s: %v", tc.call, err)
		}
		if got := stringOf(t, scriptForms(t, tc.call, sp, scope)); got != tc.want {
			t.Errorf("%s = %s, want %s", tc.call, got, tc.want)
		}
	}
}

// TestPlusIsUnchanged: the expression `+` keeps the reference's meaning in a script, in a
// registered function, and in an ordinary expression.
func TestPlusIsUnchanged(t *testing.T) {
	f := compileFunc(t, "def f(a, b):\n    return a + b\n")
	if got := f.Call([]classad.Value{listOf(t, `{1}`), listOf(t, `{2}`)}); !got.IsError() {
		t.Errorf("list + list in a function = %s, want error", got)
	}
	wants(t, runScript(t, "a = MY.L\nresult = a + a\n", `[L = {1}]`), "error")
	if got := Run(CompileProgram(mustExpr(t, `{1} + {2}`)), mustAd(t, `[]`)); !got.IsError() {
		t.Errorf("{1} + {2} = %s, want error", got)
	}
}

// TestAddAssignVectorizes: on numbers `+=` is `+`, and a script using it stays on the vector path,
// predicated stores included. The per-record answer is the oracle.
func TestAddAssignVectorizes(t *testing.T) {
	src := vecCorpus()
	n := len(src.recs)
	for _, script := range []string{
		"x = A\nx += B\nresult = x\n",
		"x = 0\nif A > 4:\n    x += A\nelse:\n    x += B\nresult = x\n",
		"x = S\nx += 1\nresult = x\n",
		"n = 0\ni = 0\nwhile i < 3:\n    n += B\n    i += 1\nresult = n\n",
	} {
		sp := mustScript(t, script)
		var scratch VecScratch
		got, ok := sp.VecEval(src, n, &scratch)
		if !ok {
			t.Errorf("%q declined the vector path", script)
			continue
		}
		for i := 0; i < n; i++ {
			if want := sp.Run(src.ad(i)); !sameValue(got.value(i), want) {
				t.Errorf("%q record %d: vector %s != scalar %s", script, i, got.value(i), want)
			}
		}
	}
}

// TestAddAssignOnlyForPlus: the other compound assignments are still exactly their operator.
func TestAddAssignOnlyForPlus(t *testing.T) {
	sp := mustScript(t, "x = 3\nx -= 1\nx *= 4\nresult = x\n")
	for _, op := range sp.Program().ops {
		if op == opAddAssign {
			t.Fatalf("a script with no += compiled %s", opAddAssign)
		}
	}
	wants(t, sp.Run(mustAd(t, `[]`)), "8")
	sp = mustScript(t, "x = 3\nx += 1\nresult = x\n")
	if !strings.Contains(strings.Join(sp.Program().ops, " "), opAddAssign) {
		t.Fatal("x += 1 did not compile to the += operator; the tests above are not testing it")
	}
}

// TestBuilderAddAssign is the same statement through the builder API.
func TestBuilderAddAssign(t *testing.T) {
	e, err := parser.ParseExpr(`{3}`)
	if err != nil {
		t.Fatal(err)
	}
	sp, err := NewScript().Let("s", mustExpr(t, `MY.L`)).AddAssign("s", e).Result(mustExpr(t, "s")).Compile()
	if err != nil {
		t.Fatal(err)
	}
	if got := stringOf(t, sp.Run(mustAd(t, `[L = {1, 2}]`))); got != "{ 1,2,3 }" {
		t.Errorf("got %s", got)
	}
}

// TestDocumentedGrowthExample is the example the user documentation gives, run.
func TestDocumentedGrowthExample(t *testing.T) {
	src := "s = {}\nfor x in MY.Sizes:\n    if x > 0:\n        s = append(s, x)\nresult = sort(s)\n"
	if got := stringOf(t, runScript(t, src, `[Sizes = {5, -1, 2, 0, 9}]`)); got != "{ 2,5,9 }" {
		t.Errorf("got %s", got)
	}
}
