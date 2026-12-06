package vm

import (
	"fmt"

	"github.com/PelicanPlatform/classad/classad"
)

// A REGISTER form of a compiled expression, and the mechanical conversion of the stack form into it.
//
// WHY. The stack discipline works for an expression because an expression's stack depth is its own
// height -- 2, for `Owner == "x" && RequestMemory > 2048`. It stops working the moment there are
// values with lifetimes that are not nested: a local that outlives the statement that defined it, a
// value carried across a loop, a column loaded once and read by three statements. A stack cannot say
// "this value is live across the loop but that one dies here", and which values are simultaneously
// live is the whole question for a vector engine, where a register is a batch and the cost of one is
// measured in hundreds of kilobytes rather than in bytes.
//
// WHAT THIS IS NOT. There is no second expression compiler here, and there must never be. The
// register form does not re-lower an AST: it consumes the Program that compile.go already produced
// and reuses its pools in place -- consts, ops, refs, nodes, funcs, members are read straight out of
// the source Program through the src pointer, not copied. So an expression is still lowered in
// exactly one place (opcode.go's opening comment), and a new operator or built-in reaches this form
// without being taught to it.
//
// WHAT MAKES IT SAFE. The conversion is mechanical: each stack push becomes a definition of a fresh
// virtual register, each pop becomes a read of one. Nothing is reordered, nothing is folded, and
// every value operation is the same call on the same pool entry. That claim is worth exactly as much
// as its test, so RunRegisters is differentially fuzzed against Run over the same Program -- same
// pools, same scope, same expected value. See FuzzRegisterParity.
//
// The two places it is more than a transcription are the jumps, and both are joins:
//
//   - A logical operator (&&, ||) is `short; <right>; combine` in the stack form, where the short
//     instruction may replace the top of the stack and jump past the combine. Both paths have to
//     deliver the operator's value in the SAME register, so the short instruction allocates the
//     destination and the matching combine is told to write it. That is a phi node resolved by
//     construction rather than by analysis -- which is all a register form needs here, and is also
//     exactly the shape an SSA pass would later recognise.
//   - The Elvis operator is `<left>; jmpIfNotUndef; <right>` with no combine to hang a destination
//     on. The jump path's value is the left operand; the fall-through path's value is whatever the
//     fallback left behind. So the fall-through gets an explicit move into the destination, emitted
//     at the join, and the jump lands after that move.

// RegOp identifies a register-form instruction.
//
// Every entry corresponds to exactly one stack Opcode, except RMove (which has no stack counterpart
// because the stack form expresses a join by leaving a value in place) and RNop.
type RegOp uint8

const (
	// RNop does nothing. Emitted only as a jump landing pad at the end of a program.
	RNop RegOp = iota

	// RConst sets Dst to src.consts[Imm]; RTrue/RFalse/RUndef/RError to the corresponding literal.
	RConst
	RTrue
	RFalse
	RUndef
	RError

	// RLoadRef resolves src.refs[Imm] and sets Dst to the result.
	RLoadRef

	// RBinop sets Dst to ApplyBinaryOp(src.ops[Imm], A, B). RUnop sets Dst to
	// ApplyUnaryOp(src.ops[Imm], A).
	RBinop
	RUnop

	// RCombineAnd/RCombineOr set Dst to ApplyBinaryOp("&&"/"||", A, B) for a logical operator whose
	// right operand was evaluated.
	//
	// The operator is in the opcode rather than in a pool index, exactly as it is in the stack form
	// (OpCombineAnd/OpCombineOr carry no argument). That is not only symmetry: a pool index would
	// have to be manufactured here, and appending one to the source Program's operator pool would
	// mutate a structure that program.go documents as read-only after compilation so that one
	// Program can be evaluated concurrently.
	RCombineAnd
	RCombineOr

	// RCallFunc sets Dst to ApplyFunction(src.funcs[Imm], args) where args are the registers listed
	// in RegProgram.args[Args].
	//
	// The arguments are an explicit list rather than a contiguous register window. The window is
	// what a register ALLOCATOR should produce -- callFuncVec's convention depends on it -- but
	// requiring it of the IR before any allocator exists would mean inserting moves here to
	// manufacture adjacency that nothing yet benefits from.
	RCallFunc

	// RMember sets Dst to src.members[Imm].eval(A).
	RMember

	// RStrListMember sets Dst to src.strLists[Imm].eval(A).
	RStrListMember

	// REvalNode sets Dst to the tree-walking evaluation of src.nodes[Imm].
	REvalNode

	// RMove sets Dst to A. Emitted at an Elvis join, and by nothing else.
	RMove

	// RShortAnd/RShortOr are the short-circuit half of a logical operator: if ShortCircuit settles
	// the operator from A alone, they set Dst to that result and jump to T; otherwise they fall
	// through to the right operand's code, which ends in the matching combine writing the same Dst.
	RShortAnd
	RShortOr

	// RJump jumps unconditionally to T.
	RJump

	// RFault ends execution with ERROR. See OpFault.
	RFault

	// RBranchCond dispatches on classad.ConditionState(A) using the register-form target triple
	// RegProgram.conds[Imm]: CondTrue falls through, the rest jump. Dst is the register every path of
	// the conditional writes, so the value is in one place at the join whichever path ran.
	RBranchCond

	// RJmpIfDefined is the Elvis test: if A is not UNDEFINED it sets Dst to A and jumps to T;
	// otherwise it falls through to the fallback, which ends in an RMove into the same Dst.
	RJmpIfDefined

	// RShortSubscript is the subscript's container test: if A is UNDEFINED or ERROR it sets Dst to
	// A and jumps to T; otherwise it falls through to the index's code, which ends in an RSubscript
	// writing the same Dst. See OpShortSubscript for why the index must be skipped.
	//
	// Unlike the Elvis join, the fall-through needs no RMove: RSubscript computes straight into Dst.
	RShortSubscript

	// RSubscript sets Dst to ApplySubscript(A, B) -- the container indexed by the index.
	RSubscript

	// RTernBranch, RTernTrue and RTernFalse are the ternary, one for one with the stack form's
	// OpTernBranch/OpTernTrue/OpTernFalse. A holds the condition in all three; B holds the arm's
	// value in the two that close an arm; T is the construct's join. All three write the same Dst,
	// which is what the ternary needs instead of a join move: the register form's phi is resolved by
	// construction here as it is for a logical operator, except that there are three writers rather
	// than two and no path that leaves the value where it already was.
	//
	// RTernBranch uses RegProgram.conds[Imm] for the false arm's start. The other two need no target
	// table: RTernTrue's only jump is to the join, and RTernFalse falls through to it.
	RTernBranch
	RTernTrue
	RTernFalse

	// RMakeList sets Dst to the list holding the values in the registers listed by args[Args], in
	// element order. The register-form twin of OpMakeList, and eager for the reason stated there.
	RMakeList

	// RSelect sets Dst to ApplySelect(A, src.selAttrs[Imm]). The register-form twin of OpSelect.
	RSelect

	// RStrcatStep sets Dst to strcat(A, B) and jumps to T when B is UNDEFINED or ERROR, falling
	// through otherwise. Every step of one strcat writes the same Dst, which is what makes the jump
	// a join with nothing to move: the value is already where the instruction after the chain reads
	// it. The register-form twin of OpStrcatStep.
	RStrcatStep
)

