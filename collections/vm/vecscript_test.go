package vm

import (
	"testing"
	"time"

	"github.com/PelicanPlatform/classad/classad"
	"github.com/PelicanPlatform/classad/parser"
)

// THE VECTOR SCRIPT EXECUTOR, held to the law every other part of this executor is held to: the same
// compiled script, run over a batch and run per record, must agree value for value.
//
// What is new here is the BINDING. An expression's vectors live and die on the stack; a local
// outlives the statement that produced it and is read again later, so it is the first thing in this
// executor with a lifetime, and the first thing a stack that recycles by depth can silently clobber.
// The scalar side of the law is the register executor, which is itself checked against the stack
// interpreter, which is checked against classad.Eval, which is differentially fuzzed against the C++
// engine -- so a divergence lands on that chain rather than on a second opinion.

// scriptShape is one script, written as the statements that build it rather than as a syntax this
// package does not yet have.
type scriptShape struct {
	name string
	lets [][2]string // {local name, expression}
	res  string
}

// vecScriptShapes are the scripts the law runs. They are chosen for what they do to a BINDING, not
// for what they do to an expression -- the expressions themselves are already covered by vecExprs.
var vecScriptShapes = []scriptShape{
	// The binding is read once, which is the shape that would pass even if a load aliased the local.
	{"read once", [][2]string{{"t", "A + B"}}, "t > 5"},
	// Read MORE than once: the second read is what fails if a kernel consumed the binding in the
	// first. `t + t` with a destructive binop over an aliased local gives 4A rather than 2A.
	{"read twice", [][2]string{{"t", "A + B"}}, "t + t"},
	{"read three times", [][2]string{{"t", "A"}}, "t + t + t"},
	// A local whose value is a STRING, so the payload has to survive the copy and not just the state.
	{"string local", [][2]string{{"s", "S"}}, `s == "user3"`},
	{"string local twice", [][2]string{{"s", "S"}}, "s + s"},
	// A local bound to a CONSTANT, which is held as one element rather than a batch.
	{"const local", [][2]string{{"k", "7"}}, "A > k"},
	{"const local twice", [][2]string{{"k", "7"}}, "k + k"},
	// A local bound to a BOOLEAN, which the logical kernels hold as bitplanes rather than data: a copy
	// that only moved the data arrays would lose it.
	{"mask local", [][2]string{{"c", "A > 4"}}, "c && F"},
	{"mask local twice", [][2]string{{"c", "A > 4"}}, "c && c"},
	{"mask local as value", [][2]string{{"c", "A > 4"}}, "c"},
	// One local reading another, so a binding is both written and read as an operand.
	{"chained", [][2]string{{"t", "A + 1"}, {"u", "t * 2"}}, "u - t"},
	// REBINDING the same name, where the right-hand side reads the previous binding. The local is one
	// place written twice, and a read after it must see the second value.
	{"rebound", [][2]string{{"t", "A"}, {"t", "t + 1"}}, "t"},
	{"rebound then read", [][2]string{{"t", "A"}, {"t", "t + t"}}, "t > 4"},
	// A binding the result never reads: it still has to run, because its expression is where a fault
	// or an ERROR would come from, and it still must not disturb the stack.
	{"unread binding", [][2]string{{"t", "A / B"}, {"u", "B + 1"}}, "u"},
	// A local whose value is UNDEFINED or ERROR, carried through a copy.
	{"undefined local", [][2]string{{"t", "Missing"}}, "t =?= undefined"},
	{"error local", [][2]string{{"t", "A / B"}}, "t =?= error"},
	// A local in a position that routes to the parity hook rather than to a fast loop.
	{"hooked local", [][2]string{{"t", "S"}}, "t && true"},
	// A script built-in that returns a scalar runs elementwise through the same call path a ClassAd
	// built-in takes, so it stays on the vector path.
	{"sqrt of a local", [][2]string{{"t", "A"}}, "sqrt(t)"},
	{"sqrt in arithmetic", [][2]string{{"t", "B * B"}}, "sqrt(t) + A"},
	// Many locals, so the per-local vectors are allocated and reused rather than being one slot.
	{"five locals", [][2]string{{"a", "A"}, {"b", "B"}, {"c", "A + B"}, {"d", "A - B"}, {"e", "A * B"}},
		"a + b + c + d + e"},
}

// compileShape builds one script.
func compileShape(t *testing.T, sh scriptShape) *ScriptProgram {
	t.Helper()
	s := NewScript()
	for _, let := range sh.lets {
		e, err := parser.ParseExpr(let[1])
		if err != nil {
			t.Fatalf("%s: parse %q: %v", sh.name, let[1], err)
		}
		s = s.Let(let[0], e)
	}
	re, err := parser.ParseExpr(sh.res)
	if err != nil {
		t.Fatalf("%s: parse %q: %v", sh.name, sh.res, err)
	}
	sp, err := s.Result(re).Compile()
	if err != nil {
		t.Fatalf("%s: compile: %v", sh.name, err)
	}
	return sp
}

// TestVecScriptMatchesScalarPerRecord is the law.
func TestVecScriptMatchesScalarPerRecord(t *testing.T) {
	src := vecCorpus()
	n := len(src.recs)
	var scratch VecScratch
	for _, sh := range vecScriptShapes {
		sp := compileShape(t, sh)
		got, ok := sp.VecEval(src, n, &scratch)
		if !ok {
			t.Errorf("%s declined; a script of bindings and a result is meant to be servable", sh.name)
			continue
		}
		for i := 0; i < n; i++ {
			want := sp.Run(src.ad(i))
			if !sameValue(got.value(i), want) {
				t.Errorf("%s record %d: vector %s (state %d) != scalar %s",
					sh.name, i, got.value(i), got.St[i], want)
			}
		}
	}
	t.Logf("%d scripts x %d records verified against the register executor", len(vecScriptShapes), n)
}

