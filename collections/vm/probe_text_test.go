package vm

import (
	"reflect"
	"testing"
)

// TestTextProbeRequirements checks the requirements a text probe carries for each term form, and
// that a query with no positive term -- including one of only *s -- yields no probe.
func TestTextProbeRequirements(t *testing.T) {
	for _, tc := range []struct {
		expr string
		want *TextProbe // nil: no probe
	}{
		{`textMatch(A, "mem*")`, &TextProbe{Attrs: []string{"A"}, Prefixes: []string{"mem"}}},
		{`textMatch(A, "*morales*")`, &TextProbe{Attrs: []string{"A"}, Substrings: []string{"morales"}}},
		{`textMatch(A, "*morales")`, &TextProbe{Attrs: []string{"A"}, Suffixes: []string{"morales"}}},
		{`textMatch({A, B}, "*ap2140@uw*")`, &TextProbe{Attrs: []string{"A", "B"}, Prefixes: []string{"uw"}, Suffixes: []string{"ap2140"}}},
		{`textMatchAll("\"*a b c*\" -*d* e")`, &TextProbe{All: true, Exact: []string{"b", "e"}, Prefixes: []string{"c"}, Suffixes: []string{"a"}}},
		{`textMatch(A, ("*x*"))`, &TextProbe{Attrs: []string{"A"}, Substrings: []string{"x"}}},
		{`textMatch(A, "-*morales*")`, nil},
		{`textMatch(A, "*")`, nil},
		{`textMatch(A, "** *-*")`, nil},
	} {
		q, err := Parse(tc.expr)
		if err != nil {
			t.Fatalf("%s: %v", tc.expr, err)
		}
		var got *TextProbe
		for _, p := range q.Probes() {
			if p.Op == TextOp {
				got = p.Text
			}
		}
		if !reflect.DeepEqual(got, tc.want) {
			t.Errorf("%s: probe %+v, want %+v", tc.expr, got, tc.want)
		}
	}
}