// RegInstr is one register-form instruction. Dst, A and B are register numbers; Imm is an index into
// one of the source Program's pools; Args indexes RegProgram.args; T is an absolute instruction
// index. Which fields are meaningful depends on Op.
type RegInstr struct {
	Op        RegOp
	Dst, A, B int32
	Imm       int32
	Args      int32
	T         int32
}

// RegProgram is a compiled expression in register form.
//
// It owns no pools. src is the stack-form Program every pool index refers to, which is what keeps
// the two forms from being able to disagree about what a constant or an operator is.
type RegProgram struct {
	code  []RegInstr
	args  [][]int32     // RCallFunc and RMakeList operand register lists
	conds []condTargets // RBranchCond targets, as REGISTER-form indices
	nregs int
	res   int32 // the register holding the expression's value, or -1 for an empty program
	src   *Program

	// localRegs is the register holding each of a script's locals, in binding order. Empty for an
	// ordinary expression. One register per local for the whole program is the model; this is what
	// makes that checkable rather than merely intended.
	localRegs []int32

	// nodeLocals[i] are the script locals the delegated subtree src.nodes[i] reads, with reg
	// translated from a local index into the REGISTER holding it. The stack form's own table
	// cannot be used here: it is indexed by local, and this program is indexed by register. Empty
	// at every index for an ordinary expression. See evalDelegated.
	nodeLocals [][]localBind
}

// Len returns the instruction count (for tests and benchmarks).
func (rp *RegProgram) Len() int { return len(rp.code) }

// NumRegs returns how many virtual registers the program defines.
//
// Each definition gets a fresh register: there is no reuse, so this is also the number of definitions
// and, for now, the peak live count. Making it smaller is the register allocator's job and is
// deliberately not done here -- an unoptimized form that is obviously correct is what the optimizer
// gets validated against.
func (rp *RegProgram) NumRegs() int { return rp.nregs }

// Source returns the stack-form Program this was lowered from.
func (rp *RegProgram) Source() *Program { return rp.src }

// LowerToRegisters converts a compiled expression from stack form to register form.
//
// It accepts every Program compile.go can produce, including one delegated wholesale to the
// evaluator, and it never fails on valid input: the stack form is well-formed by construction (the
// compiler emits balanced pushes and pops, and jumps only within the two patterns above), so there is
// no expression for which this can get stuck.
//
// It panics rather than degrades on input that cannot occur -- a stack underflow, a combine with no
// matching short-circuit, or an opcode it has not been taught. Each is a compiler bug, and each would
// otherwise produce a register program that quietly disagrees with the stack one. The last is the
// one that will actually happen: adding an opcode without extending this conversion.
// LowerToRegisters converts a compiled expression -- or a script -- from stack form to register form.
//
// A SCRIPT's locals get one register each, allocated before any code and initialized to UNDEFINED.
// That is what makes a local a place rather than a value: OpStoreLocal writes the register and
// OpLoadLocal reads it, so a binding made on one path of a branch and read after the merge is the
// same register either way, and no phi has to be constructed to say so.
//
// Initializing them matters for the same reason. A local read on a path that never bound it would
// otherwise read a register nothing wrote; UNDEFINED is the answer ClassAd already has for "no value
// here", and it keeps the register defined on every path, which the optimizer's liveness depends on.
func LowerToRegisters(p *Program) *RegProgram {
	return lowerWithInit(p, localsNeedingInit(p))
}

// lowerWithInit is LowerToRegisters with the initializer set supplied rather than computed.
//
// It exists for the test that makes the dominance analysis safe to trust: initializing EVERY local is
// trivially correct, so lowering a program both ways and comparing results checks the analysis
// against the one answer that needs no proof. A spurious initializer costs instructions; a missing
// one is a wrong answer, and this is what says there is no missing one.
func lowerWithInit(p *Program, needInit []bool) *RegProgram {
	l := &lowerer{
		src:      p,
		rp:       &RegProgram{src: p, res: -1},
		newIdx:   make([]int32, len(p.code)+1),
		pending:  map[int][]*joinPoint{},
		localReg: make([]int32, len(p.locals)),

		strcatDst: map[int]int32{},
	}
	for i := range l.localReg {
		l.localReg[i] = l.reg()
		if needInit[i] {
			l.emit(RegInstr{Op: RUndef, Dst: l.localReg[i]})
		}
	}
	l.lower()
	l.rp.localRegs = l.localReg
	l.rp.nodeLocals = regBinds(p.nodeLocals, l.localReg)
	return l.rp
}

