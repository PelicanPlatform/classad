package classad

import (
	"fmt"
	"math"
	"strings"
	"sync/atomic"
	"unsafe"

	"github.com/PelicanPlatform/classad/ast"
	"github.com/PelicanPlatform/classad/parser"
)

// ValueType represents the type of a ClassAd value.
type ValueType int

const (
	// UndefinedValue represents an undefined value
	UndefinedValue ValueType = iota
	// ErrorValue represents an error value
	ErrorValue
	// BooleanValue represents a boolean value
	BooleanValue
	// IntegerValue represents an integer value
	IntegerValue
	// RealValue represents a real (float) value
	RealValue
	// StringValue represents a string value
	StringValue
	// ListValue represents a list value
	ListValue
	// ClassAdValue represents a nested ClassAd value
	ClassAdValue
)

// Value represents the result of evaluating a ClassAd expression.
//
// A Value is copied by value constantly -- on every bytecode stack push/pop and
// every operator call -- so it is kept small: the list payload (which is nine
// words and only used by list values) lives out-of-line behind the payload
// pointer, leaving a Value that is a scalar/string/classad in one compact struct.
//
// The struct is four words laid out as a tagged union. Every payload a Value can
// carry is squeezed into two slots, and the slots are shared only ever
// pointer-with-pointer or scalar-with-scalar, never across the two:
//
//   - intVal is the non-pointer slot, shared by every scalar payload.
//   - strVal's DATA POINTER is the pointer slot, shared by the string's bytes,
//     the *ClassAd of a ClassAdValue and the *listData of a ListValue.
//
// Never crossing is not stylistic: Go's garbage collector decides which words of
// a value to scan from the STATIC type of the field, so a word that is sometimes
// a pointer and sometimes an integer is unrepresentable -- scanned, an integer is
// followed as a pointer; unscanned, a live object is freed. No amount of unsafe
// changes this, because the pointer map is baked into the type descriptor at
// compile time. strVal's data word is a pointer word in every layout it takes
// here, so the collector's view of a Value is correct whatever the tag says.
//
// Four words is the floor for a Value that keeps strVal a real Go string, which
// is what preserves the property a core value type should not give up: two
// separately built "alice" values still compare equal, and a Value still works as
// a map key. The alternative -- splitting the string into a raw {data pointer,
// length} pair across the two slots -- reaches three words and is equally
// GC-legal, but it makes string values compare by ADDRESS instead of by
// characters, a silent change that the whole test suite passes straight through.
// Eight more bytes are not worth that. See payload for how the aliasing keeps
// ad and list equality working anyway.
type Value struct {
	valueType ValueType
	// intVal holds an integer value, a boolean (0 or 1), and -- for a RealValue --
	// the IEEE-754 bits of the float64 (see real()/NewRealValue). Folding all three
	// scalar payloads here keeps Value one word smaller than a separate bool/real
	// field would, and the bits round-trip exactly (NaN/Inf/-0 included).
	//
	// For a ClassAdValue or a ListValue it holds the payload's ADDRESS as a plain
	// integer, which is what keeps those two comparing by pointer identity; see
	// payload. It is zero for every other type. A string value leaves it zero too;
	// see the prefix discussion on NewStringValue for what was measured for that
	// slot.
	intVal int64
	// strVal is a string value's characters, and for a ClassAdValue or a ListValue
	// it is a ZERO-LENGTH string whose data pointer is the *ClassAd or *listData
	// (see payload, classAd() and list()). Those three are mutually exclusive
	// -- a Value is one type, and valueType says which -- so a separate payload
	// pointer field was a word that every Value paid for and no Value used twice,
	// plus a third pointer word for the GC to scan on every Value it walked.
	strVal string
}

// payload packs an out-of-line payload pointer into the two fields a ClassAdValue
// or a ListValue carries it in, so that neither needs a field of its own. It is
// the only place that builds one, and both halves are required.
//
// strVal IS THE POINTER. It is the reference the garbage collector traces and the
// one classAd() and list() read back, and its length MUST be zero. That is not a
// free choice: any nonzero length makes Go's string equality run memequal over the
// pointed-at object's raw memory, so two unrelated ads would compare by their
// bytes, and a length exceeding the object reads out of bounds outright.
//
// INTVAL IS THE SAME ADDRESS AGAIN, as an integer, and it is there for `==`. A
// zero-length string compares equal to every other zero-length string on the
// length alone, Go never looking at the data pointers, so strVal on its own would
// make ALL ad values equal to each other and all list values equal to each other.
// Comparing the integer copy instead is what restores the pointer identity the
// pre-shrink layout had, where the payload was a *ClassAd field compared
// bitwise: two Values hold one ad exactly when they were built from one pointer.
//
// Holding an address as an integer is safe HERE because of two things, and only
// because of both. It is never converted back to a pointer or dereferenced --
// classAd() and list() read strVal, never this -- so it is not a pointer by any
// definition the runtime enforces, and it keeps nothing alive that strVal does
// not already keep alive. And it cannot go stale, because the only Go object that
// ever moves is one on a stack, and neither payload is ever on a stack: a
// &listData literal escapes outright, and a ClassAd whose address reaches
// NewClassAdValue is moved to the heap by the same analysis, which
// TestPayloadEscapesToTheHeap holds to. A heap object's address is fixed for its
// lifetime, so the integer and the pointer can never disagree.
//
// unsafe.String with a zero length keeps the pointer rather than canonicalizing
// to "" -- the standard library documents the data pointer of an empty string as
// unspecified, so TestZeroLengthAliasRoundTrip asserts the round trip and will
// fail loudly on a Go release that changes it, rather than silently handing back
// a nil ad.
func payload(p unsafe.Pointer) (int64, string) {
	return int64(uintptr(p)), unsafe.String((*byte)(p), 0)
}

// classAd reinterprets strVal's data pointer as the *ClassAd it holds. Valid only
// when valueType == ClassAdValue.
func (v Value) classAd() *ClassAd {
	return (*ClassAd)(unsafe.Pointer(unsafe.StringData(v.strVal)))
}

// list reinterprets strVal's data pointer as the *listData it holds. Valid only
// when valueType == ListValue, where it is always non-nil.
func (v Value) list() *listData {
	return (*listData)(unsafe.Pointer(unsafe.StringData(v.strVal)))
}

// listData is a list value's payload, stored out-of-line to keep Value small. It
// is immutable once constructed (materialization allocates a fresh []Value rather
// than mutating), so copies of a list Value may safely share one *listData.
//
// exprs / scope make a list value from a literal lazy: they hold the source
// element expressions and the scope to evaluate them in, rather than pre-evaluated
// values, mirroring the reference engine (a list value is its unevaluated
// ExprList). Elements are evaluated on demand by ListValue(). This lets
// string()/strcat()/etc. unparse the source expressions exactly (string({1, 1+1})
// is "{ 1,1 + 1 }"), and a self-referential list (A0 = {{A0}}) is a list value
// rather than a construction-time cycle error. Lists built programmatically by
// functions leave exprs nil and use the eager vals instead.
//
// depth records the evaluator recursion depth at which a lazy list value was
// created. Materializing the list's elements (ListValue/String/subscript) resumes
// depth accounting from here, so a value that is cyclic only through list
// materialization (A = {A}) -- where each materialization step would otherwise
// start a fresh evaluator at depth 0 -- still hits maxEvalDepth and resolves to
// error instead of overflowing the goroutine stack.
//
// bind records the TARGET binding in force when a lazy list value was created, so
// elements materialized after that evaluation returned still resolve TARGET as they
// would have during it.
type listData struct {
	vals  []Value
	exprs []ast.Expr
	scope *ClassAd
	depth int
	bind  *targetBinding
	// footprint caches Value.Footprint plus one; zero means not yet computed. It is the one field
	// written after construction, atomically, and it is a pure function of the fields above.
	footprint atomic.Int64
	// lazyInside caches whether a lazy list is anywhere in this one: 0 unknown, 1 none, 2 some
	// (see captured). Written after construction, atomically, like footprint.
	lazyInside atomic.Int32
}

// NewUndefinedValue creates an undefined value.
func NewUndefinedValue() Value {
	countValue()
	return Value{valueType: UndefinedValue}
}

// NewErrorValue creates an error value.
func NewErrorValue() Value {
	countValue()
	return Value{valueType: ErrorValue}
}

// NewBoolValue creates a boolean value.
func NewBoolValue(b bool) Value {
	countValue()
	var i int64
	if b {
		i = 1
	}
	return Value{valueType: BooleanValue, intVal: i}
}

// NewIntValue creates an integer value.
func NewIntValue(i int64) Value {
	countValue()
	return Value{valueType: IntegerValue, intVal: i}
}

// NewRealValue creates a real value.
func NewRealValue(r float64) Value {
	countValue()
	return Value{valueType: RealValue, intVal: int64(math.Float64bits(r))}
}

// real reinterprets intVal as the float64 it encodes. Valid only when
// valueType == RealValue. Inlined to a bit reinterpret, so it costs nothing over
// a plain field read.
func (v Value) real() float64 {
	return math.Float64frombits(uint64(v.intVal))
}

// NewStringValue creates a string value.
func NewStringValue(s string) Value {
	countValue()
	return Value{valueType: StringValue, strVal: s}
}

// NewListValue creates a list value.
func NewListValue(list []Value) Value {
	countValue()
	n, sp := payload(unsafe.Pointer(&listData{vals: list}))
	return Value{valueType: ListValue, intVal: n, strVal: sp}
}

// NewClassAdValue creates a ClassAd value.
func NewClassAdValue(ad *ClassAd) Value {
	countValue()
	n, sp := payload(unsafe.Pointer(ad))
	return Value{valueType: ClassAdValue, intVal: n, strVal: sp}
}

// Type returns the type of the value.
func (v Value) Type() ValueType {
	return v.valueType
}

// IsUndefined returns true if the value is undefined.
func (v Value) IsUndefined() bool {
	return v.valueType == UndefinedValue
}

// IsError returns true if the value is an error.
func (v Value) IsError() bool {
	return v.valueType == ErrorValue
}

// IsBool returns true if the value is a boolean.
func (v Value) IsBool() bool {
	return v.valueType == BooleanValue
}

// IsInteger returns true if the value is an integer.
func (v Value) IsInteger() bool {
	return v.valueType == IntegerValue
}

// IsReal returns true if the value is a real number.
func (v Value) IsReal() bool {
	return v.valueType == RealValue
}

// IsNumber returns true if the value is an integer or real.
func (v Value) IsNumber() bool {
	return v.valueType == IntegerValue || v.valueType == RealValue
}

// IsString returns true if the value is a string.
func (v Value) IsString() bool {
	return v.valueType == StringValue
}

// IsList returns true if the value is a list.
func (v Value) IsList() bool {
	return v.valueType == ListValue
}

// IsClassAd returns true if the value is a ClassAd.
func (v Value) IsClassAd() bool {
	return v.valueType == ClassAdValue
}

// BoolValue returns the boolean value. Returns error if not a boolean.
func (v Value) BoolValue() (bool, error) {
	if v.valueType != BooleanValue {
		return false, fmt.Errorf("value is not a boolean")
	}
	return v.intVal != 0, nil
}

// IntValue returns the integer value. Returns error if not an integer.
func (v Value) IntValue() (int64, error) {
	if v.valueType != IntegerValue {
		return 0, fmt.Errorf("value is not an integer")
	}
	return v.intVal, nil
}

// RealValue returns the real value. Returns error if not a real.
func (v Value) RealValue() (float64, error) {
	if v.valueType != RealValue {
		return 0, fmt.Errorf("value is not a real")
	}
	return v.real(), nil
}

// NumberValue returns the numeric value as a float64, converting integers if needed.
func (v Value) NumberValue() (float64, error) {
	switch v.valueType {
	case IntegerValue:
		return float64(v.intVal), nil
	case RealValue:
		return v.real(), nil
	default:
		return 0, fmt.Errorf("value is not a number")
	}
}

