# ClassAd Script — design

**Status:** partly implemented. The scalar register machine, the binding model, `if`/`while`, two
optimizer passes and the O2 reduction law are on `main`; the vector path for scripts, the per-record
fault model and the rest of the optimizer are not. **§11 is the ledger** — what exists, with
citations; the decisions taken while building that are not in §9; and the claims in §§2-6 that
building has since made false. Read it before trusting the prose. §12 says what is left and in what
order, and §13 covers aggregation, which the rest of this document does not: its reduction half is
built and its wire half is deliberately refused rather than guessed at.

This document exists so the semantics and the compilation model were argued before a parser or a code
generator was written. That order held: the binding model, the register machine and the reduction law
all predate the surface syntax, which now exists — `vm.ParseScript` lowers source onto the same
builder API the semantics were settled against.

**What it is:** a small imperative language whose *expressions* are ClassAd expressions and which
adds statements — assignment, conditionals, iteration, functions. Python-shaped surface, ClassAd
expression grammar underneath. The point is to script ClassAds; this document does not argue for a
particular application of that, and deliberately makes no case against any existing language.

**Two execution contexts, and the second one shapes everything.** A script runs either

- **scalar**: one ad, one result — the degenerate case; or
- **vector**: a batch of *n* records at a time, against a `ColumnSource`, inside the collections
  scan loop (`collections/vm/vecexec.go:252-259`).

Almost every hard decision below — what a fault is, how control flow is represented, what a
register costs — follows from the vector context. Where a reader of an earlier draft would expect
the scalar answer, §2.2 and §3 say why it was rebuilt.

**Citations.** Every claim about existing behavior is cited `path:line`, relative to this repository
(`/Users/bbockelm/projects/golang-classads`). Separately,
[`NOTES_TRANSFORM_LANGUAGE_FINDINGS.md`](NOTES_TRANSFORM_LANGUAGE_FINDINGS.md) records verified
findings about HTCondor's C++ transform and config-macro languages; they are not inputs to this
design.

---

## 1. The shape of the thing

Four properties, in the order they constrain the design.

**1. Expressions stay total; statements do not.** ClassAd has no exceptions and no failures:
`UNDEFINED` and `ERROR` are values that every operator and function accepts and returns
(`classad/evaluator.go:1455-1499`, `:1319-1358`). An `if` cannot be total — it must choose. §2.1
confines partiality to the statement layer and enumerates where it can arise; §2.2 decides what it
*is* in a batch.

**2. In the vector context there is no branch to take.** The vector executor has no branch opcode.
`OpShortAnd`/`OpShortOr` are deliberate no-ops, and `OpJmpIfNotUndef` (Elvis) and `OpEvalNode`
decline the whole evaluation (`collections/vm/vecexec.go:316-323`), because a batch's records
disagree about which way to go. Control flow therefore has to be **predication**, not jumps — the
SIMT model — and the mask representation it needs already exists as two bitplanes
(`collections/vm/vecmask.go:8-14`). §2.3.

**3. The whole script compiles to one instruction stream.** Not a statement walker over
per-expression programs. Statements, control flow and locals are all in the IR, so the optimizer can
see across them. §5.

**4. A register is a whole batch vector, so register allocation is a memory-bandwidth problem.**
This is the fact that justifies a real optimizer — SSA, liveness, register assignment, CSE — in a
system where a single ClassAd expression is "a handful of AST levels deep"
(`collections/vm/compile.go:26-27`). The depth of the expression is irrelevant; the *size of a live
value* is what matters. §6.1 does the arithmetic.

---

## 2. Semantics

### 2.1 Two layers: total expressions, partial statements

The governing rule:

> **ClassAd totality is preserved at the expression layer without exception. Partiality is
> introduced only at the statement layer, in a small enumerated set of places.**

Expression evaluation inside a script produces the *same value the tree-walking evaluator produces
for the same expression in the same scope*, bit for bit, including `UNDEFINED` and `ERROR`
(`classad/evaluator.go:396-470`). No script construct changes how `+`, `&&`, `=?=`, `?:`, a
function call, or a reference resolves. This is not a nicety: it is what lets the expression layer
inherit the existing C++ differential oracle (§7.1) and what keeps "an expression is lowered in
exactly one place" (`collections/vm/opcode.go:4-9`) literally true.

The fault classes:

| # | Class | Trigger |
|---|---|---|
| F1 | `condition` | an `if`/`elif`/`while` condition that is not boolean-equivalent (§2.2) |
| F2 | `target` | a dynamic assignment or `del` target that is not a valid attribute name (§2.4) |
| F3 | `trips` | a record exceeding its loop trip limit or call depth (§3) |
| F4 | `refused` | a construct the host's mode forbids, e.g. a nondeterministic built-in (§3.3) |

Producing an `UNDEFINED` or `ERROR` value never faults, and storing one into an attribute never
faults.

There is a fifth failure that is deliberately *not* a fault: exhausting the **batch element-step
budget** (§3.1) aborts the whole execution and is reported to the host as an error, not as a
per-record result. It is an operational limit, not a property of any record.

### 2.2 Conditions, re-derived for the batch

An earlier draft of this document ruled that an `UNDEFINED` condition is a **fault that stops the
script**, and argued it this way: a *constraint* ranges over many ads, so "this ad does not match"
is a legitimate answer; whereas "a script runs once over one ad, so silence is a transform that
quietly did nothing."

**The vector context is the many-records case that argument contrasted against.** A script in the
scan loop runs per record over a whole block — 8192 of them
(`collections/colblock.go:98`: `colGroupMaxRows = 8192`). Aborting a batch because one record's
condition was `UNDEFINED` would be unusable: a single malformed record would take out 8191 good
ones, and on a real table some records are always missing some attribute. The conclusion inverts.
The *motivation* — never silently treat absence as false — survives, but it has to be expressed
per record rather than per script.

**Decision.** A condition is classified by boolean equivalence, the same `boolEquiv` predicate the
evaluator uses, which accepts a boolean or a nonzero integer/real
(`classad/evaluator.go:1704-1714`). A record whose condition is not boolean-equivalent is
**faulted**: it is cleared from the live mask for the remainder of the script, and its result is
`ERROR`.

| Condition value for record *i* | Record *i* |
|---|---|
| `true`, or nonzero int/real | takes the branch |
| `false`, or zero int/real | does not take the branch (`elif`/`else` considered) |
| `UNDEFINED` | **F1-faulted**: cleared from the live mask, result `ERROR` |
| `ERROR` | **F1-faulted**: cleared from the live mask, result `ERROR` |
| string, list, ad | **F1-faulted**: cleared from the live mask, result `ERROR` |

Four properties this buys, each of which was a requirement:

1. **No silent falsiness.** A faulted record's result is `ERROR`, which is distinguishable from
   `false` by every consumer: `Vec.IsTrue` requires `VsBool` with `I == 1`
   (`collections/vm/vecexec.go:648-661`) and `CountTrue` counts only those (`:668`). A misspelled
   attribute name shows up as a column of `ERROR`, not as a column of non-matches.
2. **It is free.** The representation already exists. In data form the state is `VsError`
   (`collections/vm/vecexec.go:56`); in mask form it is the `(hi,lo) = (1,1)` encoding `mError`
   (`collections/vm/vecmask.go:32-37`). Faulting a record is clearing one bit from the live mask and
   setting that record's state.
3. **It is the existing left-biased logic, not a new rule.** `planeAnd`/`planeOr` are already
   total over all sixteen state pairs and verified against the tree-walking evaluator
   (`collections/vm/vecmask.go:25-29`), so an `ERROR` lane propagates through downstream logic
   without any special case.
4. **Scalar is the degenerate case and stays diagnosable.** With *n* = 1, "fault the record and
   continue" and "fault the script" coincide: the one record is the whole result. So the scalar
   context keeps the strong behavior — the script yields `ERROR` and a diagnostic — without a second
   rule.

**What the host receives.** Not a bare result vector. A vector, a `faulted` mask, and a *fault
report*: for each distinct fault **site** (instruction, hence source position), the class, the count
of records faulted there, and the first faulting record's index. Per-site aggregation rather than
per-record diagnostics is what keeps this affordable at 8192 records, and it is the thing that
preserves the original motivation: an operator sees "F1 at line 14: 8192 records, undefined
condition" rather than a silently empty result.

**What it costs, and the compensation.** A faulting condition is still reachable only by writing one
that is already ambiguous, and the fixes are local, visible, and total:

- `x =?= undefined` — the identity operator is total for scalars, undefined and error, and always
  returns a boolean (`classad/evaluator.go:1319-1358`; it yields `ERROR` only for list and ad
  operands). `is` is a keyword synonym (`parser/bytelexer.go:330-332`), so `MY.X is undefined` reads
  naturally and never faults.
- `isUndefined(x)` / `isError(x)` — `classad/evaluator.go:1749`. Both are strict, so both compile to
  `OpCallFunc` (`collections/vm/opcode.go:51-66`) and vectorize elementwise
  (`collections/vm/vecexec.go:538-581`).
- `x ?: fallback` — the Elvis operator collapses undefined to a default
  (`classad/evaluator.go:781-791`). Note it is currently *not* vectorized
  (`collections/vm/vecexec.go:316-323` declines `OpJmpIfNotUndef`), which §5.2 fixes by giving it a
  predicated lowering rather than a jump.

**What would change my mind:** evidence that consumers want a faulted record to be *excluded* rather
than reported as `ERROR` — i.e. that the useful default is "drop it from the result set". That is a
one-line change in how the host reads the `faulted` mask and does not disturb anything else, so it
can stay a host policy rather than a language decision.

### 2.3 Control flow is predication, not branching

The consequence of §1's point 2, and the architectural heart of the vector path.

**Representation.** Execution carries a **live mask** — one `(hi,lo)` bitplane pair over the batch
(`collections/vm/vecmask.go:8-14`) — plus a stack of enclosing live masks. The mask stack's depth is
the static predication depth, so it is bounded at compile time.

**Lowering.**

- `if c:` — evaluate `c` into a mask register `m`; the then-region runs under `live & m`; the
  else-region under `live & ~m & ~faulted_by_c`; reconvergence pops back to `live`. Records whose
  condition faulted are in neither region.
- `while c:` — a loop header recomputes `c` and ANDs it into the loop's live mask; the loop exits
  when that mask is empty. "Empty" is one popcount per 64 records
  (`collections/vm/vecexec.go:663-667`), not a per-record test. Different records leave at different
  iterations, which is exactly the SIMT behavior.
- `break` clears the record's bit from the loop's live mask; `continue` clears it for the remainder
  of the body; `return` clears it for the remainder of the function and commits the value.

**Assignment under predication is a blend, not a write.** `x = e` inside a predicated region must
leave non-live lanes untouched: `x' = select(live, e, x)`. In SSA this is precisely a phi at the
reconvergence point; in mask form it is two plane blends, and in data form a masked copy. **This is
the one genuinely new runtime primitive the vector executor needs** beyond what exists today, and it
is small.

**Scalar execution is the same IR with a uniform mask.** With *n* = 1 every mask is one bit, so the
optimizer may lower a predicated region back to an actual branch, because skipping is free when the
mask is uniform. One IR, two lowerings — and the scalar lowering is what the differential oracle
compares the vector one against (§7.3), which is the same bargain the current executor already
strikes: the scalar interpreter is "a per-record reference to test this one against on the same
Program" (`collections/vm/vecexec.go:19-23`).

**Where the vector path declines.** It keeps the existing discipline — return `ok=false` and let the
caller fall back to per-record scalar execution, never a partial answer
(`collections/vm/vecexec.go:261-278`, with the per-block fallback at `collections/colvec.go:454-463`).
Declined constructs:

- any ad **mutation** (§2.4), because the vector context has records, not an ad to mutate;
- `for x in <list>` where the list is **per-record**, because the records' lists have different
  lengths and the iteration space is ragged. A `for` over a `Const` list is fine, and is in fact
  fully unrollable at compile time (§6.8);
- anything reaching `OpEvalNode`, which `VecEval` already refuses wholesale
  (`collections/vm/vecexec.go:269-272`).

### 2.4 Binding model, mutation, and case-insensitivity

Unchanged from the earlier draft; the reasoning does not depend on the target.

**Two namespaces, one resolution order.**

1. **Script locals.** Created by assigning a bare name. **Case-insensitive**, folded with the same
   `strings.ToLower` the ad uses for attribute lookup (`classad/classad.go:204-206`).
   Function-scoped, not block-scoped: a name assigned anywhere in a function body is that function's
   local throughout, as in Python. No `global`, no `nonlocal`.
2. **Ad / record attributes.** Reached only through an explicit scope: `MY.Attr`, `TARGET.Attr`, or a
   subscript on the subject handle.

Locals are case-insensitive because the alternative is two rules in one expression: with
case-sensitive locals, `x = Owner` then a read of `X` would be an error while `owner` resolves. One
fold, everywhere.

**A bare-name assignment always writes a local and never writes the ad. Writing the ad always names
a scope.** Reading a bare name finds the local if one exists, and otherwise resolves exactly as the
ClassAd evaluator resolves an unscoped reference — current ad, then up the parent chain, then the
target ad under old-ClassAd matchmaking semantics (`classad/evaluator.go:509-543`). So every
existing expression idiom keeps working unchanged. Shadowing is possible but only by *writing* a
local with that name, which is Python's own rule.

**Mechanism, and the one evaluator change required.** The local frame is installed via the existing
custom-resolver hook, `Evaluator.SetResolver` (`classad/vm_support.go:74-76`): the resolver checks
the local frame first and otherwise delegates to ordinary ClassAd-scope resolution. That hook
currently *replaces* scope resolution entirely (`classad/evaluator.go:483-490`), so there is no way
to delegate back. **The single new addition to `classad/vm_support.go` is a
`ResolveRefIgnoringResolver` hook** — resolve this reference as if no custom resolver were installed.
It adds no semantics and it is the only change to `classad/` the whole design needs. In the vector
context it is not used at all: references come from the `ColumnSource`
(`collections/vm/vecexec.go:296-300`).

**Dynamic attribute access is ordinary ClassAd subscripting.** The scalar subject is bound as an
ad-*valued* local (`self`), so `self["GPUMem_0"]` is already fully specified: subscripting a ClassAd
value with a string key evaluates that attribute (`classad/evaluator.go:930-940`). Dynamic *write*
needs a statement form, `self[<expr>] = <expr>`, because expressions cannot assign. An F2 fault
covers a target that is not a string, is a reserved word, or is empty (`ast/ast.go:236-272`), rather
than a silently-dropped write.

**Mutation is scalar-context-only, in place, on a working copy.** The host hands the interpreter a
copy; the script mutates it; the host commits or discards. A script containing a mutation is simply
declined by the vector executor (§2.3).

### 2.5 The lazy-list aliasing hazard, and why assignment to a local is strict

A concrete soundness trap specific to this engine, and the reason local assignment cannot be lazy.

A list literal evaluates *lazily*: the value retains the element expressions and a **live pointer to
the scope ad**, materializing on demand:

```go
return Value{valueType: ListValue, list: &listData{exprs: exprs, scope: e.classad, depth: e.depth}}
```
— `classad/evaluator.go:793-806`, with `listData` documented at `classad/evaluator.go:63-79` and
on-demand materialization at `:226-240`. Meanwhile `ClassAd.Insert` mutates the ad in place
(`classad/classad.go:498-523`).

So with naive semantics:

```
items = {MY.A, MY.B}      # lazy over the live ad
MY.A = 99
print(items)              # would materialize as {99, ...}
```

The local's value would change because the ad changed underneath it. Wrong under any reading,
invisible, and untestable against anything.

**Decision: assignment to a script local is strict.** Any list value crossing into a local is
materialized to an eager `[]Value` (`classad/evaluator.go:122-125`) at the moment of assignment. An
ad-valued local is deep-copied unless it *is* the subject handle, which aliases deliberately and is
the one documented exception. The cost is zero for scalars, which is what locals overwhelmingly
hold.

Related, and relevant to §6.6: ClassAd reads in the scalar engine are **not pure** — resolution
writes a cycle marker into `ad.evaluating` (`classad/evaluator.go:583-592`) and the attribute list
sorts lazily (`classad/classad.go:327`). Consequences: a `*ClassAd` must never be shared across
goroutines, so a scalar script execution owns its subject ad exclusively; and `attrs(self)` must
return a materialized snapshot, so `for name in attrs(self): del self[name]` is well-defined.

### 2.6 Functions

```
def over_cap(requested, cap):
    if requested is undefined:
        return cap
    if requested > cap:
        return cap
    return requested
```

A `def` is a top-level statement, and its name is visible to the whole script: a call may appear
above the definition it names.

- **A call is expanded where it is written.** There is no call instruction, no frame and no return
  address; the script is still one program lowered to registers once. Each expansion gets its own
  parameter, body-local and result registers, named for the call (`over_cap#2.cap`) so a register
  dump says which call a value belongs to.
- Parameters are locals; call is by value, with §2.5's forcing rule applied to each argument.
  Arguments are evaluated in the caller's scope, left to right, exactly once each, before the body
  runs — including an argument whose parameter the body never reads, which is observable because an
  argument can fault.
- The body is **function-scoped**: a bare name in it is a parameter, a name the body itself binds,
  or an attribute of the subject ad. The caller's locals are not visible.
- A function is **not pure**. A bare name the body does not bind is an attribute, so
  `def over(): return RequestMemory > 4096` is a function of the ad as well as of its arguments.
- `return` with no operand returns `undefined`. Falling off the end returns `undefined`. Both come
  from the result register having no store that reaches the epilogue, which is what the register
  lowering already initializes to `undefined`.
- **No closures, no default arguments, no `*args`, no keyword arguments, no nested `def`.**
- **Recursion is refused**, directly or mutually, with an error naming the cycle. The reason is the
  inlining rather than a missing keyword: expanding a call means expanding whatever that call
  expands to, and a cycle has no end. No depth limit would make it work, because the expansion
  happens at compile time and the depth is not known then.
- The expanded program is **bounded**. Nesting is multiplicative — a function that calls another
  twice, which calls a third twice, expands the third four times — so a script that expands more
  than 256 calls is refused rather than compiled.
- A call inside a construct the compiler delegates to the tree-walking evaluator — a list or ad
  literal, a scope-dependent built-in such as `eval` (a select and `strcat` are compiled in a
  script, §11.2 S6) — is **refused**, for the same reason a
  local read in that position is: the evaluator resolves a function name against the built-ins and
  the registry, where a script's own function does not appear, and would quietly answer `ERROR`.
- A `def` may not shadow a built-in or a registered function, which is `classad.RegisterFunction`'s
  rule and the same one: shadowing would fork expression semantics inside one script.

**Host-registered functions.** The host may register additional strict built-ins; the registration
must be declared to the compiler so arity checking matches the evaluator's
check-arity-before-evaluating-arguments rule (`classad/evaluator.go:1814-1821`). Two guards:

1. Registering a name already in `functionArity` (`classad/evaluator.go:1744-1778`) is **refused**,
   not shadowing. Shadowing a built-in would fork expression semantics.
2. A registered function must satisfy `classad.StrictFunction`'s contract — a pure function of its
   argument values (`classad/vm_support.go:235-241`) — or it is refused in the vector context,
   because `callFuncVec` applies it elementwise through `classad.ApplyFunction` and a
   scope-dependent or nondeterministic function has no defined meaning there
   (`collections/vm/vecexec.go:516-537`).

**Script-only functions** (built: `attrs`, `sort`, `sqrt`; see §11.2 S6 for where they live and
what they mean) — `attrs(<ad>)` returning a materialized list of attribute-name strings,
and `exprof(MY.Attr)` returning an attribute's bound expression for splicing — are callable only in
script position. They must be rejected inside a `defer`-quoted expression (§2.7), because such an
expression is stored into an ad and later evaluated by a plain ClassAd evaluator that has never
heard of them, which would silently yield `ERROR`. `exprof` needs no new mechanism: it is the
existing `lookupBoundExpr` (`classad/evaluator.go:1683-1702`).

### 2.7 Storing expressions: `defer` and `${...}`

Two assignment forms, because a ClassAd attribute can hold either a value or an unevaluated
expression:

- **`MY.Attr = <expr>`** evaluates now and stores the value as a literal. The default, because `=`
  evaluating its right-hand side is what every Python programmer expects, and because a stored
  literal cannot silently change meaning later.
- **`MY.Attr = defer <expr>`** stores the expression unevaluated.

Inside a `defer`-quoted expression, **`${ <script-expr> }` evaluates at script time and splices the
result as a single AST node.** Splicing a *tree* is parenthesized by construction, so operator
precedence cannot capture it, and a spliced string value becomes a properly escaped string literal
(`ast/ast.go:49`). Building an expression by string concatenation is never necessary.

```
MY.Requirements = defer (TARGET.HasDocker && ${exprof(MY.Requirements)})
```