// regBinds translates each delegated subtree's local bindings from local indices into register
// indices. A delegated subtree READS those registers, which is why the translation happens here
// rather than at every use: the optimizer's use table needs them too (see regUses).
func regBinds(nodeLocals [][]localBind, localReg []int32) [][]localBind {
	out := make([][]localBind, len(nodeLocals))
	for i, binds := range nodeLocals {
		if len(binds) == 0 {
			continue
		}
		mapped := make([]localBind, len(binds))
		for j, b := range binds {
			mapped[j] = localBind{name: b.name, reg: localReg[b.reg]}
		}
		out[i] = mapped
	}
	return out
}

// localsNeedingInit reports which locals must be initialized to UNDEFINED before the script runs.
//
// Only the ones whose reads no store DOMINATES. If a store to the local is on every path from the
// start of the program to the read, the store ran and the register holds its value; otherwise some
// path reaches the read having stored nothing, and UNDEFINED is the answer ClassAd already has for
// "no value here".
//
// This asks the dominance question directly. It used to approximate it -- a local needed an
// initializer if its FIRST store came after the read, or if any jump target lay between the two --
// which was sound but inserted initializers that were not needed: anything after the merge of a
// branch got one whether or not both paths stored. That is not a wrong answer, it is a second
// definition of the local's register, and a second definition is what makes copy propagation refuse
// to propagate through it (see optimize.go). So the approximation cost optimization, not correctness,
// and the fix is the exact question rather than a better heuristic.
//
// An UNREACHABLE read is ignored: it cannot happen, so no initializer can be needed for it.
func localsNeedingInit(p *Program) []bool {
	need := make([]bool, len(p.locals))
	if len(need) == 0 {
		return need
	}
	stores := make([][]int, len(p.locals))
	for ip, in := range p.code {
		if in.Op == OpStoreLocal && int(in.A) < len(stores) {
			stores[in.A] = append(stores[in.A], ip)
		}
	}
	c := buildCFG(len(p.code), func(ip int, buf []int) []int { return stackSuccs(p, ip, buf) })
	for ip, in := range p.code {
		if in.Op != OpLoadLocal || int(in.A) >= len(need) || need[in.A] || !c.reach[ip] {
			continue
		}
		dominated := false
		for _, st := range stores[in.A] {
			if c.dominates(st, ip) {
				dominated = true
				break
			}
		}
		if !dominated {
			need[in.A] = true
		}
	}
	return need
}

// lowerer holds the state of one conversion.
type lowerer struct {
	src *Program
	rp  *RegProgram

	// localReg is the register holding each of a script's locals. Empty for an ordinary expression.
	localReg []int32

	// vstack maps the stack form's operand stack to the registers currently holding those operands.
	vstack []int32

	// shortDst is the destination register allocated by each pending RShort, popped by the matching
	// RCombine. A stack because logical operators nest.
	shortDst []int32

	// subDst is shortDst for the subscript: the destination allocated by each pending
	// RShortSubscript, popped by the matching RSubscript. Its own stack rather than a share of
	// shortDst, so that an unbalanced one of either kind is found where it happened.
	subDst []int32

	// ternDst is the destination allocated by each open ternary, popped by the RTernFalse that
	// closes it. Its own stack for the same reason, and because ternaries nest.
	ternDst []int32

	// strcatDst is the destination every step of one strcat writes, keyed by the stack-form index
	// the chain's jumps land on. That index identifies the chain: it is the instruction after the
	// chain's last step, and no two chains share a last step, so a strcat nested in another's
	// argument has a key of its own.
	strcatDst map[int]int32

	// pending maps a stack-form jump target to the joins that land there, innermost last.
	pending map[int][]*joinPoint

	// openConds are the conditionals whose branches are still being emitted, innermost last. An
	// OpJmp belongs to the innermost one, because conditionals nest properly and an inner one's join
	// is applied -- and the entry popped -- before the outer one's jumps are reached.
	openConds []*joinPoint

	// newIdx[oldIp] is the register-form index that oldIp's code begins at, used to retarget jumps
	// once all of it is emitted. It has one extra entry for a jump to the end of the program.
	newIdx []int32

	// jumps are the register-form indices of instructions whose T is still a stack-form index.
	jumps []int

	// condInstrs are the register-form RBranchCond indices, whose conds entry still holds stack-form
	// targets. They are ordinary code positions, so they retarget through newIdx -- unlike the jumps
	// a joinPoint owns, which are patched to a point after a join's move and never go through it.
	condInstrs []int
}

// joinPoint is one construct whose paths converge on a single register.
//
// Both constructs that need one work the same way. The path that FALLS THROUGH to the join gets an
// RMove into dst emitted at the join; every path that JUMPS to the join has already written dst
// itself, so it gets its move before its jump and lands immediately after this join's own move.
//
// Landing after its own move rather than after all of them is the part that is easy to get wrong: a
// jumping path must skip the move that would overwrite dst with an operand it never evaluated, while
// still running the moves of any join it is nested INSIDE, whose destination it has not written. One
// landing point per target cannot express that, which is what makes `A ?: (B ?: 7)` the shape that
// catches it.
//
// Elvis contributes one jumping path; a conditional contributes three (true, false, and whichever of
// undefined/error does not fall through), which is why jumpIdxs is a slice and why end has to be
// discovered from the first jump rather than known at the branch.
type joinPoint struct {
	dst      int32
	jumpIdxs []int // register-form jumps that land just after this join's move
	end      int32 // the stack-form index this join lands on, -1 until the first jump reveals it
	isCond   bool  // a conditional, so it is also on the lowerer's open-conditional stack
}