// StringValue returns the string value. Returns error if not a string.
func (v Value) StringValue() (string, error) {
	if v.valueType != StringValue {
		return "", fmt.Errorf("value is not a string")
	}
	return v.strVal, nil
}

// ListValue returns the list value. Returns error if not a list.
func (v Value) ListValue() ([]Value, error) {
	return v.listValueIn(nil)
}

// listValueIn is ListValue for a list materialized while parent is evaluating -- a
// builtin function consuming a list argument -- so the elements are evaluated as part
// of that evaluation (see lazyEvaluator).
func (v Value) listValueIn(parent *Evaluator) ([]Value, error) {
	if v.valueType != ListValue {
		return nil, fmt.Errorf("value is not a list")
	}
	ld := v.list()
	if ld.exprs != nil {
		// Lazy list: evaluate each element expression in its stored scope now.
		vals := make([]Value, len(ld.exprs))
		ev := v.lazyEvaluator(parent)
		for i, e := range ld.exprs {
			vals[i] = evalRecoveringCyclic(ev, e)
		}
		return vals, nil
	}
	return ld.vals, nil
}

// evalRecoveringCyclic evaluates a lazy list element, turning a cyclic-reference
// panic into an error value rather than letting it escape. A lazy list can be
// materialized outside the recover-protected entry points (canonical encoding,
// String), so the sentinel must not propagate there; a cyclic element becomes
// that element's error value (the list survives), matching the reference engine.
func evalRecoveringCyclic(ev *Evaluator, e ast.Expr) (result Value) {
	// Save/restore depth around the recover: Evaluate skips its depth decrement
	// when a cyclic panic unwinds (it has no per-node defer), and this is the one
	// site that recovers and then keeps evaluating with the SAME evaluator (the
	// next lazy-list element), so depth must be rewound or later elements would
	// start artificially deep and spuriously trip maxEvalDepth.
	//
	// recoverCyclic must remain a DIRECT deferred call -- recover() only stops the
	// panic when the deferred function itself calls it -- so the depth rewind is a
	// separate defer (registered after, it runs first, before recoverCyclic).
	saved := ev.depth
	defer recoverCyclic(&result)
	defer func() { ev.depth = saved }()
	return ev.Evaluate(e)
}

// listLen returns the number of elements in a list value without evaluating
// them (for a lazy list). The caller must ensure v is a list.
func (v Value) listLen() int {
	ld := v.list()
	if ld.exprs != nil {
		return len(ld.exprs)
	}
	return len(ld.vals)
}

// listElementAt evaluates and returns the i-th element of a list value,
// evaluating only that element for a lazy list (so e.g. {selfRef, x}[1]
// evaluates x without touching the self-referential element 0). The caller must
// ensure v is a list and 0 <= i < listLen().
func (v Value) listElementAt(i int, parent *Evaluator) Value {
	ld := v.list()
	if ld.exprs != nil {
		return evalRecoveringCyclic(v.lazyEvaluator(parent), ld.exprs[i])
	}
	return ld.vals[i]
}

// lazyEvaluator builds the evaluator for materializing a lazy list's elements in
// its stored scope. Its depth is the greater of the caller's current depth
// (parent, which may be nil at a top-level entry such as ListValue/String) and
// the depth at which the list value was created, so recursion accounting never
// resets going into materialization and a materialization-only cycle terminates.
//
// With a parent -- materialization during an evaluation -- the elements are evaluated
// as part of it: they see its TARGET binding and its in-progress attributes, so an
// element that refers back to an attribute being evaluated is a cycle. Without one
// (materialization after the evaluation returned) they start afresh.
func (v Value) lazyEvaluator(parent *Evaluator) *Evaluator {
	ld := v.list()
	if parent == nil {
		return &Evaluator{classad: ld.scope, depth: ld.depth, bind: ld.bind}
	}
	ev := parent.child(ld.scope)
	if ld.depth > ev.depth {
		ev.depth = ld.depth
	}
	if ev.bind == nil {
		ev.bind = ld.bind
	}
	return ev
}

// ClassAdValue returns the ClassAd value. Returns error if not a ClassAd.
func (v Value) ClassAdValue() (*ClassAd, error) {
	if v.valueType != ClassAdValue {
		return nil, fmt.Errorf("value is not a ClassAd")
	}
	return v.classAd(), nil
}

// String returns a string representation of the value.
func (v Value) String() string {
	switch v.valueType {
	case UndefinedValue:
		return "undefined"
	case ErrorValue:
		return "error"
	case BooleanValue:
		if v.intVal != 0 {
			return "true"
		}
		return "false"
	case IntegerValue:
		return fmt.Sprintf("%d", v.intVal)
	case RealValue:
		return fmt.Sprintf("%g", v.real())
	case StringValue:
		return fmt.Sprintf("%q", v.strVal)
	case ListValue:
		elems, _ := v.ListValue()
		return fmt.Sprintf("%v", elems)
	case ClassAdValue:
		if ad := v.classAd(); ad != nil {
			return ad.String()
		}
		return "[]"
	default:
		return "unknown"
	}
}

// cyclicEvalError is panicked when a cyclic attribute reference is detected
// during evaluation; recoverCyclic turns it into an error value at the
// top-level evaluation entry points.
type cyclicEvalError struct{}

// recoverCyclic recovers a cyclicEvalError panic and stores an error value in
// result; any other panic is re-raised. Use as `defer recoverCyclic(&result)`
// with a named return value.
func recoverCyclic(result *Value) {
	if r := recover(); r != nil {
		if _, ok := r.(cyclicEvalError); ok {
			*result = NewErrorValue()
			return
		}
		panic(r)
	}
}

// Evaluator handles evaluation of ClassAd expressions.
type Evaluator struct {
	classad *ClassAd
	// depth is the current evaluation recursion depth. It is inherited by
	// child evaluators created during evaluation (list-element and nested-ad
	// scopes) so a cyclic value that escapes the per-attribute cycle guard --
	// e.g. a lazy list element referencing its own attribute, A = {A[0]} --
	// fails at maxEvalDepth instead of overflowing the goroutine stack.
	depth int
	// resolver, when non-nil, supplies attribute values instead of the ClassAd
	// scope (see SetResolver). It lets a caller evaluate against an alternate
	// backing (e.g. an encoded ad) without materializing a ClassAd.
	resolver func(name string, scope ast.AttributeScope) Value
	// partial, when non-nil, is consulted before resolver and before the ClassAd
	// scope, and MAY DECLINE a reference (see SetPartialResolver): declining leaves
	// the reference to be resolved exactly as it would be with nothing installed.
	// It is suppressed while an attribute's own expression is evaluated, so the
	// names inside an attribute's value belong to the ad and not to the overlay
	// (see evalAttrExpr).
	partial func(name string, scope ast.AttributeScope) (Value, bool)
	// aliasResolver, when non-nil, supplies the value of a QUALIFIED reference --
	// `alias.Attr` naming one side of a join -- by alias index rather than by selecting a
	// member out of a record (see SetAliasResolver).
	aliasResolver func(alias int, name string) Value
	// bind, when non-nil, supplies TARGET for the ads it names in place of their own
	// target field, so an evaluation can be run against a target without writing it
	// onto either ad (see targetOf).
	bind *targetBinding
	// active is the set of (ad, attribute) pairs whose evaluation is in progress, for
	// cyclic-reference detection (see evalAttrExpr). It lives on the evaluation, not on
	// the ad: kept on the ad, every evaluation wrote to the ad, so two goroutines
	// evaluating one ad made concurrent map writes -- a fatal, unrecoverable crash.
	//
	// The first activeInline entries are stored in the Evaluator itself, so the common
	// evaluation (a handful of nested attribute references) allocates nothing; the
	// root Evaluator lives on the caller's stack. Deeper chains spill to activeMore.
	// Child evaluators start from a copy of their parent's set (see child): an
	// evaluation is strictly nested within its parent's, so a child's pushes never
	// outlive it and the parent's entries are unchanged when it resumes.
	active     [activeInline]activeAttr
	nActive    int
	activeMore []activeAttr
	// now, when nonzero, is the value a CurrentTime reference the scope does not define
	// takes, in place of reading the clock (see PinCurrentTime).
	now int64
	// noClock makes a CurrentTime the scope does not define UNDEFINED, an ordinary missing
	// attribute, rather than the time (see DisableCurrentTime). Inherited by every evaluation
	// this one starts.
	noClock bool
}

// activeInline is the number of in-progress attribute evaluations an Evaluator holds
// without allocating. Real ads rarely nest attribute references deeper than this
// (Requirements -> Start -> WithinResourceLimits -> ...).
const activeInline = 6

// activeAttr names one attribute evaluation in progress: the attribute's normalized
// name in the ad that defines it.
type activeAttr struct {
	ad   *ClassAd
	norm string
}

// targetBinding is an evaluation-scoped MY/TARGET pairing: within the evaluation,
// a's TARGET is b, and -- when symmetric -- b's TARGET is a, as a MatchClassAd pairs
// two ads. Neither ad is modified.
type targetBinding struct {
	a, b      *ClassAd
	symmetric bool
}

// targetOf returns the ad that TARGET denotes while evaluating in ad.
func (e *Evaluator) targetOf(ad *ClassAd) *ClassAd {
	if b := e.bind; b != nil {
		if ad == b.a {
			return b.b
		}
		if b.symmetric && ad == b.b {
			return b.a
		}
	}
	return ad.target
}

// isActive reports whether the attribute norm of ad is being evaluated.
func (e *Evaluator) isActive(ad *ClassAd, norm string) bool {
	n := e.nActive
	if n > activeInline {
		// Only the first n-activeInline spill entries are live; the slice may be
		// longer (pops do not shrink it, and a child shares its backing array).
		for _, a := range e.activeMore[:n-activeInline] {
			if a.ad == ad && a.norm == norm {
				return true
			}
		}
		n = activeInline
	}
	for i := 0; i < n; i++ {
		if e.active[i].ad == ad && e.active[i].norm == norm {
			return true
		}
	}
	return false
}

// pushActive records that the attribute norm of ad is being evaluated.
func (e *Evaluator) pushActive(ad *ClassAd, norm string) {
	if e.nActive < activeInline {
		e.active[e.nActive] = activeAttr{ad: ad, norm: norm}
	} else {
		e.activeMore = append(e.activeMore[:e.nActive-activeInline], activeAttr{ad: ad, norm: norm})
	}
	e.nActive++
}

// popActive removes the most recently pushed in-progress attribute.
func (e *Evaluator) popActive() {
	e.nActive--
	if e.nActive < activeInline {
		e.active[e.nActive] = activeAttr{}
	} else {
		e.activeMore[e.nActive-activeInline] = activeAttr{}
	}
}

// maxEvalDepth bounds evaluation recursion. It is far below what overflows the
// goroutine stack, and deeper than any legitimate expression reaches.
const maxEvalDepth = 2000

// NewEvaluator creates a new evaluator for the given ClassAd.
func NewEvaluator(ad *ClassAd) *Evaluator {
	return &Evaluator{classad: ad}
}

// child creates a sub-evaluator for ad that continues this evaluator's
// recursion-depth accounting, TARGET binding and in-progress attribute set. The child
// must finish before e resumes (it shares e's spill slice: its pushes land past e's
// entries, which e overwrites on its next push).
func (e *Evaluator) child(ad *ClassAd) *Evaluator {
	return &Evaluator{
		classad:    ad,
		depth:      e.depth,
		bind:       e.bind,
		active:     e.active,
		nActive:    e.nActive,
		activeMore: e.activeMore,
		now:        e.now,
		noClock:    e.noClock,
	}
}

