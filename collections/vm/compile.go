package vm

import (
	"errors"
	"fmt"
	"strings"

	"github.com/PelicanPlatform/classad/ast"
	"github.com/PelicanPlatform/classad/classad"
)

// CompileProgram lowers a ClassAd expression to a Program. Node types with
// subtle scope/laziness semantics (list, record, select) are emitted as
// OpEvalNode and delegated to the tree-walking evaluator at run time; the rest
// are native instructions.
//
// A function call is native when classad.StrictFunction accepts it -- the
// built-in is a pure function of its argument values -- and delegated otherwise.
// That split is what keeps a program containing substr() or regexp() Native(),
// and so keeps it eligible for the columnar accelerators. member/identicalMember
// over a list of constants is compiled to its own specialized OpMember, which is
// preferred over the generic call when it applies.
func CompileProgram(expr ast.Expr) *Program {
	return compileProgramAliases(expr, nil)
}

// compileProgramAliases is CompileProgram with the join aliases of CompileAliases known.
func compileProgramAliases(expr ast.Expr, aliases aliasIndex) *Program {
	c := &compiler{p: &Program{}, aliases: aliases}
	if astHeight(expr) >= maxNativeDepth {
		// Pathologically deep expression: delegate the whole thing to the
		// tree-walking evaluator so its recursion-depth guard (maxEvalDepth)
		// governs the result identically. The flat interpreter accumulates no
		// per-node depth, so a deep operator chain would otherwise compute a value
		// where the tree-walker's guard fires and returns error. Real expressions
		// are a handful of levels deep; this only trips on adversarial input.
		c.ins(OpEvalNode, c.addNode(expr, nil))
	} else {
		c.emit(expr)
	}
	c.p.aliases = aliases
	c.p.readAttrs = collectReads(expr, map[string]bool{}, nil)
	c.p.expr = expr
	c.p.vops = vopPrefix(c.p.code)
	c.p.refSlots, c.p.nColSlots = colSlots(c.p.refs)
	return c.p
}

// maxNativeDepth bounds the AST nesting the compiler lowers to native
// instructions. It must stay comfortably below classad's maxEvalDepth (the
// tree-walker's 2000-level recursion guard): a natively-compiled expression of
// height h makes the tree-walker reach depth h, so keeping h < maxNativeDepth <
// maxEvalDepth guarantees native evaluation never straddles the guard. Deeper
// expressions are delegated wholesale (see CompileProgram), which evaluates them
// through the tree-walker from depth 0 -- bit-identical to the reference, guard
// and all.
const maxNativeDepth = 1000

// astHeight returns the maximum node nesting depth of e, counting every node
// (matching the tree-walker, which increments its depth counter once per node).
func astHeight(e ast.Expr) int {
	switch v := e.(type) {
	case nil:
		return 1
	case *ast.ParenExpr:
		return 1 + astHeight(v.Inner)
	case *ast.UnaryOp:
		return 1 + astHeight(v.Expr)
	case *ast.BinaryOp:
		return 1 + max(astHeight(v.Left), astHeight(v.Right))
	case *ast.ElvisExpr:
		return 1 + max(astHeight(v.Left), astHeight(v.Right))
	case *ast.ConditionalExpr:
		return 1 + max(astHeight(v.Condition), astHeight(v.TrueExpr), astHeight(v.FalseExpr))
	case *ast.ListLiteral:
		h := 0
		for _, el := range v.Elements {
			h = max(h, astHeight(el))
		}
		return 1 + h
	case *ast.FunctionCall:
		h := 0
		for _, a := range v.Args {
			h = max(h, astHeight(a))
		}
		return 1 + h
	case *ast.SelectExpr:
		return 1 + astHeight(v.Record)
	case *ast.SubscriptExpr:
		return 1 + max(astHeight(v.Container), astHeight(v.Index))
	case *ast.RecordLiteral:
		h := 0
		if v.ClassAd != nil {
			for _, attr := range v.ClassAd.Attributes {
				h = max(h, astHeight(attr.Value))
			}
		}
		return 1 + h
	default:
		return 1
	}
}

