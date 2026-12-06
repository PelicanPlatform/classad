package classad

import "math"

// Footprint is a measure of how large a value is, in bytes: eight for any scalar, plus a string's
// length; eight plus the length of its unparsed text for an ad; and for a list, eight plus its
// elements' footprints, counted through nested lists. A list that holds one list twice counts it
// twice, which is the point: that is how large the value is when it is printed or sent, however
// little memory the sharing takes. It saturates at math.MaxInt64.
//
// A list's footprint is computed once and cached on the list, so asking again is constant time and
// a list built by nesting one list inside another many times is measured in time proportional to the
// distinct lists, not to the leaves.
//
// A LAZY list -- one read from an ad, whose elements are expressions not yet evaluated -- is measured
// without evaluating them, at eight bytes an element: what it holds is source text and a scope, and
// what its elements evaluate to is not known until someone evaluates them. A caller that needs the
// size of what a value will become uses Capture, which evaluates.
func (v Value) Footprint() int64 {
	switch v.valueType {
	case StringValue:
		return 8 + int64(len(v.strVal))
	case ListValue:
		return v.list().footprintOf()
	case ClassAdValue:
		if ad, err := v.ClassAdValue(); err == nil && ad != nil {
			return satAdd(8, int64(len(ad.unparse(true))))
		}
	}
	return 8
}

// ListLen is the number of elements in a list value, without evaluating any of them, and 0 for any
// other value.
func (v Value) ListLen() int {
	if v.valueType != ListValue {
		return 0
	}
	return v.listLen()
}

func (ld *listData) footprintOf() int64 {
	if c := ld.footprint.Load(); c != 0 {
		return c - 1
	}
	var n int64 = 8
	if ld.exprs != nil {
		n = satAdd(n, satMul(8, int64(len(ld.exprs))))
	} else {
		for _, e := range ld.vals {
			n = satAdd(n, e.Footprint())
		}
	}
	ld.setFootprint(n)
	return n
}

func (ld *listData) setFootprint(n int64) {
	if n < math.MaxInt64 {
		ld.footprint.Store(n + 1)
	}
}

// captured reports whether a list is known to hold no lazy list at any depth, computing and caching
// the answer. A lazy list is not captured; an eager one is when every list element is.
func (ld *listData) captured() bool {
	switch ld.lazyInside.Load() {
	case 1:
		return true
	case 2:
		return false
	}
	ok := ld.exprs == nil
	if ok {
		for _, e := range ld.vals {
			if e.valueType == ListValue && !e.list().captured() {
				ok = false
				break
			}
		}
	}
	if ok {
		ld.lazyInside.Store(1)
	} else {
		ld.lazyInside.Store(2)
	}
	return ok
}

func satAdd(a, b int64) int64 {
	if a > math.MaxInt64-b {
		return math.MaxInt64
	}
	return a + b
}

func satMul(a, b int64) int64 {
	if b != 0 && a > math.MaxInt64/b {
		return math.MaxInt64
	}
	return a * b
}

// Capture returns v with every lazy list in it, at any depth, replaced by an eager list whose
// elements were evaluated as part of e's evaluation (inheriting DisableCurrentTime and the target
// binding), together with the work that took. The result's Footprint is then the size of what it
// holds, not of the source text it was read from.
//
// IT IS BOUNDED. work counts one unit for every element evaluated or visited and, for an ad, one per
// 64 bytes of its text; ok is false, and the value is not to be used, as soon as work passes
// maxWork or the captured value's footprint passes maxBytes. A self-referential list -- an ad with
// `A = {A, A}` -- evaluates to a new lazy list at every level, so without the bound capturing one
// would not end; with it, it ends at maxWork.
//
// A value already captured -- no lazy list anywhere in it -- costs nothing to capture again: the
// answer is cached on each list. Lists shared within v are captured once each.
func (e *Evaluator) Capture(v Value, maxWork, maxBytes int64) (out Value, work int64, ok bool) {
	c := capturer{e: e, maxWork: maxWork, maxBytes: maxBytes, seen: map[*listData]Value{}}
	out, fp := c.value(v)
	if c.over {
		return NewErrorValue(), c.work, false
	}
	if fp > maxBytes {
		return NewErrorValue(), c.work, false
	}
	return out, c.work, true
}

type capturer struct {
	e                 *Evaluator
	maxWork, maxBytes int64
	work              int64
	over              bool
	seen              map[*listData]Value
}

func (c *capturer) charge(n int64) {
	c.work = satAdd(c.work, n)
	if c.work > c.maxWork {
		c.over = true
	}
}

// value captures one value, returning it and its footprint.
func (c *capturer) value(v Value) (Value, int64) {
	if c.over {
		return v, 0
	}
	switch v.valueType {
	case ClassAdValue:
		fp := v.Footprint()
		c.charge(fp / 64)
		return v, fp
	case ListValue:
	default:
		return v, v.Footprint()
	}
	ld := v.list()
	if ld.captured() {
		return v, ld.footprintOf()
	}
	if done, ok := c.seen[ld]; ok {
		return done, done.list().footprintOf()
	}
	var els []Value
	if ld.exprs != nil {
		c.charge(int64(len(ld.exprs)))
		if c.over {
			return v, 0
		}
		var err error
		if els, err = v.listValueIn(c.e); err != nil {
			c.over = true
			return v, 0
		}
	} else {
		c.charge(int64(len(ld.vals)))
		els = append([]Value(nil), ld.vals...)
	}
	var fp int64 = 8
	for i, el := range els {
		var efp int64
		els[i], efp = c.value(el)
		fp = satAdd(fp, efp)
		if c.over {
			return v, 0
		}
		if fp > c.maxBytes {
			c.over = true
			return v, 0
		}
	}
	out := NewListValue(els)
	old := out.list()
	old.setFootprint(fp)
	old.lazyInside.Store(1)
	c.seen[ld] = out
	return out, fp
}