func (l *lowerer) reg() int32 {
	r := int32(l.rp.nregs)
	l.rp.nregs++
	return r
}

func (l *lowerer) emit(in RegInstr) int {
	l.rp.code = append(l.rp.code, in)
	return len(l.rp.code) - 1
}

func (l *lowerer) push(r int32) { l.vstack = append(l.vstack, r) }

func (l *lowerer) pop() int32 {
	n := len(l.vstack)
	if n == 0 {
		panic("vm: register lowering stack underflow; the stack-form Program is malformed")
	}
	r := l.vstack[n-1]
	l.vstack = l.vstack[:n-1]
	return r
}

func (l *lowerer) lower() {
	for ip := 0; ip < len(l.src.code); ip++ {
		// newIdx is recorded BEFORE the joins, so a jump that is not itself one of these joins --
		// a logical short-circuit sharing this target -- lands ahead of them and still runs them.
		// Its value is what the fall-through produced, so the destinations here must receive it.
		l.newIdx[ip] = int32(len(l.rp.code))
		l.emitJoins(ip)
		l.one(ip)
	}
	// The end of the program is a jump target too -- every Elvis and every logical operator whose
	// right operand ends the expression targets it.
	l.newIdx[len(l.src.code)] = int32(len(l.rp.code))
	l.emitJoins(len(l.src.code))
	// Exactly one value, or none for an empty program. More than one means a statement did not leave
	// the stack as it found it, which is the invariant that lets statements be sequenced at all --
	// and which a branch will depend on, since its paths must reach the merge with the same stack.
	if len(l.vstack) > 1 {
		panic("vm: lowering ended with more than one value on the stack; a statement is not stack-neutral")
	}
	if len(l.vstack) > 0 {
		l.rp.res = l.vstack[len(l.vstack)-1]
	}
	// A jump to the end needs something to land on.
	if l.needsEndPad() {
		l.emit(RegInstr{Op: RNop})
	}
	l.retarget()
}

// emitJoins applies the Elvis joins registered for stack-form index ip, innermost first, and gives
// each one's jump its own landing point immediately after its own move.
//
// Innermost first is forced by the data flow: the inner Elvis's move produces the value the outer
// one's move consumes. Landing after its own move is forced by the control flow: on its jump path the
// destination is already written, so repeating the move would overwrite it with an operand that was
// never evaluated -- while the outer moves still have to run.
func (l *lowerer) emitJoins(ip int) {
	joins := l.pending[ip]
	for i := len(joins) - 1; i >= 0; i-- {
		jp := joins[i]
		src := l.pop()
		l.emit(RegInstr{Op: RMove, Dst: jp.dst, A: src})
		l.push(jp.dst)
		after := int32(len(l.rp.code))
		for _, j := range jp.jumpIdxs {
			l.rp.code[j].T = after
		}
		if jp.isCond {
			if n := len(l.openConds); n > 0 && l.openConds[n-1] == jp {
				l.openConds = l.openConds[:n-1]
			}
		}
	}
	delete(l.pending, ip)
}

// needsEndPad reports whether any jump lands one past the last instruction, which needs a landing pad
// because there is nothing there to execute.
//
// Two kinds have to be checked separately: an Elvis jump's target is already a register-form index by
// now (emitJoins resolved it), while a logical short-circuit still carries its stack-form target.
func (l *lowerer) needsEndPad() bool {
	end := len(l.rp.code)
	for _, j := range l.jumps {
		if int(l.rp.code[j].T) == len(l.src.code) {
			return true
		}
	}
	for i := range l.rp.code {
		switch l.rp.code[i].Op {
		case RJmpIfDefined, RJump:
			if int(l.rp.code[i].T) == end {
				return true
			}
		}
	}
	for _, ci := range l.condInstrs {
		t := l.rp.conds[l.rp.code[ci].Imm]
		if int(t.onFalse) == len(l.src.code) || int(t.onUndef) == len(l.src.code) || int(t.onError) == len(l.src.code) {
			return true
		}
	}
	return false
}

// retarget rewrites stack-form jump targets into register-form indices.
func (l *lowerer) retarget() {
	for _, j := range l.jumps {
		l.rp.code[j].T = l.newIdx[l.rp.code[j].T]
	}
	for _, ci := range l.condInstrs {
		t := &l.rp.conds[l.rp.code[ci].Imm]
		t.onFalse = l.newIdx[t.onFalse]
		t.onUndef = l.newIdx[t.onUndef]
		t.onError = l.newIdx[t.onError]
		// end is unused by the register form -- a conditional's paths converge through joinPoint,
		// not by a recorded index -- but it is mapped anyway so the struct never holds a mix of
		// stack-form and register-form indices for the next reader to trip over. trueEnd goes the
		// same way, for the same reason: the register form reads neither.
		t.end = l.newIdx[t.end]
		t.trueEnd = l.newIdx[t.trueEnd]
	}
}