type compiler struct {
	p *Program

	// locals maps a folded local name to its index, for a SCRIPT. Nil for an ordinary expression, in
	// which case every unscoped reference is an attribute. See Script.
	locals map[string]int32

	// aliases maps a case-folded join alias to its index, for an expression compiled with
	// CompileAliases. Nil otherwise, in which case every select is delegated as before.
	aliases aliasIndex

	// capture is the first delegated subtree found reading a script local, which is a wrong answer
	// waiting to be computed rather than a performance note. It is reported by Script.Compile and
	// is always nil outside a script, where there are no locals to capture. See delegate.
	capture error

	// inlineCall expands a call to a script function in place, reporting whether the name was one.
	// Set by Script and nil for an ordinary expression, which has no functions to call. The hook
	// goes through the Script rather than living here because an expansion emits STATEMENTS -- the
	// body's -- and the builder is what knows how to emit those. See scriptfunc.go.
	inlineCall func(*ast.FunctionCall) bool

	// isScriptFunc reports whether a name is one of the script's functions, for the refusal a
	// delegated subtree gets. Nil outside a script.
	isScriptFunc func(string) bool

	// noAd says this program has no subject ad: it is a module function being compiled for
	// registration, whose only inputs are its parameters. Set by ScriptModule.Compile and false
	// everywhere else.
	//
	// IT UNLOCKS THE EAGER LIST, and that is the whole of what it does. A list literal is otherwise
	// delegated and lazy, which is right against an ad and impossible without one: the elements are
	// evaluated later, in a scope built from the ad the literal was written in, so with no ad there
	// is no scope and with no scope a parameter has nowhere to be read from. Laziness is observable
	// in exactly one place -- string coercion unparses the element SOURCE -- and that one place is
	// why the eager form stays behind this flag rather than becoming how the language works. See
	// OpMakeList.
	noAd bool

	// script says this program is a SCRIPT (or a module function), set by NewScript. It gates the
	// constructs a script compiles natively that an ordinary expression still delegates -- a select,
	// strcat, and the script built-ins -- so an expression compiled outside a script is lowered
	// exactly as it was before any of them existed. See OpSelect, OpStrcatStep and
	// scriptbuiltin.go.
	script bool
}

// ins appends an instruction and returns its index (for later backpatching).
func (c *compiler) ins(op Opcode, a int32) int {
	c.p.code = append(c.p.code, Instr{Op: op, A: a})
	return len(c.p.code) - 1
}

// patch sets the argument of a previously-emitted instruction (a jump target).
func (c *compiler) patch(i, target int) {
	c.p.code[i].A = int32(target)
}

func (c *compiler) pushConst(v classad.Value) {
	c.p.consts = append(c.p.consts, v)
	c.ins(OpPushConst, int32(len(c.p.consts)-1))
}

func (c *compiler) addOp(op string) int32 {
	c.p.ops = append(c.p.ops, op)
	return int32(len(c.p.ops) - 1)
}

func (c *compiler) addRef(name string, scope ast.AttributeScope) int32 {
	node := ast.NewAttributeReference(name, scope)
	c.p.refs = append(c.p.refs, refInfo{name: name, scope: scope, node: node, curTime: classad.IsCurrentTimeName(name)})
	return int32(len(c.p.refs) - 1)
}

func (c *compiler) addFunc(name string, argc int) int32 {
	c.p.funcs = append(c.p.funcs, funcInfo{name: strings.ToLower(name), argc: argc, script: c.script})
	return int32(len(c.p.funcs) - 1)
}

// addNode pools a delegated subtree together with the script locals it reads, which must stay
// parallel: the interpreter indexes both with the one operand.
func (c *compiler) addNode(n ast.Expr, binds []localBind) int32 {
	c.p.nodes = append(c.p.nodes, n)
	c.p.nodeLocals = append(c.p.nodeLocals, binds)
	return int32(len(c.p.nodes) - 1)
}

