package classad

import "testing"

// TestInsertValueRoundTrips pins that a value inserted by InsertValue evaluates back to itself
// for every kind, the list and the nested ad included, and that an expression over it reads it.
func TestInsertValueRoundTrips(t *testing.T) {
	src, err := Parse(`[ i = 3; r = 2.5; s = "Ab"; b = true; l = { 1, "x", { 2 }, [ q = 4 ] }; n = [ a = 1; c = "z" ] ]`)
	if err != nil {
		t.Fatal(err)
	}
	scope := New()
	for _, name := range []string{"i", "r", "s", "b", "l", "n"} {
		scope.InsertValue(name, src.EvaluateAttr(name))
	}
	scope.InsertValue("u", NewUndefinedValue())
	scope.InsertValue("e", NewErrorValue())

	for _, name := range []string{"i", "r", "s", "b", "l", "n"} {
		want, got := src.EvaluateAttr(name), scope.EvaluateAttr(name)
		if got.String() != want.String() || got.Type() != want.Type() {
			t.Errorf("%s: got %s (%v), want %s (%v)", name, got, got.Type(), want, want.Type())
		}
	}
	if v := scope.EvaluateAttr("u"); !v.IsUndefined() {
		t.Errorf("u: got %s, want undefined", v)
	}
	if v := scope.EvaluateAttr("e"); !v.IsError() {
		t.Errorf("e: got %s, want error", v)
	}
	for expr, want := range map[string]string{
		`size(l)`:       "4",
		`l[3].q`:        "4",
		`n.c`:           `"z"`,
		`isReal(r * 2)`: "true",
		`i / 2`:         "1",
		`toUpper(s)`:    `"AB"`,
		`isReal(r)`:     "true",
		`isList(l)`:     "true",
		`isClassAd(n)`:  "true",
	} {
		ex, err := ParseExpr(expr)
		if err != nil {
			t.Fatal(err)
		}
		if got := ex.Eval(scope).String(); got != want {
			t.Errorf("%s = %s, want %s", expr, got, want)
		}
	}
}
