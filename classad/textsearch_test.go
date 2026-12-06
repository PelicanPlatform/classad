package classad

import (
	"reflect"
	"strings"
	"testing"
)

func TestTextTokens(t *testing.T) {
	cases := []struct {
		in   string
		want []string
	}{
		{"", nil},
		{"   ", nil},
		{"Hello, World!", []string{"hello", "world"}},
		{"/home/alice/run_42.sh", []string{"home", "alice", "run", "42", "sh"}},
		{"slot1_1@e2340.chtc.wisc.edu", []string{"slot1", "1", "e2340", "chtc", "wisc", "edu"}},
		{"Über straße", []string{"über", "straße"}},
		{"ÉCOLE", []string{"école"}},
		{"a" + strings.Repeat("b", 100), []string{"a" + strings.Repeat("b", TextMaxTokenLen-1)}},
		// A cut never splits a rune: 63 ASCII bytes then a 2-byte rune is 65 bytes, cut to 63.
		{strings.Repeat("x", 63) + "é", []string{strings.Repeat("x", 63)}},
	}
	for _, c := range cases {
		if got := TextTokens(c.in); !reflect.DeepEqual(got, c.want) {
			t.Errorf("TextTokens(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}

func TestParseTextQuery(t *testing.T) {
	cases := []struct {
		in   string
		want []TextTerm
	}{
		{"", nil},
		{"memory", []TextTerm{{Tokens: []string{"memory"}}}},
		{"Memory LIMIT", []TextTerm{{Tokens: []string{"memory"}}, {Tokens: []string{"limit"}}}},
		{"mem*", []TextTerm{{Tokens: []string{"mem"}, Prefix: true}}},
		{"-hold", []TextTerm{{Tokens: []string{"hold"}, Negate: true}}},
		{`"gone over" memory`, []TextTerm{{Tokens: []string{"gone", "over"}}, {Tokens: []string{"memory"}}}},
		{`-"gone over"`, []TextTerm{{Tokens: []string{"gone", "over"}, Negate: true}}},
		{`"exit cod*"`, []TextTerm{{Tokens: []string{"exit", "cod"}, Prefix: true}}},
		{"run_42", []TextTerm{{Tokens: []string{"run", "42"}}}},
		{`"unterminated phrase`, []TextTerm{{Tokens: []string{"unterminated", "phrase"}}}},
		{"- --- ***", nil},
	}
	for _, c := range cases {
		if got := ParseTextQuery(c.in).Terms; !reflect.DeepEqual(got, c.want) {
			t.Errorf("ParseTextQuery(%q) = %+v, want %+v", c.in, got, c.want)
		}
	}
}

func TestTextQueryRequired(t *testing.T) {
	exact, prefixes := ParseTextQuery(`"exit cod*" -hold memory mem*`).Required()
	if !reflect.DeepEqual(exact, []string{"exit", "memory"}) || !reflect.DeepEqual(prefixes, []string{"cod", "mem"}) {
		t.Fatalf("Required = %q, %q", exact, prefixes)
	}
}

func TestTextQueryMatch(t *testing.T) {
	doc := []string{"Job has gone over memory limit of 2048 megabytes.", "/home/alice/run_42.sh"}
	cases := []struct {
		q    string
		want bool
	}{
		{"memory", true},
		{"MEMORY Limit", true},
		{"memory disk", false},
		{"mega*", true},
		{"megx*", false},
		{`"gone over memory"`, true},
		{`"memory gone"`, false},
		{`"over mem*"`, true},
		{"run_42", true},
		{"run_43", false},
		{"memory -alice", false},
		{"memory -bob", true},
		{"-bob", false}, // no positive term: matches nothing
		{"", false},
		// A phrase may not span two fields.
		{`"megabytes home"`, false},
	}
	for _, c := range cases {
		if got := ParseTextQuery(c.q).Match(doc); got != c.want {
			t.Errorf("Match(%q) = %v, want %v", c.q, got, c.want)
		}
	}
}

func TestTextMatchBuiltins(t *testing.T) {
	ad, err := ParseOld(`HoldReason = "Job has gone over memory limit"
Cmd = "/home/alice/run.sh"
Args = "--input data.csv"
ClaimId = "secret-token-xyz"
Count = 3
Derived = strcat("comp", "uted")
Owner = "alice"`)
	if err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		expr string
		want string
	}{
		{`textMatch(HoldReason, "memory")`, "true"},
		{`textMatch(HoldReason, "disk")`, "false"},
		{`textMatch({Cmd, Args}, "alice data")`, "true"},
		{`textMatch({Cmd, Args}, "alice disk")`, "false"},
		{`textMatch({Cmd, Missing}, "alice")`, "true"},
		{`textMatch({Count, Missing}, "3")`, "false"}, // non-string elements are not fields
		{`textMatch(Missing, "alice")`, "undefined"},
		{`textMatch(Cmd, Missing)`, "undefined"},
		{`textMatch(Count, "3")`, "error"},
		{`textMatch(Cmd, 3)`, "error"},
		{`textMatch(Derived, "computed")`, "true"}, // the subject is evaluated
		{`TEXTMATCH(Cmd, "ALICE")`, "true"},
		{`textMatchAll("memory alice")`, "true"},
		{`textMatchAll("csv")`, "true"},
		{`textMatchAll("secret")`, "false"},   // private attributes are not searched
		{`textMatchAll("computed")`, "false"}, // expressions are not evaluated
		{`textMatchAll("comp*")`, "false"},
		{`textMatchAll(Missing)`, "undefined"},
		{`textMatchAll(3)`, "error"},
		{`textMatchAll("-alice")`, "false"},
	}
	for _, c := range cases {
		e, err := ParseExpr(c.expr)
		if err != nil {
			t.Fatalf("%s: %v", c.expr, err)
		}
		v := e.Eval(ad)
		if got := v.String(); got != c.want {
			t.Errorf("%s = %s, want %s", c.expr, got, c.want)
		}
	}
}

func TestTextMatchStrictness(t *testing.T) {
	if !StrictFunction("textMatch", 2) {
		t.Error("textMatch should compile natively")
	}
	if StrictFunction("textMatchAll", 1) {
		t.Error("textMatchAll needs the scope and must be delegated")
	}
	if !ReadsWholeAd("TextMatchAll") || !ReadsWholeAd("eval") || ReadsWholeAd("textMatch") {
		t.Error("ReadsWholeAd misclassifies")
	}
}