func (c *compiler) emit(expr ast.Expr) {
	switch v := expr.(type) {
	case nil, *ast.UndefinedLiteral:
		c.ins(OpPushUndef, 0)
	case *ast.ErrorLiteral:
		c.ins(OpPushError, 0)
	case *ast.BooleanLiteral:
		if v.Value {
			c.ins(OpPushTrue, 0)
		} else {
			c.ins(OpPushFalse, 0)
		}
	case *ast.IntegerLiteral:
		c.pushConst(classad.NewIntValue(v.Value))
	case *ast.RealLiteral:
		c.pushConst(classad.NewRealValue(v.Value))
	case *ast.StringLiteral:
		c.pushConst(classad.NewStringValue(v.Value))
	case *ast.AttributeReference:
		// In a script, a BARE name that is currently bound is a local, not an attribute. A scoped
		// reference (MY.x, TARGET.x) is always an attribute, which is what gives a script a way to
		// reach an attribute whose name a local has taken.
		if v.Scope == ast.NoScope && c.locals != nil {
			if idx, ok := c.locals[v.NormalizedName()]; ok {
				c.ins(OpLoadLocal, idx)
				return
			}
		}
		c.ins(OpLoadRef, c.addRef(v.Name, v.Scope))
	case *ast.ParenExpr:
		// Parentheses are transparent to evaluation.
		c.emit(v.Inner)
	case *ast.UnaryOp:
		c.emit(v.Expr)
		c.ins(OpUnop, c.addOp(v.Op))
	case *ast.BinaryOp:
		switch v.Op {
		case "&&":
			c.emitLogical(v, OpShortAnd, OpCombineAnd)
		case "||":
			c.emitLogical(v, OpShortOr, OpCombineOr)
		default:
			c.emit(v.Left)
			c.emit(v.Right)
			c.ins(OpBinop, c.addOp(v.Op))
		}
	case *ast.ElvisExpr:
		// left ?: right  ==  (left is undefined) ? right : left
		c.emit(v.Left)
		j := c.ins(OpJmpIfNotUndef, -1)
		c.emit(v.Right)
		c.patch(j, len(c.p.code))
	case *ast.FunctionCall:
		// A SCRIPT'S OWN FUNCTION IS TRIED FIRST, and no other case can take the name from it: a
		// script function may not shadow a built-in or a registered UDF, so a name that reaches
		// here as one of the script's is one nothing else answers to.
		if c.inlineCall != nil && c.inlineCall(v) {
			return
		}
		// ifThenElse becomes a branch, not a call, so it must be tried before the strict-call path
		// (which refuses it anyway, because an eager call would evaluate both branches).
		if c.emitIfThenElse(v) {
			return
		}
		// Three outcomes, in order of preference. member/identicalMember over a
		// constant list has a real vector kernel, so it gets its specialized
		// OpMember rather than the generic call -- memberVec tests a per-block
		// bitset over dictionary codes, where a generic call would box every
		// element and scan the list per record.
		if c.emitMember(v) {
			return
		}
		// stringListMember over a literal list is a set lookup rather than a per-record split.
		if c.emitStrListMember(v) {
			return
		}
		// strcat is lazy -- it stops at the first undefined or error argument -- so it cannot be a
		// strict call, and in an expression it is delegated. A script compiles the short-circuit.
		if c.emitStrcat(v) {
			return
		}
		// Otherwise a STRICT built-in becomes a native call: its arguments are
		// ordinary compiled expressions and the call itself is a pure value
		// operation. Everything else falls through to delegation -- a lazy
		// built-in, one that needs the scope or the raw AST, a nondeterministic
		// one, an unknown name and a wrong argument count, all of which
		// StrictFunction refuses and each of which would be observably wrong as
		// an eager call (see its comment).
		if !classad.StrictFunction(v.Name, len(v.Args)) {
			if c.emitScriptBuiltin(v) {
				return
			}
			c.delegate(expr)
			return
		}
		for _, a := range v.Args {
			c.emit(a)
		}
		c.ins(OpCallFunc, c.addFunc(v.Name, len(v.Args)))
	case *ast.SelectExpr:
		// `alias.Attr` over a declared join alias is a native load; every other select
		// needs the record, so it delegates with the rest.
		if c.emitAliasSelect(v) {
			return
		}
		// In a script a select is native, which is what lets it read a local ad. See OpSelect.
		if c.script {
			c.emit(v.Record)
			c.p.selAttrs = append(c.p.selAttrs, v.Attr)
			c.ins(OpSelect, int32(len(c.p.selAttrs)-1))
			return
		}
		c.delegate(expr)
	case *ast.SubscriptExpr:
		c.emitSubscript(v)
	case *ast.ConditionalExpr:
		c.emitTernary(v)
	case *ast.ListLiteral:
		// A list literal is built on the spot ONLY where there is no ad to evaluate it against
		// later. Everywhere else it delegates with the rest, and stays lazy. See OpMakeList.
		//
		// An AD literal is not given the same treatment, and the reason is not effort. Its
		// attribute values resolve against the literal ITSELF -- `[a = 1; b = a + 1]` is an ad
		// whose b is 2 -- so building it eagerly would have to decide what a bare name inside it
		// means, and in a function the answer would stop being "the sibling attribute" and start
		// being "the parameter of that name". That is a change to what the construct means, where
		// the list is a change only to when its elements are computed.
		if !c.noAd {
			c.delegate(expr)
			return
		}
		for _, el := range v.Elements {
			c.emit(el)
		}
		c.ins(OpMakeList, int32(len(v.Elements)))
	default:
		// RecordLiteral, or any future node: delegate to the evaluator.
		// (A FunctionCall reaches the evaluator too, but only the ones StrictFunction
		// refuses; the case above compiles the rest.)
		c.delegate(expr)
	}
}

