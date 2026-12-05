package classad

import "math"

// Footprint is a measure of how large a value is, in bytes: eight for any scalar, an ad included,
// plus a string's length; and for a list, eight plus its elements' footprints, counted through nested
// lists. A list that holds one list twice counts it twice, which is the point: that is how
// large the value is when it is printed or sent, however little memory the sharing takes. It
// saturates at math.MaxInt64.
//
// A list's footprint is computed once and cached on the list, so asking again is constant time and
// a list built by nesting one list inside another many times is measured in time proportional to the
// distinct lists, not to the leaves. A LAZY list -- one read from an ad, whose elements are
// expressions not yet evaluated -- is measured without evaluating them, at eight bytes an element.
func (v Value) Footprint() int64 {
	switch v.valueType {
	case StringValue:
		return 8 + int64(len(v.strVal))
	case ListValue:
		return v.list().footprintOf()
	}
	return 8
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
	if n < math.MaxInt64 {
		ld.footprint.Store(n + 1)
	}
	return n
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

// MaterializeLists returns v with every lazy list in it -- at any depth of nesting -- replaced by an
// eager one whose elements were evaluated as part of e's evaluation, inheriting e's settings
// (DisableCurrentTime, the target binding). A value with no lazy list in it is returned as it is.
// Lists shared within v are materialized once each.
//
// A caller handing a value out of an evaluation it controls uses it so the value cannot evaluate
// anything later, under some other evaluator's settings.
func (e *Evaluator) MaterializeLists(v Value) Value {
	out, _ := e.materialize(v, map[*listData]materialized{})
	return out
}

type materialized struct {
	v       Value
	changed bool
}

func (e *Evaluator) materialize(v Value, seen map[*listData]materialized) (Value, bool) {
	if v.valueType != ListValue {
		return v, false
	}
	ld := v.list()
	if done, ok := seen[ld]; ok {
		return done.v, done.changed
	}
	changed := ld.exprs != nil
	els, err := v.listValueIn(e)
	if err != nil {
		return v, false // unreachable: v is a list
	}
	out := els
	for i, el := range els {
		m, c := e.materialize(el, seen)
		if c {
			if !changed {
				out = append([]Value(nil), els...)
				changed = true
			}
			out[i] = m
		}
	}
	res := v
	if changed {
		res = NewListValue(out)
	}
	seen[ld] = materialized{res, changed}
	return res, changed
}
