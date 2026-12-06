package classad

import (
	"math"
	"strings"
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

func TestCaptureEvaluatesLazyListsUnderTheEvaluator(t *testing.T) {
	ad, err := Parse(`[S = "0123456789"; L = {CurrentTime, S, {S, S}}]`)
	if err != nil {
		t.Fatal(err)
	}
	lazy := ad.EvaluateAttr("L")
	if got := lazy.Footprint(); got != 8+3*8 {
		t.Fatalf("a lazy list's footprint = %d, want its shallow 32", got)
	}
	shared := NewListValue([]Value{lazy, lazy})
	ev := NewEvaluator(nil)
	ev.DisableCurrentTime()
	out, work, ok := ev.Capture(shared, 1000, 1<<20)
	if !ok {
		t.Fatal("capture of a small list failed")
	}
	els, _ := out.ListValue()
	inner, _ := els[0].ListValue() // a fresh, clock-on read: must find values, not expressions
	if !inner[0].IsUndefined() {
		t.Errorf("CurrentTime = %s after capturing with the clock off", inner[0])
	}
	// {undefined, "0123456789", {"0123456789", "0123456789"}}: 8 + 8 + 18 + (8 + 18 + 18) = 78, twice.
	if got, want := out.Footprint(), int64(8+2*78); got != want {
		t.Errorf("captured footprint = %d, want %d", got, want)
	}
	if work == 0 {
		t.Error("capturing evaluated elements and charged nothing")
	}
	// Captured once, free the second time.
	if again, w, _ := ev.Capture(out, 1000, 1<<20); w != 0 || again.list() != out.list() {
		t.Errorf("capturing a captured value cost %d and copied=%v", w, again.list() != out.list())
	}
}

func TestCaptureIsBounded(t *testing.T) {
	ad, err := Parse(`[A = {A, A}; S = "` + strings.Repeat("x", 100) + `"; L = {S, S, S}]`)
	if err != nil {
		t.Fatal(err)
	}
	ev := NewEvaluator(nil)
	if _, work, ok := ev.Capture(ad.EvaluateAttr("A"), 10000, 1<<40); ok || work <= 10000 {
		t.Errorf("a self-referential list captured: ok=%v work=%d", ok, work)
	}
	if _, _, ok := ev.Capture(ad.EvaluateAttr("L"), 1<<20, 200); ok {
		t.Error("a list of 324 bytes captured under a 200-byte limit")
	}
	if _, _, ok := ev.Capture(ad.EvaluateAttr("L"), 1<<20, 400); !ok {
		t.Error("a list of 324 bytes did not capture under a 400-byte limit")
	}
}

func TestFootprintOfAnAdIsItsText(t *testing.T) {
	ad, err := Parse(`[Blob = "` + strings.Repeat("y", 4096) + `"]`)
	if err != nil {
		t.Fatal(err)
	}
	if fp := NewClassAdValue(ad).Footprint(); fp < 4096 {
		t.Errorf("an ad holding 4 KiB has footprint %d", fp)
	}
}
