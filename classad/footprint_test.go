package classad

import (
	"math"
	"testing"
)

func TestFootprint(t *testing.T) {
	for _, tc := range []struct {
		v    Value
		want int64
	}{
		{NewIntValue(1), 8},
		{NewStringValue("abc"), 11},
		{NewUndefinedValue(), 8},
		{NewListValue(nil), 8},
		{NewListValue([]Value{NewIntValue(1), NewStringValue("ab")}), 8 + 8 + 10},
	} {
		if got := tc.v.Footprint(); got != tc.want {
			t.Errorf("Footprint(%s) = %d, want %d", tc.v, got, tc.want)
		}
	}
	// A list nested in itself sixty-four times counts every leaf, saturates, and is measured in time
	// proportional to the distinct lists.
	l := NewListValue([]Value{NewIntValue(1)})
	for i := 0; i < 64; i++ {
		l = NewListValue([]Value{l, l})
	}
	if got := l.Footprint(); got != math.MaxInt64 {
		t.Errorf("a list with 2^64 leaves has footprint %d, want saturation", got)
	}
}

func TestMaterializeListsHonoursTheEvaluator(t *testing.T) {
	ad, err := Parse(`[L = {CurrentTime, 1}]`)
	if err != nil {
		t.Fatal(err)
	}
	lazy := ad.EvaluateAttr("L")
	shared := NewListValue([]Value{lazy, lazy, NewIntValue(2)})
	ev := NewEvaluator(nil)
	ev.DisableCurrentTime()
	out := ev.MaterializeLists(shared)
	els, _ := out.ListValue()
	for _, i := range []int{0, 1} {
		inner, _ := els[i].ListValue() // a fresh, clock-on read: must find values, not expressions
		if !inner[0].IsUndefined() {
			t.Errorf("element %d: CurrentTime = %s after materializing with the clock off", i, inner[0])
		}
	}
	eager := NewListValue([]Value{NewIntValue(1)})
	if got := ev.MaterializeLists(eager); got.list() != eager.list() {
		t.Error("a list with nothing lazy in it was copied")
	}
}
