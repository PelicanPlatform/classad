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
		{`textMatch(HoldReason, "*emor* *imit")`, "true"},
		{`textMatch(HoldReason, "\"*one over mem*\"")`, "true"},
		{`textMatch(HoldReason, "-*emor* gone")`, "false"},
		{`textMatchAll("*lic* *put")`, "true"},
		{`textMatchAll("*ecre*")`, "false"}, // private attributes are not searched
		{`textMatchAll("*")`, "false"},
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

func TestParseTextQuerySubstring(t *testing.T) {
	cases := []struct {
		in   string
		want []TextTerm
	}{
		{"*morales*", []TextTerm{{Tokens: []string{"morales"}, Prefix: true, Suffix: true}}},
		{"*morales", []TextTerm{{Tokens: []string{"morales"}, Suffix: true}}},
		{"**morales**", []TextTerm{{Tokens: []string{"morales"}, Prefix: true, Suffix: true}}},
		{"-*morales*", []TextTerm{{Tokens: []string{"morales"}, Prefix: true, Suffix: true, Negate: true}}},
		// A bare word of several tokens is a phrase, its first token a suffix and its last a prefix.
		{"*ap2140@uw*", []TextTerm{{Tokens: []string{"ap2140", "uw"}, Prefix: true, Suffix: true}}},
		{"*foo.bar.baz", []TextTerm{{Tokens: []string{"foo", "bar", "baz"}, Suffix: true}}},
		{`"*gone over mem*"`, []TextTerm{{Tokens: []string{"gone", "over", "mem"}, Prefix: true, Suffix: true}}},
		{`" *gone over "`, []TextTerm{{Tokens: []string{"gone", "over"}, Suffix: true}}},
		// A * applies to the nearest token across separators; between words it is a separator.
		{"*.edu", []TextTerm{{Tokens: []string{"edu"}, Suffix: true}}},
		{".*edu", []TextTerm{{Tokens: []string{"edu"}, Suffix: true}}},
		{"edu*.", []TextTerm{{Tokens: []string{"edu"}, Prefix: true}}},
		{"@*wisc.edu.*", []TextTerm{{Tokens: []string{"wisc", "edu"}, Prefix: true, Suffix: true}}},
		{" *edu", []TextTerm{{Tokens: []string{"edu"}, Suffix: true}}},
		{".edu", []TextTerm{{Tokens: []string{"edu"}}}},
		{"foo*bar", []TextTerm{{Tokens: []string{"foo", "bar"}}}},
		{"*foo*bar*", []TextTerm{{Tokens: []string{"foo", "bar"}, Prefix: true, Suffix: true}}},
		{"*Über*", []TextTerm{{Tokens: []string{"über"}, Prefix: true, Suffix: true}}},
		// Terms with no token are dropped.
		{"*", nil},
		{"**", nil},
		{"*-*", nil},
		{"-*", nil},
		{`"*"`, nil},
		{"* *foo", []TextTerm{{Tokens: []string{"foo"}, Suffix: true}}},
	}
	for _, c := range cases {
		if got := ParseTextQuery(c.in).Terms; !reflect.DeepEqual(got, c.want) {
			t.Errorf("ParseTextQuery(%q) = %+v, want %+v", c.in, got, c.want)
		}
	}
}

func TestTextQueryRequirements(t *testing.T) {
	q := ParseTextQuery(`"*exit cod*" -*hold* memory *mor* *ales "*a b c" x*`)
	want := TextRequirements{
		Exact:      []string{"memory", "b", "c"},
		Prefixes:   []string{"cod", "x"},
		Suffixes:   []string{"exit", "ales", "a"},
		Substrings: []string{"mor"},
	}
	if got := q.Requirements(); !reflect.DeepEqual(got, want) {
		t.Fatalf("Requirements = %+v, want %+v", got, want)
	}
	// Required keeps its two results and leaves the newer kinds out.
	exact, prefixes := q.Required()
	if !reflect.DeepEqual(exact, want.Exact) || !reflect.DeepEqual(prefixes, want.Prefixes) {
		t.Fatalf("Required = %q, %q", exact, prefixes)
	}
	for _, q := range []string{"", "*", "-foo", "-*foo*"} {
		if r := ParseTextQuery(q).Requirements(); !r.Empty() {
			t.Errorf("Requirements(%q) = %+v, want empty", q, r)
		}
	}
	if r := ParseTextQuery("*foo").Requirements(); r.Empty() {
		t.Error("a suffix requirement reported empty")
	}
}

func TestTextQueryMatchSubstring(t *testing.T) {
	long := strings.Repeat("h", 60) + "abcdefghij" // 70 bytes: posted as its first 64
	doc := []string{
		"Owner damorales4 at ap2140.uw.osg-htc.org",
		"/home/alice/run_42.sh",
		"Größe ÜBERmaß",
		long,
	}
	cases := []struct {
		q    string
		want bool
	}{
		{"*morales*", true},
		{"morales", false},
		{"morales*", false},
		{"*morales", false},
		{"*morales4", true},
		{"*MORALES4*", true},
		{"*damorales4*", true}, // a substring may be the whole token
		{"*xmorales*", false},
		{"*42", true},
		{"*ali*", true},
		{"*lic", false},
		{"*lice", true},
		// Phrases: the first token may match as a suffix, the last as a prefix.
		{"*ap2140@uw*", true},
		{"*p2140@uw*", true},
		{"*p2140@w*", false}, // uw must begin with w
		{"*p214@uw*", false}, // ap2140 must end with p214
		{`"*2140 uw osg*"`, true},
		{`"*2140 u osg*"`, false}, // middle tokens are exact
		{"*home/alice/run*", true},
		{"*ome.alice", true},
		{"*ome.alic", false},
		{"*morales4 at ap*", true},
		{`"*morales4 at ap*"`, true},
		{"*rales4.at.ap2140.uw.osg.htc.org", true},
		{"*rales4 at", true}, // two terms: *rales4, at
		// A phrase never spans two fields.
		{`"*sh größ*"`, false},
		// Negation.
		{"alice -*morales*", false},
		{"alice -*xyz*", true},
		{"-*morales*", false}, // no positive term
		// Unicode: lower-cased like the text, compared at rune boundaries.
		{"*RÖß*", true},
		{"*ößE", true},
		{"*ross*", false},
		{"*ermaß", true},
		{"*ÜBER*", true},
		{"*öß*", true},
		// The 64-byte cut: a token is its first TextMaxTokenLen bytes.
		{"*hhhhabc*", true},
		{"*hhhhabcd", true},
		{"*abcdefghij", false}, // its real end was cut away
		{"*ghij*", false},
		{"*" + long + "*", true}, // the query word is cut the same way
		// Degenerate queries match nothing.
		{"*", false},
		{"**", false},
		{"*-*", false},
		{"* -*", false},
		{"* alice", true}, // the * is dropped, alice remains
	}
	for _, c := range cases {
		if got := ParseTextQuery(c.q).Match(doc); got != c.want {
			t.Errorf("Match(%q) = %v, want %v", c.q, got, c.want)
		}
	}
}

// TestTextMatchSubstringFeatureProbe pins the constraint a client uses to tell a server that
// understands *word* from one that does not: an older parser read "*morales*" as the prefix term
// morales*, which "xmoralesx" does not satisfy.
func TestTextMatchSubstringFeatureProbe(t *testing.T) {
	e, err := ParseExpr(`textMatch("xmoralesx", "*morales*")`)
	if err != nil {
		t.Fatal(err)
	}
	if v := e.Eval(New()); v.String() != "true" {
		t.Fatalf("feature probe = %s, want true", v.String())
	}
}
