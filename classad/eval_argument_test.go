package classad

import "testing"

// TestEvalConvertsItsArgument guards that eval() converts a non-string
// argument the way the reference engine's convertValueToStringValue does,
// rather than refusing everything that is not already a string.
//
// The wanted values were measured against HTCondor's libclassad (26.3.0)
// through the config macro $EVAL, which reaches this function.
func TestEvalConvertsItsArgument(t *testing.T) {
	cases := []struct {
		arg  string
		want string
	}{
		// Already a string: taken as it stands and parsed, not quoted.
		{`"1+1"`, "2"},
		{`"x"`, "undefined"}, // parses as an attribute reference

		// Converted, then parsed back.
		{`0`, "0"},
		{`1 + 1`, "2"},
		{`true`, "true"},
		{`1.5`, "1.500000000000000E+00"},
		{`{1, 2}`, "{ 1,2 }"},
		{`[a = 1]`, "[ a = 1 ]"},
		{`eval(0)`, "0"},

		// Not convertible: ERROR, including undefined, which does NOT come
		// back as undefined.
		{`undefined`, "error"},
		{`error`, "error"},
		{`nosuchattr`, "error"},
	}
	for _, c := range cases {
		ad, err := Parse(`[ r = eval(` + c.arg + `) ]`)
		if err != nil {
			t.Errorf("eval(%s): parse: %v", c.arg, err)
			continue
		}
		got, ok := ad.EvaluateAttr("r").Unparse()
		if !ok {
			t.Errorf("eval(%s): result does not unparse", c.arg)
			continue
		}
		if got != c.want {
			t.Errorf("eval(%s) = %s, want %s", c.arg, got, c.want)
		}
	}
}