// Evaluate evaluates an expression in the context of the ClassAd.
//
// Depth is tracked to bound recursion (a cyclic reference or a pathologically
// deep expression panics with cyclicEvalError once maxEvalDepth is reached).
// The increment/decrement is done inline rather than with `defer e.depth--`:
// this function recurses once per AST node, and because a recover() sits in an
// ancestor frame (the recoverCyclic at every evaluation entry point) the Go
// compiler cannot open-code those defers, so a per-node defer put the whole
// tree-walk on the slow stack-defer path -- ~25% of matchmaking CPU. On the
// cyclic-panic path the decrement is skipped (depth is left inflated), which is
// harmless: every terminal entry point recovers into a fresh or SetScope-reset
// evaluator, and the one recover-and-continue caller (evalRecoveringCyclic, for
// lazy-list elements) saves and restores depth around each element.
func (e *Evaluator) Evaluate(expr ast.Expr) Value {
	if expr == nil {
		return NewUndefinedValue()
	}
	if e.depth >= maxEvalDepth {
		// Too deep to be anything but a cycle; treat it as one.
		panic(cyclicEvalError{})
	}
	e.depth++
	v := e.evalNode(expr)
	e.depth--
	return v
}

// evalNode dispatches one expression node. Callers go through Evaluate, which
// manages the recursion-depth guard.
func (e *Evaluator) evalNode(expr ast.Expr) Value {
	switch v := expr.(type) {
	case *ast.ParenExpr:
		// Parentheses are transparent to evaluation (they only affect parsing
		// precedence and unparsing).
		return e.Evaluate(v.Inner)

	case *ast.IntegerLiteral:
		return NewIntValue(v.Value)

	case *ast.RealLiteral:
		return NewRealValue(v.Value)

	case *ast.StringLiteral:
		return NewStringValue(v.Value)

	case *ast.BooleanLiteral:
		return NewBoolValue(v.Value)

	case *ast.UndefinedLiteral:
		return NewUndefinedValue()

	case *ast.ErrorLiteral:
		return NewErrorValue()

	case *ast.AttributeReference:
		return e.evaluateAttributeReference(v)

	case *ast.BinaryOp:
		return e.evaluateBinaryOp(v)

	case *ast.UnaryOp:
		return e.evaluateUnaryOp(v)

	case *ast.ConditionalExpr:
		return e.evaluateConditional(v)

	case *ast.ElvisExpr:
		return e.evaluateElvis(v)

	case *ast.ListLiteral:
		return e.evaluateList(v)

	case *ast.RecordLiteral:
		// A read-only view of the record: its AST belongs to the enclosing ad.
		return NewClassAdValue(&ClassAd{ad: v.ClassAd})

	case *ast.FunctionCall:
		return e.evaluateFunctionCall(v)

	case *ast.SelectExpr:
		return e.evaluateSelectExpr(v)

	case *ast.SubscriptExpr:
		return e.evaluateSubscriptExpr(v)

	default:
		return NewErrorValue()
	}
}

// rootOf returns the outermost ad of ad's enclosing scope chain -- the root ad
// an absolute (".attr") reference resolves against. The chain is the same one
// an unscoped lookup walks; a top-level ad is its own root. A nil ad has no
// root, and the caller resolves that to undefined.
func rootOf(ad *ClassAd) *ClassAd {
	for ad != nil && ad.parent != nil {
		ad = ad.parent
	}
	return ad
}

func (e *Evaluator) evaluateAttributeReference(ref *ast.AttributeReference) Value {
	if ref.NormalizedName() == currentTimeAttr {
		return e.evaluateCurrentTime(ref)
	}
	return e.resolveAttributeReference(ref)
}

// evaluateCurrentTime resolves a reference named CurrentTime (see currenttime.go). The ad
// the reference names -- this ad for an unscoped or MY reference, the target for TARGET,
// the parent for PARENT -- supplies its own CurrentTime when it defines one, whatever the
// value, undefined included. When it does not, the reference is the current time: the
// lookup does not go on to an enclosing scope or, in matchmaking, to the target ad. No
// such ad (TARGET with no target, PARENT at the top level) is undefined.
func (e *Evaluator) evaluateCurrentTime(ref *ast.AttributeReference) Value {
	// A partial resolver that answers CurrentTime owns it outright: it is naming a
	// binding of its own, not reporting what the ad holds, so none of the "does the ad
	// define it" reasoning below applies. Declining leaves all of that intact.
	if e.partial != nil {
		if v, ok := e.partial(ref.Name, ref.Scope); ok {
			return v
		}
	}
	if e.resolver != nil {
		// The resolver contract (SetResolver): undefined for an unscoped or MY
		// CurrentTime means the ad does not define it.
		v := e.resolver(ref.Name, ref.Scope)
		if v.IsUndefined() && isCurrentTimeRef(ref) {
			return e.nowValue()
		}
		return v
	}
	ad := e.classad
	switch ref.Scope {
	case ast.TargetScope:
		if ad == nil {
			return NewUndefinedValue()
		}
		ad = e.targetOf(ad)
	case ast.ParentScope:
		if ad == nil {
			return NewUndefinedValue()
		}
		ad = ad.parent
	default:
		if ad == nil {
			return e.nowValue() // no scope: evaluated as in an empty ad
		}
	}
	if ad == nil {
		return NewUndefinedValue()
	}
	if owner, expr := ad.currentTimeExpr(); expr != nil {
		return e.evalAttrExpr(owner, currentTimeAttr, expr)
	}
	return e.nowValue()
}

// DisableCurrentTime turns the CurrentTime magic off for this evaluator and for every evaluation it
// starts -- a select into a nested ad, a subscript of one, a lazy list's elements materialized
// through ListElements or a built-in -- so a CurrentTime that the ad being read does not define is
// UNDEFINED, as any missing attribute is. An ad that does define CurrentTime still supplies it.
//
// It exists for a caller whose result must be a function of the values it was given: a registered
// script function, whose evaluator has no scope of its own and would otherwise read the wall clock
// through an argument ad that lacks CurrentTime. Pinning a time instead would be deterministic and
// still wrong, since the time is not one of the function's arguments.
func (e *Evaluator) DisableCurrentTime() { e.noClock = true }

// ListElements materializes a list value's elements as part of this evaluation, exactly as a
// list-consuming built-in does: a lazy list's elements are evaluated in the scope the list captured,
// inheriting this evaluator's settings (DisableCurrentTime, the target binding). It is an error for
// a value that is not a list.
func (e *Evaluator) ListElements(v Value) ([]Value, error) { return v.listValueIn(e) }

// nowValue is the value of a CurrentTime the scope does not define: the pinned time
// (PinCurrentTime), or the clock.
func (e *Evaluator) nowValue() Value {
	if e.noClock {
		return NewUndefinedValue()
	}
	if e.now != 0 {
		return NewIntValue(e.now)
	}
	return currentTimeValue()
}

// Bare scope keywords. Under HTCondor's old ClassAd semantics a few names
// resolve to an ad rather than to an attribute: SELF and MY are the ad the
// reference is evaluated in, ROOT and TOPLEVEL the outermost ad of its scope
// chain, and PARENT the enclosing one. The reference engine turns these on in
// the same call that makes CurrentTime magic (SetOldClassAdSemantics,
// src/classad/classad.cpp), and this package implements that mode
// unconditionally -- CurrentTime included, see currenttime.go -- so they are
// always in effect here too.
//
// Their value is an ad, which is why they matter beyond a missing-attribute
// lookup: condor_submit switches on the TYPE a request_<tag> evaluates to, and
// an ad is neither a number nor undefined, so `request_gpus = MY` asks for
// nothing where `request_gpus = undefined` still asks for a count.
const (
	selfAttr     = "self"
	myAttr       = "my"
	rootAttr     = "root"
	topLevelAttr = "toplevel"
	parentAttr   = "parent"
)

// resolveBareScopeName resolves an unscoped reference that names one of the
// scope keywords, against the scope level ad where an ordinary lookup for it
// just failed. The second result reports whether norm is such a keyword at all.
// ad is the scope level being walked and is never nil; a non-nil ad always has
// a root, so only PARENT can come up empty, at the top of the chain.
//
// A keyword resolves at that level instead of continuing up the enclosing
// chain, matching the reference engine, which returns from inside its own
// scope-walking loop (ClassAd::LookupInScope). An attribute of the same name
// therefore shadows the keyword only in the ads at or below the one that
// defines it, never from an enclosing scope.
func (e *Evaluator) resolveBareScopeName(ad *ClassAd, norm string) (Value, bool) {
	switch norm {
	case selfAttr, myAttr:
		return NewClassAdValue(ad), true
	case rootAttr, topLevelAttr:
		return NewClassAdValue(rootOf(ad)), true
	case parentAttr:
		if ad.parent == nil {
			return NewUndefinedValue(), true
		}
		return NewClassAdValue(ad.parent), true
	}
	return NewUndefinedValue(), false
}

func (e *Evaluator) resolveAttributeReference(ref *ast.AttributeReference) Value {
	if e.partial != nil {
		if v, ok := e.partial(ref.Name, ref.Scope); ok {
			return v
		}
		// Declined: fall through to whatever would have resolved it with nothing
		// installed -- a full resolver if there is one, otherwise the ClassAd scope.
	}
	if e.resolver != nil {
		// A custom resolver replaces ClassAd-scope resolution entirely (used for
		// evaluating a native program against an encoded ad). It receives the
		// original-cased name and the reference's scope.
		return e.resolver(ref.Name, ref.Scope)
	}
	// Resolve the reference name case-insensitively. The folded name is
	// precomputed on the AST node at parse time (NewAttributeReference), so this
	// hot path -- run once per candidate per reference during matchmaking -- does
	// not allocate a fresh strings.ToLower result on every lookup.
	norm := ref.NormalizedName()
	switch ref.Scope {
	case ast.MyScope:
		// MY.attr - always the current ClassAd (no scope-chain fallthrough).
		return e.evalAttrIn(e.classad, norm)
	case ast.TargetScope:
		if e.classad == nil {
			return NewUndefinedValue()
		}
		return e.evalAttrIn(e.targetOf(e.classad), norm)
	case ast.ParentScope:
		if e.classad == nil {
			return NewUndefinedValue()
		}
		return e.evalAttrIn(e.classad.parent, norm)
	case ast.RootScope:
		// .attr - the outermost ad of the enclosing scope chain, which is what
		// the reference engine calls the root ad. No fallthrough: an absolute
		// reference names one ad, so a miss there is undefined rather than a
		// walk back down it.
		return e.evalAttrIn(rootOf(e.classad), norm)
	default:
		// Unscoped: search the current ad, then up the enclosing (parent) scope
		// chain, matching the reference engine. The chain is established by the
		// select operator (see evaluateSelectExpr); a top-level ad has no parent
		// so this is just a lookup in the current ad.
		for ad := e.classad; ad != nil; ad = ad.parent {
			if expr := ad.lookupNorm(norm); expr != nil {
				return e.evalAttrExpr(ad, norm, expr)
			}
			// Checked after the lookup at each level, so a real attribute
			// shadows the keyword, and before walking up, so an unshadowed
			// keyword resolves here rather than against an enclosing scope.
			if v, ok := e.resolveBareScopeName(ad, norm); ok {
				return v
			}
		}
		// Old-ClassAd matchmaking fallthrough: an unqualified reference not found
		// in MY (this ad and its parent scope chain) resolves against the TARGET
		// ad when one is set. This is what HTCondor relies on during matchmaking --
		// a startd START expression names job attributes and a job's Requirements
		// names machine attributes, both unqualified. Mirrors the C++ classad
		// alternateScope mechanism (src/classad/attrrefs.cpp FindExpr):
		//
		//	rc = current->LookupInScope( attributeStr, tree, state );
		//	if ( !expr && !absolute && rc == EVAL_UNDEF && current->alternateScope )
		//		rc = current->alternateScope->LookupInScope( attributeStr, tree, state );
		//
		// where alternateScope is set to the peer ad by MatchClassAd under old
		// semantics. Only bare references reach here (MY./TARGET./PARENT./absolute
		// refs are handled in their own cases above), matching the C++ !expr &&
		// !absolute guard. The attribute found in the target evaluates in the
		// target's own context (evalAttrExpr rebinds the scope), so ITS unqualified
		// refs resolve target-ad-first and then fall back through the target's own
		// target -- the same ping-pong the C++ code allows, bounded by the shared
		// per-(ad,attr) cyclic-reference guard in evalAttrExpr.
		if e.classad != nil {
			for ad := e.targetOf(e.classad); ad != nil; ad = ad.parent {
				if expr := ad.lookupNorm(norm); expr != nil {
					return e.evalAttrExpr(ad, norm, expr)
				}
			}
		}
		return NewUndefinedValue()
	}
}