// one lowers the single stack-form instruction at ip.
func (l *lowerer) one(ip int) {
	in := l.src.code[ip]
	switch in.Op {
	case OpPushConst:
		d := l.reg()
		l.emit(RegInstr{Op: RConst, Dst: d, Imm: in.A})
		l.push(d)
	case OpPushTrue:
		d := l.reg()
		l.emit(RegInstr{Op: RTrue, Dst: d})
		l.push(d)
	case OpPushFalse:
		d := l.reg()
		l.emit(RegInstr{Op: RFalse, Dst: d})
		l.push(d)
	case OpPushUndef:
		d := l.reg()
		l.emit(RegInstr{Op: RUndef, Dst: d})
		l.push(d)
	case OpPushError:
		d := l.reg()
		l.emit(RegInstr{Op: RError, Dst: d})
		l.push(d)
	case OpLoadRef:
		d := l.reg()
		l.emit(RegInstr{Op: RLoadRef, Dst: d, Imm: in.A})
		l.push(d)
	case OpBinop:
		// The stack form pops right then left, so left was pushed first.
		b := l.pop()
		a := l.pop()
		d := l.reg()
		l.emit(RegInstr{Op: RBinop, Dst: d, A: a, B: b, Imm: in.A})
		l.push(d)
	case OpUnop:
		a := l.pop()
		d := l.reg()
		l.emit(RegInstr{Op: RUnop, Dst: d, A: a, Imm: in.A})
		l.push(d)
	case OpMember:
		a := l.pop()
		d := l.reg()
		l.emit(RegInstr{Op: RMember, Dst: d, A: a, Imm: in.A})
		l.push(d)
	case OpStrListMember:
		a := l.pop()
		d := l.reg()
		l.emit(RegInstr{Op: RStrListMember, Dst: d, A: a, Imm: in.A})
		l.push(d)
	case OpCallFunc:
		f := l.src.funcs[in.A]
		args := make([]int32, f.argc)
		for i := f.argc - 1; i >= 0; i-- {
			args[i] = l.pop()
		}
		l.rp.args = append(l.rp.args, args)
		d := l.reg()
		l.emit(RegInstr{Op: RCallFunc, Dst: d, Imm: in.A, Args: int32(len(l.rp.args) - 1)})
		l.push(d)
	case OpMakeList:
		// The same operand-list machinery a call uses, because the shape is the same: n values
		// popped in reverse and one produced. Sharing it means the optimizer's use list and its
		// register rewrite cover both with one case apiece rather than two that can drift.
		els := make([]int32, in.A)
		for i := int(in.A) - 1; i >= 0; i-- {
			els[i] = l.pop()
		}
		l.rp.args = append(l.rp.args, els)
		d := l.reg()
		l.emit(RegInstr{Op: RMakeList, Dst: d, Args: int32(len(l.rp.args) - 1)})
		l.push(d)
	case OpEvalNode:
		d := l.reg()
		l.emit(RegInstr{Op: REvalNode, Dst: d, Imm: in.A})
		l.push(d)
	case OpLoadLocal:
		d := l.reg()
		l.emit(RegInstr{Op: RMove, Dst: d, A: l.localReg[in.A]})
		l.push(d)
	case OpStoreLocal:
		// The statement's value goes into the local's register and leaves the stack, so a statement
		// is stack-neutral and the next one starts clean.
		l.emit(RegInstr{Op: RMove, Dst: l.localReg[in.A], A: l.pop()})
	case OpShortAnd, OpShortOr:
		// The left operand stays on the stack for the combine; the destination is allocated here so
		// that both the short-circuit path and the combine write the same register.
		if len(l.vstack) == 0 {
			panic("vm: register lowering found a short-circuit with no left operand")
		}
		a := l.vstack[len(l.vstack)-1]
		d := l.reg()
		op := RShortAnd
		if in.Op == OpShortOr {
			op = RShortOr
		}
		j := l.emit(RegInstr{Op: op, Dst: d, A: a, T: in.A})
		l.jumps = append(l.jumps, j)
		l.shortDst = append(l.shortDst, d)
	case OpShortSubscript:
		// The container stays on the stack for the element load, exactly as a logical operator's
		// left operand stays for its combine, and both paths write the one destination allocated
		// here.
		if len(l.vstack) == 0 {
			panic("vm: register lowering found a subscript with no container")
		}
		a := l.vstack[len(l.vstack)-1]
		d := l.reg()
		j := l.emit(RegInstr{Op: RShortSubscript, Dst: d, A: a, T: in.A})
		l.jumps = append(l.jumps, j)
		l.subDst = append(l.subDst, d)
	case OpSubscript:
		b := l.pop()
		a := l.pop()
		n := len(l.subDst)
		if n == 0 {
			panic("vm: register lowering found an element load with no matching container test")
		}
		d := l.subDst[n-1]
		l.subDst = l.subDst[:n-1]
		l.emit(RegInstr{Op: RSubscript, Dst: d, A: a, B: b})
		l.push(d)
	case OpSelect:
		a := l.pop()
		d := l.reg()
		l.emit(RegInstr{Op: RSelect, Dst: d, A: a, Imm: in.A})
		l.push(d)
	case OpStrcatStep:
		// All of one strcat's steps write one destination, so whichever step jumps to the end, the
		// value is in the register the code after the chain reads -- the fall-through from the last
		// step included -- and the jump needs no move. The accumulator of every step after the
		// first IS that destination.
		b := l.pop()
		a := l.pop()
		d, ok := l.strcatDst[int(in.A)]
		if !ok {
			d = l.reg()
			l.strcatDst[int(in.A)] = d
		}
		j := l.emit(RegInstr{Op: RStrcatStep, Dst: d, A: a, B: b, T: in.A})
		l.jumps = append(l.jumps, j)
		l.push(d)
	case OpTernBranch:
		// The condition stays on the stack for the rest of the construct, exactly as a logical
		// operator's left operand stays for its combine. The destination allocated here is written
		// by all three of the ternary's instructions, so the value is in one register at the join
		// whichever outcome ran and there is nothing for a join move to carry.
		if len(l.vstack) == 0 {
			panic("vm: register lowering found a ternary with no condition")
		}
		a := l.vstack[len(l.vstack)-1]
		d := l.reg()
		t := l.src.conds[in.A]
		l.rp.conds = append(l.rp.conds, t) // stack-form targets; retarget() maps them
		k := int32(len(l.rp.conds) - 1)
		ci := l.emit(RegInstr{Op: RTernBranch, Dst: d, A: a, Imm: k, T: t.end})
		l.condInstrs = append(l.condInstrs, ci)
		l.jumps = append(l.jumps, ci)
		l.ternDst = append(l.ternDst, d)
	case OpTernTrue:
		// The arm's value is popped either way: on the true outcome it is moved into the
		// destination, and on the undefined outcome it is discarded and the false arm runs next.
		if len(l.ternDst) == 0 {
			panic("vm: register lowering found a ternary true arm with no matching branch")
		}
		tv := l.pop()
		if len(l.vstack) == 0 {
			panic("vm: register lowering lost a ternary's condition")
		}
		a := l.vstack[len(l.vstack)-1]
		d := l.ternDst[len(l.ternDst)-1]
		j := l.emit(RegInstr{Op: RTernTrue, Dst: d, A: a, B: tv, T: l.src.conds[in.A].end})
		l.jumps = append(l.jumps, j)
	case OpTernFalse:
		n := len(l.ternDst)
		if n == 0 {
			panic("vm: register lowering found a ternary false arm with no matching branch")
		}
		fv := l.pop()
		a := l.pop() // the condition leaves the stack here, and the result takes its place
		d := l.ternDst[n-1]
		l.ternDst = l.ternDst[:n-1]
		l.emit(RegInstr{Op: RTernFalse, Dst: d, A: a, B: fv})
		l.push(d)
	case OpCombineAnd, OpCombineOr:
		b := l.pop()
		a := l.pop()
		n := len(l.shortDst)
		if n == 0 {
			panic("vm: register lowering found a combine with no matching short-circuit")
		}
		d := l.shortDst[n-1]
		l.shortDst = l.shortDst[:n-1]
		op := RCombineAnd
		if in.Op == OpCombineOr {
			op = RCombineOr
		}
		l.emit(RegInstr{Op: op, Dst: d, A: a, B: b})
		l.push(d)
	case OpBranchCond:
		// The condition is consumed; every path of the conditional writes one destination, allocated
		// here so the join has a single register to converge on. The join's own index is not known
		// yet -- it is the common target of the branch's jumps -- so it is discovered at the first
		// OpJmp below.
		a := l.pop()
		d := l.reg()
		t := l.src.conds[in.A]
		l.rp.conds = append(l.rp.conds, t) // stack-form targets; retarget() maps them
		k := int32(len(l.rp.conds) - 1)
		ci := l.emit(RegInstr{Op: RBranchCond, Dst: d, A: a, Imm: k})
		l.condInstrs = append(l.condInstrs, ci)
		l.openConds = append(l.openConds, &joinPoint{dst: d, end: -1, isCond: true})
	case OpBranchVoid:
		// A statement branch: the condition is consumed and nothing is produced, so there is no
		// destination to join on and no entry on the open-conditional stack. Dst is a register
		// nothing reads, which keeps the instruction's shape uniform for the optimizer's use/def
		// view rather than making it a special case there.
		a := l.pop()
		t := l.src.conds[in.A]
		l.rp.conds = append(l.rp.conds, t)
		k := int32(len(l.rp.conds) - 1)
		ci := l.emit(RegInstr{Op: RBranchCond, Dst: l.reg(), A: a, Imm: k})
		l.condInstrs = append(l.condInstrs, ci)
	case OpJmpVoid:
		j := l.emit(RegInstr{Op: RJump, T: in.A})
		l.jumps = append(l.jumps, j)
	case OpFault:
		// The operand is the fault site, carried through so the runner can report WHICH construct
		// faulted rather than only that one did.
		l.emit(RegInstr{Op: RFault, Imm: in.A})
	case OpJmp:
		// Belongs to the innermost open conditional. Its value goes into that conditional's
		// destination before the jump, and the jump lands just after the join's own move.
		n := len(l.openConds)
		if n == 0 {
			panic("vm: register lowering found an unconditional jump outside a conditional")
		}
		jp := l.openConds[n-1]
		if jp.end < 0 {
			jp.end = in.A
			l.pending[int(in.A)] = append(l.pending[int(in.A)], jp)
		}
		src := l.pop()
		l.emit(RegInstr{Op: RMove, Dst: jp.dst, A: src})
		j := l.emit(RegInstr{Op: RJump, T: -1})
		jp.jumpIdxs = append(jp.jumpIdxs, j)
	case OpJmpIfNotUndef:
		// The stack form pops the left operand on the fall-through path and leaves it as the result
		// on the jump path, so the register form pops it here and the jump carries it into Dst.
		a := l.pop()
		d := l.reg()
		// Not added to l.jumps: emitJoins resolves this jump's target directly, because it lands
		// after its own move rather than at the target's newIdx.
		j := l.emit(RegInstr{Op: RJmpIfDefined, Dst: d, A: a, T: -1})
		l.pending[int(in.A)] = append(l.pending[int(in.A)],
			&joinPoint{dst: d, jumpIdxs: []int{j}, end: in.A})
	default:
		// An opcode this conversion has not been taught. It must fail LOUDLY rather than produce
		// something: the stack interpreter pushes ERROR for an opcode it does not know, and emitting
		// ERROR here would match that -- but only for an opcode NEITHER form implements. The real
		// case is an opcode the stack form implements and this one has not been taught yet, where
		// emitting ERROR is a silent wrong answer in a form that looks like it agreed. Every Opcode
		// is handled above today, so reaching this is a programming error: a new opcode was added
		// without extending the lowering.
		panic(fmt.Sprintf("vm: register lowering has no case for opcode %d; a new opcode must be taught to both forms", in.Op))
	}
}

