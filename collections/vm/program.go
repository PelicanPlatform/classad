package vm

import (
	"github.com/PelicanPlatform/classad/ast"
	"github.com/PelicanPlatform/classad/classad"
)

// funcInfo is a pooled built-in call targeted by OpCallFunc: the folded function
// name and the number of argument values the instruction pops.
//
// argc is recorded rather than re-derived from the name because several built-ins
// are variadic or have optional arguments (join, split, substr, regexp), so the
// arity accepted at compile time is the only thing that says how deep this call's
// operands sit on the stack.
type funcInfo struct {
	name string // already lower-cased, as classad matches built-in names
	argc int

	// fn is a SCRIPT built-in's implementation, and nil for every call classad answers. Carrying
	// the function rather than a flag is what keeps every executor on one dispatch: applyFunc. See
	// scriptbuiltin.go.
	fn scriptFn

	// script marks a call compiled in a script, whose result is held to the script's value cap
	// (maxScriptValueBytes). A call in an ordinary expression is not: an expression answers what
	// classad.Eval answers, whatever the size.
	script bool
}

// condTargets is where OpBranchCond goes for each condition state other than true, which falls
// through, plus the instruction the whole conditional converges on. All four are absolute
// instruction indices.
//
// end is not needed to execute the stack form -- each branch jumps there and the interpreter just
// follows -- but the VECTOR executor evaluates every branch and blends at the join, so it has to know
// where the join is. Recording it here keeps that out of the emitter's layout: inferring it as
// "one past the error push" would make the vector executor depend on how emitIfThenElse happens to
// order its tail.
type condTargets struct {
	onFalse, onUndef, onError, end int32

	// loop marks a While's header rather than an If's branch. The two are told apart explicitly
	// because the vector executor runs them differently -- an If evaluates both arms once, a loop
	// re-enters this instruction with a smaller live set until none is left -- and the shapes are
	// otherwise distinguishable only by the accident that a While's false target IS its end, which
	// is a property of today's lowering rather than a rule.
	loop bool

	// header is the instruction a loop's condition starts at, which is where its back edge lands.
	// Zero for an If.
	header int32

	// trueEnd is the instruction that closes a TERNARY's true arm -- its OpTernTrue -- and so the
	// end of the region that arm occupies. The ternary is the one construct here whose arms are not
	// delimited by the other targets: its false arm begins at onFalse and ends one before end, but
	// the true arm's extent is visible nowhere else, and the vector executor needs it to know which
	// records to run that arm for. Zero for an If or a While, neither of which has one.
	trueEnd int32
}

// refInfo is a pooled attribute reference (name + scope) targeted by OpLoadRef.
type refInfo struct {
	name string
	// node is the reference as an AST node, built once at compile time. The interpreter hands it
	// straight to the evaluator, which would otherwise construct one -- heap-allocating and folding
	// the name -- on every resolution of every record. Read-only after compilation, so one program
	// can be evaluated concurrently by several Matchers.
	node  *ast.AttributeReference
	scope ast.AttributeScope
	// curTime marks a reference named CurrentTime, in any scope: when the ad it names
	// does not define it, its value is a time rather than undefined.
	curTime bool
}