// delegate emits a subtree as a tree-walking evaluation, binding -- in a script -- the locals that
// subtree reads to the registers holding them.
//
// A delegated subtree is evaluated with ev.Evaluate against the SCOPE, which is the ad and knows
// nothing of a script's registers. So before running one the interpreter overlays the locals it
// reads on that scope with a partial resolver, and which names the overlay answers is decided here,
// at compile time: a bare name bound as a local where the subtree sits is the local, and everything
// else -- MY.x included -- is resolved against the ad as it always was. See evalDelegated.
//
//	x = Cpus + 1
//	result = random(x) -- random is delegated (it is not deterministic), and reads the LOCAL x
//
// THREE POSITIONS STILL CANNOT READ A LOCAL, because they are evaluated by an evaluator of their
// own that the overlay does not reach: a list literal's elements (lazy -- materialized later, from
// a captured scope, possibly after the script's registers are gone), an ad literal's attribute
// values, and the first argument of countMatches/evalInEachContext. A local read in one of them is
// refused with LocalCaptureError rather than silently resolved to the attribute of the same name.
//
// BINDING THE CONSTRUCT TO A LOCAL IS NOT A WAY ROUND IT. `x = {a, b}` is refused in the same
// place as `{a, b}`, because the refusal is about the elements and not about where the list ends
// up; MY.x, where the attribute really was meant, is the only one-line answer. A list literal in a
// MODULE FUNCTION does not reach here at all -- with no ad there is nothing to be lazy against, so
// the compiler builds it on the spot (see OpMakeList).
func (c *compiler) delegate(expr ast.Expr) {
	c.ins(OpEvalNode, c.addNode(expr, c.bindDelegated(expr)))
}

// bindDelegated resolves a delegated subtree's local reads, recording the first refusal it finds.
// The first one wins: later ones are almost always the same mistake, and a compiler that reports
// five is a compiler whose first line is ignored.
func (c *compiler) bindDelegated(expr ast.Expr) []localBind {
	// A CALL TO A SCRIPT FUNCTION IS A DIFFERENT MISTAKE AND IS STILL REFUSED. The evaluator
	// resolves a function name against the built-ins and the UDF registry; a script's own function
	// is in neither, so a delegated subtree calling one evaluates to ERROR. The overlay cannot help
	// -- it answers attribute references, and a call is not one.
	if c.capture == nil && c.isScriptFunc != nil {
		if name := callsScriptFunc(expr, c.isScriptFunc); name != "" {
			c.capture = &ScriptCallCaptureError{Func: name, Expr: expr.String()}
		}
	}
	if c.locals == nil {
		return nil
	}
	binds, blocked := scanDelegatedLocals(expr, c.locals)
	if blocked != nil && c.capture == nil {
		c.capture = blocked
	}
	return binds
}