// RunRegisters executes rp against scope and returns the resulting Value.
//
// It produces the same value Run produces for the Program rp was lowered from, which is the property
// FuzzRegisterParity exists to enforce. Every value operation goes through the same classad hooks the
// stack interpreter uses, so neither form has its own copy of any semantics.
func RunRegisters(rp *RegProgram, scope *classad.ClassAd) (result classad.Value) {
	result, _ = RunRegistersLimited(rp, scope, DefaultStepBudget)
	return result
}

// DefaultStepBudget bounds how many CHARGED STEPS one execution may run. A step is a value
// operation; step.go says which instructions those are and why the line is drawn there.
//
// A bound is not optional once a program can loop: `while true: x = x` has no answer, and the
// evaluator's contract is that evaluation returns. It is counted in work rather than in wall clock
// on purpose -- a time limit makes the same script succeed or fail depending on what else the
// machine is doing, which is not reproducible, and a fault nobody can reproduce cannot be debugged
// or differentially tested.
//
// It used to count every instruction. The same number now permits somewhat more of them, because
// moves and jumps are no longer billed; that is a deliberate loosening, and the bound still holds
// because every loop iteration passes through a condition expression and so is charged at least one
// step (TestEveryLoopIterationIsCharged).
//
// The value is large enough that no terminating script written by hand will reach it and small
// enough to stop a runaway quickly.
const DefaultStepBudget = 1 << 22