// evalAttrIn looks up an already-normalized name in ad and evaluates its value.
func (e *Evaluator) evalAttrIn(ad *ClassAd, norm string) Value {
	if ad == nil {
		return NewUndefinedValue()
	}
	expr := ad.lookupNorm(norm)
	if expr == nil {
		return NewUndefinedValue()
	}
	return e.evalAttrExpr(ad, norm, expr)
}

// evalAttrExpr evaluates expr -- the value bound to the already-normalized name
// norm in ad -- with cyclic-reference detection. A cycle (the attribute is
// already being evaluated in ad, by this evaluation) panics a cyclicEvalError
// sentinel, recovered as error at the top-level entry points (distinct from an
// error value, which =?= / =!= would compare as a type).
//
// The expression is evaluated in ad's context by temporarily rebinding the
// evaluator's ClassAd rather than allocating a child evaluator per reference.
// The deferred cleanup restores the ClassAd and pops the in-progress marker even
// when a cyclic panic unwinds. Nothing here writes to ad.
func (e *Evaluator) evalAttrExpr(ad *ClassAd, norm string, expr ast.Expr) Value {
	// Fast path: a literal attribute value references nothing, so it cannot form a
	// cyclic reference and its value does not depend on the scope. Skip the
	// per-reference cyclic-detection bookkeeping (a map insert + deferred delete)
	// and the scope rebinding entirely. Real ads are overwhelmingly literal-valued
	// (Cpus = 8, Arch = "X86_64", ...), so this is the common case. A literal
	// wrapped in parentheses falls to the slow path, which is correct and rare.
	if isLiteralExpr(expr) {
		return e.Evaluate(expr)
	}
	if e.isActive(ad, norm) {
		panic(cyclicEvalError{})
	}
	e.pushActive(ad, norm)
	saved := e.classad
	e.classad = ad
	// A partial resolver overlays the scope the CALLER is evaluating in; it does not
	// reach inside an attribute's value. `A = B + 1` means the ad's B wherever A is
	// read, so the overlay is suppressed for the whole of this evaluation, nested
	// attribute references included, and restored however this returns -- a cyclic
	// panic unwinding through here included.
	savedPartial := e.partial
	e.partial = nil
	defer func() {
		e.partial = savedPartial
		e.classad = saved
		e.popActive()
	}()

	return e.Evaluate(expr)
}

// isLiteralExpr reports whether e is a literal -- a value that references no
// attributes and so can neither depend on the scope nor participate in a cyclic
// reference. Used by evalAttrExpr to skip cyclic-detection bookkeeping. A literal
// wrapped in a ParenExpr is deliberately not treated as a literal here, to keep
// the check O(1); the slow path handles it correctly.
func isLiteralExpr(e ast.Expr) bool {
	switch e.(type) {
	case *ast.IntegerLiteral, *ast.RealLiteral, *ast.StringLiteral,
		*ast.BooleanLiteral, *ast.UndefinedLiteral, *ast.ErrorLiteral:
		return true
	}
	return false
}

func (e *Evaluator) evaluateBinaryOp(op *ast.BinaryOp) Value {
	// && and || implement short-circuit three-valued logic: the right operand
	// is evaluated only when the left does not already determine the result, so
	// "false && q" is false even when q would cycle or error (and likewise
	// "true || q"). This must run before the generic error/undefined
	// propagation below ("false && error" is false, "true || undefined" true).
	if op.Op == "&&" || op.Op == "||" {
		return e.evaluateShortCircuit(op)
	}

	// Predicate fast path: a comparison whose operands are both literal-backed is
	// decided straight off the stored AST, with no Value built for either side (see
	// predicate.go). Everything it cannot prove it reproduces exactly falls through to
	// the ordinary Value comparison, from inside evaluateComparison, which resolves
	// each operand ONCE whichever way it goes. This is the only hook: nested && / ||
	// reach it once per conjunct, through evaluateShortCircuit's descent into each
	// spine node's operands.
	if c := comparisonKind(op.Op); c != cmpNone && e.predicateEligible() {
		return e.evaluateComparison(c, op)
	}

	left := e.Evaluate(op.Left)
	right := e.Evaluate(op.Right)
	return e.applyBinaryValues(op.Op, left, right)
}

// applyBinaryValues applies a binary operator to two already-evaluated operand
// values. It is the value-level core shared by the AST evaluator (above) and the
// exported ApplyBinaryOp hook used by the bytecode interpreter, so both compute
// binary operations through identical logic.
//
// && and || are included for the interpreter's combine path (after it has decided
// the right operand must be evaluated); the AST path never reaches here for them
// because evaluateBinaryOp short-circuits first.
func (e *Evaluator) applyBinaryValues(op string, left, right Value) Value {
	// Comparison accounting (compiled out unless -tags classadmetrics). This is the
	// dispatch site both the tree-walking evaluator and the bytecode interpreter
	// reach, and counting here rather than inside valuesEqual is what keeps != --
	// implemented by negating == -- from being counted twice.
	countComparisonOp(op)

	// Logical and meta-equality operators do not propagate errors generically.
	switch op {
	case "&&":
		return e.evaluateAnd(left, right)
	case "||":
		return e.evaluateOr(left, right)
	case "is":
		return e.evaluateIs(left, right)
	case "isnt":
		return e.evaluateIsnt(left, right)
	}

	// Handle error propagation for the remaining operators.
	if left.IsError() || right.IsError() {
		return NewErrorValue()
	}

	switch op {
	// Arithmetic operators
	case "+":
		return e.evaluateAdd(left, right)
	case "-":
		return e.evaluateSubtract(left, right)
	case "*":
		return e.evaluateMultiply(left, right)
	case "/":
		return e.evaluateDivide(left, right)
	case "%":
		return e.evaluateModulo(left, right)

	// Comparison operators
	case "<":
		return e.evaluateLessThan(left, right)
	case ">":
		return e.evaluateGreaterThan(left, right)
	case "<=":
		return e.evaluateLessOrEqual(left, right)
	case ">=":
		return e.evaluateGreaterOrEqual(left, right)
	case "==":
		return e.evaluateEqual(left, right)
	case "!=":
		return e.evaluateNotEqual(left, right)

	// Bitwise operators (integer-only).
	case "&", "|", "^", "<<", ">>", ">>>":
		return e.evaluateBitwise(op, left, right)

	default:
		return NewErrorValue()
	}
}

func (e *Evaluator) evaluateUnaryOp(op *ast.UnaryOp) Value {
	return e.applyUnaryValue(op.Op, e.Evaluate(op.Expr))
}

// applyUnaryValue applies a unary operator to an already-evaluated operand value.
// Shared by the AST evaluator and the exported ApplyUnaryOp hook.
func (e *Evaluator) applyUnaryValue(op string, val Value) Value {
	if val.IsError() {
		return val
	}

	// Unary operators propagate undefined (e.g. -undefined, +undefined,
	// !undefined are all undefined in the reference engine).
	if val.IsUndefined() {
		return NewUndefinedValue()
	}

	switch op {
	case "-":
		if val.IsInteger() {
			intVal, _ := val.IntValue()
			return NewIntValue(-intVal)
		}
		if val.IsReal() {
			realVal, _ := val.RealValue()
			return NewRealValue(-realVal)
		}
		return NewErrorValue()

	case "+":
		if val.IsNumber() {
			return val
		}
		return NewErrorValue()

	case "!":
		// Logical not uses the same three-valued, number-coercing view as
		// && / ||: !undefined is undefined, !0 is true, !5 is false.
		switch logicalView(val) {
		case lsTrue:
			return NewBoolValue(false)
		case lsFalse:
			return NewBoolValue(true)
		case lsUndef:
			return NewUndefinedValue()
		default:
			return NewErrorValue()
		}

	case "~":
		// Bitwise not requires a genuine integer (undefined already handled
		// above); a real or boolean operand is an error.
		if val.IsInteger() {
			i, _ := val.IntValue()
			return NewIntValue(^i)
		}
		return NewErrorValue()

	default:
		return NewErrorValue()
	}
}

func (e *Evaluator) evaluateConditional(cond *ast.ConditionalExpr) Value {
	condVal := e.Evaluate(cond.Condition)

	// The condition coerces a number to its truthiness like && / || do, so
	// "1 ? a : b" selects a and "0 ? a : b" selects b. Undefined yields
	// undefined; a non-coercible condition (string/list/error) is an error.
	switch logicalView(condVal) {
	case lsTrue:
		return e.Evaluate(cond.TrueExpr)
	case lsFalse:
		return e.Evaluate(cond.FalseExpr)
	case lsUndef:
		// An undefined condition yields undefined, but -- unlike a true/false
		// condition, which evaluates only the taken branch -- the reference
		// engine still evaluates BOTH branches. An error *value* in a branch is
		// absorbed (the result stays undefined), but a cyclic self-reference is
		// a hard failure that propagates: undefined ? 1 : error is undefined,
		// while undefined ? {} : A0 (with A0 the attribute itself) is error.
		e.Evaluate(cond.TrueExpr)
		e.Evaluate(cond.FalseExpr)
		return NewUndefinedValue()
	default:
		return NewErrorValue()
	}
}

// evaluateElvis evaluates the Elvis operator (expr1 ?: expr2).
// If expr1 evaluates to undefined, returns expr2; otherwise returns expr1.
func (e *Evaluator) evaluateElvis(elvis *ast.ElvisExpr) Value {
	leftVal := e.Evaluate(elvis.Left)

	// If left side is undefined, evaluate and return the right side
	if leftVal.IsUndefined() {
		return e.Evaluate(elvis.Right)
	}

	// Otherwise, return the left side value (including error values)
	return leftVal
}

func (e *Evaluator) evaluateList(list *ast.ListLiteral) Value {
	// Lazy: do not evaluate the elements now. Carry the source expressions
	// (non-nil even when empty, to distinguish a literal from a
	// programmatically-built list) and the scope to evaluate them in. Elements
	// are evaluated on demand by ListValue(). This matches the reference engine
	// (a list value is its unevaluated ExprList): string coercion can unparse
	// the source expressions, and a self-referential list is a value rather
	// than a construction-time cycle error.
	exprs := list.Elements
	if exprs == nil {
		exprs = []ast.Expr{}
	}
	countValue()
	n, sp := payload(unsafe.Pointer(&listData{exprs: exprs, scope: e.classad, depth: e.depth, bind: e.bind}))
	return Value{valueType: ListValue, intVal: n, strVal: sp}
}

func (e *Evaluator) evaluateSelectExpr(sel *ast.SelectExpr) Value {
	return e.ApplySelect(e.Evaluate(sel.Record), sel.Attr)
}

// ApplySelect selects attr from an already-evaluated record value, returning the same value the
// tree-walking evaluator produces for the equivalent *ast.SelectExpr. It is the select counterpart
// of ApplySubscript, and evaluateSelectExpr is this function plus the evaluation of the record, so
// the two cannot hold different ideas of what `.` means.
//
// It is NOT `record[attr]`, and the differences are the reason it exists: a list record is
// projected element by element ({[A=1],[A=2]}.A is {1,2}, where a string subscript of a list is
// ERROR), and an attribute the record lacks -- or an unscoped name inside the selected value --
// resolves up e's scope chain, where a subscript evaluates in the record alone.
//
// e is the evaluator the record was evaluated with: its scope is what the record's scope is chained
// to. A scope-less evaluator chains to nothing, so a missing attribute is UNDEFINED.
func (e *Evaluator) ApplySelect(recordVal Value, attr string) Value {
	if recordVal.IsUndefined() {
		return NewUndefinedValue()
	}
	if recordVal.IsError() {
		return NewErrorValue()
	}

	// List projection: selecting an attribute from a list maps the select over
	// each element, matching the reference engine. So {[A=1],[A=2]}.A is
	// {1,2}, {[A=1],[B=2]}.A is {1,undefined} (the missing attribute chains to
	// the enclosing scope), {1,2,3}.A is {error,error,error} (a non-ad element
	// selects to error), and {}.A is the empty list.
	if recordVal.IsList() {
		return e.projectList(recordVal, attr)
	}

	return e.selectAttr(recordVal, attr)
}