// LocalCaptureError reports a script expression that reads a local from a position no overlay can
// reach: inside a list literal, an ad literal, or the first argument of countMatches or
// evalInEachContext, each of which is evaluated in an evaluator of its own. See compiler.delegate.
type LocalCaptureError struct {
	Local string // the local the subtree reads, as the script spelled it
	Expr  string // the delegated subtree, unparsed
}

func (e *LocalCaptureError) Error() string { return "vm: script: " + e.detail() }

// detail is the sentence without the package prefix, for a caller -- the parser -- that puts a line
// and column in front of it instead.
func (e *LocalCaptureError) detail() string {
	return fmt.Sprintf("%s reads the local %q from a list literal, an ad literal or a per-ad "+
		"context, each of which is evaluated in a scope of its own where a local does not exist; "+
		"write MY.%s if the attribute was meant. Binding the construct to a local does not help: "+
		"`x = %s` is refused in the same place, because its elements still read %q",
		e.Expr, e.Local, e.Local, e.Expr, e.Local)
}

// detailed is a compiler refusal that can render itself without the "vm: script: " prefix.
type detailed interface{ detail() string }

// captureDetail renders a compiler refusal for a diagnostic that supplies its own position.
func captureDetail(err error) string {
	var d detailed
	if errors.As(err, &d) {
		return d.detail()
	}
	return err.Error()
}

// emitStrcat compiles strcat(a0, ..., an-1) in a script to its short-circuit chain, and reports
// whether it did. See OpStrcatStep for the layout and for why the jump is decided by each argument
// rather than by the value accumulated so far.
//
// strcat is a ClassAd built-in, so no registration can take the name, and it accepts any number of
// arguments, so there is no arity for the delegated form to answer differently. strcat() is "".
func (c *compiler) emitStrcat(v *ast.FunctionCall) bool {
	if !c.script || !strings.EqualFold(v.Name, "strcat") {
		return false
	}
	c.pushConst(classad.NewStringValue(""))
	jumps := make([]int, 0, len(v.Args))
	for _, a := range v.Args {
		c.emit(a)
		jumps = append(jumps, c.ins(OpStrcatStep, -1))
	}
	end := len(c.p.code)
	for _, j := range jumps {
		c.patch(j, end)
	}
	return true
}

// emitScriptBuiltin compiles a call to a script built-in, and reports whether the name was one. A
// wrong argument count is a compile error rather than a run-time ERROR, as every other check a
// script can make at compile time is; the call still pushes one value so the enclosing expression's
// operands stay balanced while the error travels to Compile.
func (c *compiler) emitScriptBuiltin(v *ast.FunctionCall) bool {
	if !c.script {
		return false
	}
	b := lookupScriptBuiltin(v.Name)
	if b == nil {
		return false
	}
	if n := len(v.Args); n < b.min || (b.max >= 0 && n > b.max) {
		if c.capture == nil {
			c.capture = &ScriptBuiltinArityError{Func: b.name, Min: b.min, Max: b.max, Got: n}
		}
		c.ins(OpPushError, 0)
		return true
	}
	for _, a := range v.Args {
		c.emit(a)
	}
	c.p.funcs = append(c.p.funcs, funcInfo{name: b.name, argc: len(v.Args), fn: b.fn, script: true})
	c.ins(OpCallFunc, int32(len(c.p.funcs)-1))
	return true
}

// ScriptBuiltinArityError reports a call to a script built-in with the wrong number of arguments.
type ScriptBuiltinArityError struct {
	Func     string
	Min, Max int
	Got      int
}

func (e *ScriptBuiltinArityError) Error() string { return "vm: script: " + e.detail() }

func (e *ScriptBuiltinArityError) detail() string {
	want := fmt.Sprintf("%d", e.Min)
	if e.Max != e.Min {
		want = fmt.Sprintf("%d to %d", e.Min, e.Max)
	}
	return fmt.Sprintf("%s takes %s argument(s), and this call passes %d", e.Func, want, e.Got)
}