// RunRegistersLimited is RunRegisters with an explicit step budget. ok=false means the budget ran
// out, in which case the value is ERROR.
//
// The two are distinguishable because they are different kinds of thing: ERROR is an answer the
// script computed, while exhausting the budget means it did not finish. The design keeps that
// distinction for the vector case, where a runaway costs one record and a budget overrun abandons
// the whole batch; here the single record is the whole result, so both end the script and only the
// caller's report differs.
func RunRegistersLimited(rp *RegProgram, scope *classad.ClassAd, budget int) (result classad.Value, ok bool) {
	ev := classad.NewEvaluator(scope)
	defer classad.RecoverCyclic(&result)
	result, ok, _, _ = execReg(rp, ev, make([]classad.Value, rp.nregs), budget)
	return result, ok
}

// RunRegistersFault is RunRegistersLimited plus the fault report: which construct stopped the script
// and why, or nil if none did.
//
// It is a separate entry point rather than a wider return on the existing ones because the report is
// a diagnostic, and the two existing signatures are what every caller in the tree uses.
func RunRegistersFault(rp *RegProgram, scope *classad.ClassAd, budget int) (result classad.Value, ok bool, fault *Fault) {
	ev := classad.NewEvaluator(scope)
	defer classad.RecoverCyclic(&result)
	result, ok, fp, _ := execReg(rp, ev, make([]classad.Value, rp.nregs), budget)
	if fp.site >= 0 {
		fault = rp.src.faultAt(fp.site, fp.cond)
	}
	return result, ok, fault
}

// faultPoint is where a fault stopped a run and what the condition held there. site is -1 when
// nothing faulted.
//
// The condition VALUE travels with the site because the site alone cannot say why: a fault site is
// static and the three causes an unreadable condition can have -- undefined, error, no truthiness
// at all -- are only distinguishable from the value. See conditionCause.
type faultPoint struct {
	site int32
	cond classad.Value
}