`defer` is a soft keyword, recognized only as the first token of an assignment's right-hand side.
*Alternatives considered:* a `setexpr(ad, "Attr", ...)` built-in (hides the distinction in a call and
cannot be checked statically); backtick quotation (reads as shell); making `=` store expressions and
adding `:=` for evaluation (inverts Python's expectation).

Both forms are scalar-context-only, since they are mutations (§2.3).

### 2.8 Everything checkable is checked at compile time

Compiling a script fully resolves, with no ad and no `ColumnSource` present:

- every expression parsed and lowered to instructions;
- every function name and arity checked against `functionArity` (`classad/evaluator.go:1744-1778`)
  plus the host's registrations, using the evaluator's check-arity-before-arguments rule
  (`:1814-1821`);
- every static assignment target checked as a valid attribute name (`ast/ast.go:236-272`);
- `break`/`continue` outside a loop, `return` outside a function, duplicate parameter names rejected;
- script-only functions rejected inside `defer`-quoted expressions (§2.6);
- budgets required to be present (§3);
- in deterministic mode, nondeterministic built-ins rejected (§3.3);
- predication depth and mask-stack depth computed, so neither can overflow at run time.

Compilation deliberately proves nothing about values: it cannot know whether `MY.Owner` will be
defined. F1 is the runtime half of the same contract.

---

## 3. Budgets and determinism, re-derived for the batch

The expression engine is *total*: expressions are finite trees, cycles are detected and resolved to
`ERROR` (`classad/evaluator.go:572-600`), and recursion is capped at `maxEvalDepth = 2000`
(`:368-370`). There is no instruction budget, wall-clock limit, or `context.Context` anywhere in
`collections/vm` — grepping for them returns nothing. Totality is why none were needed. Loops and
recursion destroy that invariant, so bounds are part of the language definition rather than
hardening.

An earlier draft specified a flat per-script step budget. In the vector context "a step" is
ambiguous: one instruction dispatch does *n* records' work. Per-record and per-batch budgets are
different things and both are needed.

### 3.1 Per-batch: an element-step budget (aborts, does not fault)

One unit per instruction executed **times the batch width at that point** — so the unit is an
*element-step*, and compaction (§6.4) genuinely reduces consumption rather than hiding it. This is
the real cost model: it is proportional to work done, it is deterministic, and it is the same number
whether a script is executed scalar or vector, which makes it an oracle-friendly quantity (§7.3).

> **Corrected in §14.5.** "The same number whether scalar or vector" does not survive predication: a
> predicated instruction touches dead lanes while scalar execution skips them. §14.5 splits this into
> *charged steps* — the budget and the §7.3 comparison quantity, charged `popcount(live)` — and *real
> work*, which is a benchmark's business. Read that before implementing this paragraph.

Exhaustion **aborts the execution** and is reported to the host as an error, not as a per-record
`ERROR`. It is a statement about the script, not about any record. A script that exhausts it would
have produced the same result at any batch size, so a host must not retry it scalar.

### 3.2 Per-record: loop trips and call depth (fault, do not abort)

- **Loop trip limit**, counted per record. A record exceeding it is **F3-faulted** — cleared from the
  loop's live mask with result `ERROR` — rather than killing the batch. The SIMT loop then terminates
  naturally when every record has either finished or faulted, which means a runaway loop costs one
  record's correctness and not the scan's.
- **Call depth**, counted per record for the same reason. Separate from `maxEvalDepth`, which bounds
  expression nesting rather than script recursion.

Making these per-record is what keeps a divergent loop usable: the alternative is that one pathological
record determines the fate of 8191 others.

### 3.3 No wall clock; deterministic mode

**No wall-clock limit.** The reflexive answer to "loops in a scan" is a timeout, and it is refused
for one reason that outweighs the rest: a wall-clock bound makes the language **nondeterministic**.
The same script over the same records would succeed or fault depending on machine load, which
destroys reproducible faults and destroys differential testing (§7), the one discipline this
codebase enforces. The element-step budget is deterministic and is a sound proxy for time, because
every step is a value operation with no I/O and the regex built-ins use Go's `regexp`
(`classad/functions.go:8,907`), which is RE2 and linear. A host that genuinely needs a wall-clock
kill implements it *outside* the interpreter as a supervisory abort, reported as a host error and
never as a script fault.

**Deterministic mode** is the default. The engine already knows which built-ins are not functions of
their arguments: `nonStrictFunctions` lists `random`, `time` and `formatTime` as nondeterministic
and `StrictFunction` refuses exactly that set (`classad/vm_support.go:195-241`). Calling one is an
F4 fault, and `CurrentTime` is folded once at compile time to a single injected "now" — not a new
mechanism, since `vm.Compile` already does precisely this so that "a single now is baked into both
the program and its index probes" (`collections/vm/query.go:17-28`, `classad/vm_support.go:129-139`).

Determinism is a prerequisite for every oracle in §7, not a feature.

---

## 4. Syntax

Python-shaped statements, ClassAd expressions. Blocks are introduced by `:` and delimited by
indentation. The work is in the lexical contract, because ClassAd's token set was not designed to sit
next to significant whitespace; each rule below resolves a specific collision.

### 4.1 Significant whitespace is the right choice here, for a ClassAd-specific reason

Braces are not available. `{...}` is a ClassAd **list literal** (`parser/classad.y:264-265`:
`'{' opt_expr_list '}'` → `ast.ListLiteral`; evaluated at `classad/evaluator.go:793-806`) and
`[...]` is a ClassAd **ad literal** (`parser/classad.y:80-88`: `'[' attr_list ']'`). A
brace-delimited block syntax would overload the one token that already means "list" in every
expression on every line. Indentation uses a lexical channel ClassAd does not use at all: newline is
currently plain whitespace (`parser/bytelexer.go`, `skipTrivia`), so promoting it to a token takes
nothing away.

### 4.2 Lexical rules

1. **Logical lines.** A `NEWLINE` token ends each logical line. This is a change: `skipTrivia`
   currently treats `\n`, `\r`, `\f`, `\v` as whitespace alongside spaces and tabs.

2. **Implicit line joining.** A newline inside an unclosed `(`, `[` or `{` emits no `NEWLINE`. One
   depth counter covers all three, which is necessary because ClassAd's `[` is both
   ad-literal-open and subscript-open — the same token either way (`parser/classad.y:57`:
   `%left '.' '[' '('`). This is what lets a multi-line ad literal, with its `;` separators, appear
   as an assignment's right-hand side:

   ```
   policy = [
       MaxRetries = 3;
       OnFailure  = "hold"
   ]
   ```

3. **Explicit line joining.** A trailing `\` joins lines.

4. **Indentation is spaces only.** A tab in the indentation of a logical line is a lexical error, not
   a width guess. Python 3 rejects *inconsistent* mixing; this rejects tabs outright, because the
   surrounding ecosystem is tab-ambiguous and a silently misread indent changes control flow.
   `INDENT`/`DEDENT` otherwise follow Python.

5. **The block colon is the last token of the header's logical line, and there are no one-line
   suites.** `if MY.Cpus > 4: big = true` is a syntax error; the suite must be an indented block.

   This is the collision that looks fatal and is not. `:` is a ClassAd token at the *lowest*
   precedence — the ternary (`parser/classad.y:41`: `%left '?' ':'`) — so a header's expression can
   contain colons: `if MY.Cpus > 4 ? A : B :` has two. But:

   > **No valid ClassAd expression ends with a bare `:` token.** The only productions containing `:`
   > are the ternary `expr '?' expr ':' expr`, which requires a following expression
   > (`parser/classad.y:41`), and the Elvis operator `?:`, which the lexer emits as a *single* token
   > and which also requires a right operand (`parser/bytelexer.go:59-66`).

   So the header's final `:` is unambiguously the block colon, identifiable with zero lookahead and
   no backtracking. Banning one-line suites is what buys that: with them, `if x: y = a ? b : c` would
   end in `c`, and a "last colon at depth 0" heuristic would pick the ternary's colon instead. One
   small Python deviation removes the entire ambiguity class.

6. **Comments.** `#` to end of line. ClassAd's existing `//` and `/* */` remain legal inside
   expressions (`parser/bytelexer.go`, `skipTrivia`), except that a `/* */` comment may **not** span a
   line break in script context, so it cannot swallow a `NEWLINE` and silently join two statements.

7. **Strings are `"..."` only.** `'...'` is a ClassAd **quoted attribute name**, not a string
   (`parser/bytelexer.go:76-77` → `scanQuotedIdentifier`, which yields an `IDENTIFIER`). This is the
   worst Python-muscle-memory trap in the language, and the parser must emit a dedicated diagnostic —
   *"'...' is a quoted attribute name; use \"...\" for a string"* — wherever a `'`-quoted token
   appears in value position. It is also the escape hatch in rule 8.

8. **Statement keywords are soft keywords.** `if elif else for while def return break continue pass
   del fail in defer` are keywords only in statement-leading position (`in` only inside a `for`
   header, `defer` only leading an assignment's right-hand side), matched **case-sensitively
   lowercase**. Everywhere else they lex as `IDENTIFIER`.

   This is required, not stylistic: ClassAd attribute names are case-insensitive
   (`classad/classad.go:204-206`, `ast/ast.go:415-420`), so `For`, `IF` and `Return` must remain
   usable attribute names. The one residual hazard — an expression statement beginning with an
   attribute named exactly lowercase `for` — is solved by the existing quoted-identifier syntax:
   `'for' + 1`. ClassAd has lived with this shape of problem since `error` became a reserved word
   (`ast/ast.go:252-272`).

9. **No `and` / `or` / `not`.** Use `&&`, `||`, `!`. Adding the word forms would fork the expression
   grammar and break any ad with an attribute so named. Likewise no `None` (`undefined`), no
   `True`/`False` (`true`/`false`, case-insensitive per `ast/ast.go:264-265`), no f-strings, no
   walrus, no comprehensions. `is` keeps its ClassAd meaning, `=?=`
   (`parser/bytelexer.go:330-332`) — close enough to Python's identity operator not to mislead.

   This is the honest cost of "expressions are ClassAd expressions":
   `if MY.Cpus > 4 && !isUndefined(MY.Owner):` is Python-shaped but not Python-flavored.

10. **Augmented assignment** `+= -= *= /= %=` are new tokens. They cannot collide: no ClassAd
    production allows a binary arithmetic operator immediately followed by `=`
    (`parser/classad.y:50-51` require an expression after each), so in expression position they are a
    syntax error, which is correct.

### 4.3 Statements

```
<name> = <expr>              # local assignment (strict, §2.5)
<name> += <expr>             # <name> = <name> + <expr>, except list += list concatenates (§11.2 S7)
MY.<Attr> = <expr>           # ad write, evaluated            [scalar context only]
MY.<Attr> = defer <expr>     # ad write, expression stored    [scalar context only]
self[<expr>] = <expr>        # dynamic ad write               [scalar context only]
del MY.<Attr>  /  del self[<expr>]                            [scalar context only]
if / elif / else
while <expr>:
for <name>[, <name>...] in <expr>:
break / continue / pass
def <name>(<params>):  /  return [<expr>]
fail <expr>                  # fault this record with a message
```

`fail <expr>` raises a distinguished per-record fault whose payload is the evaluated expression; it
aggregates per site like any other fault (§2.2).

`for` destructuring binds positionally when the element is a list. Iterating a non-list is a fault
reported in its own class (`iterable`); an `UNDEFINED` iterable faults rather than silently
iterating zero times, for the §2.2 reason. A per-record (non-`Const`) iterable is declined by the
vector executor (§2.3).

### 4.4 Examples

Three small scripts, chosen to exercise the features rather than to argue a use case.

**(a) Locals, undefined handling, a derived value.**

```
# Effective memory request, with a floor and an explicit absence case.
want = MY.RequestMemory
if want is undefined:
    want = 2048
if want < 512:
    want = 512
result = want
```

**(b) A loop over a list value, with an accumulator.** Not expressible as a single ClassAd
expression without `sum`/`join` gymnastics, and the shape that makes `while`/`for` worth having:

```
# Largest input file size, ignoring entries that are not numbers.
biggest = 0
for sz in MY.InputSizes:
    if isInteger(sz) && sz > biggest:
        biggest = sz
result = biggest
```

In the vector context this is declined if `InputSizes` is per-record and ragged (§2.3), and unrolled
at compile time if it is `Const` (§6.8).

**(c) Iteration over attribute names, with a dynamic write.** Scalar context only, since it mutates:

```
# Clamp every per-GPU memory attribute to a ceiling.
ceiling = 40000
for name in attrs(self):
    if regexp("^GPUMem_", name):
        if self[name] > ceiling:
            self[name] = ceiling
```

**(d) A function, inlined by the optimizer.**

```
def clamp(x, lo, hi):
    if x is undefined:
        return lo
    if x < lo:
        return lo
    if x > hi:
        return hi
    return x

result = clamp(MY.RequestMemory, 512, 40000)
```

---

## 5. Compilation: one instruction stream for the whole script

### 5.1 One Program, registers rather than a stack

**Decision: the entire script — statements, control flow, locals, function bodies — compiles to a
single instruction stream over a register file.** Not a statement interpreter walking a tree of
per-expression `Program`s.

Reasons, in order:

1. **An optimizer needs to see across statements.** Liveness of a loop-carried local, CSE between
   two statements that both read `MY.Cpus`, and compaction placement across a predicated region are
   all inter-statement properties. A statement walker over opaque expression programs can see none of
   them, which forecloses §6 entirely.
2. **The vector path cannot nest executions cheaply.** Each `VecEval` call resets the scratch stack
   and re-enters dispatch (`collections/vm/vecexec.go:279-281`); a statement walker would pay that
   per statement per batch, and worse, each sub-program's result would have to be copied out of the
   scratch stack before the next one reset it.
3. **Predication is not expressible as a composition of unpredicated programs.** A mask has to be
   threaded through every instruction in a region, which means the region has to be one program.

**Registers, not an operand stack.** The existing stack discipline works because an expression's
stack depth is its own height — 2, for `Owner == "x" && RequestMemory > 2048`. A script has
long-lived locals and loop-carried values with no such bound, and §6.1 shows that *which* values are
simultaneously live is the dominant cost. A stack cannot express "this value is live across the loop
but that one dies here"; registers plus a liveness analysis can.

### 5.2 Expression leaves still lower through the existing compiler

Non-negotiable, and the reason the oracle survives. Every ClassAd sub-expression inside a script is
lowered by the **existing** `compile.go` emitter — the same `OpPushConst`/`OpLoadRef`/`OpBinop`/
`OpUnop`/`OpCallFunc`/`OpEvalNode` repertoire (`collections/vm/opcode.go:17-72`), the same
`StrictFunction` gate for native calls (`collections/vm/compile.go:15-18`), the same
`maxNativeDepth` delegation rule (`:21-31`, `:37-45`). The script compiler adds instructions
*around* expression code; it does not add a second way to compile an expression.

Mechanically: emit expression code into the same instruction buffer with a register destination
rather than a stack push. The cleanest form is an SSA-building pass over the stack-shaped output —
each push defines a fresh virtual register, each pop consumes one — which is a mechanical
stack-to-register conversion and cannot change semantics.

Two existing stack-shaped idioms become explicit IR, and both get better for it:

- `OpShortAnd`/`OpShortOr` + `OpCombineAnd`/`OpCombineOr` (`collections/vm/compile.go:200-213`)
  become a predicated region plus a plane combine. The vector executor's current no-op treatment of
  the short opcodes (`collections/vm/vecexec.go:316-317`) is then no longer a special case: short-
  circuiting is predication, and a `Const` condition makes it a compile-time branch.
- `OpJmpIfNotUndef` (Elvis) becomes `m = isUndefined(left); result = select(m, right, left)`, which
  is why §2.2 can promise `?:` works in the vector context where today `VecEval` declines it
  (`collections/vm/vecexec.go:322`).

### 5.3 The calling convention comes from `callFuncVec`

`callFuncVec` is the closest thing in the tree to the convention the script's `def` calls need
(`collections/vm/vecexec.go:538-581`), and it should be generalized rather than paralleled. What it
establishes:

- **Operands are a contiguous window.** `base := s.depth - f.argc`, args are `s.stack[base:base+argc]`
  (`:539-543`). A register-based call passes a contiguous register range, which keeps that shape.
- **The destination is taken after reserving it**, because `push` may grow the backing slice and
  invalidate an earlier window (`:543-544` — the comment says so explicitly). The register file has
  the same hazard and needs the same discipline.
- **Arguments are forced to data form but `Const` is deliberately not materialized**, because
  `valueData` reads element 0 for a const vector (`:546-555`). §6.5 generalizes this into an
  invariant.
- **All-`Const` arguments collapse the call to one evaluation** (`:556-566`), which for a script
  means a call on literals is constant-folded at run time even when the optimizer did not fold it
  statically.
- **The result is moved into the deepest argument's slot by pointer swap**, "rather than copying the
  payload [to keep] every vector in the pool" (`:573-578`). Under a register file this hand-written
  trick becomes the allocator's job — assigning a result to a dying operand's register is
  **coalescing**, which is the standard thing an SSA allocator does. That the existing code arrived
  at it by hand is evidence the register model is the right generalization.

### 5.4 What a script program carries

Beyond today's `Program` fields — `code`, `consts`, `ops`, `refs`, `nodes`, `funcs`, `readAttrs`,
`expr` (`collections/vm/program.go:19-36`) — a script program adds: the register count and each
register's declared form (§6.5), the local-name to register map (for diagnostics, not for
execution), the predication depth, the fault-site table mapping instruction index to source
position, and the budget trio.

`readAttrs` generalizes to the union over the whole script, which keeps the store's planner
(`collections/vm/compile.go:215-222`) and `Native()` (`collections/vm/wirematch.go:12`) working
unchanged.

---

## 6. The optimizer

### 6.1 The cost model: a register is a batch, so FORM is what costs

*(Retitled. This was "so allocation is a bandwidth problem"; the bandwidth half is measured false
below and the form half is what survived.)*

An earlier draft rejected SSA, liveness, register assignment and CSE on the grounds that ClassAd
expressions are a handful of AST levels deep. **That is the wrong cost model and should be
discarded.** It measured the *depth of an expression* and the cost of *instruction dispatch*, when
the quantity that matters is the *size of a live value*.

The arithmetic. A `Vec` in data form carries `I []int64` (8 B/record), `S []string` (16 B/record — a
string header) and `St []uint8` (1 B/record) (`collections/vm/vecexec.go:64-72`), plus two bitplanes
at 0.25 B/record. So:

| Register form | Bytes per record | At *n* = 8192 | At *n* = 16 | Relative |
|---|---|---|---|---|
| Data | 25 | ~200 KiB | ~400 B | 1x |
| Raw, 2-byte column | 2 | ~16 KiB | 32 B | 1/12 |
| Mask (two bitplanes) | 0.25 | ~2 KiB | 4 B | 1/100 |
| `Const` | — (one element) | ~25 B | ~25 B | 1/8000 |

**The *n* = 8192 column is the wrong one to read, and it is the one this section was built on.** 8192
is `colGroupMaxRows`, a row BACKSTOP; what seals a row group on real ads is `colGroupTargetBytes`,
128 KiB of uncompressed row form (`collections/colblock.go:88-98`). An OSPool slot ad is ~8.6 KB of
that, so a block — and therefore the batch, and therefore a register — is about **sixteen records**.
Measured over the committed real pool sample: p50 = 16, max = 16, record-weighted mean 14.7, pinned
by `TestProductionBlockWidthIsSetByBytesNotRows` (`collections/blockwidth_test.go`). The row cap
would bind only on ads narrow enough that 8192 of them fit in 128 KiB — about 16 bytes of row form
each, which no ClassAd worth storing is; thirty numeric attributes still seals at 2048 on the byte
rule. So 8192 is not the other common case, it is a bound nothing reaches.

**Two further corrections to the 25 B.** Only 9 of it is touched by numeric work: `S` is allocated
unconditionally so that `LoadColumn` can receive a `Vec` by value (`:153-157`) and `copyVec`
explicitly skips it unless some element really is a string (`:836-842`). For the numeric arithmetic
this section is about, the cache-relevant figure is `I` + `St` and the other 16 B is never read.

And the live register COUNT for a real constraint is two to four vectors, not the five to ten
assumed below. The reason is stronger than
"real constraints are small": **expression size does not buy register pressure at all.** The
lowering is left-associative, so a four-conjunct `&&` holds the same three vectors as a two-conjunct
one, and a seven-term arithmetic chain over four columns — fourteen value operations — also holds
three, because each product is consumed by the sum above it and only the accumulator lives. Pinned
across all of those by `TestVectorPeakLiveIsExpressionShaped`. Only a script binding read after its
definition raises the count, which is why §11.2's "eight locals all read at the end" had to be
constructed on purpose to reach nine.

Peak live bytes for a real production constraint is therefore about **a kilobyte** — three vectors
at sixteen records — not the one to two megabytes consequence 3 assumes.

The three consequences are kept because the first two survive and the third does not, and which is
which is the point:

1. **Spilling a register spills a batch.** A spill is ~200 KiB of traffic, not 8 bytes. Spilling must
   be treated as nearly prohibitive, and **rematerialization is cheap by comparison** — reloading a
   column through the `ColumnSource` is usually cheaper than spilling and reloading a derived vector,
   because the block is already in the cache. This *inverts* the usual scalar-compiler preference for
   spilling over recomputation.
2. **The objective is peak simultaneously-live bytes, not register count.** An allocator that counts
   registers would make exactly the wrong decisions: fifty live mask registers cost a quarter of one
   live data register. Form must be part of the cost function, which means it must be part of the IR
   (§6.5).
3. ~~**The target is cache residency.** At ~200 KiB per data register, five to ten
   simultaneously-live data registers evict the batch itself from a 1–2 MiB L2.~~ **Measured, and
   false** — and not merely at the real batch width. False even at 8192 with thirty-four live
   vectors, where the register file is 6.9 MiB allocated and 2.4 MiB touched. Sweeping the batch
   width from 8192 down to 16 is tiling's effect without tiling's machinery, and throughput per
   element does not improve at any narrower width at any register pressure; below about 512 it gets
   steadily worse. Best width is 512-4096 at every pressure, and 8192 is within 3% of it. See
   `BenchmarkTileHot` (`collections/vm/tilewidth_bench_test.go`) and the strike
   of §6.8 item 10, which has the numbers.

   The "1–2 MiB L2" is also not this hardware. An M2 Pro has 128 KiB of L1d per P-core and **16 MiB
   of L2 shared across the P-core cluster** (`sysctl hw.perflevel0.l2cachesize`), so even granting
   the 200 KiB figure it would take eighty live data registers to fill L2, not five to ten. The
   sentence was wrong about the register, wrong about the cache, and wrong about the conclusion;
   only the last of those needed measuring.

   **Why the mechanism was never going to fire.** Cache capacity pays only where there is reuse to
   capture. A register here is written by one instruction and streamed by the next, in order, which
   is the access pattern a hardware prefetcher serves perfectly; and the interpretive cost in those
   script arms is 4.3-5.4 ns per element per value operation, fifteen to nineteen cycles, which is
   more than the L2 hit a smaller working set would have avoided and does not move as the working
   set ranges over four orders of magnitude. Nothing here is stalling on memory, so there is no
   stall for residency to remove. **An argument from bytes needs a measured stall before it is an
   argument about time.**

What survives of 1 and 2 is their RELATIVE content, which is width-independent and therefore
untouched: a spill and a rematerialization both scale with the batch, so reloading a column stays
cheaper than spilling a derived vector at sixteen records exactly as at 8192, and a mask stays 100x
cheaper than data at every width. What does not survive is consequence 1's absolute gloss — a spill
is ~400 bytes at the real width, which is not "nearly prohibitive", it is a memcpy — and the whole
of consequence 3. What dies with it is the inference from "a register is large" to "allocation
controls cache residency", so §6.2–6.7 should be read as designed against *form selection*
(consequence 2), which measures, and not against residency, which does not. The earlier objection — "real ClassAd expressions are a handful of AST
levels deep, so a peephole over five nodes earns nothing" — is still answered rather than ignored:
it is true, and irrelevant, because nothing here optimizes instruction count.

**The gate this section should be read through, which is the general result and not a footnote to
one struck item.** Every argument from bytes moved — this section's own, and several passes on
§6.8's list — imports one premise without stating it: **that the compute per element is small
compared to the memory cost per element.** That premise is checkable in an afternoon, before
anything is built, and it has a number:

> **Cycles per element per value operation.** Near one, the memory-traffic arguments apply and
> everything in this section is live. Near twenty, the executor is its own bottleneck, no working
> set fits well enough to matter, and every byte-based argument about it is premature.

This executor measures **fifteen to nineteen** — 4.3 ns per element per value operation at one live
binding, 5.4 ns at thirty-two, counting the column loads and local copies that go with them. A state
byte examined, a switch dispatched, three-valued logic reconstructed; more than an L1 miss that hits
L2. The floor is lower and shows what kind of problem this is: a `Const`-specialized comparison runs
at 1.7 ns per element, about six cycles, so the gap between six and nineteen is dispatch and
generality rather than memory. That is why §6.8 item 10 was struck, and it is the first thing to re-measure if the kernels
ever get substantially faster, because it is the quantity that decides whether this whole section is
describing the real cost or a plausible one. **A pass justified by bytes now has to discharge that
premise rather than assume it**; §12 says which of §6.8's items do and which do not.

### 6.2 SSA construction and predication

**SSA, because liveness over mutable locals in a loop is otherwise a fixpoint.** A script's locals
are mutable and loop-carried; without SSA, "where does this value's live range begin and end" is a
dataflow fixpoint over a mutable name table, computed per pass. In SSA it is a single backward walk,
and a loop-carried local is one phi at the loop header. Given §6.1, getting live ranges exactly right
is the whole game, so the IR should be the form that makes them cheap and obvious.

Construction is the standard one: build the CFG from the predication structure (which is reducible by
construction — the language has no `goto`), insert phis at join points, rename.

**Predication is in the IR, not in the backend.** Each instruction carries a predicate register
(§2.3), and `select`/blend at reconvergence points *is* the phi. That identity is load-bearing: it
means the SSA machinery and the vector execution model want the same thing, and the scalar lowering
(a real branch, §2.3) is a *de-predication* pass rather than a separate code path.

### 6.3 Liveness and register assignment

- **Liveness:** backward pass over the SSA CFG, with live ranges measured in **bytes × form**, not in
  register slots.
- **Assignment: linear scan over live intervals**, with peak simultaneous bytes as the cost.
  Graph-colouring is overkill for the shape this produces — few, long-lived, very large registers in
  mostly straight-line code with reducible loops — and linear scan handles exactly that shape well.
- **The three decisions that actually matter**, in order of value:
  1. **Which values live in mask form.** A 100x factor. Any boolean-valued intermediate should stay
     in bitplanes; `toData` should appear only where a kernel genuinely indexes elements.
  2. **Which values are rematerialized rather than kept live.** Candidates: any `OpLoadRef` (reload
     the column), any `Const` (recompute from the constant pool — free), and any strict function of
     still-live registers.
  3. **Which values can defer materialization** — stay `Raw`, `Dict` or `Const` (§6.5).
- **Spill policy:** last resort, costed at the register's byte size, and only after rematerialization
  has been tried. A spill slot is a pooled `*Vec`, so spilling is also an allocation the pool has to
  absorb (§6.7).
- **Coalescing** subsumes `callFuncVec`'s hand-written pointer swap (§5.3): a result assigned to a
  dying operand's register needs no move at all.

### 6.4 Compaction: where, when, and how results get back

The pass with the most teeth, and the one with the most ways to be subtly wrong.

**The problem.** After a selective predicate the live mask is sparse, but every downstream kernel
still runs over all *n* lanes. The tree's current answer is to abandon vectorization below 25%
density:

```go
// minLiveNum/minLiveDen is the visible fraction below which a block goes to colScope instead. The vector
// executor evaluates EVERY record in a block, including superseded ones, while colScope evaluates only
// the visible ones -- so on a heavily updated table the vectorized scan can do mostly wasted work. It is
// worth roughly 8x per record, so it stays ahead while more than an eighth of a block is visible; the
// guard trips at a quarter, leaving margin rather than sitting on the crossover.
	minLiveNum = 1
	minLiveDen = 4
```
— `collections/colvec.go:56-63`, checked per block at `:444`. Compaction replaces that bail-out:
compact and stay vectorized.

**Where the pass inserts a compaction — chosen statically.** Candidate sites are the entry of each
basic block *B* whose live-in mask is a strict subset of its predecessor's. A candidate becomes a
site only when all three hold:

1. *B*'s dominated region is long enough to pay — the pass's estimate is
   `instructions × live data registers` in that region versus the gather cost, which is
   `popcount(live) × live registers` element moves;
2. no instruction in the region needs original record positions (nothing position-dependent; the
   scatter at reconvergence restores them, so this is about instructions *inside* the region);
3. every register crossing the site is in a form compaction can move (§6.5).

**When it fires — decided dynamically.** The emitted `COMPACT` instruction reads the live mask's
popcount and compacts only if density is below a threshold. Selectivity is data-dependent, so a
static estimate would be wrong per block; this mirrors the existing design, where the 25% guard is
a per-block run-time check (`collections/colvec.go:444`) rather than a per-query decision. **So:
static site selection, dynamic firing.** That split is the design, not a hedge.

**Threshold.** Start at the existing 1/4 and calibrate, do not guess. Note the compaction threshold
is strictly *looser* than the bail-out threshold it replaces: the bail-out's alternative is
re-evaluating scalar (worth ~8x per the comment above), whereas compaction's cost is a gather —
one `CopyElem`-class move per surviving record per live register. The right default is whatever makes
a synthetic selectivity sweep monotone; a threshold that makes the curve non-monotone is a bug, and
that sweep is a test (§7.4), not a benchmark.

**What it does to the bitplanes.** `COMPACT` sets `n' = popcount(live)`, rewrites every live
register's elements into positions `0..n'-1`, and resets `live` to all-ones over `n'` records with
the tail bits cleared. Tail-clearing is not optional and the existing code says why: bits past *n*
"must be clear, or a popcount over the tail counts records that do not exist"
(`collections/vm/vecexec.go:793-797`).

A dense prefix is also the point, not just a side effect: `planeAnd`'s fast path takes **one branch
per 64 records** when neither operand has an `UNDEFINED` or `ERROR` in that word
(`collections/vm/vecmask.go:52-56`), and compaction maximizes how often that fires by packing the
surviving lanes together.

**How results scatter back.** `COMPACT` records a **selection vector** — the original index of each
surviving lane — and the region's results scatter through it at reconvergence. The primitive exists
and is named as such:

> *"This is the scatter primitive. Boxing through `classad.Value` would work and is what a caller
> without it must do, but it allocates for strings and loses the dictionary encoding, turning a code
> copy into a string materialization per record."*
> — `collections/vm/vecexec.go:1243-1246`, `func (v *Vec) CopyElem(i int, src *Vec, j int) bool` (`:1249`)

So the scatter is `for i, j := range sel { out.CopyElem(j, compacted, i) }`. Lanes absent from the
selection vector keep whatever the enclosing region left there, which is correct because they were
not live — and is exactly why the blend semantics of §2.3 have to be right.

**Nesting.** Selection vectors compose, but a nested one is relative to its parent, so the pass keeps
a stack of them and each reconvergence point scatters through the innermost only. The stack's depth is
the predication depth, known at compile time (§2.8), so it needs no dynamic bound.

**The failure mode to fuzz hardest.** Scatter-back is where off-by-one and wrong-index bugs live, and
they are *silent* — a wrong position produces a plausible wrong answer, not a crash. This codebase has
shipped that shape of bug before (a rewritten segment whose locations were not reconciled; unstable
zone identifiers that gave silently wrong counts). §7.4's compaction-transparency law is the
countermeasure and should be treated as the highest-value test in the plan.

### 6.5 Non-materialized representations: form is part of the IR

`Vec` carries three representations whose entire purpose is to *avoid* materializing, each with a
measured justification:

- **`Raw`** — the column in stored width. "Lanes come from width. A column fitted to two bytes is 8
  lanes of a 128-bit vector against 2 as int64, and widening it at load throws that away before any
  kernel sees it" (`collections/vm/vecexec.go:75-85`).
- **`Dict`** — dictionary codes; a comparison against a string literal becomes an integer range test
  because the dictionary is fold-ordered (`collections/vm/vecexec.go:88-95`, `:240-251`).
- **`Const`** — one value standing for the batch. "A literal in an expression is the dominant case,
  and materializing one across a block cost **9.8% of a scan** in the profile — nine bytes per record
  written per block, to say the same thing 1000 times" (`collections/vm/vecexec.go:97-105`).

**A register holds an unmaterialized vector, and form is part of its type in the IR.** A register is
typed `(form, width)` with form ∈ {`Mask`, `Data`, `Raw`, `Dict`, `Const`}. This is forced by §6.1:
the forms differ by up to 8000x in bytes, so an allocator that could not see form would be costing
fiction.

**Materialization becomes an explicit instruction the optimizer inserts, never a side effect of a
kernel.** Today it is a side effect — `toData`, `toMask`, `ensureInts` and `materialize` are called
from inside `binopVec`, `unopVec` and `callFuncVec` — and the hazard has already been paid once in
this codebase, recorded in the source:

> *"toData converts the vector in place to data form. It deliberately does NOT materialize a Const
> vector: compareVec calls this and then specializes on Const, so materializing here would silently
> disable that specialization — which it did, and cost the whole optimization until the benchmark
> showed no gain."*
> — `collections/vm/vecexec.go:820-823`

That is exactly the trap: an invisible conversion that gives back a measured win, detectable only by
benchmarking. Making conversions explicit instructions means the pass can see them, hoist them, sink
them, and — most importantly — a test can assert that none was inserted where none was needed.
§7.4's representation-transparency law covers correctness; the "no unnecessary conversion" assertion
covers the performance regression that correctness tests cannot see.

**Does compaction force materialization? For `Raw`, yes — so don't compact `Raw`.** `CopyElem` calls
`src.ensureInts()` (`collections/vm/vecexec.go:1253`), because "a raw element means nothing once
separated from its width and signedness" (`:1247-1248`). Compacting a `Raw` register therefore pays
exactly the widening that `Raw` exists to avoid. Rule:

- **`Raw`**: never compacted. A `Raw` register crossing a compaction site is instead
  **rematerialized after it** — reload the column, then compact — which costs a column read rather
  than a widen-then-gather, and keeps the width-native comparison path (`simdCompareRaw`) available
  up to the site. If the downstream region forces materialization anyway, the pass may compact it
  directly; that is a cost comparison it can make statically.
- **`Const`**: never compacted and never materialized by compaction. A `Const` register is
  position-independent, which is also what keeps `callFuncVec`'s all-`Const` fast path
  (`collections/vm/vecexec.go:556-566`) intact across a compaction boundary.
- **`Dict`**: compacts fine — `CopyElem` preserves codes (`collections/vm/vecexec.go:1253-1262`).
  But a `DictResolver` is per-block (`collections/vm/vecexec.go:240-241`), so a `Dict`-form register
  must not outlive its block. State that as an invariant the allocator enforces, because a register
  file that spans blocks (§6.7) makes violating it possible for the first time.
- **`Mask`**: compacts as a bitplane permutation — cheaper than a data gather by the ratio in §6.1,
  and the case compaction most wants to be in.

### 6.6 CSE: re-derived, and sound where it matters

The earlier draft concluded CSE is unsound here. That conclusion was reasoned from the **scalar**
evaluator: `evalAttrExpr` writes `ad.evaluating[norm]` as a cycle marker
(`classad/evaluator.go:583-592`) and the attribute list sorts lazily
(`classad/classad.go:327`), so an attribute read is not a pure function and two textually identical
reads are not interchangeable.

**That hazard does not survive vectorization.** In the vector executor no reference is resolved
through the evaluator at all. `OpLoadRef` calls `src.LoadColumn(r.name, r.scope, s.push())`
(`collections/vm/vecexec.go:296-300`), and the evaluator the executor carries exists only for the
value-operation hooks:

> *"The vector executor never resolves a reference through the evaluator — refs come from the
> ColumnSource — so an empty scope is enough for the value-operation hooks."*
> — `collections/vm/vecexec.go:353-357`, where it is constructed as `classad.NewEvaluator(nil)`

No ad, so no `evaluating` map and no lazy sort. The hazard was real and is scalar-only.

**Where CSE is sound:**

| Candidate | Vector context | Scalar context |
|---|---|---|
| `OpBinop` / `OpUnop` | sound | sound |
| `OpCallFunc` (strict built-ins) | sound | sound |
| `OpLoadRef` | **sound**, given the contract addition below | unsound in general (cycle markers, lazy sort) |
| `OpEvalNode` | n/a — `VecEval` declines the program outright | unsound: opaque |
| across an ad mutation | n/a — mutation is declined | barrier (below) |

- **Operators and strict calls are sound in both contexts.** `ApplyBinaryOp`, `ApplyUnaryOp` and
  `ApplyFunction` are functions of their argument values, and `StrictFunction` is the compile-time
  gate that already excludes exactly the ones that are not — the nine lazy, scope/AST-dependent and
  nondeterministic built-ins (`classad/vm_support.go:210-218`, `:235-241`). The purity split this
  design needs already exists and is already the single source of truth for it; CSE consumes it
  rather than re-deriving it, which was the substance of the original objection and is satisfied.
- **`OpLoadRef` needs one contract addition.** CSE on a column load is sound only if
  `ColumnSource.LoadColumn` is a pure function of `(name, scope)` for the duration of one batch. The
  interface does not say so today (`collections/vm/vecexec.go:252-259`). **Add it to the interface
  documentation**, because otherwise CSE depends on an unstated property of every implementation —
  and `blockVecSource` does satisfy it, but by construction rather than by promise.
- **Mutation is a barrier, in the scalar context only.** A write to `MY.X` invalidates every
  expression whose read set contains `X`. The read set is already computed — `collectReads`
  (`collections/vm/compile.go:215-222`) — so the rule is precise: a mutation instruction is a CSE
  barrier for every available expression whose reads intersect the written attribute, and a dynamic
  target (`self[expr] = v`) is a barrier for everything. Since mutation is scalar-context-only
  (§2.3), **the vector hot loop never hits a barrier** — which is the context where CSE is worth
  anything, because a redundant `OpLoadRef` there costs a whole column load.

**Net: CSE is sound for every expression a vectorized script can contain**, because that set excludes
`OpEvalNode` by construction (`VecEval` declines when `len(prog.nodes) != 0`,
`collections/vm/vecexec.go:269-272`) and excludes mutation. In the scalar context CSE is restricted
to operators and strict calls, which is where it is worth little and can simply be switched off.

### 6.7 The register file is `VecScratch` generalized

**Yes — the register file is the existing pool, addressed by register number instead of stack
depth.** `VecScratch` already holds the vector stack and reuses it across batches and across queries
via `vecScratchPool` (`collections/vm/vecexec.go:337-350`, `collections/colvec.go:54`), growing on
demand and re-slicing to the batch width in `push` (`:371-387`).

**What changes.** Slots are addressed by register number, so `push`'s invariant — the vector at this
depth is free, because we just popped — is gone. Lifetime comes from the allocator's live intervals
instead. That is the point: the stack discipline *is* a trivial allocator, and §6.1 is the argument
that a trivial allocator is no longer good enough.

**What must be preserved, and gets harder:**

1. **The capacity re-check.** `push` reallocates when the batch grew beyond the pooled vector's
   capacity (`collections/vm/vecexec.go:376-379`). A register file sized for one block must re-slice
   per block, not alias a stale length.
2. **`Release()`'s string clearing, which matters more than before.** A string element "aliases a
   block's decompressed string region rather than copying it, so a pooled stack would otherwise pin
   whichever region it last read — for as long as the pool holds it, and even if the table it came
   from has since been dropped" (`collections/vm/vecexec.go:1212-1223`). A whole-script register file
   holds values *longer* than an expression stack does, and across more blocks. **New invariant: the
   register file is `Release`d at every block boundary, not only at query end** — and a `Dict`-form
   register must be dropped there too (§6.5).
3. **Reuse guarantees weaken, deliberately.** The stack gives "O(1) reuse, always, by construction."
   A register file gives "reuse as good as the allocator." That is an acceptable trade only because
   the allocator is testable: §7.4's register-pressure-invariance law sweeps the budget from
   spill-heavy to spill-free and requires identical results, so a bad allocation is a performance
   bug and never a correctness one.
4. **Coalescing replaces the pointer swap.** `callFuncVec`'s manual move of the result into the
   deepest argument's slot (`collections/vm/vecexec.go:573-578`) becomes an allocator decision
   (§6.3).

### 6.8 What the optimizer does and does not include

**In scope, roughly in order of expected value:**

1. **Form selection** — keep values in `Mask`/`Const`/`Raw`/`Dict` where possible; insert explicit
   conversions only where needed (§6.5). Highest value per §6.1's table.
2. **Liveness + linear-scan register assignment with coalescing and rematerialization** (§6.3).
3. **Compaction placement** (§6.4).
4. **CSE / GVN** over the sound set (§6.6), where the prize is a deduplicated column load.
5. **Constant folding and propagation**, reusing `FoldConstants` (`classad/vm_support.go:129-139`) for
   expression-level folding and propagating `Const`-form registers through the IR. A `Const` predicate
   turns a predicated region into a compile-time branch, which is how short-circuiting over literals
   stops costing anything (§5.2).
6. Inlining is not on this list: a script function is expanded at its call site by the compiler
   (§2.6), so liveness and CSE already see across a call and a recursive one is refused outright.
7. **Compile-time unrolling of a `for` over a `Const` list**, which is both the common case and the
   only way such a loop vectorizes at all (§2.3).
8. **Dead code and dead store elimination**, which falls out of SSA and matters here because a dead
   data register is 200 KiB.
9. **Deferred column loads -- sinking a load into the narrowest predicate that needs it.**
   Distinct from both 4 and 8: CSE deduplicates a load and DCE removes one nothing reads, but
   neither defers one that is read only under a predicate. If `Owner` is read only inside
   `if RequestGpus > 0:`, a block where nothing passes must never touch that column. The
   counterpart to loop-invariant hoisting, in the opposite direction: hoist out of loops, sink into
   predicates.

   **Two corrections, and the second changes what is left of this item.**

   **A column load is not a decompression on this path, and the 78% does not apply to it.** The
   entry used to say it was, and rank this item first on that basis. The block cache decompresses a
   *region* once; a load extracts one column from bytes that are already decompressed, so what a
   skipped load elides is an extraction, not a zstd pass. `veccolcache.go` had already measured this
   and says so in its own header -- for a fitted-width numeric column with no escapes the extraction
   is a SLICE of bytes the block already holds, so eliding it saves almost nothing, while for a
   string column it is a dictionary parse or a positional walk over every preceding field, measured
   at -38% on a two-term string disjunction. `loadStr` puts the same cost the other way round and
   more sharply: without a dictionary the string region is positional, so reaching a field means
   walking the fields before it once per record, and that walk measured **55% of a string scan** --
   which is why the dictionary exists. The value of this item is therefore concentrated entirely on
   string and materialized columns, is near zero on raw numeric ones, and is largest exactly where
   the dictionary is absent. Note also what it is NOT bounded by: the hot tier is numeric by
   construction, but that governs which columns stay uncompressed for the count paths, not what the
   vector executor can load -- `LoadColumn` serves any string field of the block's schema. The 78% figure
   is real but belongs to the MUTABLE per-record read path, where each record's payload is
   compressed individually and no block-level cache can help; carrying it onto the columnar vector
   path conflated two different readers.

   **The motivating example was already half built.** `&&`, `||`, Elvis and the conditional already
   narrow the live set and take the jump when it is empty (`vecpath.go`), and
   `TestVecSkipAvoidsTheColumnLoad` asserts the column is not merely unused but never LOADED. What
   had no such skip was the `if` STATEMENT: `enterIf` narrowed the live mask to an empty set and
   then ran the arm regardless, loading every column the body reads for nobody. **That half is now
   built** -- an empty arm jumps to the else arm, and an empty else arm jumps to the join -- which
   is the statement form of the same rule, and is exactly this item's own example. What remains of
   item 9 beyond it is genuine code motion: sinking a load that is lowered ABOVE the predicate
   guarding it, which the current lowering mostly does not produce, since a load is emitted at its
   use site.

   **Where the remaining value most likely is**, and this is a claim to measure rather than a
   result: the skip fires only when the guarding predicate is written FIRST, so ordering a
   conjunction to put a cheap, selective term ahead of an expensive string one would convert loads
   that are always paid into loads that are usually skipped. `collections/match_reorder.go` already
   does cost-ordered conjunct reordering, but only for matchmaking, and its cost model scores
   EVALUATION rather than the per-form LOAD cost that governs here -- which is the same fact item 1
   needs and the storage layer already knows.
10. ~~**Tiling and kernel fusion.**~~ **Struck. Measured, and it does not pay.** The claim was that
   peak live bytes is `registers x 8192 x 25B`, so tiling the batch into cache-sized sub-batches
   would cut the peak 8-16x and make MORE live registers affordable rather than fewer, which would
   put it ahead of item 2. Two things are wrong with it, and the second is the one that matters.

   **The width is wrong by ~512x.** 8192 is `colGroupMaxRows`, a backstop; the byte budget seals a
   real block at about sixteen records (§6.1). A tile is a subdivision of a batch, and the batch is
   already sixteen wide. The constraint this item names — `Raw` and `Dict` are block-scoped, so a
   tile must not straddle a block — is what fixes that: it is precisely the rule that prevents a
   batch from being *larger* than a block, and it leaves tiling nothing to subdivide. The constraint
   listed as limiting the optimization turns out to eliminate it.

   **And the mechanism does not fire even at 8192.** `BenchmarkTileHot`
   (`collections/vm/tilewidth_bench_test.go`) sweeps the width from 8192 down to 16 over a
   cache-resident corpus, so the register file is the only thing that grows with the width, across a
   register-pressure gradient from 2 to 34 live vectors — 404 KiB to 6.9 MiB allocated, 144 KiB to
   2.4 MiB touched. Narrowing the width never helps. Best width is 512-4096 at every pressure, and
   width 8192 is within 3% of it; below 512 the curve degrades steadily.

   **The control is what settles it rather than the flatness.** The predicted signature was specific:
   no effect at low register pressure, a growing effect as pressure rises, with the turnover width
   moving as the working set crosses the cache. The observed signature is the exact inverse. Relative
   cost at width 16 against each arm's own best, min of 14 runs over both sweep directions, on an idle machine:

   | live vectors | allocated at *n*=8192 | best ns/elem | at w=16 | w=16 vs best |
   |---|---|---|---|---|
   | 2 (the control, `A0 > 32`) | 404 KiB | 1.69 | 5.10 | **3.02x** |
   | 3 (one binding) | 606 KiB | 12.89 | 19.76 | 1.53x |
   | 4 (two bindings) | 808 KiB | 28.61 | 41.46 | 1.45x |
   | 6 (four bindings) | 1.2 MiB | 60.38 | 84.52 | 1.40x |
   | 10 (eight bindings) | 2.0 MiB | 128.20 | 173.20 | 1.35x |
   | 18 (sixteen bindings) | 3.6 MiB | 259.30 | 338.60 | 1.31x |
   | 34 (thirty-two bindings) | 6.9 MiB | 519.60 | 667.10 | 1.28x |

   The penalty is *largest* where the working set is *smallest*, and falls monotonically as live
   bytes grow by a factor of seventeen. That is per-call fixed cost being amortized over more
   per-element work, not residency — and the control arm, whose working set does not vary with
   register pressure at all, shows the strongest version of it. **A working-set effect cannot be
   strongest in the arm that has no working set.** Had the sweep been run at one register pressure,
   or without the control, the rising part of the curve would have been easy to read as the
   predicted effect with the sign misremembered.

   **Why the argument was appealing, which matters more than that it was wrong.** It is not a bad
   argument. It is *the* argument for tiling in vectorized query execution, and it is correct in the
   systems it comes from — where kernels are compiled, a pass over a column costs on the order of one
   cycle per element, and memory genuinely is the limit. Imported here it carries a premise it does
   not state: **that the compute per element is small compared to the memory cost per element.** This
   executor spends fifteen to nineteen cycles per element per value operation on interpretive
   overhead — a state byte examined, a switch dispatched, three-valued logic reconstructed — which is
   more than an L1 miss that hits L2. Under that premise there is no stall to recover and tiling cannot
   help, however large the register file gets.

   So the discriminating quantity is **cycles per element per operation**, and it is cheap to check
   before building anything: if it is near one, the tiling argument applies; if it is near twenty,
   the executor is its own bottleneck and every byte-based argument about it is premature. That is
   the generalization worth keeping, and it applies to §6.1's whole cost model rather than only to
   this item.

   Nothing here argues against tiling in general; it argues that **this executor is not memory-bound
   and so has no tiling-shaped headroom.** If the kernels ever get fast enough for memory to bind,
   the same sweep is how that will show: a minimum would appear below 8192 and would move with
   register pressure. Re-run it then; do not re-derive it from the byte count.

   **What was NOT tested, and should not be struck with it: kernel fusion.** This item bundles two
   things. Tiling is narrowing the batch, which is what the sweep varies and what the refuted
   argument was about. Fusion is running several instructions over one tile before moving to the
   next, so an intermediate never reaches memory at all — a different mechanism, and a width sweep
   over an unfused executor says nothing about it. It survives as a candidate, with its justification
   changed: its value here cannot be the memory traffic it saves, since there is no memory stall to
   recover, but the per-element interpretive work it removes — one pass's loop setup and one round of
   per-element state dispatch per instruction fused away. That is the quantity this measurement
   identifies as the limit, so fusion belongs beside item 1 and costed in operations removed, not
   ahead of item 2 and costed in bytes. Measuring it needs a fused kernel to compare against and is
   a build, not a sweep.
11. **Early exit on an empty live mask.** A popcount at region entry and a jump past it. §2.3 gives
   `while` this; nothing else has it, and on a selective script it is nearly free.
12. **Loop-invariant code motion.** The motivating case is concrete: there is no regular-expression
   cache anywhere in the library -- five bare `regexp.Compile` call sites in `classad/functions.go`
   -- so `regexp()` with a constant pattern recompiles per element in the vector path and per record
   in the scalar one. Hoisting that out of the element loop is likely the largest constant-factor win
   available on string-heavy work. Half a pass that recognizes `Const` arguments, half a change to
   the built-in.
13. **A definedness (totality) analysis.** Proves a subexpression yields only TRUE or FALSE, never
   UNDEFINED or ERROR, from columnar metadata that already exists -- presence bitmaps and the
   dictionary's `noEscape` flag. It pays twice: it lets the form-selection pass emit the
   one-instruction AND instead of leaving `planeAnd` to discover per 64 records that the
   three-valued apparatus was unnecessary (`collections/vm/vecmask.go:52-56`), and it is the
   *precondition* for the pass in the next paragraph.

**Unsound here, and worth writing down because every database reaches for it:**

**Reordering the operands of `&&` or `||` by selectivity or cost is not legal.** ClassAd's logical
operators are LEFT-BIASED, not commutative: `ERROR && FALSE` is ERROR while `FALSE && ERROR` is
FALSE. The tables say so, and so does the comment above them, which adds the reason this is easy to
get wrong -- a combine "that quietly symmetrised them would still pass any corpus that never put an
ERROR on the left" (`collections/vm/vecmask.go:25-29`). Reordering therefore requires discharging
pass 13 on both operands first; with totality proved, the operator is commutative and the reordering
is sound. Without it, the pass is a silent wrong-answer generator on exactly the records that are
already unusual.

**Out of scope, with reasons:**

- **Instruction scheduling.** The cost is memory traffic, not pipeline hazards; the host CPU reorders
  anyway.
- **Loop unrolling of data-dependent loops.** The batch *is* the unrolling.
- **Autovectorization.** The IR is already vector.
- **Alias analysis beyond the read/write-set barrier rule** (§6.6). Attributes are named; there are no
  pointers.
- **A second expression lowering.** Expression code comes from `compile.go` and nowhere else (§5.2).
- **Any pass that cannot be switched off individually.** §7.4 requires per-pass switches, so a pass
  that cannot be isolated cannot be validated and does not ship.

---

## 7. Testing: the oracle problem

A whole-script register IR with an optimizer is a much larger new surface than a statement walker,
and the parity discipline here demands a differential oracle
(`collections/vm/opcode.go:4-9`). Five layers.

### 7.1 O1 — the expression layer keeps its existing oracle, for free

Every ClassAd sub-expression in a script is lowered by the existing compiler into the existing
opcodes (§5.2), so `FuzzDifferential` (`collections/vm/vm_test.go:263-291`) and the C++ differential
harness against `libclassad` (`fuzz/README.md`, in-process via cgo per `fuzz/README.md:16-25`,
canonical encoding in `fuzz/canon/`) already cover 100% of expression semantics, seeded with the
parity corpus (`collections/vm/parity_corpus_test.go:3-7`). Saying precisely what is *not* newly
tested is the first job of the plan.

### 7.2 O2 — reduce the new parts to the old parts and test the reduction

The answer to "what is the oracle for a language with no reference implementation." The law:

> For a script consisting only of local assignments followed by a single result expression, where
> every right-hand side is a pure expression, the script's result must equal `classad.Eval` of the
> fully-inlined expression.

```
a = <X>
b = <Y>
result = a + b          ===     Eval( (<X>) + (<Y>) )
```

Generate `X`, `Y` with the existing grammar-directed generator (`fuzz/gen/gen.go`) and compare in
canonical form (`fuzz/canon/`). This pins the **binding model** — scoping, case-insensitive folding,
the strict-assignment forcing rule of §2.5 — against the tree-walking evaluator, and therefore
transitively against the C++ engine. It works only because expression semantics are unforked (§2.1),
which is why that rule is not merely aesthetic.

### 7.3 O3 — scalar/vector agreement

The strongest oracle for the vector path, and the same bargain the existing executor already strikes:
the scalar interpreter is "a per-record reference to test this one against on the same Program"
(`collections/vm/vecexec.go:19-23`).

> The same script over the same records must produce **element-identical** results — values, fault
> mask, per-site fault counts, and element-step budget consumption — whether executed scalar
> record-by-record or vector batch-by-batch, at every batch size including 1, including a partial
> final batch, and including batch boundaries that fall inside a loop's divergence.

Three properties make this a real test rather than a tautology: the two executors share only the IR
and the `classad` hooks; the fault model is per-record by construction (§2.2), so the comparison is
elementwise; and the budget is in element-steps (§3.1), so it is batch-size-invariant and a
divergence in consumption localizes a bug that the values alone might hide.

This also covers the predication model: a script whose records take different branches, leave a loop
at different iterations, and fault at different sites is exactly the input that distinguishes correct
predication from plausible predication.

### 7.4 O4 — optimizer parity, with per-pass isolation

> Optimized and unoptimized execution of the same script must agree, and **every pass must be
> individually switchable** so a divergence localizes to one pass.

The specific laws, in descending order of how much I would trust them to find real bugs:

1. **Compaction transparency.** Results with compaction forced at *every* candidate site must equal
   results with it disabled everywhere, and both must equal the dynamic-threshold run. Fuzz hardest
   here: scatter-back is where silent position bugs live (§6.4).
2. **Representation transparency.** Forcing every register to `Data` form at allocation must equal
   letting `Raw`/`Dict`/`Const` survive. This directly tests §6.5's trap — the one this codebase has
   already paid for once — and it is the only correctness test that can catch a conversion inserted
   where none was needed. Pair it with an assertion on the *count* of inserted conversions, since
   correctness alone cannot see that regression.
3. **Register-pressure invariance.** Sweep the register budget from one that forces heavy spilling to
   one that forces none; all results must agree. This is what makes a bad allocation a performance bug
   rather than a correctness one (§6.7).
4. **Pass isolation.** `-O0`, each single pass alone, and all passes together must all agree, over the
   same generated corpus.
5. **Pass idempotence.** Running a pass twice equals running it once. Cheap, and it catches a pass
   whose output violates its own input invariants.
6. **Selectivity monotonicity.** Across a synthetic predicate sweep, element-steps consumed must be
   monotone in selectivity. A non-monotone curve means the compaction threshold is wrong (§6.4), and
   this is a test rather than a benchmark because the monotonicity is a property, not a number.

### 7.5 O5 — metamorphic laws for the rest

- **Desugaring equivalence.** `elif` chains versus nested `if`; `for x in L:` versus `while` over an
  index; `a += b` versus `a = a + b`; an inlined function versus a called one. Same results, same
  faults, same fault sites. Strong because the two forms share almost no path above the IR.
  **One documented exception:** where `a` and `b` are both lists, `a += b` is their concatenation and
  `a = a + b` is `ERROR` (§11.2 S7). A check of this law asserts the concatenation in that case; it
  does not skip it (`TestAddAssignDesugaringLaw`).
- **Determinism.** In deterministic mode the same `(script, records)` yields bit-identical results
  across runs.
- **Budget monotonicity.** A script completing under element-step budget *N* completes identically
  under any *M* > *N*; a per-record trip fault at limit *N* reproduces at the same record and site for
  every *M* < *N*.
- **Fault locality.** Faulting one record must not change any other record's result. The law that
  makes §2.2's per-record model mean something, and the one a careless mask bug breaks immediately.
- **Mutation/aliasing law.** For every local assigned before an ad mutation, its value after the
  mutation equals its value before. §2.5's hazard as an executable test.

### 7.6 First deliverable

**D1 — `script/`: the statement IR, SSA construction, an unoptimized register-machine interpreter,
and O2. No surface syntax and no optimizer.** Programs are constructed through a Go builder API, not
parsed.

Done when: the O2 reduction fuzzer runs clean against `classad.Eval`; the fault classes of §2.1 are
enumerated with a test each; the budgets of §3 are enforced with deterministic diagnostics; §2.5's
aliasing law holds; and `ResolveRefIgnoringResolver` (§2.4) is the only addition to `classad/`.

Why unoptimized first, and why no syntax: the optimizer's entire validation story (§7.4) is "it agrees
with the unoptimized execution," so the unoptimized executor is the oracle and has to exist and be
trusted first. And every semantic question here is answerable without syntax, while every syntax
question in §4 is answerable without semantics.

Then: **D2** the vector executor for the script IR, predication and blends, validated by O3 —
this is the deliverable that proves the retarget. **D3** the lexer and parser (indentation, implicit
joining, the colon rule, soft keywords) against a golden-file corpus plus a negative corpus per
diagnostic. **D4** the optimizer, one pass at a time, each gated on its O4 law and each individually
switchable; form selection first, then liveness and allocation, then compaction, then CSE. **D5**
`def`/`return` with inlining, `defer`/`${}`, and host function registration.

### 7.7 O6 — a test asserts its own fixture still exercises the rule it guards

The companion to §7.8, and the more general of the two: **a passing test and a vacuous test look
identical in the output.** If a fixture drifts so that it no longer reaches the condition an
assertion is about, the assertion holds trivially and the suite stays green. Nothing distinguishes
that from coverage.

This is not hypothetical here either, and it is what made a mutation run informative rather than
merely noisy. Mutating `colGrouping.full` to ignore the byte budget failed exactly five tests in the
`collections` package. Two of them — `TestRowGroupsNoRunts` and `TestColGroupsAlignedToEight` —
failed not because an assertion went false but because each checks that its fixture still produced
more than one row group, and said so:

> *"no segment held more than one row group, so the aligned-prefix back-off never ran and this test
> asserted nothing"*

Without that check those two would have **passed while testing nothing**, the mutation would have
looked better contained than it was, and "exactly five failed" would have been a coincidence rather
than evidence. `colgroup_bench_test.go` records the same hazard from the benchmark side, where a
segment smaller than the group size being measured makes two "different" regimes the same
measurement.

**So: any test whose assertion depends on its fixture reaching some condition checks that condition
and fails when it stops holding.** The cost is one branch; what it buys is that a mutation run, a
refactor, or a changed default cannot quietly convert coverage into green. State the precondition,
not only the result.

### 7.8 O7 — which path ran, because a declining fast path is a silent wrong *measurement*

The sharper, path-specific case of §7.7, added after a measurement was very nearly taken on a code
path it was not measuring.

**The hazard.** A fast path that declines per unit of work and falls back to a correct slow path
produces a result that is **right in value and wrong in provenance**. Every oracle in §7.1–7.5
compares values, so every one of them passes. A benchmark then reports a number for the fast path
that is the slow path's number, and someone reasons from it.

**It is not hypothetical and it is not rare.** Building the §6.8 item 10 measurement, an end-to-end
scan over the committed real pool sample measured ~4000 ns/record and was read as a slow vector
path. It was not the vector path at all: `lastVecSplit` showed `vecBlocks: 0, scopeBlocks: 1673` —
every block falling to `colScope` — while `VectorEvalCount` returned `ok=true` and the correct
count. The cause is worth knowing because the fixture is the natural one to write:
`BuildAndEnableSchemaScan` picks the hot tier **by demand**, and a fixture that drives no demand
gets whichever eight attributes the sample happens to favour — here `OpSysMajorVer`, `UpdatesLost`,
`DetectedCpus` and four `Monitor*` attributes. `Memory` and `Cpus`, which is what a constraint over
these ads would actually read, sit in the cold tail, and a constraint over a cold column declines
the vector path on every block. Querying a hot attribute instead put the same scan at ~100
ns/record: a **40x** error, with nothing in the result saying so.

**So the law**, which is §7.7 applied to the one precondition that matters most here. Any test or
benchmark claiming to exercise an accelerated path asserts **which path ran**, from a counter the path itself maintains, and does so **before** it reports anything.
`lastVecSplit` already is that counter for the vector scan; `BenchmarkVecScanBlockWidth`
(`collections/blockwidth_bench_test.go`) fails outright when `vecBlocks == 0`.

Two details that are the difference between the guard working and not. It must **fail, not warn** —
a warning in benchmark output is invisible beside the numbers, which is exactly how ~4000
ns/record got read as a slow fast-path rather than as a different path. And it belongs in the
**benchmark** as much as the test: a test that silently exercises the fallback loses coverage, which
is bad, but a benchmark that silently measures the fallback emits a number that then gets built on,
which is worse.

---

**It happened anyway, to the benchmark fixture rather than to a kernel, and it cost two retracted
measurements.**

`poolSampleFixture` wrote twenty thousand ads and enabled the accelerator. What it did not do was
close the **active segment**, which has no columnar block and therefore goes to `rowEvalWindow` and
through the whole ClassAd evaluator (`colvec.go`, the `seg == nil` arm). On a simple constraint that
tail was **624 records of 20000 -- 3% of the rows and about three quarters of the CPU**, which puts
the row path at roughly **88x the per-record cost** of the vector one.

Nothing about the output looked wrong. The scan answered correctly, `vecBlocks` was large,
`scopeBlocks` was zero, and the ns/op was plausible. The counter that would have said so,
`rowWindows`, was the one field of the split nobody printed.

Two conclusions were drawn from it and both were wrong. A conjunction-ordering benchmark reported
the string operand first running 1.6x faster and attributed it to dictionary encoding; on the sealed
fixture the same comparison is **1.02x**, and the original effect was the row evaluator, where
short-circuiting changes which attribute is looked up and lookup is a positional walk through the
record. A uniform-state flag was reported as below the noise floor and *not worth building*; the
truthful statement was that the harness could not see it, since the vector executor was about a
quarter of what was being timed.

`sealActiveSegments` now closes the tail and `assertNoRowWindows` fails the fixture if one ever
returns. With the tail gone the same scan runs **0.59 ms against 1.76 ms**, and
`BenchmarkVecScanBlockWidth` reports **29.7 ns/elem** where it used to report about 88 -- so **the
recorded width figures in §6.8 item 10 predate this and should be re-taken** before being quoted
again.

**What the clean scan actually spends its time on is worth more than either retracted result.**
`LoadColumn` is about 62% of it, and inside that the visible costs are `fixEscapes` and
`escapedNode` -- repairing escaped values by walking the record's wire form in the cold tail, per
escaped record, on every scan. The comparison kernel the two spikes were trying to improve is a
small slice of the remainder: with the uniform fast path firing on 94% of `compareVecConst` calls,
it is worth about 1%. **Escape repair is the cost centre on this shape, not arithmetic and not
dispatch.**

The rule this adds to §7.8: a fixture is part of the path, and **a benchmark has to assert its
fixture takes the path it claims to measure**, not merely that the fast path exists.


## 8. What this is not

- **Not a general-purpose language.** No modules or imports, no classes, no dict or set types, no
  mutable containers beyond the subject ad, no iterators or generators, no comprehensions, no
  operator overloading, no string formatting beyond ClassAd built-ins.
- **No exceptions and no `try`/`except`.** A fault is a per-record outcome (§2.2) reported to the host,
  not a catchable control transfer. In-script recovery would let a script swallow a trip-limit fault,
  and it has no coherent meaning when different records fault at different sites. The total predicates
  (`is undefined`, `isError`, `?:`) cover the cases a handler would.
- **No I/O of any kind.** No file, network, subprocess, environment or clock access. This is what makes
  the element-step budget a sound time proxy (§3.3) and what makes the language safe in a scan loop.
- **No concurrency within a script.** A `*ClassAd` is not safe for concurrent use — reads write cycle
  markers and sort lazily (`classad/evaluator.go:583-592`, `classad/classad.go:327`). One scalar
  execution owns its subject ad; one register file belongs to one goroutine, as `VecScratch` already
  does.
- **No `eval` of script text.** ClassAd's expression-level `eval()` (`classad/evaluator.go:1545-1584`)
  stays as it is; there is no statement-level counterpart. Dynamic statement construction would be
  unanalyzable, unbudgetable, and unoptimizable.
- **No shadowing or redefinition of ClassAd built-ins** (§2.6).
- **Not a second expression lowering** (§5.2), and not a second IR for the vector executor — the same
  instruction stream runs both ways (§2.3).
- **No instruction scheduling, loop unrolling of data-dependent loops, or autovectorization** (§6.8).
- **No ad mutation in the vector context** — declined, with a scalar fallback (§2.3).

---

## 9. Decisions, and what would change each

| # | Decision | Reason | What would change my mind |
|---|---|---|---|
| D1 | Two execution contexts, one IR; the vector context drives the design | The vector executor has no branch opcode and declines `OpEvalNode` (`vecexec.go:269-272`, `:316-323`), so it constrains everything | Nothing — a scalar-only design would have to be rebuilt to vectorize |
| D2 | A non-boolean condition **faults that record** (cleared from the live mask, result `ERROR`); it does not abort the script | In a batch of 8192 (`colblock.go:98`) one bad record must not take out the rest; `VsError`/`mError` already exist to say so (`vecexec.go:53`, `vecmask.go:30-35`) | Evidence that consumers want faulted records *dropped* rather than reported as `ERROR` — a host policy, not a language change |
| D3 | Expressions stay bit-identically total; partiality only at the statement layer | Makes O1 and O2 possible (§7) | A construct that provably cannot be expressed without expression-level faulting |
| D4 | Control flow is **predication**, not branching; assignment under a predicate is a blend | No branch opcode in the vector executor; the mask form already exists; predication's phi *is* SSA's phi | Nothing for the vector path; the scalar path keeps real branches as a de-predication pass |
| D5 | Bare assignment writes a **local**; ad writes always name a scope; locals are case-insensitive | Cannot mutate by accident; one fold rule; matches Python's local-shadows-global | Evidence operators overwhelmingly want the ad as the default write target |
| D6 | Local assignment is **strict** (forces lazy lists) | `listData` holds a live scope pointer (`evaluator.go:793-806`) while `Insert` mutates in place (`classad.go:498`) | A cheaper fix such as copy-on-write in `Insert` — but that changes the ad layer for everyone |
| D7 | Whole script → **one instruction stream over a register file**; no statement walker | An optimizer must see across statements; predication must thread one region; a stack cannot express long-lived locals | A profile showing the optimizer wins nothing — but that is D9's question, not this one |
| D8 | Expression leaves still lower through the **existing** `compile.go` | Keeps one lowering site (`opcode.go:4-9`), which is what O1 depends on | Nothing |
| D9 | A real optimizer: form selection, SSA, liveness, linear-scan allocation, coalescing, rematerialization, compaction, CSE | **A register is a batch**, so form selection is worth a factor of 100 in bytes AND in operations. ~~Allocation controls cache residency~~ — the residency half is **measured false** (§6.1 consequence 3, §6.8 item 10), and with it the ranking that put allocation second | **Already changed, by exactly the evidence this row named.** The sweep is the profile showing peak live bytes is not the bottleneck: flat from 400 B to 6.9 MiB of live register. What survives is the form half |
| D10 | **Form is part of a register's type**; materialization is an explicit instruction | The forms differ by up to 8000x in bytes; an invisible conversion already cost a measured 9.8% win once (`vecexec.go:824-829`) | Nothing — this is the trap, documented in the source |
| D11 | Compaction: **static site selection, dynamic firing**; `Raw` rematerialized rather than compacted; `Const` never compacted | Selectivity is data-dependent, so firing must be dynamic, as the existing 25% guard already is (`colvec.go:444`); `CopyElem` widens `Raw` (`vecexec.go:1241`) | A measurement that a static selectivity estimate is accurate enough per block |
| D12 | CSE is **sound in the vector context**, including on `OpLoadRef`, given a purity clause added to `ColumnSource` | The cycle-marker hazard is scalar-only: the vector executor resolves no reference through the evaluator (`vecexec.go:296-300`, `:353-357`) | A `ColumnSource` implementation that cannot promise purity per batch — then CSE drops `OpLoadRef` and keeps the rest |
| D13 | Register file = `VecScratch` generalized; `Release`d per **block**, not per query | It already pools and re-slices (`vecexec.go:337-387`); a longer-lived file pins string regions longer (`:1209-1219`) | Nothing; the invariant is strictly stronger than today's |
| D14 | Budgets: per-batch **element-steps** (aborts), per-record **trips/depth** (fault); no wall clock | Element-steps are batch-size-invariant, which makes them an O3 comparison quantity; a timeout would make faults irreproducible | A host that cannot tolerate the worst case — answered by an external supervisory abort |
| D15 | Significant whitespace; block colon is the header's last token; no one-line suites | `{}` and `[]` are already list and ad literals; the colon rule is then provably unambiguous (§4.2 rule 5) | Nothing — decided |
| D16 | No `and`/`or`/`not`, no f-strings, no comprehensions | Each forks the ClassAd expression grammar | Nothing, given "expressions are ClassAd expressions" |
| D17 | Unoptimized register interpreter ships **first** and is the optimizer's oracle | §7.4's entire story is "the optimizer agrees with it" | Nothing |
| D18 | Every optimizer pass individually switchable | A divergence must localize to one pass | Nothing; a pass that cannot be isolated cannot be validated |

---

## 10. Open questions

1. ~~**Does `ColumnSource.LoadColumn` promise per-batch purity?**~~ **Answered in §14.7: yes, and it is
   not the binding constraint.** `blockVecSource` satisfies it, but the vector kernels overwrite their
   left operand and convert their right operand in place — and `toMask` is lossy on numbers — so CSE
   on a load needs a copy at the second use or an ownership analysis, not merely a purity clause. The
   clause should still be written into the interface's comment.
2. **Compaction's real threshold.** The 1/4 inherited from `minLiveNum`/`minLiveDen`
   (`collections/colvec.go:62-63`) is a bail-out threshold, not a gather threshold, and the gather is
   cheaper. Measure with the §7.4 selectivity sweep; do not pick a number.
3. **Does compaction subsume the per-block bail-out?** If a compacted vector path beats `colScope` at
   every density, `minLiveNum`/`minLiveDen` and the `countBlockScoped` fallback
   (`collections/colvec.go:444-459`) become dead code. That would be a significant simplification and
   should be checked explicitly rather than assumed.
4. **Ragged per-record `for` loops.** §2.3 declines them to scalar. A per-record iteration count is
   representable (iterate to the maximum, predicate the tail), so this may be a capability rather than
   a limit — but it costs `max(len)` iterations for every record, so it needs a density argument of its
   own before it is worth building.
5. **Fault report granularity.** Per-site aggregation (§2.2) loses which records faulted beyond the
   first. Is the `faulted` mask enough for consumers, or does a host need per-record sites?
6. **Budget defaults.** The numbers in §3 are unset on purpose; derive them from the O4 corpus.
7. **Naming.** "ClassAd Script" is a placeholder.

---

## 11. Implementation status, 2026-11-01

Everything above §11 was written before any of it existed, and enough now exists that a reader
cannot tell from the prose which parts are code and which are still argument. This section is the
ledger. Every "shipped" claim is on `main` with a citation; §11.3 lists the places where the prose
above is now **wrong**, and should be trusted over it.

The short version: the scalar register machine, its two optimizer passes, the binding model and the
O2 reduction law are real. The vector path for *scripts* is not built at all — what landed in the
vector path is a widening of what an **expression** can contain, which is a prerequisite for it and
is worth more on its own than it looks (§11.1, last row).

### 11.1 Shipped

| From | What | Where |
|---|---|---|
| D7 | Whole program → one instruction stream over a register file, with its own opcode set | `collections/vm/regir.go:49-125`, `:188` |
| D17 | The unoptimized register interpreter, and it is in fact used as the optimizer's oracle | `collections/vm/regir.go:636`, `collections/vm/optimize_test.go:28-51` |
| D8 | Expression leaves still lower through the existing `compile.go`, unforked | `collections/vm/script.go:215-226` |
| D5 | Binding model: bare name is a local, locals fold case-insensitively, a scoped reference is always the attribute, `x = x + 1` reads the attribute and binds the local | `collections/vm/script.go:75-111`, pinned by `collections/vm/script_test.go:134` |
| §2.1 | Statement layer exists: `Let`, `If`/`else`, `While`, `Result` | `collections/vm/script.go:75,113,164,197` |
| §3 | A *deterministic* budget, with the no-wall-clock rule held | `collections/vm/regir.go:651,661` |
| O2 | The reduction law — a script of local bindings plus a result equals `classad.Eval` of the inlined expression — as a corpus test and a fuzzer | `collections/vm/script_test.go:39-63,112` |
| §6.8.8 | Dead code elimination | `collections/vm/optimize.go:290` |
| D18 | Per-pass switches, with the zero value running nothing, and a test that the zero value is inert | `collections/vm/optimize.go:27-37`, `collections/vm/optimize_test.go:178` |
| §2.6 | Host-registered functions, with both guards: a built-in name is refused, and the registration must satisfy the strictness contract | `classad/udf.go:100`, `classad/vm_support.go:277-289` |
| §6.8.12 | The *built-in half* of the regexp LICM case: a compile cache, measured at 7.2x–16.5x on the call | `classad/regexpcache.go` |
| §5.2 | Native calls, `member`, `stringListMember` over a constant list, `ifThenElse`, and Elvis all execute in the **vector** path, where before them a function call forced the whole expression off it | `collections/vm/vecexec.go:346-372` |
| §2.6 | In a script: `rec.Field` compiles to `OpSelect` (the evaluator's own select, `classad.Evaluator.ApplySelect`), and `strcat` to a chain of `OpStrcatStep` that keeps the short-circuit. Neither delegates, so both reach a registered function. An ordinary expression still delegates both | `collections/vm/compile.go` (`emitStrcat`, the `SelectExpr` case), `collections/vm/opcode.go` |
| §2.6 | Script built-ins `attrs`, `sort`, `sqrt`, `append`, `concat`, compiled as strict calls carrying their implementation; `sqrt` vectorizes elementwise, the list-valued ones decline the batch | `collections/vm/scriptbuiltin.go` |
| §4.3 | `+=` compiles to its own operator, `opAddAssign`: `+`, except list += list concatenates. Vectorizes as `+` | `collections/vm/scriptbuiltin.go` (`addAssign`), `collections/vm/script.go` (`AddAssign`) |

That last row is the one with the most leverage and the least to show for itself in this document.
`Query.Native()` gates every columnar accelerator, and before this work *any* function call in a
constraint turned it off. Widening what the vector path accepts therefore buys the accelerators on
expressions that previously fell to the row scan — a bigger effect than making any single opcode
faster, and the reason the UDF question and the script question turned out to be the same question.

### 11.2 Decisions made while building, which belong in §9 and were not in the draft

**S1 — Locals are places, not bindings, and §6.2 promised SSA.** One register per local for the
whole program (`collections/vm/regir.go:146-152`), written by `OpStoreLocal` and read by
`OpLoadLocal` (`collections/vm/opcode.go:104-124`). So **the register form is not SSA for locals**,
and a pass must count definitions rather than assume single assignment, which is what `defCounts`
exists for (`collections/vm/optimize.go:98-107`).

This was a choice and not a necessity, and it is worth being exact about, because an earlier draft of
this section justified it by saying SSA "cannot express a binding made on one path of a branch and
read after the join without a phi." That is backwards: a phi is *exactly* how SSA expresses it. The
real reasons were these.

- **For expressions, the lowering is already phi elimination.** `LowerToRegisters` is a single forward
  pass that pre-allocates a join's destination and has every path write it
  (`collections/vm/regir.go:330-336` — `joinPoint`). That is what phi *elimination* produces, as
  parallel copies at the predecessors, and elimination is mandatory before anything can execute
  because no machine runs a phi. Building SSA and then eliminating it would have produced the same
  instructions through two more passes.
- **For loops, places avoid the one hard case.** A loop-carried value is where SSA construction is
  genuinely fiddly, and a place needs no phi on a back edge at all: the register is simply written
  each time round. `While`'s own comment says so.
- **Nothing had asked for a CFG.** The lowerer has no basic blocks and no dominance, because no pass
  needed them yet.

**What it has cost so far**, concretely rather than in principle:

- `localsNeedingInit` (`collections/vm/regir.go:223-255`) is a **hand-rolled conservative stand-in for
  dominance**: it inserts an UNDEFINED initializer whenever the first store is after a read, or
  whenever any jump target sits between the store and the read. Dominance answers that exactly, so
  this is a pass that would be deleted rather than improved.
- Copy propagation only fires in straight-line regions, because without single assignment it has to
  bail at every jump target (§14's S4). Under SSA it would fire across joins.
**A third cost I claimed here, and then measured, and it is not real.** The claim was that a place's
live range must be the entire program by construction, so places *maximize* peak live bytes — the
quantity §6.1 identifies as dominating cost. **Liveness says otherwise.** It is a property of
definition and use positions rather than of names: `liveIn = uses u (liveOut \ def)` kills a register
at its next definition and after its last read whether or not the same name is reused later. Eight
locals bound in a chain with only the last read hold **two** registers live at a time, not eight; eight
locals all read at the end hold nine, and that nine is inherent because the sum needs every operand at
once. Both numbers are pinned by `TestPlacesDoNotInflatePeakLive`.

The generalization those numbers only check: **at a join SSA is weakly *worse* for this quantity**,
because a phi needs both of its operands live simultaneously while a place has already merged them
into one register. And for the vector target specifically, §14.2's masked store needs a destination
that persists across the join — which is what a place is.

**So places are not the thing to fix before D2a, and §12 is ordered accordingly.** What SSA is still
worth is naming for CSE and the interference structure a register allocator wants; what it is not
worth is peak live bytes. Note also that the two costs above are real but were *both* paid off without
SSA: dominance replaced `localsNeedingInit`'s approximation and copy propagation's straight-line
condition, so the passes that places were blocking are unblocked. If SSA is built later the route is a
separate pass over the completed program rather than work inside the incremental builder, the CFG
already exists, and a phi has two lowerings — moves at the predecessors scalar, a blend under the live
mask vector.

**S2 — Expression-level branches vectorize by *blending*, not by predication.** §2.3 says control
flow is predication. What actually shipped for `?:` and `ifThenElse` evaluates **both paths
unconditionally** and selects per record at the join (`collections/vm/vecexec.go:358-372`, blend at
`:443`). That is sound *precisely because* expressions are total and pure (§2.1): evaluating a path
no record took cannot fault, cannot mutate, and costs only time.

It does not generalize, and the distinction needs to be written down before either half is extended.
A `while` body cannot be evaluated unconditionally — it has no bound — and a statement region cannot
be once mutation exists. So §2.3's mask-stack predication remains the design for **statements**, and
blending is an expression-level special case that happens to be cheaper than predication where it
applies. Expect both in the final executor, not one.

**S3 — The shipped budget is an instruction count, not element-steps.** `DefaultStepBudget = 1 << 22`
(`collections/vm/regir.go:651`), decremented per instruction in the scalar register machine, with
exhaustion returning `ok=false` rather than a value. It satisfies §3.3's determinism requirement and
nothing else: there are no per-record trip limits, so a runaway `while` consumes the whole budget and
reports failure for the script instead of faulting the one record (§3.2). §3.1's element-step unit is
still the right unit for the vector path and is still unbuilt.

**S4 — Copy propagation, which §6.8 does not list.** §6.8's list assumed SSA, where a copy is a
renaming rather than an instruction. Under S1 it is a real instruction and the dominant one: every
read of a local lowers to a move, so an expression-heavy script accumulates them in proportion to how
much it reuses its own bindings. The pass is at `collections/vm/optimize.go:167-220` with three
soundness conditions, two of which currently overlap for the shapes the compiler emits — the source
says which and why neither is removable, because an overlap that is a property of today's lowering is
exactly what a later reader deletes.

**S5 — A UDF registry in `classad/`, not in `collections/vm/`.** `classad.RegisterFunction`
(`classad/udf.go:100`) publishes an append-only copy-on-write table through an atomic pointer, so the
per-record read path is one atomic load and the whole check costs nothing when nothing is registered.
Because `StrictFunction` consults it (`classad/vm_support.go:285-287`), a registered UDF
**automatically** compiles to `OpCallFunc` and vectorizes elementwise with no further work — which is
the concrete payoff of §2.6's rule that registrations are declared to the compiler.

**S6 — Script built-ins live in the script compiler, not in ClassAd's built-in set.** `attrs`, `sort`
and `sqrt` (and S7's `append` and `concat`) have no ClassAd spelling, and adding them to `functionArity` would fork the expression
language from every other implementation of it and take three names away from
`RegisterFunction`. So `lookupScriptBuiltin` answers only inside a script, and the names are
**reserved**: `classad.RegisterFunction` refuses them (`classad.ScriptBuiltinName`), and no ClassAd
built-in has one. Resolving at compile time against a registry that can grow would otherwise give
one source two meanings over the life of a process -- the built-in for a script compiled before a
same-named registration, the UDF for one compiled after. A script's own `def` still wins inside that
script. A query constraint calling `sort` is still an unknown function, which is `ERROR`.

**Charged for their work.** A call is one value operation (§11.2 S3's unit), but `sort` and `attrs`
do n log n work and the `strcat` chain copies the accumulated string at every step, so a budget
counting them as one step stopped being a proxy for time: twenty sorts of a 2^20-element list cost
209 steps and 2 GiB. Each built-in now reports the work it did beyond its step -- n log n, or one
step per eight bytes of string produced -- and the stack and register executors add it to the
charge, identically. The vector executor declines a call that reports any, which never happens over
vector elements, since an element is a scalar.

**One cap on what a script builds, checked where values are produced.** A per-built-in cap was not a
bound: `join("", s, s)` doubles a string past it in one step a trip, `split` makes a list of any
length, and a length cap that counts a list's top level never sees `{L, L}` doubling the leaves.
So the cap is on `classad.Value.Footprint` -- eight bytes a scalar plus a string's length, through
nested lists, cached per list so a self-nested list is measured in time proportional to its distinct
lists -- and it is applied to the result of every call (any built-in, ClassAd's included), strcat
step, list literal and delegated subtree, in every executor: the only instructions that make a value
rather than move or take one apart. Past 16 MiB the run ends as an exhausted budget does; the vector
executor declines a call whose result is over it, and the per-record path then ends the run.

**A registered function has no clock.** `ApplySelect` and a subscript of an ad read the CurrentTime
magic when the ad lacks CurrentTime, which made `def f(s): return s.CurrentTime` a nondeterministic
function that the purity gate admitted (and `s["CurrentTime"]` one on main already).
`ScriptFunc.Call` evaluates with `Evaluator.DisableCurrentTime`, inherited by every evaluation it
starts, so there a CurrentTime the ad does not define is `UNDEFINED`. It also recovers a cyclic
argument ad to `ERROR` rather than letting the panic reach the scan.

**Argument data the function returns untouched is the caller's to evaluate.** A list or an ad read
from an argument holds expressions; returned as it is, the caller evaluates them under its own
evaluator, exactly as it would reading the argument directly -- `f(N)[0]` is `N.L[0]`. The function
computed nothing time-dependent. Materializing the result inside the call was tried and removed:
on self-referential argument data (`[A = {A, A}]`) it is exponential, and one job ad wedged a scan
worker.

**Data from the ad is captured when a script builds it in.** `Footprint` measures a lazy list as its
source, eight bytes an element, and an ad as its unparsed text -- what printing or sending it
produces. A script that nested a lazy list of 64 references to a 1 KiB string in a list of its own and
doubled it fourteen times built a GiB of evaluated data while measuring 8.8 MB. So every list a script
builds -- a list literal here, `append`, `concat` and `+=` under S7 -- goes through
`Evaluator.Capture`: lazy lists inside it, at any depth, are evaluated under the run's evaluator,
the evaluation is charged (one step an element, one per 64 bytes of an ad's text) and bounded by the
step budget and the value cap, and the result's footprint is then exact. A captured list is marked so
it is never walked again. A lazy value merely passed through -- bound to a local, returned -- is not
expanded. Self-referential data ends at the bound rather than hanging. The
compiled call carries its implementation in `funcInfo.fn`, so all three executors dispatch it through
`applyFunc` with no table of their own. A call inside a delegated subtree is refused, as a script
function's is (§2.6).

The semantics, each chosen to have an oracle or a one-line rule:

- `attrs(ad)` orders names by `strings.ToLower` byte order. An ad does not keep one order -- a parsed
  ad has the order written, an ad that crossed `dbrpc` the order serialized, and a nested ad is a
  view whose attribute list is the order written, not sorted -- so the order is made a function of
  the names. §2.5's promise, a materialized snapshot, holds: the result is a fresh list.
- `sort(list)`: all numbers (int, real, bool as 0/1) by exact value, NaN first; or all strings by
  `CompareStringsFold`; stable; anything else `ERROR`. The reference engine has no `sort`, so the
  oracle is ClassAd's own `<=` on adjacent elements plus a permutation check
  (`FuzzSortIsAnOrderedPermutation`).
- `sqrt(x)` is `pow(x, 0.5)`, value for value, which gives it `classad.Eval` as its oracle.

**A select and `strcat` compile natively in scripts only**, gated on `compiler.script`. In an
expression both stay delegated, because making them native there flips `Native()` for queries that
use them onto columnar paths whose vector executor would decline them per block -- a change to the
query paths, not to the language, and not one this needed. `strcat`'s chain jumps on each
**argument**, not on the accumulated value: an ad argument makes the answer `ERROR` without stopping
the reference, which still evaluates (and can fail on) the arguments after it. Neither has a vector
lowering: a select produces from an ad, which a `Vec` cannot hold, and `OpStrcatStep` declines the
batch, which is exact because the per-record path is.

**S7 — List growth is two functions and `+=`, and `+` is unchanged.** `list + list` is `ERROR` in the
reference engine, so changing `+` would fork expression semantics (§2.1). A script grows a list with
`append(list, v)` (`v` as a list literal's last element, so `append({a}, v)` is `{a, v}` and
`classad.Eval` of the literal is its oracle), `concat(a, b)` (`ERROR` if either is, then `UNDEFINED` if
either is, then `ERROR` unless both are lists), or `+=` on a list-valued local.

`+=` cannot be decided by the compiler, because whether a local holds a list is known only per
record. It compiles to one binary operator, `+=`, whose value is `concat(a, b)` when `a` is a list and
`a + b` otherwise. Because `concat` answers as `+` does for every right operand that is not a list,
the operator differs from `+` for exactly one pair of operand types: list and list. That is the
exception §7.5's desugaring law now states.

The vector executor treats `+=` as `+`, which is exact rather than a shortcut: a `Vec` has no state
that holds a list, so a batch with a list-valued operand has declined before reaching the operator.
Numeric `+=` therefore keeps the arithmetic kernel and predicated stores (`TestAddAssignVectorizes`,
and a predicated and a loop shape in the batch-invariance law). It is an operator string rather than
an opcode for the same reason: in every respect the compiler, the optimizer and the charge care
about, it is a binary operator.

**Each charges the elements it produces, and its result is held to the value cap** (S6's
mechanism; the cap counts a nested list's leaves, so `append(append({}, L), L)` -- two elements at
the top, twice the leaves -- is stopped too). Charged one step, `L += L` built a GiB in 125 steps and thirty thousand appends ran
five seconds inside the budget. Growth by copying is still quadratic in the number of appends, and
that is now visible in the charge rather than hidden from it.

**Aggregate state is not amortized, by decision.** `db/scriptagg` calls `add` once per row with a
fresh budget, so an aggregate whose state collects every value copies the whole state per row: O(n²)
over a group (40k rows measured at 5.4 s and 24.6 GiB). Appending in place would need proof that the
engine holds the only reference to the state across the call -- an ownership analysis over the
compiled function (the state parameter read once, consumed by the append, never aliased into another
local or the result) plus a mutable list representation in `classad.Value`, which is immutable and
shared freely today. That is neither contained nor parity-safe enough to add here, so list-growing
state is documented as unsuitable for large groups, and medians and percentiles go to built-in
aggregates.

**S8 — ClassAd's own built-ins and operators are charged for their inputs in a script.** S6 charged the
script built-ins, and that left the old ones: `sum`, `member`, `join`, `split`, the string functions,
and `==`/`=?=` over long strings or lists all do O(n) work for one step, so a loop of `sum(L)` over a
2^19-element list ran 1000 iterations in about 2 s on a million steps -- a full budget near a hundred
CPU-minutes. In a script, every ClassAd call and operator also charges `inputWork` of its operands:
a list's length plus one (`Value.ListLen`, which evaluates nothing), a string's length in 64-byte
units. It is the stack and register executors' charge alike; ordinary expressions are untouched
(`funcInfo.script`, `Program.script`).

The vector executor bills the same amount per lane (`VecScratch.chargeLane`): a string lane's length
for an operator or a call, and for the fused list-column loops each record's length from the
column's bounds, all only for live lanes, so the batch charge equals the per-record sum
(`TestInputChargeOnTheVectorPath`, `TestInputChargeOnFusedListColumns`). Declining instead was the
first version, and it put ordinary script shapes on the per-record path at ten times the cost -- a
78-byte path compared with `==`, `size(L) > 2` over a list column -- where the same constraints as
plain expressions stayed vector. Exactness against the per-record BUDGET is kept by declining only
when a record's input charges could pass it: more than half its share, or with the loop's
instruction bound or the program's on top more than all of it.

### 11.3 Corrections — prose above that is now false

1. **The header.** "Nothing implemented" is no longer true; see §11.1.
2. **§2.2** says `?:` "is currently *not* vectorized". It is, by blending (S2).
3. **§2.2 is incomplete rather than wrong about calls.** It says the total predicates `isUndefined`
   and `isError` compile to `OpCallFunc` and vectorize elementwise, which is still true. A reader will
   reasonably assume `ifThenElse` takes the same route, since it is a function in the ClassAd grammar
   — it does not. It compiles to `OpBranchCond`, a three-way dispatch on `classad.ConditionState`
   (`collections/vm/opcode.go:61-75`), and in the vector path it blends. Which functions are *not*
   calls is now a thing the compiler decides, and §5.2 should say so.
4. **§6.8 item 12** says there is no regular-expression cache anywhere in the library. There is now
   (`classad/regexpcache.go`); the *pass* it was arguing for is still unbuilt, and with the cache in
   place its remaining value is smaller than the item claims.
5. **§2.5's hazard is not yet guarded, and cannot yet fire.** D6 (strict local assignment) is *not*
   implemented: a register holds whatever `classad.Value` the machine produced, lazy lists included.
   It is unreachable today only because no ad mutation exists to change the scope underneath one. The
   guard must land in the same change as the first mutation, not after it.
6. **§2.1's fault table is aspirational.** Only `OpFault` exists (`collections/vm/opcode.go:139-148`),
   which ends the script with `ERROR`. There is no fault mask, no fault-site table, and no fault
   report — so F1–F4 are currently one undifferentiated outcome, and the per-record model of §2.2 is
   entirely unbuilt.

### 11.4 Three findings from building it

None is a design change; all three are the kind of thing this document exists to keep.

- **A real-arithmetic divergence, found by the parity fuzzer rather than by reading.** A real result
  that overflows to `+Inf` is `ERROR` in the reference while `-Inf` and NaN are not; the vector path
  served `+Inf` (`collections/vm/vecexec.go:653-657`). It reproduced on the parent commit, so it was
  pre-existing — the new fuzzer found it, the new code did not cause it.
- **A static read set is only sound when every read is syntactically visible.** `IsMatchAll` /
  `IsMatchNone` decided a constraint against an empty ad, guarded only by the references the
  expression *mentions*; an `eval()` reads attributes named at run time, so a constraint containing
  one was folded to "matches nothing" and `COUNT(*)` returned 0 where the row scan found 400. Fixed
  by requiring `vm.SelfRefsSafe` (`db/archive.go:658-660`, `:695-697`;
  `collections/vm/plan.go:97-101`). §6.6 should absorb the general form: CSE and every other pass
  that reasons about a read set inherits this precondition, and `eval()` is the one construct that
  violates it.
- **A blend dropped the dictionary its codes belonged to, and answered ERROR.** Found while reading
  `blend` for §14.2, which proposes generalizing it into the masked store. The join built its result
  with `Dict` set to nil and then copied each chosen element with `CopyElem`, which preserves a
  dictionary *code*; a code with no dictionary resolves as ERROR, so over a dictionary-encoded string
  column every record of `Owner ?: "nobody"` evaluated to ERROR. Not a decline — `Native()` admits
  both Elvis and the conditional, and the columnar count path takes the result, so a constraint built
  on one returned a **wrong count**. Fixed by having the result adopt one source's dictionary and
  resolve every code that came from another.

  The general form is worth carrying into §14.2, because the masked store inherits it exactly: a Vec
  carries meaning outside its own elements — a dictionary, a `Const` flag, a `Raw` width — and
  **moving an element between vectors is not the same operation as moving its value**. A store that
  scatters elements into a destination has to answer, for each of those, whether the destination can
  mean the same thing by them. The non-materialized representations of §6.5 are what make this a
  recurring hazard rather than a one-off bug.

---

## 12. What is left, and what blocks what

Ordered by dependency rather than by appeal. The notable thing about the order is that **the critical
path to the database payoff does not pass through syntax at all** — D3 is last, and nothing above it
needs it.

0. **Done, and recorded here because it changed this list twice.** A real CFG with dominators, and
   liveness over it. The CFG replaced two approximations — `localsNeedingInit`'s "any jump target
   between the store and the read" and copy propagation's straight-line condition — with actual
   dominance, and fixed a bug where the control-flow opcodes claimed to define register 0, which is
   the first local, so copy propagation silently refused it in every script with a branch. Measured on
   24 bind/branch/read scripts: initializers 25 → 1, optimized instruction count 288 → 242. Liveness
   then **refuted the reason I had put SSA first** (see S1), so SSA is no longer at the head of this
   list. The lesson worth keeping: §6.1's argument is quantitative, so a priority derived from it
   should be measured before it is acted on.
1. **The per-record fault model (§2.2).** First, because it is a *representation* decision that
   everything below it encodes: a vector executor for statements has nowhere to put "this record's
   condition was undefined" until the fault mask and the per-site report exist. Cheap — `VsError` and
   `mError` already exist — and it cannot be retrofitted around.
2. **Predication for statements, and the masked blend (§2.3).** ~~The one genuinely new runtime
   primitive.~~ **Built, for `If`.** `OpStoreLocal` and `OpLoadLocal` are served, so a script's
   bindings are vectors; `OpBranchVoid` and `OpJmpVoid` are served, so an `If` splits the live mask,
   runs both arms, and rejoins on their union; and a store under a predicate writes only its live
   lanes. Measured at 2.2x the register executor per record for a flat `If` and 2.2x nested — lower
   than the 3.2x–3.7x a straight-line script gets, which is the right shape, because both arms run.

   Three things the build settled that the design had not:

   - **A local is a place**, as in the register lowering — which is what makes a store under a
     predicate expressible at all: there is a destination to leave untouched. A read of one is a
     **copy**, forced by §14.7. The copy is the price of the whole model and it is ~3 ns/element,
     against a 1.9x *win* where a binding is read twice.
   - **Mask ownership is the hard part**, and it is not in §14.1. A nested region is entered with the
     enclosing region's own arm mask as its live mask, so freeing it at the inner join corrupts the
     enclosing region's join. A region borrows its outer mask and owns only the two it allocates.
   - **Setting the planes up is not free.** Doing it per batch cost ~2% of an *expression* scan —
     every block of every columnar scan — for state an expression cannot use. It is now conditional
     on the program having statements, and a branch sets them up itself if they are missing, so the
     flag is an optimization and not a correctness dependency.

   **`While` is built too, so this item is done.** The trips run in lockstep and the live set
   shrinks: a record that left on trip three is not live for trips four onward, so it is neither
   re-executed nor billed for them. 3.5x where every record takes the same number of trips, 2.0x
   with trips spread over 16, 1.6x over 256 — the win narrowing as the live set collapses earlier.

   The trip limit was as cheap as predicted: one counter per loop is already a per-record trip count.

   **A second bound was needed that was in no plan, and its absence is a hang rather than a wrong
   answer.** A trip costs a full-WIDTH pass however few records are still going, because the kernels
   do not compact — so one record taking a million trips does a million full-width passes, every one
   of them permitted by the per-record budget. The executor compares the width it has spent against
   what the records actually needed, which the charge already counts, and abandons the batch when
   they diverge too far. Abandoning rather than faulting is what makes the guard free of risk: the
   per-record path is exact, so only time is at stake.

   That guard needs an absolute floor as well as a ratio, which is worth remembering past this
   context: **a ratio says nothing about a small number.** On a batch of eight records the ratio
   trips within a few trips and is right to — the vector path really is doing eight times the
   necessary work — but it is doing it to a couple of hundred operations in total, and the re-run it
   would trigger costs more than the waste.
3. **The element-step budget (§3.1), and per-record trip limits (§3.2).** ~~Required before O3.~~
   **Built.** A charged step is now a *value operation*, the vector executor bills each record for
   what it would have run scalar, and both are verified against the stack interpreter per record.
   What is left of this item is the **per-record trip limit**, which only `While` needs.

   Three things the build settled, none of which was in §3.1 or §14.5:

   - **Which instructions count, and why the answer is forced.** The three executors span two
     instruction sets. Counting every instruction makes them disagree by construction — the register
     form spends a move on a join and on every local read, where the stack form leaves a value in
     place, and neither is doing more work. Counting only value operations makes the lowering 1:1, so
     a record's charge is a property of the **expression** rather than of the form it was lowered to.
     That is what lets a divergence between two executors be attributed rather than merely noticed.
     Measured over every corpus in the package before being built on: 17577 record-expression pairs,
     zero disagreements.
   - **The charge forced predication onto expressions, which turned out to be worth more than the
     charge.** §14.5 resolved the charge for a predicated instruction and said nothing about the
     three constructs that are not predicated — Elvis, the conditional, and the `&&`/`||`
     short-circuit — which evaluate every path for everybody. Billing a record for a path it would
     have jumped over required narrowing the live mask around each of them; and once the mask is
     there, a path that **no** record takes can simply be skipped. 2.98x on a selective conjunction,
     3.58x on an Elvis whose fallback is never needed, 1.51x on a conditional.
   - **Accounting must not be per instruction.** Testing the opcode, accumulating the charge and
     comparing it to the budget cost **11% of a string-comparison scan together**, where each alone
     cost between 1% and 4%. The superlinearity is the signal: that is a code-layout effect in the
     dispatch loop, not arithmetic, and the way out of one is to take the work out of the loop rather
     than to shave it. The charge for a run of instructions is now read from a prefix sum built once
     per program, and the executor does arithmetic only where a run ends.

   §14.5 should absorb the first and third of those; §14.1's table should note that the live mask is
   now read for something other than a store, which is the condition it named for its own rules
   becoming load-bearing.
4. **O3 itself (§7.3).** The deliverable that proves the retarget — and **now the top of the list**,
   with everything it depends on built. Three of its four quantities are checked today, and the gaps
   are specific rather than vague:

   | O3 demands | state |
   |---|---|
   | values element-identical | **done** — every corpus in the package, per record |
   | element-step consumption | **done** — per record at batch size 1, and as a batch sum |
   | fault *mask* | **done** indirectly: a faulted record's answer is ERROR, which the value comparison catches, and the fault SETS are compared outright for the revival case |
   | per-site fault *counts* | **not built.** The vector executor accumulates a fault plane and never attributes it to a site, so only the scalar half of that comparison exists |
   | at every batch size, including 1 | **done** — `TestVecBatchInvariance` sweeps every split pattern of the corpus, not two sizes |
   | including a partial final batch | **done** — the sweep's uneven splits end in one |
   | including a boundary inside a loop's divergence | **done** — the law runs a loop corpus as well as an expression one |

   The last row is where the value is. A split falling between two trips of a loop is precisely the
   input that distinguishes an executor carrying no state across batches from one that happens to
   work when nothing is in flight. Two bugs of exactly that shape have already been found and fixed
   — a binding leaking between batches, and a mask released twice after a mid-loop decline — each
   caught by a test written for it rather than by a law. **The law is now built** and turns that from
   luck into coverage: `TestVecBatchInvariance` compares values AND charge, per record, over every
   split pattern of both corpora, and `TestVecBatchInvarianceIsNotVacuous` fails if the programs all
   declined or the corpus collapsed to one record. It has already earned itself — the stale join
   condition recorded further down this section was found by it, by splitting a corpus so that some
   batches contained no faulting record.

   So the one row of this item still open is **per-site fault counts**, and the reason is structural
   rather than pending: the vector executor declines `OpFault` outright, so there is no vector half
   of that comparison to make.
5. **Form selection (§6.8.1) and deferred column loads (§6.8.9).** The two highest-value passes, and
   both need the vector path to exist before they mean anything — a form is a property of a `Vec`,
   and what a deferred load elides is a function of that same form. **The sizing this item used to
   carry was wrong and is withdrawn:** "a deferred load defers a decompression, and roughly 78% of
   mutable read CPU is zstd" is true of the mutable per-record reader and false of this path, where
   the block cache decompresses each region once and a load extracts a column from already
   decompressed bytes. See §6.8 item 9 for the measurement and for what survives it — which is
   mostly form selection, since the load cost this item attacks is near zero on a raw numeric column
   and real only on a string one.

   One concrete thing was proposed here, and arrived as a request from outside: **a `Vec` has nowhere
   to record that its column is uniformly typed**, and the storage layer already knows. `loadNum`
   writes one declared state across an escape-free column, and the `Raw` form carries no per-element
   state at all. A consumer told "every element of this column is an integer" would not have to
   rediscover it. The rule that goes with it is the ordinary one: any kernel that writes per-element
   states clears the flag.

   **Spiked, and NOT recommended. Two findings, and the second is the reason.**

   The place it would pay is real. `compareVecConst` serves `column OP literal`, the commonest shape
   a constraint has, and it loads `St[i]` and runs a switch chain PER ELEMENT. And it is not a
   corner: `RawColumnUseful` is `simdSupportsWidth`, which is false in any build without
   `GOEXPERIMENT=simd`, so the ordinary build never takes the `Raw` path and every numeric column
   arrives through the state-filling one.

   **The invariant is harder to hold than "clear it in the kernels" suggests, and it leaked within
   four test shapes.** A spike that set the flag in `loadNum` and cleared it in every kernel that
   writes `St` still returned a wrong answer -- 19206 against a true 18642 on an arithmetic chain.
   The audit that found it reported a vector tagged from an eight-record block being compared at
   twenty-four elements: vectors are pooled and reused across blocks, so a scalar field survives
   where the slice contents are replaced. Three separate paths have to agree for the flag to be
   true, and one of them cannot be fixed where you would look for it -- **`SetInt` and `SetReal`
   have VALUE receivers.** They mutate through the aliased slices, so a struct field assigned inside
   them is written to a copy and lost. Any such flag must therefore be maintained at kernel
   granularity rather than by the setters, which is also where it belongs for cost, but it means the
   obvious place to put the discipline is the one place it cannot go.

   **And the win does not pay for that.** The invariant-free alternative is to decide uniformity per
   batch -- one pass over the state bytes before the kernel runs -- which is always correct and
   needs no flag at all. Measured against the unmodified executor over the OSPool sample, with the
   arms interleaved and eight rounds each, the two orders disagree in SIGN: 0.98x on the minimum and
   1.07x on the median. The effect is below the noise floor of the machine available, and it cannot
   be large in principle, because the batch is about sixteen records -- so the per-element switch
   that the flag removes and the scan that the alternative adds are both tiny, and the flag's
   advantage over the scan is smaller still.

   **This is the third item in the same family to fail for the same reason**, after tiling (§6.8
   item 10) and the deferred-load ranking (item 9): an optimization justified by removing
   per-element work, where the batch is already too small for per-element work to be what costs.
   Worth stating as a rule for this list -- at a sixteen-record block, an optimization has to remove
   a PASS or a LOAD, not a branch.
6. **`for` over a `Const` list, and `def` with inlining (§6.8.6-7).** Language completeness. Neither
   blocks the database use, and `for` over a *per-record* list stays declined (§2.3) until open
   question 4 gets its density argument.
7. **D3, the lexer and parser.** Last on purpose. Every semantic question above is answerable through
   the builder API, and holding syntax back keeps the §4 lexical argument free to change.

Three items on §6.8's list have been overtaken and should be re-costed rather than built as written.
Item 12 (LICM for regexp) now has its built-in half done. Item 10's **tiling half is struck**: it
was measured before being acted on, as item 0's lesson requires, and the measurement refutes it —
see §6.8 item 10 for the numbers and §6.1 consequence 3 for what it takes down with it. Its
**fusion half is not struck**, because a width sweep does not test it; it moves down the list rather
than up, and is re-justified by operations removed rather than by bytes.

**And the premise §6.1's gate names is now owed by every pass on that list that was justified by
memory traffic rather than by operations removed.** The measurement that struck item 10 did not
strike those, but it did withdraw the assumption they were ranked on, so each needs re-reading
against it. The audit, which is a claim to check rather than a result:

| item | justified by | survives the premise? |
|---|---|---|
| 1, form selection | 100x fewer bytes **and** fewer operations — a mask is one `planeAnd` per 64 records, not per record | **Yes**, and on the operations half, which never needed the premise. Unaffected; still first |
| 9, deferred column loads | a load not performed is a **decompression** not performed, ~78% of mutable read CPU | **The justification is withdrawn** — it was the one row of this audit that was wrong, and in the direction that flatters it. A load on this path is an *extraction* from an already-decompressed region, not a decompression, so this IS a cache effect and the 78% belongs to another reader entirely. What survives is narrower and form-dependent: near zero on a raw numeric column, real on a string one. See §6.8 item 9 |
| 5, constant folding / `Const` propagation | a `Const` is one element instead of *n*; materializing one cost a measured 9.8% of a scan | **Yes** — the 9.8% was *measured*, not derived from a byte count, and what it removes is per-element writes |
| 8, dead code elimination | "a dead data register is 200 KiB" | **Weakened, not struck.** The byte figure is ~400 B at the real width, so the motivation is the operations a dead computation runs, not the memory it holds. Still worth doing, worth much less than the entry implies |
| 3, compaction | each arm runs at `popcount(live)` instead of *n* | **Yes** — it removes *work for records*, which is operations, not bytes. §6.4's open question about its threshold is unaffected |
| 2, liveness and register assignment | **peak live bytes controls cache residency** | **No.** This is the one the measurement takes, below |
| 10, tiling | peak live bytes | **No.** Struck |

The pattern is worth naming: **every item justified by work removed survives, and every item
justified only by bytes resident does not.** Nothing on the list needs rebuilding; what needs
redoing is the ranking, which was ordered by a quantity that turns out not to bind.

And item 2 (liveness and register allocation) **loses the argument it was ranked by**, because the
same measurement takes it. Item 2 is second on §6.8's list on the strength of §6.1's claim that peak
live bytes controls cache residency; that claim is now measured false over a working set ranging
from 400 bytes to 6.9 MiB. What is left of item 2 is real but much smaller: coalescing removes
moves, and rematerialization removes work. Neither is a residency argument, and neither is worth
being second. It should be re-costed against what the sweep actually found, which is that the limit
is **per-element interpretive cost — fifteen to nineteen cycles per value operation, flat across
four orders of magnitude of working set.** The passes that attack that are the ones that reduce
operations per element or the per-element cost of one: item 1 (form selection, where a mask is 100x
less data *and* fewer operations), item 9 (deferred loads, where the elided work is a
decompression), item 5 (constant folding) and item 11 (early exit). Items ranked by bytes moved
should be re-ranked by operations removed until a measurement says otherwise.

**A second-order finding, and the one place the width does cost something.** At the real
sixteen-record block, the per-call fixed cost the sweep exposes is being paid once per sixteen
records. In the isolated microbenchmark that is worth 1.28x-3.02x. End to end over a real scan it is
much less, because decompression and block setup dominate what the width cannot change: forcing
whole-segment blocks (969 records against the byte-sealed 11.6) is worth **1.16x** on a minimal
constraint and **1.05x** on a seven-term chain, and most of that is already had by 64 records
(`BenchmarkVecScanBlockWidth`, min of 10 over both orders, idle machine). So it is a real but minor effect, pointing the opposite way
from tiling: the batch is already small, and what little the width is worth lies in making it
*bigger*. It is also not freely available, for exactly the reason item 10 named — `Raw` and `Dict`
alias one block's bytes, so a batch cannot straddle a block — and the byte budget that sets the
block has its own justification in point-read latency and compression ratio
(`collections/colblock.go:82-92`) that a vector-executor argument does not get to overrule.

---

## 13. User-defined *aggregates*

§2.6 and the shipped registry (S5) give the host a user-defined **scalar** function: a function of
argument values, compiled to `OpCallFunc`, vectorized elementwise. That covers projections and
predicates. It does not cover aggregation — and aggregation is where this database's query layer
actually spends its time, so a UDF story that stops at scalars stops short of the use that motivated
it.

**The reduction half is now built** (`db/udaf.go`, `db/udafcheck.go`). An aggregate is registered by
name, named in an `AggSpec` as `AggUser` plus that name, and the shared GROUP BY core reduces with it
exactly as it reduces with SUM.

**So is the columnar half, grouped and ungrouped** (`db/coludaf.go`, `db/colgroupudaf.go`,
`collections.NumValuesQuery`, `collections.GroupValuesConstraintAggs`). An aggregate that can take
its argument as a column says so by implementing `ColumnAccumulator`, and two rungs of the aggregate
ladder feed it from the same block-pruned, unboxed passes that answer SUM — the ungrouped value
pass, and the grouping machinery itself, with each group carrying the caller's accumulators instead
of the fixed numeric statistics. Measured on 50k records:

| | scan | column | built-in | speed-up |
|---|---|---|---|---|
| ungrouped | 17.84 ms | **2.13 ms** | 2.15 ms | 8.4x |
| grouped | 24.72 ms | **3.87 ms** | 3.86 ms | 6.4x |

Both at parity with the built-in they imitate — within 1% either way, which is the claim that
matters; the absolute figures are from one run on a machine that was not idle, so they are
comparable to each other and not to a number measured elsewhere.

An earlier draft of this table quoted faster absolutes that were measured **before** the layout bug
in §13.6 was fixed, which means they were measured against a handicapped built-in. The parity
conclusion survived the fix; the numbers did not, and are replaced here rather than left standing. The grouped rung takes `COUNT(*)` alongside, filtered
or not, since a group's record count is kept beside the accumulators rather than derived from them;
a *built-in value* aggregate in the same request is refused, because a group holds either the fixed
statistics or the caller's accumulators and never both.

What is *not* built is the wire: no frame has a field to put an aggregate's name in, so both ends of
the RPC refuse one rather than send a request that looks well formed and asks for something
unnameable.

### 13.1 Why it looked like more than it was

This section previously argued the extension was large, on two grounds. One held up and one did not.

**The selector really is a closed byte on the wire.** `db.AggFunc` is a `uint8` enum aliased straight
into the RPC layer and decoded as `AggFunc(r.u8())`. That part was right, and it is why §13.6 still
has a wire item in it.

**But the channel was already cut, by COUNT DISTINCT.** Its selector sits past `AggMax`, and three
behaviours follow from that alone: `anyFiltered` routes any request carrying it onto the extended
opcodes, so an older server refuses rather than silently answering a *different* aggregate;
`ColumnarAggregate`'s switch declines it through the default arm; and the materialized-view layer
cannot name it, because `ViewAggFunc` is a separate string enum admitting only count/sum/avg.
`AggUser` inherits all three by sitting past `AggMax` too. The honest size of the change was
therefore a registry, a reduction case, and a refusal — not a new mechanism. **A feature that looks
structural is worth re-costing against the last feature of its shape that shipped**; the previous
draft of this section had read the code and still over-estimated, because it reasoned from the enum
rather than from what the most recent addition to the enum had cost.

**The cliff is real, and the first draft of this section described the wrong one.** It said the
columnar path "does not read values at all: it computes the answer from a zone's precomputed
`NumStats`", and that a user-defined aggregate therefore could not plug in because the rows are never
visited. That is false, and it was repeated from the draft into the shipped doc comment before
anyone checked it. `NumStats` is the **output** of a columnar pass, not an input to it:
`schemaScanStatsMulti` walks a segment's blocks, rules whole blocks out by zone map and per-block
min/max, and then *reads the surviving column's values* into an accumulator.

There are three tiers, and only the middle one is what a built-in SUM actually gets:

| tier | what it reads | who uses it |
|---|---|---|
| index-resident | nothing — attributes a segment's postings | the archive's GROUP BY **count** only |
| columnar value pass | the argument as a contiguous column, block-pruned, unboxed | COUNT(attr), SUM, AVG, MIN, MAX |
| record scan | every matching record decoded, argument boxed per row | everything else, including a user-defined aggregate |

So the headline is: **a user-defined aggregate forfeits the columnar value pass**. What it loses is
the column layout, the block pruning and the absence of boxing — not the reading of values, which
both tiers do. SUM and MIN do not get the index-resident tier either, so that one is not part of the
gap between a built-in and a user-defined aggregate.

Getting this right matters because it changes what is buildable. "The rows are never visited" makes
the gap structural and closes the question; "the values are read from a column instead of from
decoded records" makes it an interface question, and nothing about `Accumulator` forecloses a
column-shaped accumulate riding the same pass. §13.6 carries that as work rather than as a
limitation. The row path, meanwhile, accumulates per group and defers the arithmetic to the ClassAd
library's own `Sum`/`Avg`/`Min`/`Max` at the end, and a user-defined aggregate plugs in there
cleanly; a test pins the columnar decline rather than leaving it to a `default:` arm nobody reads.

### 13.2 Four operations, and *merge* turned out to be load-bearing for an unexpected reason

The interface is init / accumulate / merge / finalize, as `Aggregate.NewAccumulator` and
`Accumulator.Add` / `Merge` / `Result`.

Merge was put in the interface for a parallelism that does not exist: the record-scan reduction is
strictly serial over one `iter.Seq`, so every accumulator it builds is folded by `Add` alone. This
section used to say so plainly, and the justification was that leaving merge out would bake the
serialism into the contract — the moment a per-segment reduction exists, an interface without merge
is single-threaded *by construction* in the one place the engine is not.

**The grouped columnar rung calls it, and not for that reason.** Two *storage* groups can render to
the same label — an integer `1` and a real `1.0` are distinct group values and one output row — so
the shaper folds them together before emitting, exactly as the built-in path folds their statistics.
Folding two groups' accumulators is `Merge`. The law it is held to, associative *and* commutative, is
what makes folding in storage-group order sound.

Worth recording as a shape rather than a detail: **a requirement justified by a parallelism that did
not exist turned out to be load-bearing for a reason that had nothing to do with parallelism.** Had
the interface shipped without merge, the grouped rung would have had to grow a second way to combine
two groups, or silently emit a duplicate row the reference does not.

It also stayed untested far longer than it looked. The ladder's shared fixture is all integers, so no
two groups ever collided there; deleting the `Merge` call outright left every test green until a
fixture with a mostly-integer column holding the occasional real was written for it.

The law it must satisfy is **associative and commutative**, not merely associative, because nothing
promises the order partial states are produced or combined in — zone and segment identity has
already produced one silent wrong-count bug in this engine. An aggregate whose merge is
order-sensitive would be correct in every test its author thought to write, because an author tests
the order their own code produces, and wrong in production. That is the worst failure mode
available, which is why the law got a checker rather than a sentence (§13.5).

The view layer's requirement is **strictly stronger** and remains unmet by design: a view maintained
by delta needs merge under *deletion*, not merge under union. It admits only COUNT/SUM/AVG and says
why — "MIN/MAX would need a rescan when the current extreme is removed". A user-defined aggregate is
query-only, and the type system enforces that rather than a check.

### 13.3 An explicit state type, from the built-ins' own shape

Worth recording because it inverts the expected direction. The built-in accumulator **retains every
argument value** for SUM/AVG/MIN/MAX and hands the whole slice to the library at the end. That is
deliberate: it makes type coercion (int64-exact sums, int/real promotion, boolean and undefined
handling, error propagation) match HTCondor's `sum()`/`avg()` *exactly* rather than being a
re-implementation of it.

The cost is that built-in aggregate state is O(group size), not O(1) — parity bought with memory. So
an aggregate with its own bounded state is **better behaved than the built-in it imitates**. That is
the argument for giving the interface a state of its own rather than modelling it on the built-in
accumulator, and against the obvious shortcut of handing an implementation the accumulated value
slice. `Accumulator` is therefore the implementation's own type, and the engine only ever hands a
`Merge` an accumulator from the same registration.

### 13.4 The four questions, answered

1. **Who may register one?** The host process, at start-up, by linking Go code into the server. The
   trust model question this previously raised — the admin-labelled trust the WASM loader needs —
   did not arise while nothing here was *loaded*: registering a Go aggregate requires the ability to
   link code into the process, which is already total trust, so a trust label would be ceremony on
   top of a decision already made. **That moment has now arrived** — an aggregate can be a WASM
   module (§13.10) — and the answer is the loader's existing one: trust is the admin's field, the
   module has no way to ask for it, and it relaxes the wall-clock backstop and nothing else.
2. **What is the wire representation?** Unresolved, and **refused rather than half-answered**. Every
   aggregate frame is a function selector plus an argument (plus a filter, on the extended opcodes);
   none has a field for a name. Sending `AggUser` over the existing frame would arrive as "the
   selector past MAX, argument such-and-such" without the one thing identifying which aggregate was
   meant, and the server would look up the *empty name*. So the client refuses locally, with its own
   sentinel, and the server treats such a frame as malformed — because a client built against this
   package will never produce one, and one that did is not asking for anything expressible.
3. **May one appear in a materialized view?** No, and the view layer's own enum already prevents it.
   Query-only is the stated starting point (§13.2).
4. **Does it see values or columns?** **Values**, and the reason is specific rather than
   conservative: the path a user-defined aggregate plugs into has already boxed them. The reduction
   evaluates each row's argument into a `classad.Value` before any aggregate sees it, so a
   batch-shaped accumulate would save nothing *there*. The path where not boxing matters is the
   columnar one — and that is exactly the path a user-defined aggregate cannot use at all. The
   question the vectorized WASM ABI faces therefore does not bind here, and the two do not need a
   shared answer after all.

### 13.5 The columnar rung, and the two promises opting into it makes

The pass that answers SUM differs from the record scan in two ways an aggregate can be sensitive to,
and no signature can check either. Implementing `ColumnAccumulator` is the declaration that neither
applies — which is why it is an opt-in interface rather than something the engine infers.

**Order.** The pass walks segments, then blocks, skipping blocks a zone map rules out. That is not
the order a record scan visits the same records in, and not insertion order. An aggregate whose
answer depends on the order it is fed gives a *different answer depending on which rung served the
query* — and which rung runs depends on the schema, the constraint and what has been sealed, so it
can change under a caller who changed nothing. Both answers look right. The reference's own
`min()`/`max()` cannot make this promise over a column holding a NaN, which is exactly why the
built-in path declines that case instead of answering it.

**What is offered.** The pass yields only the column's *numeric* values. A record whose argument is
absent, undefined, a string or an expression is never offered — where the record scan calls `Add`
for every row in the group, undefined included. An aggregate that counts what it was handed, or
treats undefined as a contribution, must not implement the interface; one that already skips
non-numbers, as SUM, AVG, MIN and MAX all do, loses nothing.

`CheckAggregate` tests both for any aggregate that opts in: `AddNum` must agree with `Add` over the
same numbers, and must give the same answer over them reversed and rotated. Neither check runs for
an ordinary `Accumulator`, which is not claiming either property.

The rung is held to the ladder's existing rule — every rung's answer equals the reference's for the
same request — by the test that already enforces it for every other rung, with the new one named
explicitly so that silently declining everything cannot pass as success.

### 13.6 Four findings from building it

**The laws cannot be exact for a floating-point aggregate, and that is not the implementation's
fault.** The obvious first thing anyone writes here is a variance — precisely because its state is
bounded where the built-in's is O(group size). Floating-point addition is not associative, so a
correct variance gives answers differing in the last bits depending on how the rows were divided
into partial states. A checker demanding exact equality would reject every correct implementation of
it while happily passing an integer aggregate that is genuinely broken. So the comparison is the
caller's (`CheckAggregateEqual`), and an aggregate needing slack has thereby *said* it needs slack,
in its own tests, where a reader can see how much and judge it. A tolerance built into the checker
would have applied silently to aggregates that should have been exact.

The same is quietly true of the **built-in** SUM over reals, which sums the retained values in
arrival order. It is order-dependent in the same last bits; it is simply serial today, so nothing has
noticed. Whatever introduces a parallel or per-segment reduction inherits that, and it is not a
user-defined-aggregate problem.

**Containment is per query, not per row — the opposite of the scalar rule.** A scalar UDF that panics
is turned into an ERROR *value*, and can be, because one record evaluating to ERROR is an ordinary
outcome that says nothing about the others. An aggregate has no such room: a group's answer is a
function of every row in it, so a state that stopped being updated part-way does not yield a worse
answer, it yields a **wrong one that is indistinguishable from a right one**. The query fails
instead. Per query also costs nothing per row, where a recovery around each `Add` would be a deferred
call on the hottest loop in the reduction.

**A struct's field ORDER was load-bearing, the comment said so, and I inserted above it anyway.**
Carrying the sink factory meant adding one field to `groupAccum`, and it went at the top. That
pushed `n`, `bktN`, `mAcc` and the bucket intervals along by eight bytes each — the fields ordered
so that the single-column bucketed memo hit, the shape a time series asks, reads one cache line.
`TestGroupAccumHotFieldOffsets` pins their byte offsets and failed immediately. The struct's own
comment explains the ordering, directly above the line the field was added to.

Two things worth keeping from it. The first is that **a layout invariant needs a test that fails,
because a comment does not stop anyone** — this one has one, it worked, and that is the only reason
the regression lasted minutes rather than until someone profiled a dashboard. The second is about
measurement: the grouped benchmark was run *before* the fix, so it compared a user-defined
aggregate against a **handicapped built-in**, and the parity it reported was not the parity it
looked like. It happened to survive re-measurement, which is luck rather than method. A benchmark
run between writing a change and testing it is measuring something that does not exist yet.

**A surviving mutation does not always mean delete the guard.** Cutting the checker's split points
down to the midpoint alone survived the whole suite. The previous time a mutation survived in this
work it proved a guard redundant and the guard went. Here the opposite was right, and the
discriminator is *whose* code the guard protects: that one guarded a path this package's own tests
could cover, so coverage was the proof it was unnecessary; this one guards implementations this
package will never see, so the test corpus is not a sample of the population it serves. The fix was
to write the bug the cuts exist for — an aggregate wrong only when one side of a merge holds exactly
one element, which is what special-casing a state of one and getting it wrong looks like — and the
mutation then died.

### 13.7 What is left

- **The wire.** A frame that can carry an aggregate's name, under its own opcode, with the
  `ErrExtendedAggregateUnsupported` precedent for a server too old to know it. Until then a
  user-defined aggregate runs against the `db` package in process.
- ~~**A parallel or per-segment reduction**~~ — **built, for the ungrouped pass; see §13.8.** It did
  make `Merge` load-bearing, and it did turn the built-in float SUM's arrival-order dependence from
  latent into live, both exactly as predicted here.
- **The statistics shortcut**, separately and much narrower: an aggregate that can declare itself a
  function of the `NumStats` a pass already computes (a range, a mean) could be answered from them
  without its own accumulate. Worth far less than the item above, and worth building only after
  something asks for it.
- ~~**A loadable aggregate**~~ — **built; see §13.10.** The trust question §13.4 deferred came due
  exactly as predicted, and was answered by the loader's existing label rather than by anything new.
- **Views**, if ever, and only behind merge-under-deletion.

---

### 13.8 Fanning the pass out, and what the measurement said instead

The pass walks segment windows, and a segment window is what a parallel `Query` already fans out
over: immutable bytes, lock-free reads, no cross-segment dependency. So the fan-out is the existing
one with a different consumer — work stolen a window at a time, one accumulator per worker, folded
on the calling goroutine once every worker has returned.

**The fold is the caller's, not the pass's**, through a `newSink`/`merge` pair, because the two
callers fold different things: `NumStats` merges field by field, and a user-defined aggregate merges
with its own `Merge`. Three promises make an unsynchronized accumulator safe, and they are worth
stating because they are what a reader has to check rather than infer: `newSink` is called once per
worker **on the calling goroutine** before any worker starts; each sink is fed by **exactly one**
goroutine; `merge` runs **on the calling goroutine** after every worker has returned, and not at all
if the pass declined. The serial path calls both the same way, so a caller has one path to get right
rather than two.

**`Merge`'s laws turned out to be exactly the fan-out's preconditions, which is not a coincidence but
is worth noticing.** `CheckAggregate` already enforces associativity, commutativity and identity
because §13.2 argued a parallel reduction would need them. Which worker draws which segment is a
race, so the fold order is not fixed between two runs of the same query — and that is precisely the
hypothesis those three laws discharge. The laws were written against an imagined caller and fit the
real one without amendment.

**Exactly one field moved, and the test says so.** `TestStatsAccumMergeMatchesOnePass` splits a value
list at every split point and compares the merged accumulator against one serial pass, field by
field. It failed the first time it ran, on `Sum` and on nothing else — float64 addition is not
associative, so a different grouping lands on different last bits. Everything else is exact and is
compared exactly: `IntSum` accumulates in `int64`, and `Min`/`Max` are comparisons rather than
accumulations, so no grouping can move them. The test states the float difference as a **bound** —
within a relative epsilon of the sum of the magnitudes, which is the error bound float summation
actually obeys — rather than widening the comparison until it passes. §13.6 predicted this field and
no other; it is pleasant to have the prediction land, and it would have been much easier to ship a
tolerance over the whole struct and never find out.

**A declining worker aborts the whole pass.** The alternative — drop that window, let the others
answer — returns an aggregate over a subset of the records as though it covered all of them, which
is the exact failure every rung of this ladder exists to avoid. The fold does not run either, so no
caller can read a partial accumulator by mistake.

#### What the measurement said that the design did not

Two things, neither of which was in the plan.

**The row fallback, not the columnar block, is where the time goes — and the fast path reports
success while taking it.** Instrumenting the pass per path gave **~12 ns/record through a columnar
block and ~206-315 ns/record through the row fallback**, a 17-26x gap. On a fixture built with 1 MiB
segments, *every* segment fell to the row fallback — `blocks=0` — because nothing had sealed, and the
`columnar-aggregate` rung answered, correctly and 15x slower than it looks, with nothing in the
result saying which path ran. The first scaling numbers off that fixture were nonsense for this
reason, and the only thing that caught it was counting what the pass actually did rather than
trusting the rung's name. A rung that can silently degrade needs an observable that says it did; this
one still does not have one, and that belongs on the list below.

**The threshold is not the `Query` threshold, and borrowing it would have been wrong in the
direction nobody checks.** The reasoning that set the initial value — the aggregate pass is cheaper
per record than a `Query`, so the same bytes are a shorter pass, so the fan-out should be gated
*lower* — is sound and gave the wrong answer, because what the fan-out has to amortize is a fixed
cost against *total work*, and a cheaper pass per record means a given byte count is **less** work to
win back, not more. Measured, the crossover sits far above where that reasoning put it:

| pass size | serial vs fanned out |
|---|---|
| 2 MB | 0.62x — fan-out loses |
| 4 MB | 0.73x — loses |
| 8 MB | 0.77x — loses |
| 16 MB | 1.05x — break-even |
| 32 MB | **2.80x — wins** |
| 64 MB | **2.35x — wins** |

The gate went to 32 MB, 128x the value the argument produced. The lesson is the same one §12's item 0
records: an argument that is quantitative in form is still not a measurement, and this one was wrong
by two orders of magnitude while reading as obvious.

**The gate is set where the win is decisive, not at the crossover**, and that choice is partly about
measurement hygiene rather than about performance. A fan-out that merely breaks even is not worth
the worker tokens it takes from concurrent queries, which draw from the same budget — so there is no
reason to chase the crossover. And a crossover is the kind of quantity a loaded machine invents: it
has to be re-measured per machine, where a 2x margin survives one. The numbers above were taken on a
box under load, which biases *against* the fan-out, so the threshold is conservative by construction.

A gate needs testing from BOTH sides, and the second side was found by the CI timeout rather than by
thinking about it. Every fan-out test asserts the fan-out *happened*, so all of them would pass with
the threshold deleted and every aggregate fanned out — a 25-40% regression no correctness test can
see. `TestASmallPassDoesNotFanOut` closes that.

The other side is subtler. Those tests originally cleared the real gate by building a fixture at its
scale, which under `-race` put the `db` module over its CI timeout — tens of megabytes per fixture,
seven of them, for data whose size is incidental to everything being tested. Lowering the gate for
the tests (`Options.AggMinBytes`) fixes the cost and introduces the hole: with every fan-out test on
an override, raising the DEFAULT to something nothing reaches would leave the whole suite green while
the fan-out never happened in production. So exactly one test pays for a real-scale fixture and
asserts a pass that size *does* fan out at the default. The two together bracket the constant —
one catches a default too low, the other a default too high — and a mutation of the constant in
either direction now dies.

That test skips under `-race`: the race detector has nothing to say about whether a gate constant
permits a fan-out, and building the fixture under it takes minutes.

#### What is left here

- ~~**The grouped pass.**~~ **Built; see §13.9.**
- **An observable for the degraded path**, per the finding above: a pass that answered entirely from
  the row fallback is 17-26x off its advertised cost and says nothing.
- **A worker budget shared with the scans.** The aggregate pass draws from the same `qsem`, so the
  two compete, which is intended; whether the per-query cap should differ between them has not been
  measured.

### 13.9 The grouped fold, and the one thing that is not a map union

The grouped pass fans out on the same terms as the ungrouped one. What differs is the state a worker
owns: an ungrouped worker needs an accumulator, where a grouped one needs an accumulator, a group
map, **its own string table**, and its own copy of the filter planes.

**The string table is the whole difficulty, and it is the kind that does not announce itself.** A
string group component's key holds a *query-local* id into the accumulator's `strVal`, assigned in
the order that accumulator happened to meet values. Two workers therefore disagree twice over: the
same owner is id 3 to one and id 17 to the other, and two different owners collide on one id. A fold
that unioned the maps by their stored keys would **split** one group across two ids and **fuse** two
groups that shared one — and what comes back is a plausible set of counts over plausible-looking
group labels. No assertion on the shape of the result catches it. So every string component is
resolved back through the source's table and re-interned into the destination's.

This is the same hazard as a process-local intern id read against the wrong table, one scope down.

**Nothing else is remapped, deliberately.** A bucketed component's stored raw is already its bucket's
edge, so the key is canonical. Re-entering it through the group-forming path would floor an
already-floored value — idempotent in exact arithmetic, and not a thing to ask of a float quotient
twice. Merging on the stored key avoids the question rather than reasoning about it.

**The filter planes are per-worker for a reason worth stating.** `groupFilters` looks like compiled,
read-only state and is three-quarters that, but `cand` is rebuilt per block, `idxs` per segment, and
`pass` is rewritten **per record**. Sharing one across workers does not corrupt a structure or trip
the race detector's view of anything a test asserts; it attributes one record's filter verdict to a
different record in a different group. The answer is a number, and it is wrong.

**The sink fold has to come from the caller.** The storage layer holds a `GroupSink`, which only
accepts values — it cannot fold two of them. So a caller supplying `newSink` supplies
`MergeGroupSink` too, and for a user-defined aggregate that is its own `Merge`, column by column.
`Merge` now has three callers: group-label collision folding, the ungrouped fan-out, and this.

**What the tests are built around**, since the failure mode is a plausible answer rather than an
error: a fixture with 37 distinct string owners interleaved so every worker meets a different subset
in a different order, and an exactly-known count per owner. The test asserts the group count, every
group's value, that no owner appears twice, and that the per-group counts sum to the record count —
the last two being what a split and a fusion respectively look like from outside.

**A test that was flaky because its premise was false, which is worth more than the test.** The
decline test here first used §13.8's technique: store an expression-valued cell, which the pass
cannot read, and assert it declines. It passed in isolation and failed about one run in four — *by
reporting a correct answer*. The grouped path has a scoped tier that **evaluates** such a cell: 10
declines in 12 runs over an identical fixture, every serving run agreeing with the scan. The fixture
was not provoking the condition under test, it was racing a tier choice. The ungrouped pass has no
such tier, which is the whole reason the technique is sound one section up, and nothing said so.

Two theories were wrong on the way to that and are recorded so they are not re-derived: a constant
expression is **not** folded by the encoder (`1 + 1` is stored as `(1 + 1)`), and the parallel path
is **not** failing to propagate declines. What settled it was catching the serving case and
comparing it against the scan oracle — the check that should have come first, since "is the answer
wrong, or is my expectation wrong" is the only question that distinguishes a bug from a bad test.

The decline is now injected through a test-only hook. What is under test is the fan-out's handling
of a decline, not the storage condition that provokes one, and injecting it makes the distinction
explicit instead of relying on a fixture to hold a tier choice still.

---

### 13.10 A loadable aggregate: WASM, and where the state has to live

`wasmudf` could already supply a user-defined *function*. It can now supply a user-defined
*aggregate*: `Loader.LoadAggregate` compiles a module exporting init / fold / merge / result under
its own ABI version, `UDAF.Aggregate()` hands it back as a `db.Aggregate`, and
`wasmudf.RegisterAggregate` is the one-call form. The four operations of §13.2 are the four exports,
which is pleasant but not the interesting part.

**The interesting part is that the obvious representation does not work, and the reason is a
lifetime rather than a cost.** A guest would naturally allocate an accumulator in its own memory and
hand the host an opaque *handle*. That is the fast design — nothing crosses the boundary per fold —
and it is what anyone writes first. It is unimplementable here. A handle is meaningful only inside
the instance that minted it, so an accumulator holding one **pins that instance for its whole life**;
`Accumulator` is Add/Merge/Result with no close, so nothing tells the host when one is finished; and
there is no moment that could be *inferred* either, because **when the columnar pass declines, every
worker's accumulator is dropped with neither Merge nor Result ever called** — §13.8's abort rule,
arriving as a memory-management problem two sections later. The guest memory could then be reclaimed
only by a finalizer, and the instances it pinned would be unavailable to other queries until the
collector got round to them.

So the state is **bytes the host owns**: fold and merge are pure functions of byte ranges, instances
are borrowed per call exactly as the scalar path borrows them, an accumulator is an ordinary Go
value, and the host can *cap* the state, which it cannot do for memory behind a handle. What it
costs is a copy in and out per call, which is why a fold takes a **batch**. Measured on an M2 Pro,
one column value through the guest costs 1657 ns at a batch of 1, 51 ns at 256 and 44–57 ns at 1024
— so the batch is worth about 30x and the default is set at the knee rather than at the end.

**Two findings worth keeping.**

*The interruptibility tax changes shape between a function and an aggregate.* wazero's termination
check sits at every loop **back-edge**, and §2's measurement of it (~340 ns per *call*) was taken
against a scalar guest, which crosses one back-edge per call. An aggregate's fold crosses one per
**value**. The same module labelled trusted folds a value in 18 ns against 57 ns untrusted: roughly
**two thirds of the per-value cost is the ability to stop the guest**, where for a function it was a
fixed per-call fee. Nothing about the ABI explains the number, and nobody would have predicted it
from §2's figure.

*The columnar opt-in is the one thing the guest gets to declare, and it is not a capability.*
`db.ColumnAccumulator` is Go's way of making §13.5's two promises; a WASM guest makes them by
exporting an optional `classad_udaf_fold_num` with fold's signature. The loader reads the export from
the **compiled module**, like the vector entry point, and the accumulator it then builds is a
*different Go type* — because the engine decides with a type assertion, and a single type carrying a
flag would be asserted successfully by every aggregate and the promise would be unenforceable. This
is deliberately *not* the trust label: it is a claim about the guest's own arithmetic, and a guest
that declares it falsely computes a wrong aggregate exactly as a guest that adds wrongly does.

**One small thing the engine does that this made visible.** `ColumnarUserAggregate` builds an
accumulator to decide whether the aggregate opted in and keeps it as worker zero, because
constructing one may have side effects. A WASM accumulator has that property more strongly — it
could own guest memory — but with the state in the host the identity is read from the guest *once,
at load*, and constructing one is a slice copy with no side effect at all. The engine's care is
still right for the aggregates it cannot see; it simply does not bite here. What *is* visible is the
other arm: when the assertion **fails**, that accumulator is discarded, so a scan-served query builds
two and the accumulator count cannot be used to tell the rungs apart. The merge count can.

---

## 14. The vector script executor, specified

§12 puts the fault model, predication and the element-step budget first, in that order. They are one
design and not three, because the fault mask is part of the predication state and the budget is what
prices the two control-flow lowerings against each other. This section is that design, at the level
of detail someone could build from. Writing it out turned up a **mistake in §3.1**, recorded in
§14.5.

### 14.1 The state one vector script execution carries

| | What | Note |
|---|---|---|
| `regs` | the register file: one `*Vec` per register | `VecScratch` generalized (§6.7, D13); lazily allocated, released per block |
| `live` | **one** plane, not a `(hi,lo)` pair | the records still executing |
| mask stack | the enclosing `live` masks | depth is static and computed at compile time (§2.8), so it cannot overflow |
| `faulted` | one plane, **monotone** | accumulated, never cleared |
| `faultSites` | per site hit: instruction, class, count, first record | §2.2's report; per-site, not per-record |
| `steps` | the charged-step counter | §14.5 |

*(Corrected while building: the table first said `live` was a `(hi,lo)` pair, by analogy with a
value's mask form. It is not. "Executing" is a boolean, where a value is three-valued, so `live` is
one plane and so is `faulted`. `Vec.CountTrue` already took a single-plane live mask, so the
convention was in the tree before this said otherwise.)*

**`live` and `faulted` are not two views of one thing, and conflating them is the bug this layout
exists to prevent.** `live` is pushed and popped at region boundaries; `faulted` only ever grows.
And faulting record *i* must clear its bit from **every mask on the stack**, not just the top one —
clearing only the top leaves the record dead inside the region and alive again at the reconvergence
point, which is both wrong and plausible-looking. A fault is "this record is done for the rest of the
script" (§2.2), and that sentence has to be true of the whole stack.

**But that rule is currently unobservable, and knowing why matters more than the rule.** Because a
faulted record's answer is overwritten with ERROR at the end whatever happened in between, excluding
a faulted record from an arm mask changes no result: it could take both arms, or the wrong one, and
still answer ERROR. Three separate mutations of exactly this — don't exclude faults from the then
mask, from the else mask, or from the enclosing masks — survive the whole test suite, and no test
written against the executor's output can catch them.

That is not an argument for dropping them. It locates where predication's correctness actually
lives: **in the fault plane, not in arm-mask hygiene.** The masks are about not doing work for
records that are finished. They become load-bearing the moment anything reads `live` for something
other than deciding a store — an early exit when no record is live, or compaction — which is exactly
§14.3's condition for predication paying for itself at all. So the rules are kept, and the fact that
nothing tests them is written next to them rather than discovered later.

**That condition has since arrived, from an unexpected direction.** Making the charge exact required
narrowing `live` around the three constructs that evaluate every path — Elvis, the conditional and
the short-circuit — and the executor now reads the narrowed mask to decide whether a path is taken
by *nobody*, in which case it jumps over it. So `live` is read for something other than a store
today, and the arm-mask rules above are closer to load-bearing than when this was written. They are
still not *tested*, because the constructs that skip are expression-level and cannot fault; a
statement-level early exit is what would finally make them so.

### 14.2 The one new kernel, which already half exists

§2.3 calls masked assignment "the one genuinely new runtime primitive". It is closer than that
suggests. The existing join blend selects per record between **two freshly computed vectors**
(`collections/vm/vecexec.go:443`); a masked store selects per record between a computed vector and
**the destination register's prior contents**. Same operation, different second operand. So this is a
generalization of `blend`, not a new kernel beside it — and the two should share one implementation,
because a selection written twice is a selection that will diverge on the `Const` and dictionary
cases.

One wrinkle that belongs in the design and not in the discovery: a masked store **forces its
destination out of the forms that describe the whole vector at once**. A register held as `Const`
says one thing about every record and one held as `Raw` is a column at a single stored width, so
neither can absorb a value that differs per lane; both are expanded. §6.5 makes form part of a
register's type precisely so that conversion is an instruction rather than a surprise, and a masked
store is the place a silent materialization would otherwise appear. The exception worth
special-casing is a `Const` source equal to the destination's existing constant, which is a no-op.

**Correction, from building it: a dictionary is not one of those forms, and the first draft of this
section was wrong to lump it in.** "A masked store forces its destination to data form" sounds right
and costs a string per record. A dictionary describes a vector's codes *individually*, so a
destination can keep its own codes while the store writes other values into other lanes — a mixed
vector is a shape the executor already reads, and column `E` of the dictionary corpus is one. What
genuinely cannot survive is a code from a **different** dictionary, because two dictionaries number
their entries independently; such a code is resolved to its string as it lands. An unbound
destination adopts the source's dictionary instead.

The general rule, which §14.1's finding above and the blend bug in §11.4 are the other two instances
of: **resolution is the correctness mechanism, and carrying a dictionary is the optimization.** A
selection that resolves everything is always right and always slow; one that carries a dictionary it
cannot justify is fast and wrong. Every place that moves elements between vectors has to answer that
question, and there are now three of them — `blend`, the masked store, and `CopyElem`'s callers in
the storage layer.

### 14.3 Predication does not save work; predication *plus* something else does

The conclusion that should govern the implementation order, and it is not the intuitive one.

A masked instruction still touches every lane: the mask selects what is *kept*, not what is
*computed*. So, counting real work over a batch of width *n*:

| Lowering | Cost of a two-armed region | Wins when |
|---|---|---|
| **Blend** (speculate both arms, select at the join) | both arms at full *n*, no bookkeeping | always, among these two |
| **Predicate** (mask each arm) | both arms at full *n*, **plus** mask push/pop and a masked store per assignment | never, on its own |
| Predicate + **empty-mask early exit** (§6.8.11) | only the arms whose mask is non-empty, at full *n*, plus one popcount per 64 records (`collections/vm/vecexec.go:829`) | a whole block goes one way — common on clustered or sorted data |
| Predicate + **compaction** (§6.4) | each arm at `popcount(live)`, plus a gather and a scatter at *n* | selectivity is low **and** the region is long enough to amortize the gather |

So predication is *strictly worse than blending* until it is paired with early exit or compaction.
That is the answer to the seam S2 opened: the two lowerings are not two philosophies, they are two
points on one cost curve whose crossover is a function of **selectivity and region length** — the same
two quantities §6.4's threshold already turns on (`collections/colvec.go:57-64`, fired at `:463`).
The crossover is therefore *measurable*, with the §7.4 selectivity sweep, and the optimizer's choice
is a cost-model decision rather than a taste one.

Two corollaries worth having in writing:

- **For expressions, blending is right and will stay right.** The region is one or two instructions, so
  there is nothing to amortize a gather over. The crossover is reached only by statement regions, which
  is why blending could ship for `?:` and `ifThenElse` without any of this machinery.
- **Build the early exit before compaction.** It is a popcount and a jump, it is what `while` needs
  anyway (§2.3), and it may move the crossover far enough that compaction's threshold question (open
  question 2) stops mattering for control flow and stays confined to scans.

### 14.4 When speculation is not merely expensive but *wrong*

A region may be blended only if it is **bounded**, cannot **mutate**, and cannot **fault**.

- *Bounded* rules out a `while` body, which has no static bound. Nothing recovers this; loops are
  predicated.
- *Cannot mutate* is free today, because §2.3 declines mutation in the vector context outright. It
  becomes load-bearing the moment that changes, so it should be checked by the compiler now rather
  than assumed.
- *Cannot fault* is the subtle one, and it is where §14.1's monotone `faulted` mask bites. If both
  arms are evaluated and arm A faults record *i* that actually took arm B, that fault must not be
  recorded — but `faulted` is monotone *by design*, so there is nowhere to put a fault that may need
  taking back. **Rollback is the wrong answer**: it reintroduces exactly the ordering dependence the
  monotone mask exists to remove. The right answer is that a speculated region must be *provably*
  fault-free.

Which gives §6.8 item 13 — the definedness analysis — a second and larger job than the one it was
listed for. It was justified as a kernel-selection pass (prove a subexpression is two-valued, emit the
one-instruction AND instead of `planeAnd`). It is also **the analysis that licenses speculation**, and
therefore the pass that decides whether a region gets the cheap lowering at all. That is a much
stronger reason to build it than the one §6.8 gives, and it should move up that list.

At the expression layer the obligation is discharged for nothing: expressions are total (§2.1), so
they cannot fault. That is the whole reason blending shipped first.

### 14.5 Charged steps, and a correction to §3.1

§3.1 claims the element-step count is "the same number whether a script is executed scalar or vector,
which makes it an oracle-friendly quantity" (§7.3 then uses it as one of the four things scalar and
vector execution must agree on elementwise). **With predication that claim is false**, and the reason
is §14.3: a predicated instruction touches dead lanes, while scalar execution — where the mask is
uniform, so early exit always applies — skips them. Charge real work and the two paths disagree;
charge what the two paths have in common and the number no longer tracks real work.

These are two different quantities and the draft conflated them. Resolution:

- **Charged steps** — the budget, and the O3 comparison quantity. A predicated instruction is charged
  `popcount(live)`, not *n*. Batch-size-invariant by construction, so scalar execution of record *i*
  charges exactly what vector execution charges lane *i*, and O3 can compare them elementwise.
- **Real work** — a benchmark's business, not the budget's. It is the quantity §14.3's table is about,
  and it is what the optimizer minimizes.

**Three things this section did not say, all settled by building it.**

*Which instructions are charged at all.* Not every one: **a step is a value operation** — a literal,
an attribute load, an operator, a logical combine, a member test, a call, a delegated subtree — and
not a jump, a short-circuit test, a move, a local load or store, or a nop. The line is forced rather
than chosen, because the three executors span **two instruction sets**: the stack interpreter and the
vector executor share one, the register executor has its own. Counting every instruction makes them
disagree by construction, since the register form spends a move on a join and on every local read
where the stack form leaves a value in place, and neither is doing more work than the other. Counting
value operations makes the lowering 1:1, so a record's charge is a property of the expression rather
than of the form it was lowered to — which is the whole point of having the quantity. Checked over
every corpus in the package before anything was built on it: 17577 record-expression pairs, zero
disagreements.

That choice has a termination obligation, and it is discharged against the **compiler** rather than
the interpreter: a loop whose condition and body contained no value operation would never be billed
and so would never stop, and it cannot exist because every back edge passes through a condition
expression and the smallest expression is a literal.

*Where the accounting happens.* **Not in the dispatch loop.** Testing the opcode, accumulating the
charge and comparing it to the budget cost **11% of a string-comparison scan together**, where each
one alone cost between 1% and 4%. The superlinearity is the whole signal — it says the cost is code
layout in a hot switch rather than the arithmetic, and the answer to that is to remove the work, not
to shave it. The charge for a contiguous run of instructions is a static property, so it is read from
a prefix sum built once per program and billed only where a run ends: a jump, a region boundary, the
end. The dispatch loop does no accounting at all, and the regression goes to a median of +0.45%.

*Where the accounting is wrong when nobody looks.* The charge is settled where a run of instructions
ENDS, and every such point has to be found. Two were missed — the two arms of a statement-level `If`
— so an arm was billed at whatever live count was last set. No test noticed, because the charge law
ran over expressions and an `If` is a statement; extending the law to statements, which loops forced,
found it immediately. The lesson is about the law rather than the bug: **a law checked over one kind
of input says nothing about the other kind**, and the charge is exactly the sort of quantity whose
coverage gap is invisible because the answers stay right.

The general form of the cost finding is worth keeping too: **a measurement whose parts are each small
and whose sum is not is not telling you about the parts.** Three separate 1-4% costs that compose to 11% are one effect, and
optimizing any of the three individually would have found nothing.

The thing to notice before accepting this: charged steps no longer bound wall time tightly, because
dead-lane work is unbilled. The slack is bounded by the batch width — at most 8192
(`collections/colblock.go:98`) — which is a known constant, and the budget's job is **termination**,
not fine cost control. A factor-of-width slack is acceptable for termination and unacceptable for
costing, which is exactly why the two quantities have to be named separately rather than reconciled.

### 14.6 Build order, and what each step is proved by

- **D2a — register file, `live` mask, masked store, `if`/`else` only.** No loops, no new faults. Proved
  by O3 at every batch size including 1 and a partial final batch. This is the step that shows the
  register model survives contact with the vector path; everything after it is additive.
- **D2b — the fault mask, the site table, and the report.** Proved by §7.5's fault-locality law, which
  is the one a careless mask bug breaks immediately, plus a test that a fault clears the record from
  every enclosing mask (§14.1).
- **D2c — `while`, per-record trip limits, and the empty-mask early exit**, which `while` needs anyway.
  Proved by O3 on scripts whose records leave the loop at different iterations, and by §7.5's budget
  monotonicity.
- **Then measure §14.3's crossover**, before building compaction for control flow. If the early exit
  moves it far enough, compaction stays a scan optimization and the control-flow path never needs it —
  which would be the cheapest possible outcome and is not the one the draft assumed.

### 14.7 Today's vector kernels are destructive in **both** operands, which constrains D2a and CSE

Checking open question 1 — does `ColumnSource.LoadColumn` promise per-batch purity? — turned up
something larger than the question. The answer to the question is yes:
`blockVecSource.LoadColumn` reads a fixed block through a block cache, writes only `dst`, and is
deterministic and idempotent for a given `(block, name, scope)` (`collections/colvec.go:105-131`).
Purity holds and can be written into the interface's contract.

**It is not the binding constraint.** The vector kernels do not compute into a destination; they
**overwrite their left operand, and convert their right operand's representation in place**:

```go
func logicalVec(op string, l, r *Vec) bool {
    l.toMask()
    r.toMask()                                     // <- mutates r
    planeAnd(l.Hi, l.Lo, r.Hi, r.Lo, l.Hi, l.Lo)   // <- result into l
```
— `collections/vm/vecexec.go:1488-1497`; `arithVec` does the same with `ensureInts`/`toData`
(`:604-608`), `unopVec` and `strListVec` replace their single operand
(`:744`, `collections/vm/strlist.go:128`), and `memberVec` writes `s.top()`
(`collections/vm/member.go:340`).

Two consequences, and the second is a correctness obligation rather than a performance note.

**1. A register-form vector executor cannot map `Dst = op(A, B)` onto these kernels as written.** The
register form's whole shape is a separate destination (`collections/vm/regir.go:127-137`), and these
kernels have none. D2a therefore has to choose, per kernel, between copying an operand to the
destination first (a memcpy at batch width) and keeping the stack machine's in-place discipline
behind a register-level ownership rule — the same choice the allocator makes when it coalesces a
result into a dying operand's register (§5.3). The right answer is probably "coalesce when the
operand is dead here, copy when it is not", which is standard, but it has to be *decided* rather than
discovered: a kernel called with a live operand silently corrupts it, and the corruption is a wrong
value and not a crash.

**2. `r.toMask()` is lossy, so CSE on a load needs more than purity.** A data vector of numbers
converts to a mask by ClassAd operand truthiness — a nonzero number becomes TRUE — so a vector that
has been through `toMask` no longer holds its numbers. In `x > 1 && x`, if the two reads of `x` were
CSE'd to one vector, `logicalVec`'s `r.toMask()` would clobber the operand the comparison still
needed. Today this cannot happen because every `OpLoadRef` pushes a fresh vector, which is precisely
the cost CSE wants to remove.

So §6.6's CSE on `OpLoadRef` needs **either** a copy at the second use **or** an ownership analysis
that shares only where the sharer is the last consumer. The copy is still a win and should be the
first version: a load is a *decompression* — roughly 78% of mutable read CPU is zstd — while a copy
is a memcpy at batch width, so even an unconditional copy at every reuse buys most of the prize. The
ownership analysis is the optimization *of* CSE, not its precondition.

**What to change in the tree now, independent of any of this:** write the purity contract into
`ColumnSource`'s doc comment (`collections/vm/vecexec.go:271-278`), which is what open question 1
asked for, and write the destructiveness into each kernel's. The kernels' behaviour is currently
discoverable only by reading their bodies, and it is the kind of contract that a future caller
violates once and silently.

**Since written, the first caller to hit consequence 1 chose the copy, and it is cheap.** Serving
`OpLoadLocal` is exactly the case this section describes: a binding is live across its reads, so a
read that handed the kernel the binding's own vector would corrupt it, and `t + t` would answer `4t`
rather than `2t`. `loadLocal` copies, and `copyVec` copies the *form* rather than normalizing one —
a mask as two bitplanes, a `Const` as a single element, the string payload only when some element is
actually a string. Measured at 8192 records, that copy is ~3 ns/element against the equivalent
inlined expression, against a 1.9x win where the binding is read twice. So the prediction above
holds in the one case now built: "copy when the operand is live" is affordable, and the ownership
rule that would avoid the copy is an optimization rather than a precondition.

That is evidence for D2a's default, not a proof of it. The binding case is the *easy* one — a local
is live by definition, so there was no coalescing decision to get wrong. The case that still has to
be decided rather than discovered is the ordinary `Dst = op(A, B)` where `A` is dying: that is where
a wrong answer is silent.

---

# Writing the ad

Everything the language does today derives a value. `result` is the one output, the subject ad is
read-only, and the scalar and vector engines agree because neither can change anything. A write
turns it into a language that transforms a record, which is a different thing with a different set
of guarantees — and most of the cost below is in the guarantees, not in the opcode.

## The fork that decides the rest

**Is a script that writes allowed where a constraint is evaluated?**

A constraint runs per record inside a scan: potentially over thousands of records, potentially in
parallel, potentially against a mirror of someone else's data. A `*ClassAd` is explicitly not safe
to share across goroutines, so a mutating constraint forces exclusive ownership of each record's ad
for the length of its evaluation, and a scan that mutates what it is scanning has no defined
meaning at all.

The answer that keeps everything else simple is **no**: a write is legal only in a transform entry
point, which takes one ad it owns, and a constraint remains a pure function of a record. Then the
scan paths need no new reasoning — they need one refusal, which they can make at compile time.

Deciding otherwise is not fatal, but it makes every item below harder, and it should be decided
first rather than discovered.

## Form

```
MY.RequestMemory = RequestMemory * 2
```

The left side names a scope explicitly, because a bare name already means a local and that rule is
settled. `MY.` is the subject ad. `TARGET.` is someone else's ad in a matchmaking context and is
refused — a script may read it and may not change it.

**Store the value, not the expression.** A ClassAd attribute can hold either, and the unevaluated
form is the more powerful one: it is how an attribute stays a rule rather than a number. It is also
where cycles come from — storing an expression that mentions the attribute it is stored in, or two
that mention each other, is a construction-time cycle the reader meets later and somewhere else. A
value-storing write cannot do that. The deferred form is worth having and is worth having second.

## What it costs

**1. Reads stop being order-independent.** `MY.X = 1` followed by a read of `X` has to see 1, so a
reference load is no longer a pure function of the ad for the length of a run. Every optimisation
that treats `OpLoadRef` as hoistable or common-subexpression-eliminable becomes wrong in the
presence of a write. The cheap answer is a barrier: a write is a scheduling fence for reference
loads, conservatively for all attributes rather than just the one written. That gives up some
optimisation in scripts that write and none in scripts that do not, which is the right trade for a
first version.

This is the item that is easy to miss, because nothing fails loudly. The wrong answer is a stale
read, which looks like a plausible result.

**2. The purity gate needs a fourth kind of rule.** A registered script function must not reach the
ad. `checkPure` refuses a non-empty read set, a scoped reference, an alias load and a delegated
node — all of them *reads*. A write is none of those, so without a new rule the gate admits a
mutating function, which would then mutate whatever ad an expression happened to be evaluated
against. It needs its own rule and its own test.

**3. The vector executor must decline.** A batch has columns, not records with identity; there is no
ad to write. This is the same shape as the existing loop-jump decline: a flag on the program,
checked before execution, with a test proving the decline is attributable to the write.

**4. The read set must not grow.** A written attribute is not a column to scan, and a planner told
otherwise looks for something that is not there. A write contributes whatever its right-hand side
*reads*, and contributes the written name to nothing.

**5. Failure has to be a value, not a fault.** Writing UNDEFINED or ERROR stores UNDEFINED or ERROR.
They are values in this language everywhere else, and a write that faulted on them would be a second
rule for no gain. Writing an attribute that does not exist creates it.

## Scope, in order

1. `MY.Attr = <expr>`, value-storing, top-level attribute of the subject ad. One opcode, the write
   barrier, the purity rule, the vector decline.
2. `del MY.Attr`.
3. The deferred form that stores an expression, with whatever cycle rule that needs.
4. Nested and subscripted targets — `MY.A.B`, `MY.L[0]` — which need a path expression on the left
   and are a larger change than the other three together.

Items 3 and 4 are the ones to leave out of a first version. They are not refinements of item 1; each
is its own design.

## What this does not settle

Whether a transform's output is the mutated ad, a copy, or a record of the changes made. That
question belongs to whatever calls the transform, and nothing above depends on the answer.