// emitIfThenElse compiles ifThenElse(cond, t, f) to a branch, and reports whether it did.
//
// Layout, with each path pushing exactly one value so the stack stays balanced at the join:
//
//	  <cond>
//	  branch          ; true falls through; false/undef/error jump
//	  <t>
//	  jmp end
//	onFalse:
//	  <f>
//	  jmp end
//	onUndef:
//	  push undefined  ; NEITHER branch is evaluated
//	  jmp end
//	onError:
//	  push error      ; likewise
//	end:
//
// A call with the wrong argument count is declined, which leaves it delegated -- and delegation is
// what gets it right, because the reference returns ERROR for a bad arity WITHOUT evaluating any
// argument (evaluateFunctionCall special-cases ifThenElse before its arity check).
func (c *compiler) emitIfThenElse(v *ast.FunctionCall) bool {
	if !strings.EqualFold(v.Name, "ifThenElse") || len(v.Args) != 3 {
		return false
	}
	c.emit(v.Args[0])
	c.p.conds = append(c.p.conds, condTargets{})
	k := int32(len(c.p.conds) - 1)
	c.ins(OpBranchCond, k)

	c.emit(v.Args[1]) // the true branch falls through
	jTrue := c.ins(OpJmp, -1)

	onFalse := len(c.p.code)
	c.emit(v.Args[2])
	jFalse := c.ins(OpJmp, -1)

	onUndef := len(c.p.code)
	c.ins(OpPushUndef, 0)
	jUndef := c.ins(OpJmp, -1)

	onError := len(c.p.code)
	c.ins(OpPushError, 0)

	end := len(c.p.code)
	c.p.conds[k] = condTargets{
		onFalse: int32(onFalse), onUndef: int32(onUndef), onError: int32(onError), end: int32(end),
	}
	c.patch(jTrue, end)
	c.patch(jFalse, end)
	c.patch(jUndef, end)
	return true
}

// emitTernary compiles the ternary `cond ? t : f`.
//
// The condition is left on the stack for the whole construct, because all three instructions
// dispatch on it and nothing else can carry a decision across a join here:
//
//	  <cond>
//	  ternBranch        ; true/undefined fall through; false jumps to onFalse; anything else
//	                    ; replaces the condition with ERROR and jumps to end, running no arm
//	  <t>
//	  ternTrue          ; true: <t> is the result, jump to end
//	                    ; undefined: discard <t> and fall through -- the false arm runs too
//	onFalse:
//	  <f>
//	  ternFalse         ; false: <f> is the result. undefined: UNDEFINED, both arms having run
//	end:
//
// THE UNDEFINED PATH WALKS BOTH ARMS, which is the reference engine's rule and not an accident of
// this layout: an undefined condition evaluates the true arm and then the false arm, discards both
// values and yields UNDEFINED. The values being discarded does not make the evaluation
// unobservable, because evaluating an arm can fail outright -- a cyclic self-reference panics,
// which the interpreter turns into ERROR for the whole program -- while an error VALUE in an arm is
// simply absorbed.
//
// Sharing the two arm blocks between three outcomes is what keeps this linear. A lowering with one
// block per outcome would emit each arm twice, and `a ? 1 : (b ? 2 : (c ? 3 : 4))` -- the shape a
// lookup table takes in ClassAd -- would double with every level.
func (c *compiler) emitTernary(v *ast.ConditionalExpr) {
	c.emit(v.Condition)
	c.p.conds = append(c.p.conds, condTargets{})
	k := int32(len(c.p.conds) - 1)
	br := c.ins(OpTernBranch, k)

	c.emit(v.TrueExpr) // the true arm falls through
	trueEnd := c.ins(OpTernTrue, k)

	onFalse := len(c.p.code)
	c.emit(v.FalseExpr)
	c.ins(OpTernFalse, k)
	end := len(c.p.code)

	// onUndef and onError name where each of those two outcomes goes, which is what the control-flow
	// graph reads them as: an undefined condition continues into the true arm, and a condition with
	// no truthiness at all leaves for the join without touching either arm.
	c.p.conds[k] = condTargets{
		onFalse: int32(onFalse), onUndef: int32(br + 1), onError: int32(end),
		end: int32(end), trueEnd: int32(trueEnd),
	}
}