// TestVecScriptUnboundLocalIsUndefined reaches a shape the compiler cannot emit.
//
// In a straight-line script every OpLoadLocal is preceded by its OpStoreLocal -- a name is not a local
// until Let has bound it, so a read before the store compiles to an ATTRIBUTE reference instead. The
// read-before-store shape needs a branch, where a store on one path does not reach a read after the
// merge, and the vector executor declines branches today. So the program is built by hand: the
// executor's answer for an unbound local has to be pinned BEFORE the construct that produces one
// arrives, or it gets settled by whatever the first branch implementation happens to do.
//
// UNDEFINED is the answer, because it is what the register lowering's initializer already writes for
// the same case (localsNeedingInit).
func TestVecScriptUnboundLocalIsUndefined(t *testing.T) {
	src := vecCorpus()
	n := len(src.recs)
	p := &Program{code: []Instr{{Op: OpLoadLocal, A: 0}}, locals: []string{"t"}}
	var scratch VecScratch
	got, ok := execVec(p, scratch.evaluator(), src, n, &scratch, int64(n)*DefaultStepBudget)
	if !ok {
		t.Fatal("reading an unbound local declined; it has a defined answer")
	}
	for i := 0; i < n; i++ {
		if !got.value(i).IsUndefined() {
			t.Errorf("record %d: an unbound local read as %s, want undefined", i, got.value(i))
		}
	}
}

// TestVecScriptBindingsDoNotLeakAcrossBatches pins what reset is for. The per-local vectors SURVIVE
// reset on purpose, so a scan reuses them across blocks rather than allocating per block; the only
// thing standing between one batch's binding and the next batch's read of an unbound local is the
// localsSet flag being cleared.
//
// It uses hand-built programs for the same reason the test above does, and it is the only thing that
// makes that clearing load-bearing: no script the compiler can emit today reads a local it has not
// stored, so without this the flags could be left set and nothing would notice until the masked store
// made the shape reachable -- at which point the bug would be a stale value from another block, which
// is a wrong answer rather than a crash.
func TestVecScriptBindingsDoNotLeakAcrossBatches(t *testing.T) {
	src := vecCorpus()
	n := len(src.recs)
	var scratch VecScratch

	// Batch one binds local 0 to a constant and returns it.
	bind := &Program{
		code:   []Instr{{Op: OpPushConst, A: 0}, {Op: OpStoreLocal, A: 0}, {Op: OpLoadLocal, A: 0}},
		consts: []classad.Value{classad.NewIntValue(42)},
		locals: []string{"t"},
	}
	got, ok := execVec(bind, scratch.evaluator(), src, n, &scratch, int64(n)*DefaultStepBudget)
	if !ok {
		t.Fatal("the binding program declined")
	}
	if v := got.value(0); !sameValue(v, classad.NewIntValue(42)) {
		t.Fatalf("the binding program returned %s, want 42", v)
	}

	// Batch two reads local 0 through the SAME scratch without storing it.
	read := &Program{code: []Instr{{Op: OpLoadLocal, A: 0}}, locals: []string{"t"}}
	got, ok = execVec(read, scratch.evaluator(), src, n, &scratch, int64(n)*DefaultStepBudget)
	if !ok {
		t.Fatal("the reading program declined")
	}
	for i := 0; i < n; i++ {
		if !got.value(i).IsUndefined() {
			t.Errorf("record %d: read %s from a local this batch never stored; "+
				"the previous batch's binding leaked", i, got.value(i))
		}
	}
}

// TestVecScriptDeclinesNonTerminatingLoops pins what is left of the boundary.
//
// It used to say "While is not served". That is no longer true -- a terminating loop runs over a
// batch, and vecloop_test.go is where it is checked. What a loop cannot do is run forever, so what
// this guards is that a loop with no exit DECLINES, handing the batch to the per-record path where
// each record meets its own budget and gets its own ERROR, rather than spinning.
//
// The budget is passed explicitly and small. Through the public entry point the same program
// declines after the per-record budget's worth of trips, which is correct and takes seconds; the
// question here is the behaviour, not the constant.
func TestVecScriptDeclinesNonTerminatingLoops(t *testing.T) {
	src := vecCorpus()
	n := len(src.recs)
	for _, tc := range []struct{ name, cond string }{
		// A condition that never changes: every record that enters goes round forever.
		{"constant condition", "A > 4"},
		{"literally true", "true"},
	} {
		sp, err := NewScript().
			While(mustExpr(t, tc.cond), func(s *Script) { s.Let("t", mustExpr(t, "1")) }).
			Result(mustExpr(t, "t")).Compile()
		if err != nil {
			t.Fatalf("%s: compile: %v", tc.name, err)
		}
		var scratch VecScratch
		done := make(chan bool, 1)
		go func() {
			_, ok := execVec(sp.Program(), scratch.evaluator(), src, n, &scratch, int64(n)*4096)
			done <- ok
		}()
		select {
		case ok := <-done:
			if ok {
				t.Errorf("%s was served; a loop with no exit must decline", tc.name)
			}
		case <-time.After(20 * time.Second):
			t.Fatalf("%s did not return: a loop with no exit is spinning rather than declining", tc.name)
		}
	}
}