// execReg runs rp against ev, using regs as the register file. regs must have at least rp.nregs
// entries; the caller may retain its backing array to amortize allocation across evaluations.
//
// The fault point is returned rather than rendered here because the report is a diagnostic the hot
// path should not pay for: a caller that does not want one ignores it.
func execReg(rp *RegProgram, ev *classad.Evaluator, regs []classad.Value, budget int) (classad.Value, bool, faultPoint, int) {
	p := rp.src
	code := rp.code
	steps := 0
	// The condition of the branch that last declined to choose, which is the one that sent control
	// to a fault site: RFault is reachable from nowhere else, and the branch that reaches it is the
	// one executed immediately before. Carrying it here rather than on the instruction keeps the
	// fault site a static thing and costs an assignment on a path that is about to end the run.
	var faultCond classad.Value
	for ip := 0; ip < len(code); {
		in := code[ip]
		if isRegValueOp(in.Op) {
			steps++
			if steps > budget {
				return classad.NewErrorValue(), false, faultPoint{site: -1}, steps
			}
		}
		switch in.Op {
		case RNop:
			ip++
		case RConst:
			regs[in.Dst] = p.consts[in.Imm]
			ip++
		case RTrue:
			regs[in.Dst] = classad.NewBoolValue(true)
			ip++
		case RFalse:
			regs[in.Dst] = classad.NewBoolValue(false)
			ip++
		case RUndef:
			regs[in.Dst] = classad.NewUndefinedValue()
			ip++
		case RError:
			regs[in.Dst] = classad.NewErrorValue()
			ip++
		case RLoadRef:
			regs[in.Dst] = ev.ResolveRefNode(p.refs[in.Imm].node)
			ip++
		case RBinop:
			var work int
			var ok bool
			l, r := regs[in.A], regs[in.B]
			regs[in.Dst], work = applyBinop(ev, p.ops[in.Imm], l, r)
			if p.script {
				work = addWork(work, addWork(inputWork(l), inputWork(r)))
			}
			if steps, ok = chargeWork(steps, work, budget); !ok {
				return classad.NewErrorValue(), false, faultPoint{site: -1}, steps
			}
			ip++
		case RCombineAnd:
			regs[in.Dst] = ev.ApplyBinaryOp("&&", regs[in.A], regs[in.B])
			ip++
		case RCombineOr:
			regs[in.Dst] = ev.ApplyBinaryOp("||", regs[in.A], regs[in.B])
			ip++
		case RUnop:
			regs[in.Dst] = ev.ApplyUnaryOp(p.ops[in.Imm], regs[in.A])
			ip++
		case RMember:
			regs[in.Dst] = p.members[in.Imm].eval(regs[in.A])
			ip++
		case RStrListMember:
			regs[in.Dst] = p.strLists[in.Imm].eval(regs[in.A])
			ip++
		case RCallFunc:
			f := p.funcs[in.Imm]
			srcs := rp.args[in.Args]
			args := make([]classad.Value, len(srcs))
			for i, r := range srcs {
				args[i] = regs[r]
			}
			var work int
			var ok bool
			regs[in.Dst], work = applyFunc(ev, f, args)
			if steps, ok = chargeWork(steps, work, budget); !ok {
				return classad.NewErrorValue(), false, faultPoint{site: -1}, steps
			}
			ip++
		case RMakeList:
			srcs := rp.args[in.Args]
			els := make([]classad.Value, len(srcs))
			for i, r := range srcs {
				els[i] = regs[r]
			}
			var work int
			var ok bool
			regs[in.Dst], work = captured(ev, classad.NewListValue(els))
			if steps, ok = chargeWork(steps, addWork(work, capWork(regs[in.Dst])), budget); !ok {
				return classad.NewErrorValue(), false, faultPoint{site: -1}, steps
			}
			ip++
		case REvalNode:
			regs[in.Dst] = evalDelegated(ev, p.nodes[in.Imm], rp.nodeLocals[in.Imm], regs)
			if p.script && capWork(regs[in.Dst]) != 0 {
				return classad.NewErrorValue(), false, faultPoint{site: -1}, budget + 1
			}
			ip++
		case RMove:
			regs[in.Dst] = regs[in.A]
			ip++
		case RJump:
			ip = int(in.T)
		case RFault:
			// Ends the script. Returning here rather than jumping to an end label keeps the fault
			// out of the register file: there is no result to have produced.
			return classad.NewErrorValue(), true, faultPoint{site: in.Imm, cond: faultCond}, steps
		case RBranchCond:
			t := rp.conds[in.Imm]
			switch classad.ConditionState(regs[in.A]) {
			case classad.CondTrue:
				ip++
			case classad.CondFalse:
				ip = int(t.onFalse)
			case classad.CondUndef:
				faultCond = regs[in.A]
				ip = int(t.onUndef)
			default:
				faultCond = regs[in.A]
				ip = int(t.onError)
			}
		case RShortAnd:
			if res, done := ev.ShortCircuit("&&", regs[in.A]); done {
				regs[in.Dst] = res
				ip = int(in.T)
			} else {
				ip++
			}
		case RShortOr:
			if res, done := ev.ShortCircuit("||", regs[in.A]); done {
				regs[in.Dst] = res
				ip = int(in.T)
			} else {
				ip++
			}
		case RJmpIfDefined:
			if !regs[in.A].IsUndefined() {
				regs[in.Dst] = regs[in.A]
				ip = int(in.T)
			} else {
				ip++
			}
		case RTernBranch:
			switch classad.ConditionState(regs[in.A]) {
			case classad.CondTrue, classad.CondUndef:
				ip++
			case classad.CondFalse:
				ip = int(rp.conds[in.Imm].onFalse)
			default:
				// Neither arm runs: a condition with no truthiness is the whole answer.
				regs[in.Dst] = classad.NewErrorValue()
				ip = int(in.T)
			}
		case RTernTrue:
			if classad.ConditionState(regs[in.A]) == classad.CondTrue {
				regs[in.Dst] = regs[in.B]
				ip = int(in.T)
			} else {
				// Undefined: the arm's value is discarded and the false arm runs next.
				ip++
			}
		case RTernFalse:
			if classad.ConditionState(regs[in.A]) == classad.CondUndef {
				regs[in.Dst] = classad.NewUndefinedValue()
			} else {
				regs[in.Dst] = regs[in.B]
			}
			ip++
		case RShortSubscript:
			if v := regs[in.A]; v.IsUndefined() || v.IsError() {
				regs[in.Dst] = v
				ip = int(in.T)
			} else {
				ip++
			}
		case RSubscript:
			regs[in.Dst] = ev.ApplySubscript(regs[in.A], regs[in.B])
			ip++
		case RSelect:
			regs[in.Dst] = ev.ApplySelect(regs[in.A], p.selAttrs[in.Imm])
			ip++
		case RStrcatStep:
			arg := regs[in.B]
			var work int
			var ok bool
			regs[in.Dst], work = strcatStep(ev, regs[in.A], arg)
			if steps, ok = chargeWork(steps, work, budget); !ok {
				return classad.NewErrorValue(), false, faultPoint{site: -1}, steps
			}
			if arg.IsUndefined() || arg.IsError() {
				ip = int(in.T)
			} else {
				ip++
			}
		default:
			regs[in.Dst] = classad.NewErrorValue()
			ip++
		}
	}
	if rp.res < 0 {
		return classad.NewUndefinedValue(), true, faultPoint{site: -1}, steps
	}
	return regs[rp.res], true, faultPoint{site: -1}, steps
}