// emitLogical compiles a short-circuiting logical operator (&& or ||):
//
//	<left>
//	short   L_end     ; if left short-circuits, replace top with result, jump end
//	<right>
//	combine           ; pop right,left; push combined value
//	L_end:
func (c *compiler) emitLogical(v *ast.BinaryOp, short, combine Opcode) {
	c.emit(v.Left)
	j := c.ins(short, -1)
	c.emit(v.Right)
	c.ins(combine, 0)
	c.patch(j, len(c.p.code))
}

// collectReads walks expr collecting distinct unscoped attribute-reference names
// (in first-seen order) that the expression may read. It over-approximates
// (e.g. it includes the argument of unparse(), which is not actually read),
// which is safe for the query planner. Scoped references (MY/TARGET/PARENT) are
// excluded because they do not resolve against the current ad's attributes.
func collectReads(expr ast.Expr, seen map[string]bool, out []string) []string {
	switch v := expr.(type) {
	case nil:
		return out
	case *ast.AttributeReference:
		if v.Scope == ast.NoScope && !seen[v.Name] {
			seen[v.Name] = true
			out = append(out, v.Name)
		}
	case *ast.ParenExpr:
		out = collectReads(v.Inner, seen, out)
	case *ast.UnaryOp:
		out = collectReads(v.Expr, seen, out)
	case *ast.BinaryOp:
		out = collectReads(v.Left, seen, out)
		out = collectReads(v.Right, seen, out)
	case *ast.ElvisExpr:
		out = collectReads(v.Left, seen, out)
		out = collectReads(v.Right, seen, out)
	case *ast.ConditionalExpr:
		out = collectReads(v.Condition, seen, out)
		out = collectReads(v.TrueExpr, seen, out)
		out = collectReads(v.FalseExpr, seen, out)
	case *ast.ListLiteral:
		for _, el := range v.Elements {
			out = collectReads(el, seen, out)
		}
	case *ast.FunctionCall:
		for _, a := range v.Args {
			out = collectReads(a, seen, out)
		}
	case *ast.SelectExpr:
		// Only the record, unlike ReadPlan's walk, which also seeds the member because
		// it chains out to this ad. This set is the demand signal (which attributes a
		// scan would profit from having indexed), and an index on the chained-to name
		// answers nothing: a select yields no probe. ScriptFunc.checkPure, the other
		// reader of this set, refuses a select outright -- it compiles to a delegated
		// subtree, which is its rule 4 -- so it does not depend on this case either.
		out = collectReads(v.Record, seen, out)
	case *ast.SubscriptExpr:
		out = collectReads(v.Container, seen, out)
		out = collectReads(v.Index, seen, out)
	case *ast.RecordLiteral:
		if v.ClassAd != nil {
			for _, attr := range v.ClassAd.Attributes {
				out = collectReads(attr.Value, seen, out)
			}
		}
	}
	return out
}

// emitSubscript compiles `container[index]` to an element load.
//
// The layout is the Elvis operator's, for the same reason: the index must not be evaluated when the
// container already settles the result.
//
//	<container>
//	shortSubscript -> END      ; container UNDEFINED or ERROR: it is the result
//	<index>
//	subscript                  ; pop index, container; push the element
//	END:
//
// The operands are ordinary compiled expressions, so each is native or delegated on its own merits:
// `{1, x}[0]` has a delegated list literal under a native element load. What matters is that the
// load itself is native, because that is what a script needs to index one of its own locals and
// what `for` is built on.
func (c *compiler) emitSubscript(v *ast.SubscriptExpr) {
	c.emit(v.Container)
	j := c.ins(OpShortSubscript, -1)
	c.emit(v.Index)
	c.ins(OpSubscript, 0)
	c.patch(j, len(c.p.code))
}