// projectList maps a select over a list's elements.
func (e *Evaluator) projectList(listVal Value, attr string) Value {
	elems := listVal.listElementsPropagating(e)
	results := make([]Value, len(elems))
	for i, el := range elems {
		results[i] = e.selectAttr(el, attr)
	}
	return NewListValue(results)
}

// listElementsPropagating evaluates a list value's elements WITHOUT recovering
// a cyclic-reference panic (unlike ListValue, which localizes a cycle to an
// error element). Used by list projection so that a cyclic element aborts the
// whole select to error -- matching the reference engine, where (A.A) with
// A = {0 % A0} and A0 = A.A is error, not list[error]. The panic propagates to
// the nearest recover (the enclosing attribute evaluation, or the outermost
// ListValue if projection happens during a later materialization).
func (v Value) listElementsPropagating(parent *Evaluator) []Value {
	ld := v.list()
	if ld.exprs != nil {
		vals := make([]Value, len(ld.exprs))
		ev := v.lazyEvaluator(parent)
		for i, e := range ld.exprs {
			vals[i] = ev.Evaluate(e)
		}
		return vals
	}
	return ld.vals
}

// selectAttr resolves record.attr for an already-evaluated record value (a
// single element of a `.` select). A list is projected in turn; any other
// non-ad record is an error.
func (e *Evaluator) selectAttr(recordVal Value, attr string) Value {
	// undefined/error elements propagate (so {undefined,[A=1]}.A is
	// {undefined,1}); any other non-ad element selects to error.
	if recordVal.IsUndefined() {
		return NewUndefinedValue()
	}
	if recordVal.IsError() {
		return NewErrorValue()
	}
	// A list element is projected in turn, so the mapping is recursive:
	// {{}}.A is { {} } (the inner list has nothing to map over) and
	// {{1}}.A is { { error } }, not a flat error element.
	if recordVal.IsList() {
		return e.projectList(recordVal, attr)
	}
	if !recordVal.IsClassAd() {
		return NewErrorValue()
	}
	ad, _ := recordVal.ClassAdValue()
	if ad == nil {
		return NewErrorValue()
	}

	// Connect the nested ad's scope to the selecting scope, so that an
	// attribute missing from the nested ad -- or an unscoped reference inside
	// the selected attribute's value -- resolves up the enclosing scope chain,
	// matching the reference engine ([x=1].A resolves A in the enclosing ad,
	// and [A=[].A] is a cycle). The parent link goes on a copy of the ad
	// value: the value need not be private to this evaluation (a resolver or
	// NewClassAdValue can hand back a shared ad), and writing its parent would
	// both race with other readers and leave it chained to this scope. Resolve
	// the attribute as an unscoped reference so it chains (and participates in
	// cycle detection).
	scoped := &ClassAd{ad: ad.ad, index: ad.index, target: ad.target, parent: e.classad, lexicalParent: true}
	nested := e.child(scoped)
	return nested.evaluateAttributeReference(ast.NewAttributeReference(attr, ast.NoScope))
}

func (e *Evaluator) evaluateSubscriptExpr(sub *ast.SubscriptExpr) Value {
	containerVal := e.Evaluate(sub.Container)

	// THE INDEX IS NOT EVALUATED when the container already settles the result. That is not an
	// optimization: evaluating an expression can panic on a cyclic reference, so `Missing[Cyc]` is
	// undefined here and would be an error if the index ran. ApplySubscript answers the same for an
	// undefined or error container, so a caller that evaluates both operands still gets this value
	// -- but a compiled form has to skip the index to get this behaviour.
	if containerVal.IsUndefined() {
		return NewUndefinedValue()
	}
	if containerVal.IsError() {
		return NewErrorValue()
	}

	return e.ApplySubscript(containerVal, e.Evaluate(sub.Index))
}

// Arithmetic operations
// numericOperand reports whether v can act as a number in arithmetic and
// relational contexts. Booleans participate as integers (true=1, false=0),
// matching the C++ reference engine where BOOLEAN_VALUE is part of the numeric
// value mask. isInt is true for integers and booleans (so int/bool operands
// keep an integer result type); iv/rv carry the integer and real views.
//
// Note this is operator-level coercion only: the value's own type is unchanged,
// so isInteger()/isReal() still report false for a boolean.
func numericOperand(v Value) (isNum, isInt bool, iv int64, rv float64) {
	switch v.valueType {
	case IntegerValue:
		return true, true, v.intVal, float64(v.intVal)
	case RealValue:
		return true, false, 0, v.real()
	case BooleanValue:
		if v.intVal != 0 {
			return true, true, 1, 1
		}
		return true, true, 0, 0
	default:
		return false, false, 0, 0
	}
}

// realArithResult mirrors the reference engine's doRealArithmetic result check:
// a result of +Inf (HUGE_VAL) is an error, while -Inf and NaN are returned as
// ordinary real values. (1.0/0.0 is error, but -1.0/0.0 is -INF and 0.0/0.0 is
// NaN.)
func realArithResult(comp float64) Value {
	if math.IsInf(comp, 1) {
		return NewErrorValue()
	}
	return NewRealValue(comp)
}

func (e *Evaluator) evaluateAdd(left, right Value) Value {
	if left.IsUndefined() || right.IsUndefined() {
		return NewUndefinedValue()
	}
	ln, li, liv, lrv := numericOperand(left)
	rn, ri, riv, rrv := numericOperand(right)
	if !ln || !rn {
		return NewErrorValue()
	}
	if li && ri {
		return NewIntValue(liv + riv)
	}
	return realArithResult(lrv + rrv)
}

func (e *Evaluator) evaluateSubtract(left, right Value) Value {
	if left.IsUndefined() || right.IsUndefined() {
		return NewUndefinedValue()
	}
	ln, li, liv, lrv := numericOperand(left)
	rn, ri, riv, rrv := numericOperand(right)
	if !ln || !rn {
		return NewErrorValue()
	}
	if li && ri {
		return NewIntValue(liv - riv)
	}
	return realArithResult(lrv - rrv)
}

func (e *Evaluator) evaluateMultiply(left, right Value) Value {
	if left.IsUndefined() || right.IsUndefined() {
		return NewUndefinedValue()
	}
	ln, li, liv, lrv := numericOperand(left)
	rn, ri, riv, rrv := numericOperand(right)
	if !ln || !rn {
		return NewErrorValue()
	}
	if li && ri {
		return NewIntValue(liv * riv)
	}
	return realArithResult(lrv * rrv)
}

func (e *Evaluator) evaluateDivide(left, right Value) Value {
	if left.IsUndefined() || right.IsUndefined() {
		return NewUndefinedValue()
	}
	ln, li, liv, lrv := numericOperand(left)
	rn, ri, riv, rrv := numericOperand(right)
	if !ln || !rn {
		return NewErrorValue()
	}

	if li && ri {
		// Integer / integer yields an integer (truncated toward zero), matching
		// the C++ reference engine; integer division by zero is an error. Guard
		// the one signed-overflow case (MinInt64 / -1) that would panic in Go;
		// libclassad yields MaxInt64 there, so mirror that.
		if riv == 0 {
			return NewErrorValue()
		}
		if liv == math.MinInt64 && riv == -1 {
			return NewIntValue(math.MaxInt64)
		}
		return NewIntValue(liv / riv)
	}

	// Real division: division by zero produces +Inf/-Inf/NaN; only +Inf is an
	// error (handled by realArithResult), so -1.0/0.0 is -INF and 0.0/0.0 NaN.
	return realArithResult(lrv / rrv)
}

func (e *Evaluator) evaluateModulo(left, right Value) Value {
	if left.IsUndefined() || right.IsUndefined() {
		return NewUndefinedValue()
	}
	ln, li, liv, _ := numericOperand(left)
	rn, ri, riv, _ := numericOperand(right)
	// Modulo requires integer-typed operands (booleans count as integers).
	if !ln || !rn || !li || !ri {
		return NewErrorValue()
	}

	if riv == 0 {
		return NewErrorValue()
	}

	// Any integer modulo ±1 is 0; special-casing -1 also avoids the
	// MinInt64 % -1 signed-overflow panic in Go.
	if riv == -1 {
		return NewIntValue(0)
	}

	return NewIntValue(liv % riv)
}

// evaluateBitwise implements the integer bitwise operators. Both operands must
// be genuine integers (a real or boolean operand is an error, unlike the
// arithmetic operators), and undefined propagates. Shift counts are masked with
// & 63 like the reference engine (and C on 64-bit), so the shift never panics
// and e.g. 1 << 64 == 1; >> is arithmetic (sign-extending) and >>> is logical.
func (e *Evaluator) evaluateBitwise(op string, left, right Value) Value {
	if left.IsUndefined() || right.IsUndefined() {
		return NewUndefinedValue()
	}
	if !left.IsInteger() || !right.IsInteger() {
		return NewErrorValue()
	}
	l, _ := left.IntValue()
	r, _ := right.IntValue()
	switch op {
	case "&":
		return NewIntValue(l & r)
	case "|":
		return NewIntValue(l | r)
	case "^":
		return NewIntValue(l ^ r)
	case "<<":
		return NewIntValue(l << uint(r&63))
	case ">>":
		// Arithmetic right shift. For a negative value the reference engine
		// shifts one bit at a time, re-forcing the sign bit, for min(64, count)
		// steps -- so a count >= 64 saturates to -1 rather than wrapping.
		if l >= 0 {
			return NewIntValue(l >> uint(r&63))
		}
		steps := r
		if steps > 64 {
			steps = 64
		}
		val := l
		for i := int64(0); i < steps; i++ {
			val = (val >> 1) | math.MinInt64
		}
		return NewIntValue(val)
	case ">>>":
		// Logical right shift. The reference engine, for a negative value,
		// shifts right one, clears the sign bit, then shifts the remaining
		// count-1 (masked & 63) -- so e.g. (-29 >>> 0) is 0, not -29.
		if l >= 0 {
			return NewIntValue(l >> uint(r&63))
		}
		val := (l >> 1) & math.MaxInt64
		val >>= uint((r - 1) & 63)
		return NewIntValue(val)
	default:
		return NewErrorValue()
	}
}

// lowerASCII folds an ASCII upper-case byte to lower case, leaving every other
// byte unchanged. This matches the C ctype/strcasecmp behavior the reference
// engine uses (it is intentionally ASCII-only, not Unicode-aware).
func lowerASCII(c byte) byte {
	if c >= 'A' && c <= 'Z' {
		return c + ('a' - 'A')
	}
	return c
}

// compareStringsFold compares two strings case-insensitively, byte for byte,
// like strcasecmp: it returns -1, 0, or 1. The relational and equality
// operators (< <= > >= == !=) use this because the C++ reference engine
// compares strings case-insensitively. (=?=/=!= remain case-sensitive; see
// evaluateIs.)
func compareStringsFold(a, b string) int {
	n := len(a)
	if len(b) < n {
		n = len(b)
	}
	for i := 0; i < n; i++ {
		ca, cb := lowerASCII(a[i]), lowerASCII(b[i])
		if ca != cb {
			if ca < cb {
				return -1
			}
			return 1
		}
	}
	switch {
	case len(a) < len(b):
		return -1
	case len(a) > len(b):
		return 1
	default:
		return 0
	}
}