// Program is a compiled expression: a flat instruction stream plus the constant
// pools its instructions index into.
type Program struct {
	code      []Instr
	consts    []classad.Value // OpPushConst
	ops       []string        // OpBinop / OpUnop operator strings
	refs      []refInfo       // OpLoadRef
	aliasRefs []aliasRef      // OpLoadAlias
	nodes     []ast.Expr      // OpEvalNode (delegated subtrees)
	// nodeLocals[i] are the script locals nodes[i] reads, with the register each one lives in.
	// Parallel to nodes, and empty at every index for an ordinary expression program, which has no
	// locals. See evalDelegated.
	nodeLocals [][]localBind
	funcs      []funcInfo    // OpCallFunc
	conds      []condTargets // OpBranchCond

	// selAttrs are the attribute names OpSelect selects, indexed by its operand.
	selAttrs []string

	// members are the constant lists of member/identicalMember calls (OpMember).
	members []*memberSet

	// strLists are the constant lists of stringListMember calls (OpStrListMember).
	strLists []*strListSet

	// faultSites are the places a script can fault, indexed by OpFault's operand. Empty for an
	// ordinary expression program, which cannot fault at all.
	faultSites []faultSite

	// locals are a script's local names, in binding order, indexed by OpLoadLocal. Empty for an
	// ordinary expression program. Kept for diagnostics; execution goes by index.
	locals []string

	// vops[i] is how many charged instructions precede instruction i, with a final entry for the end
	// (see vopPrefix). Built at compile time because a Program is shared by concurrent evaluations
	// and must be read-only once compiled.
	vops []int32

	// refSlots[i] is the cache slot for refs[i], or -1 when that column is named once and is loaded
	// straight onto the stack. nColSlots is how many slots there are. See veccolcache.go.
	refSlots  []int32
	nColSlots int

	// hasStatements marks a program with statement-level control flow -- an If or a While. It is set
	// by the script builder rather than derived, because the vector executor needs it BEFORE it has
	// looked at an instruction: it decides whether to set up the predication planes, which cost about
	// 2% of an expression scan and which an expression can never use.
	hasStatements bool

	// script marks a program compiled from a script, set by Script.compile. It is what holds the
	// values its list literals and delegated subtrees produce to the script's value cap; an ordinary
	// expression program answers what classad.Eval answers, whatever the size.
	script bool

	// hasLoopJump marks a program holding a `break` or a `continue`. It is set by the script
	// builder for the vector executor, which recognises an If by the shape of the jumps between its
	// arms and a While by its back edge, and has no region for a jump that leaves a loop early or
	// restarts it from inside an arm. See execVec, which declines such a program to the per-record
	// path rather than running a shape it would read as some other construct.
	hasLoopJump bool

	// hasTailCall marks a program holding a self-tail-call, whose back edge goes to the first
	// instruction of a function body. It is set by the script builder for the vector executor, which
	// reads control flow by REGION: a While is recognised by the conditional at its header, and that
	// conditional is what drops the records it has become false for from the live set. A function
	// entry has no conditional on it, so there is nothing for the lockstep walk to shrink the batch
	// by, and a tail call written in one arm of an If would take the whole batch backwards with the
	// other arm unrun. See execVec, which declines such a program to the per-record path.
	hasTailCall bool

	// readAttrs is the set of distinct unscoped attribute names the program may
	// read, in first-seen order. Used by the store's query planner (M3) to pick
	// the hot-header fast path; nil-safe to ignore.
	readAttrs []string

	// expr is the source expression, retained so the store can compute a read
	// plan (see ReadPlan) for partial-decode evaluation.
	expr ast.Expr

	// aliases are the join aliases the program was compiled with (CompileAliases), case-folded
	// to their index. Retained because probe extraction has to tell `j.Owner` -- the Owner of
	// the other side of a join -- from `Res.Mem`, a select into a nested record of THIS ad:
	// the two are the same AST node and only the declared alias list separates them. Nil for an
	// ordinary expression, where every select is a genuine one.
	aliases aliasIndex

	// now, when nonzero, is the time a CurrentTime reference the scope does not define
	// evaluates to (see Compile). Zero reads the clock, as the evaluator does.
	now int64
	// foldNow reports that the query reads an unscoped or MY CurrentTime, which the
	// planner's probes fold to now (see Probe).
	foldNow bool
}

// ReadAttrs returns the distinct unscoped attribute names the program may read.
// The slice must not be mutated.
func (p *Program) ReadAttrs() []string { return p.readAttrs }

// Len returns the number of instructions (for tests/benchmarks).
func (p *Program) Len() int { return len(p.code) }