// Comparison operations.
//
// The ordering operators follow the reference engine's doComparison: operands
// are promoted by coerceToNumber, so two integers (booleans count as 0/1)
// compare as int64 and only an int/real pair promotes the integer to a double.
// Comparing two integers as float64 would make 9007199254740993 >
// 9007199254740992 false, since both round to 2^53.
func (e *Evaluator) evaluateLessThan(left, right Value) Value {
	if left.IsUndefined() || right.IsUndefined() {
		return NewUndefinedValue()
	}

	if ln, li, liv, lrv := numericOperand(left); ln {
		if rn, ri, riv, rrv := numericOperand(right); rn {
			if li && ri {
				return NewBoolValue(liv < riv)
			}
			return NewBoolValue(lrv < rrv)
		}
	}

	if left.IsString() && right.IsString() {
		leftStr, _ := left.StringValue()
		rightStr, _ := right.StringValue()
		return NewBoolValue(compareStringsFold(leftStr, rightStr) < 0)
	}

	return NewErrorValue()
}

func (e *Evaluator) evaluateGreaterThan(left, right Value) Value {
	if left.IsUndefined() || right.IsUndefined() {
		return NewUndefinedValue()
	}

	if ln, li, liv, lrv := numericOperand(left); ln {
		if rn, ri, riv, rrv := numericOperand(right); rn {
			if li && ri {
				return NewBoolValue(liv > riv)
			}
			return NewBoolValue(lrv > rrv)
		}
	}

	if left.IsString() && right.IsString() {
		leftStr, _ := left.StringValue()
		rightStr, _ := right.StringValue()
		return NewBoolValue(compareStringsFold(leftStr, rightStr) > 0)
	}

	return NewErrorValue()
}

func (e *Evaluator) evaluateLessOrEqual(left, right Value) Value {
	if left.IsUndefined() || right.IsUndefined() {
		return NewUndefinedValue()
	}

	if ln, li, liv, lrv := numericOperand(left); ln {
		if rn, ri, riv, rrv := numericOperand(right); rn {
			if li && ri {
				return NewBoolValue(liv <= riv)
			}
			return NewBoolValue(lrv <= rrv)
		}
	}

	if left.IsString() && right.IsString() {
		leftStr, _ := left.StringValue()
		rightStr, _ := right.StringValue()
		return NewBoolValue(compareStringsFold(leftStr, rightStr) <= 0)
	}

	return NewErrorValue()
}

func (e *Evaluator) evaluateGreaterOrEqual(left, right Value) Value {
	if left.IsUndefined() || right.IsUndefined() {
		return NewUndefinedValue()
	}

	if ln, li, liv, lrv := numericOperand(left); ln {
		if rn, ri, riv, rrv := numericOperand(right); rn {
			if li && ri {
				return NewBoolValue(liv >= riv)
			}
			return NewBoolValue(lrv >= rrv)
		}
	}

	if left.IsString() && right.IsString() {
		leftStr, _ := left.StringValue()
		rightStr, _ := right.StringValue()
		return NewBoolValue(compareStringsFold(leftStr, rightStr) >= 0)
	}

	return NewErrorValue()
}

func (e *Evaluator) evaluateEqual(left, right Value) Value {
	return valuesEqual(left, right)
}

// valuesEqual implements the == operator's value semantics (also used by
// member()): numeric types coerce across int/real/bool, strings compare
// case-insensitively, reals compare exactly, and any other cross-type or
// list/classad comparison is an error. Undefined propagates.
func valuesEqual(left, right Value) Value {
	// Regular == / != propagate undefined even when both sides are undefined
	// (undefined == undefined is undefined). Identity (=?=) handles the
	// "undefined is undefined -> true" case separately in evaluateIs.
	if left.IsUndefined() || right.IsUndefined() {
		return NewUndefinedValue()
	}

	if left.Type() != right.Type() {
		// Numeric types (int/real/bool) coerce and compare across types; a
		// boolean compares as 1/0. Any other cross-type comparison -- e.g.
		// string vs int, or list/classad vs anything -- is an error in the
		// reference engine (coerceToNumber), not false.
		ln, li, liv, lrv := numericOperand(left)
		rn, ri, riv, rrv := numericOperand(right)
		if ln && rn {
			if li && ri {
				return NewBoolValue(liv == riv)
			}
			// The reference engine compares reals with exact IEEE equality
			// (no tolerance), so 0.1 + 0.2 == 0.3 is false.
			return NewBoolValue(lrv == rrv)
		}
		return NewErrorValue()
	}

	switch left.Type() {
	case BooleanValue:
		leftBool, _ := left.BoolValue()
		rightBool, _ := right.BoolValue()
		return NewBoolValue(leftBool == rightBool)
	case IntegerValue:
		leftInt, _ := left.IntValue()
		rightInt, _ := right.IntValue()
		return NewBoolValue(leftInt == rightInt)
	case RealValue:
		leftReal, _ := left.RealValue()
		rightReal, _ := right.RealValue()
		return NewBoolValue(leftReal == rightReal)
	case StringValue:
		leftStr, _ := left.StringValue()
		rightStr, _ := right.StringValue()
		return NewBoolValue(compareStringsFold(leftStr, rightStr) == 0)
	default:
		return NewErrorValue()
	}
}

func (e *Evaluator) evaluateNotEqual(left, right Value) Value {
	result := e.evaluateEqual(left, right)
	if result.IsError() || result.IsUndefined() {
		return result
	}
	boolVal, _ := result.BoolValue()
	return NewBoolValue(!boolVal)
}

// evaluateIs checks for strict identity (same type and same value).
// Unlike ==, this distinguishes between undefined and error, and does not perform type coercion.
func (e *Evaluator) evaluateIs(left, right Value) Value {
	// IS operator: strict identity check
	// - Different types -> false
	// - Same type -> compare values
	// - Undefined IS Undefined -> true
	// - Error IS Error -> true

	if left.Type() != right.Type() {
		return NewBoolValue(false)
	}

	switch left.Type() {
	case UndefinedValue:
		return NewBoolValue(true) // undefined is undefined
	case ErrorValue:
		return NewBoolValue(true) // error is error
	case BooleanValue:
		leftBool, _ := left.BoolValue()
		rightBool, _ := right.BoolValue()
		return NewBoolValue(leftBool == rightBool)
	case IntegerValue:
		leftInt, _ := left.IntValue()
		rightInt, _ := right.IntValue()
		return NewBoolValue(leftInt == rightInt)
	case RealValue:
		leftReal, _ := left.RealValue()
		rightReal, _ := right.RealValue()
		return NewBoolValue(leftReal == rightReal)
	case StringValue:
		leftStr, _ := left.StringValue()
		rightStr, _ := right.StringValue()
		return NewBoolValue(leftStr == rightStr)
	case ListValue, ClassAdValue:
		// The reference engine cannot compare lists or classads with =?= / =!=:
		// such a comparison is an error (only the type-mismatch case above
		// yields a boolean, e.g. {1} =?= 1 is false).
		return NewErrorValue()
	default:
		return NewErrorValue()
	}
}

// evaluateIsnt is the negation of evaluateIs.
func (e *Evaluator) evaluateIsnt(left, right Value) Value {
	result := e.evaluateIs(left, right)
	if result.IsError() {
		return result
	}
	boolVal, _ := result.BoolValue()
	return NewBoolValue(!boolVal)
}

// Logical operations.
//
// The reference engine uses three-valued logic with short-circuiting. Operands
// are coerced to booleans the same way the truthiness of a number is taken:
// a non-zero number is true, zero is false, undefined stays undefined, and any
// other type (string, list, classad, error) behaves like error. The
// short-circuit operand wins regardless of what the other side is, so
// "false && error" is false and "true || undefined" is true.

// logicalState is the boolean view of an operand for && / ||.
type logicalState int

const (
	lsFalse logicalState = iota
	lsTrue
	lsUndef
	lsErr // error, or a value not coercible to boolean
)

func logicalView(v Value) logicalState {
	switch v.valueType {
	case BooleanValue:
		if v.intVal != 0 {
			return lsTrue
		}
		return lsFalse
	case IntegerValue:
		if v.intVal != 0 {
			return lsTrue
		}
		return lsFalse
	case RealValue:
		if v.real() != 0 {
			return lsTrue
		}
		return lsFalse
	case UndefinedValue:
		return lsUndef
	default:
		return lsErr
	}
}

// mapState turns a logicalState back into a Value (used for the non-short-
// circuiting branch where the result is simply the other operand's truth).
func mapState(s logicalState) Value {
	switch s {
	case lsTrue:
		return NewBoolValue(true)
	case lsFalse:
		return NewBoolValue(false)
	case lsUndef:
		return NewUndefinedValue()
	default:
		return NewErrorValue()
	}
}

// evaluateShortCircuit evaluates a && / || expression, deferring evaluation of
// the right operand until the left operand's truth value requires it. A false
// (for &&) or true (for ||) left operand decides the result outright; an error
// left operand is an error; only a true/undefined (&&) or false/undefined (||)
// left operand evaluates the right and applies the full three-valued logic.
//
// A left operand that is itself a && / || continues a left-deep spine -- the
// shape "a || b || c || ..." parses into -- and the spine is folded iteratively
// by evaluateSpine instead of recursed through, so a chain's length does not
// count against the recursion-depth guard. Every other left operand is the
// ordinary two-operand case, which takes the direct path here.
func (e *Evaluator) evaluateShortCircuit(op *ast.BinaryOp) Value {
	switch l := op.Left.(type) {
	case *ast.BinaryOp:
		if l.Op == "&&" || l.Op == "||" {
			return e.evaluateSpine(op)
		}
	case *ast.ParenExpr:
		// Parentheses are transparent, so they may be hiding a spine.
		return e.evaluateSpine(op)
	}
	return e.combineShortCircuit(op, e.Evaluate(op.Left))
}

// combineShortCircuit applies one && / || node to its already-evaluated left
// operand, evaluating the node's right operand only when the left does not
// decide the result.
func (e *Evaluator) combineShortCircuit(op *ast.BinaryOp, left Value) Value {
	switch logicalView(left) {
	case lsErr:
		return NewErrorValue()
	case lsFalse:
		if op.Op == "&&" {
			return NewBoolValue(false)
		}
	case lsTrue:
		if op.Op == "||" {
			return NewBoolValue(true)
		}
	}
	right := e.Evaluate(op.Right)
	if op.Op == "&&" {
		return e.evaluateAnd(left, right)
	}
	return e.evaluateOr(left, right)
}

// spineInline is how many spine nodes evaluateSpine holds in its stack array
// before it spills to the heap. Hand-written expressions sit far inside it, so
// they fold without allocating; a machine-generated membership constraint runs
// past it and spills, which its own evaluation cost dwarfs.
const spineInline = 16

// evaluateSpine evaluates a left-deep && / || spine by folding it left to
// right, bottom node first, with no recursion between spine nodes.
//
// The fold is the recursive evaluation rearranged, not an approximation of it.
// Evaluating the top node means evaluating its left operand -- the node below --
// and combining the result with the top node's own operator, down to the
// deepest node, whose left operand is not a spine node. So the value the deepest
// node's left operand produces is the fold's first accumulator, and each node
// from there up applies ITS OWN operator to the accumulator: a mixed spine such
// as "(a || b) && c" combines with || then with &&, exactly as the recursion
// does. A node whose accumulator already decides its result returns that result
// without evaluating its right operand, and the fold carries that value to the
// next node up, which is what the recursion hands its parent. An error
// accumulator is an error at every node above it, so no right operand past it
// is ever evaluated.
//
// Parentheses are transparent to evaluation, so they are peeled while walking
// down: an explicitly parenthesised chain is the same chain.
//
// The recursion-depth guard keeps its job. A spine is a finite run of nodes in
// one stored AST, so folding it cannot loop; every operand hanging off it is
// still evaluated through Evaluate and still charges the depth its own nesting
// needs, and a cyclic attribute reference reached through one still trips the
// guard.
func (e *Evaluator) evaluateSpine(op *ast.BinaryOp) Value {
	var inline [spineInline]*ast.BinaryOp
	spine := inline[:0]
	node := op
	var base ast.Expr
	for {
		spine = append(spine, node)
		next := node.Left
		for {
			p, ok := next.(*ast.ParenExpr)
			if !ok {
				break
			}
			next = p.Inner
		}
		b, ok := next.(*ast.BinaryOp)
		if !ok || (b.Op != "&&" && b.Op != "||") {
			base = next
			break
		}
		node = b
	}
	acc := e.Evaluate(base)
	for i := len(spine) - 1; i >= 0; i-- {
		acc = e.combineShortCircuit(spine[i], acc)
	}
	return acc
}

func (e *Evaluator) evaluateAnd(left, right Value) Value {
	l, r := logicalView(left), logicalView(right)
	switch l {
	case lsFalse:
		return NewBoolValue(false) // false && anything == false
	case lsErr:
		return NewErrorValue()
	case lsTrue:
		return mapState(r) // true && x == x
	default: // lsUndef
		switch r {
		case lsFalse:
			return NewBoolValue(false)
		case lsErr:
			return NewErrorValue()
		default: // true or undefined
			return NewUndefinedValue()
		}
	}
}

func (e *Evaluator) evaluateOr(left, right Value) Value {
	l, r := logicalView(left), logicalView(right)
	switch l {
	case lsTrue:
		return NewBoolValue(true) // true || anything == true
	case lsErr:
		return NewErrorValue()
	case lsFalse:
		return mapState(r) // false || x == x
	default: // lsUndef
		switch r {
		case lsTrue:
			return NewBoolValue(true)
		case lsErr:
			return NewErrorValue()
		default: // false or undefined
			return NewUndefinedValue()
		}
	}
}

// evaluateUnparse handles the unparse() function which returns the string representation
// of an attribute's expression without evaluating it.
// unparse(attribute_name) - Returns the unparsed expression string for the given attribute
func (e *Evaluator) evaluateUnparse(args []ast.Expr) Value {
	if len(args) != 1 {
		return NewErrorValue()
	}

	// The argument should be an attribute reference
	attrRef, ok := args[0].(*ast.AttributeReference)
	if !ok {
		return NewErrorValue()
	}

	// Determine which ClassAd to look up the attribute in based on scope
	var targetClassAd *ClassAd
	switch attrRef.Scope {
	case ast.MyScope:
		targetClassAd = e.classad
	case ast.TargetScope:
		if e.classad != nil {
			targetClassAd = e.targetOf(e.classad)
		}
	case ast.ParentScope:
		if e.classad != nil {
			targetClassAd = e.classad.parent
		}
	case ast.RootScope:
		targetClassAd = rootOf(e.classad)
	default:
		targetClassAd = e.classad
	}

	if targetClassAd == nil {
		return NewUndefinedValue()
	}

	// Look up the attribute's expression (not evaluated)
	expr := targetClassAd.lookupInternal(attrRef.Name)
	if expr == nil {
		return NewUndefinedValue()
	}

	// Return the string representation of the expression
	return NewStringValue(expr.String())
}

// evaluateEval handles the eval() function, which parses its argument as a
// ClassAd expression and evaluates it in the context of the current ClassAd.
//
// The argument does not have to be a string. The reference engine converts it
// first (convertValueToStringValue), so an integer, real, boolean, list or
// nested ad is unparsed and the resulting text is parsed back: eval(0) is 0,
// eval(1 + 1) is 2, eval({1, 2}) is { 1,2 }. Only undefined and error fail to
// convert, and a failed conversion is ERROR -- so eval(undefined) is error,
// not undefined.
func (e *Evaluator) evaluateEval(args []ast.Expr) Value {
	if len(args) != 1 {
		return NewErrorValue()
	}

	exprStr, ok := evalArgString(e.Evaluate(args[0]))
	if !ok {
		return NewErrorValue()
	}

	// The parser expects a full ClassAd, so we wrap the expression in a temporary attribute
	// Parse it as "[__eval_tmp = <expression>]" and extract the expression
	wrappedStr := "[__eval_tmp = " + exprStr + "]"

	node, err := parser.Parse(wrappedStr)
	if err != nil {
		return NewErrorValue()
	}

	// The result should be a ClassAd
	classAd, ok := node.(*ast.ClassAd)
	if !ok || len(classAd.Attributes) != 1 {
		return NewErrorValue()
	}

	// Extract the expression from the temporary attribute
	expr := classAd.Attributes[0].Value

	// A partial resolver answers names the caller's compiler could see. It cannot see into a
	// string parsed here, at run time, so the overlay is suppressed for it: a name in the parsed
	// expression resolves against the ad, which is the scope eval evaluates in. Without this,
	// eval("x") would mean the ad's x or an overlaid x depending on whether the enclosing
	// expression happened to mention x somewhere else entirely.
	savedPartial := e.partial
	e.partial = nil
	defer func() { e.partial = savedPartial }()

	// Evaluate the expression in the current context
	return e.Evaluate(expr)
}

// evaluateIfThenElse implements ifThenElse(cond, t, f) with the same lazy,
// number-coercing semantics as the ?: operator (see evaluateConditional): the
// condition's truthiness selects a branch and only that branch is evaluated, so
// a self-referential or erroring unselected branch is never touched
// (ifThenElse(1, 0, B) is 0). Undefined yields undefined; a non-coercible
// condition is an error.
func (e *Evaluator) evaluateIfThenElse(args []ast.Expr) Value {
	if len(args) != 3 {
		return NewErrorValue()
	}
	switch logicalView(e.Evaluate(args[0])) {
	case lsTrue:
		return e.Evaluate(args[1])
	case lsFalse:
		return e.Evaluate(args[2])
	case lsUndef:
		return NewUndefinedValue()
	default:
		return NewErrorValue()
	}
}

// evaluateEvalInEach implements countMatches (wantList=false: the integer count of
// nested ads for which the expression is boolean-true) and evalInEachContext
// (wantList=true: the list of per-ad results). It mirrors evalInEachContext_func in
// src/condor_utils/compat_classad.cpp: arg0 is an expression -- or, as generated for
// GPU matching, an attribute reference resolved to its bound expression -- evaluated
// in the scope of each nested ad in the arg1 list. countMatches never propagates
// undefined/error (an undefined list is 0, a non-matching element is simply not
// counted), which is what lets it drive matchmaking, e.g.
//
//	Requirements = ... && countMatches(MY.RequireGPUs, TARGET.AvailableGPUs) >= RequestGPUs
//
// where the slot advertises AvailableGPUs = { GPUs_tag1, ... } with each GPUs_tagN a
// nested ad, and MY.RequireGPUs is a job expression like `Capability > 4` evaluated
// against each GPU ad. The expression may also name attributes of the job, as
// condor_submit's gpus_minimum_memory does with GlobalMemoryMb >= GPUsMinMemory; see
// evalInNested.
func (e *Evaluator) evaluateEvalInEach(args []ast.Expr, wantList bool) Value {
	if len(args) != 2 {
		return NewErrorValue()
	}
	// If arg0 is an attribute reference, resolve it to its bound expression in the
	// current context so its unqualified refs re-resolve against each nested ad; a
	// failed lookup falls back to evaluating the reference itself (projection).
	evalExpr := args[0]
	if ref, ok := unwrapParens(args[0]).(*ast.AttributeReference); ok {
		if bound, ok := e.lookupBoundExpr(ref); ok {
			evalExpr = bound
		}
	}
	listV := e.Evaluate(args[1])
	if listV.IsUndefined() {
		if wantList {
			return NewUndefinedValue()
		}
		return NewIntValue(0)
	}
	elems, err := listV.listValueIn(e)
	if err != nil {
		return NewErrorValue()
	}
	// The ad the nested ads belong to: the one the list was read in.
	container := listV.list().scope
	if container == nil {
		container = e.classad
	}
	if wantList {
		out := make([]Value, len(elems))
		for i, el := range elems {
			out[i] = e.evalInNested(evalExpr, el, container)
		}
		return NewListValue(out)
	}
	var n int64
	for _, el := range elems {
		if b, ok := boolEquiv(e.evalInNested(evalExpr, el, container)); ok && b {
			n++
		}
	}
	return NewIntValue(n)
}

// evalInNested evaluates expr with the nested ad (elem, which must evaluate to a
// ClassAd) as the innermost scope; a non-ClassAd element yields undefined/error,
// which countMatches simply does not count.
//
// A name the nested ad lacks is looked up in container, the ad it belongs to, and then
// in container's TARGET, which is also the nested ad's TARGET. So when a job evaluates
// an expression over a slot's devices, TARGET there is the job: the reverse of what it
// means in the rest of the job's expression. This mirrors evaluateInContext in
// src/condor_utils/compat_classad.cpp.
func (e *Evaluator) evalInNested(expr ast.Expr, elem Value, container *ClassAd) Value {
	ad, err := elem.ClassAdValue()
	if err != nil {
		if elem.IsUndefined() {
			return NewUndefinedValue()
		}
		return NewErrorValue()
	}
	if container != nil {
		target := e.targetOf(container)
		if target == nil && e.classad != nil && container == e.targetOf(e.classad) {
			// EvalWithContext pairs the ads in one direction only.
			target = e.classad
		}
		// The links go on a copy, as in selectAttr: the ad may be shared.
		ad = &ClassAd{ad: ad.ad, index: ad.index, target: target, parent: container, lexicalParent: true}
	}
	return e.child(ad).Evaluate(expr)
}

// lookupBoundExpr returns the AST expression bound to an attribute reference in the
// context this evaluator evaluates against (MY / unscoped -> this ad; TARGET -> its
// target), or false if the attribute is unbound.
func (e *Evaluator) lookupBoundExpr(ref *ast.AttributeReference) (ast.Expr, bool) {
	ad := e.classad
	if ref.Scope == ast.TargetScope {
		if ad == nil {
			return nil, false
		}
		ad = e.targetOf(ad)
	}
	if ad == nil {
		return nil, false
	}
	ex, ok := ad.Lookup(ref.Name)
	if !ok || ex == nil {
		return nil, false
	}
	return ex.expr, true
}

// boolEquiv reports a value's boolean-equivalent truth (a boolean, or a nonzero
// integer/real), matching the reference engine's IsBooleanValueEquiv; other types
// are not boolean-equivalent.
func boolEquiv(v Value) (val, ok bool) {
	switch v.valueType {
	case BooleanValue, IntegerValue:
		return v.intVal != 0, true
	case RealValue:
		f, _ := v.RealValue()
		return f != 0, true
	}
	return false, false
}

func unwrapParens(e ast.Expr) ast.Expr {
	for {
		p, ok := e.(*ast.ParenExpr)
		if !ok || p.Inner == nil {
			return e
		}
		e = p.Inner
	}
}

// funcArity is the accepted argument-count range of a built-in: [min, max],
// with max == -1 meaning unbounded (variadic).
type funcArity struct {
	min, max int
}

func (a funcArity) accepts(n int) bool {
	return n >= a.min && (a.max < 0 || n <= a.max)
}

// functionArity is the set of built-in function names (lower-cased) the engine
// recognizes, each mapped to its accepted argument-count range. It is used to
// reject an unknown function -- or a known function called with the wrong
// number of arguments -- BEFORE evaluating its arguments, matching the
// reference engine (which checks arity first, so a cyclic/erroring argument to
// a wrong-arity call is never evaluated). It must list every name handled by
// evaluateFunctionCall (the switch below plus the specially-cased
// unparse/eval/ifthenelse); TestKnownFunctionsCoversDispatch guards that they
// stay in sync.
var functionArity = map[string]funcArity{
	"unparse": {1, 1}, "eval": {1, 1}, "ifthenelse": {3, 3},
	"strcat": {0, -1}, "substr": {2, 3}, "size": {1, 1}, "tolower": {1, 1},
	"toupper": {1, 1}, "floor": {1, 1}, "ceiling": {1, 1}, "ceil": {1, 1},
	"round": {1, 1}, "random": {0, 1}, "int": {1, 1}, "real": {1, 1},
	"isundefined": {1, 1}, "iserror": {1, 1}, "isstring": {1, 1},
	"isinteger": {1, 1}, "isreal": {1, 1}, "isboolean": {1, 1},
	"islist": {1, 1}, "isclassad": {1, 1}, "time": {0, 0}, "member": {2, 2},
	"stringlistmember": {2, 3}, "stringlistimember": {2, 3}, "regexp": {2, 3},
	"string": {1, 1}, "bool": {1, 1}, "pow": {2, 2}, "quantize": {2, 2},
	"sum": {1, 1}, "avg": {1, 1}, "min": {1, 1}, "max": {1, 1}, "join": {1, -1},
	"split": {1, 2}, "splitusername": {1, 1}, "splitslotname": {1, 1},
	"strcmp": {2, 2}, "stricmp": {2, 2}, "versioncmp": {2, 2},
	"version_in_range": {3, 3},
	"versionge":        {2, 2}, "versiongt": {2, 2}, "versionle": {2, 2},
	"versionlt": {2, 2}, "versioneq": {2, 2},
	"countmatches": {2, 2}, "evalineachcontext": {2, 2},
	"formattime": {0, 2}, "interval": {1, 1}, "identicalmember": {2, 2},
	"anycompare": {3, 3}, "allcompare": {3, 3}, "stringlistsize": {1, 2},
	"stringlistsum": {1, 2}, "stringlistavg": {1, 2}, "stringlistmin": {1, 2},
	"stringlistmax": {1, 2}, "stringlistsintersect": {2, 3},
	"stringlistsubsetmatch": {2, 3}, "stringlistregexpmember": {2, 4},
	"regexpmember": {2, 3}, "regexps": {3, 4}, "replace": {3, 4},
	"replaceall": {3, 4},
	"textmatch":  {2, 2}, "textmatchall": {1, 1},
}

// evaluateStrcat implements strcat with the reference engine's short-circuit:
// arguments are evaluated left-to-right and evaluation stops at the first
// undefined or error one, so a later cyclic argument is never reached --
// strcat(undefined, A2) with a self-referential A2 is undefined, not error.
// (Lists and ads are concatenable: they stringify via unparse, so strcat does
// not stop on them.) The collected prefix (through the first undefined/error
// value) is handed to builtinStrcat, whose flag logic would have stopped at the
// same point. A cyclic argument reached before any stop still propagates (its
// Evaluate panics) and fails the call.
func (e *Evaluator) evaluateStrcat(argExprs []ast.Expr) Value {
	args := make([]Value, 0, len(argExprs))
	for _, ax := range argExprs {
		v := e.Evaluate(ax)
		args = append(args, v)
		if v.IsUndefined() || v.IsError() {
			break // strcat stops at the first undefined/error argument
		}
	}
	return builtinStrcat(args)
}

// Built-in function evaluation
func (e *Evaluator) evaluateFunctionCall(fc *ast.FunctionCall) Value {
	// Function names are matched case-insensitively, like the reference engine
	// (so SUBSTR, suBstr and substr are the same function).
	funcName := strings.ToLower(fc.Name)

	// Handle unparse() specially - it needs access to the raw AST and ClassAd context
	if funcName == "unparse" {
		return e.evaluateUnparse(fc.Args)
	}

	// Handle eval() specially - it needs to parse and evaluate in the current context
	if funcName == "eval" {
		return e.evaluateEval(fc.Args)
	}

	// Handle ifThenElse() specially - like the ?: operator it evaluates only
	// the selected branch (so ifThenElse(1, 0, B) is 0 and never evaluates a
	// self-referential B), rather than eagerly evaluating all arguments.
	if funcName == "ifthenelse" {
		return e.evaluateIfThenElse(fc.Args)
	}

	// An unknown function, or a known function called with the wrong number of
	// arguments, is an error and its arguments are NOT evaluated, matching the
	// reference engine (which checks arity before evaluating args). So
	// A((A0)) and pow(A0) -- with A0 the attribute itself -- are error without
	// the cyclic argument ever being evaluated.
	arity, known := functionArity[funcName]
	if !known {
		// A registered user-defined function, reached the same way and with the same arity rule. The
		// tree-walking evaluator has to know about them: a UDF that worked only in a compiled program
		// would be a divergence between the two engines, which is the one thing this package does not
		// allow itself.
		if u, udf := lookupUDF(funcName); udf {
			if !u.arity.accepts(len(fc.Args)) {
				return NewErrorValue()
			}
			args := make([]Value, len(fc.Args))
			for i, arg := range fc.Args {
				args[i] = e.Evaluate(arg)
			}
			return callUDF(u, args)
		}
	}
	if !known || !arity.accepts(len(fc.Args)) {
		return NewErrorValue()
	}

	// strcat evaluates its arguments left-to-right and stops at the first one it
	// cannot concatenate (undefined/error/list/ad), so a later cyclic argument
	// is never reached: strcat(undefined, A2) with a cyclic A2 is undefined.
	if funcName == "strcat" {
		return e.evaluateStrcat(fc.Args)
	}

	// countMatches / evalInEachContext evaluate arg0 in the scope of each nested ad
	// in the arg1 list, so they need the raw argument expressions and the current
	// scope rather than pre-evaluated argument values.
	switch funcName {
	case "countmatches":
		return e.evaluateEvalInEach(fc.Args, false)
	case "evalineachcontext":
		return e.evaluateEvalInEach(fc.Args, true)
	case "textmatchall":
		return e.evaluateTextMatchAll(fc.Args)
	}

	// Evaluate all arguments. A cyclic argument propagates (the reference
	// engine's argument Evaluate returns false on a cycle, failing the call):
	// strcmp(undefined, A2) with a cyclic A2 is error, not undefined.
	args := make([]Value, len(fc.Args))
	for i, arg := range fc.Args {
		args[i] = e.Evaluate(arg)
	}

	return applyBuiltin(e, funcName, args)
}

// applyBuiltin dispatches a STRICT built-in to its implementation: a function of
// already-evaluated argument values, with no access to the raw AST and no
// attribute lookup of its own. funcName must already be lower-cased.
//
// The evaluator parameter is NOT a scope for reading attributes. Ten
// list-consuming built-ins (member, identicalMember, sum, avg, min, max, join,
// quantize, anyCompare, allCompare) need one to MATERIALIZE a lazy list argument
// -- a list value built from a literal holds its element expressions plus the ad
// they were written in, and realizing its elements means evaluating them in that
// captured scope (see Value.listValueIn). Nothing here resolves a free attribute
// reference, which is what lets a compiled executor call a built-in at all.
//
// The consequence for a caller with no real scope is precise rather than vague:
// hand these functions a list argument and the list decides its own scope, so the
// evaluator passed here is irrelevant; hand them a non-list and they return ERROR
// before touching it. collections/vm relies on the second half -- see callFuncVec.
//
// The non-strict built-ins -- the ones that are lazy or do need the calling scope
// or the AST (eval, unparse, ifThenElse, strcat, countMatches, evalInEachContext)
// -- are handled by evaluateFunctionCall before it gets here and never reach this
// table. classad.StrictFunction is the predicate that keeps those two sets in
// agreement; see its comment for the rule.
//
// Arity is NOT checked here: evaluateFunctionCall checks it before evaluating any
// argument (an arity error must not evaluate a cyclic argument), and the compiler
// checks it at compile time. An unknown name still returns ERROR, so a direct
// caller cannot fall off the end of the table.
func applyBuiltin(e *Evaluator, funcName string, args []Value) Value {
	// Dispatch to the appropriate function (funcName is already lower-cased)
	switch funcName {
	// String functions
	case "strcat":
		return builtinStrcat(args)
	case "substr":
		return builtinSubstr(args)
	case "size":
		return builtinSize(args)
	case "tolower":
		return builtinToLower(args)
	case "toupper":
		return builtinToUpper(args)

	// Math functions
	case "floor":
		return builtinFloor(args)
	case "ceiling", "ceil":
		return builtinCeiling(args)
	case "round":
		return builtinRound(args)
	case "random":
		return builtinRandom(args)
	case "int":
		return builtinInt(args)
	case "real":
		return builtinReal(args)

	// Type checking functions
	case "isundefined":
		return builtinIsUndefined(args)
	case "iserror":
		return builtinIsError(args)
	case "isstring":
		return builtinIsString(args)
	case "isinteger":
		return builtinIsInteger(args)
	case "isreal":
		return builtinIsReal(args)
	case "isboolean":
		return builtinIsBoolean(args)
	case "islist":
		return builtinIsList(args)
	case "isclassad":
		return builtinIsClassAd(args)

	// Time functions
	case "time":
		return builtinTime(args)

	// List functions
	case "member":
		return builtinMember(e, args)
	case "stringlistmember":
		return builtinStringListMember(args)
	case "stringlistimember":
		return builtinStringListIMember(args)

	// Pattern matching functions
	case "regexp":
		return builtinRegexp(args)
	case "textmatch":
		return builtinTextMatch(e, args)

	// Control flow functions
	// ifThenElse is handled lazily before argument evaluation (above).

	// Type conversion functions
	case "string":
		return builtinString(args)
	case "bool":
		return builtinBool(args)

	// Math functions
	case "pow":
		return builtinPow(args)
	case "quantize":
		return builtinQuantize(e, args)

	// List aggregation functions
	case "sum":
		return builtinSum(e, args)
	case "avg":
		return builtinAvg(e, args)
	case "min":
		return builtinMin(e, args)
	case "max":
		return builtinMax(e, args)

	// String manipulation functions
	case "join":
		return builtinJoin(e, args)
	case "split":
		return builtinSplit(args)
	case "splitusername":
		return builtinSplitUserName(args)
	case "splitslotname":
		return builtinSplitSlotName(args)
	case "strcmp":
		return builtinStrcmp(args)
	case "stricmp":
		return builtinStricmp(args)

	// Version comparison functions. The reference engine spells the per-operator
	// helpers versionGT/GE/LT/LE/EQ (camelCase, case-sensitive); Go's dispatch is
	// case-insensitive, so we accept any casing (versionGE, versionge, ...). Being
	// more lenient about spelling never turns a valid query into an invalid one,
	// and it lets real queries -- e.g. versionGE(split(CondorVersion)[1], "25.0")
	// -- work instead of erroring on an unknown function.
	case "versioncmp":
		return builtinVersioncmp(args)
	case "version_in_range":
		return builtinVersionInRange(args)
	case "versionge":
		return builtinVersionRelational(args, func(c int) bool { return c >= 0 })
	case "versiongt":
		return builtinVersionRelational(args, func(c int) bool { return c > 0 })
	case "versionle":
		return builtinVersionRelational(args, func(c int) bool { return c <= 0 })
	case "versionlt":
		return builtinVersionRelational(args, func(c int) bool { return c < 0 })
	case "versioneq":
		return builtinVersionRelational(args, func(c int) bool { return c == 0 })

	// Time formatting functions
	case "formattime":
		return builtinFormatTime(args)
	case "interval":
		return builtinInterval(args)

	// List comparison functions
	case "identicalmember":
		return builtinIdenticalMember(e, args)
	case "anycompare":
		return builtinAnyCompare(e, args)
	case "allcompare":
		return builtinAllCompare(e, args)

	// StringList functions
	case "stringlistsize":
		return builtinStringListSize(args)
	case "stringlistsum":
		return builtinStringListSum(args)
	case "stringlistavg":
		return builtinStringListAvg(args)
	case "stringlistmin":
		return builtinStringListMin(args)
	case "stringlistmax":
		return builtinStringListMax(args)
	case "stringlistsintersect":
		return builtinStringListsIntersect(args)
	case "stringlistsubsetmatch":
		return builtinStringListSubsetMatch(args)
	case "stringlistregexpmember":
		return builtinStringListRegexpMember(args)

	// Regex functions
	case "regexpmember":
		return builtinRegexpMember(e, args)
	case "regexps":
		return builtinRegexps(args)
	case "replace":
		return builtinReplace(args)
	case "replaceall":
		return builtinReplaceAll(args)

	default:
		// Unknown function
		return NewErrorValue()
	}
}
