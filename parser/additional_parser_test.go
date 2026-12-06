package parser

import (
	"errors"
	"fmt"
	"io"
	"strings"
	"testing"

	"github.com/PelicanPlatform/classad/ast"
)

// errReader always returns an error on read.
type errReader struct{}

func (errReader) Read(p []byte) (int, error) {
	return 0, errors.New("boom")
}

// failAfterReader emits a fixed set of byte chunks and then returns an error.
type failAfterReader struct {
	chunks [][]byte
	idx    int
}

func (r *failAfterReader) Read(p []byte) (int, error) {
	if r.idx >= len(r.chunks) {
		return 0, errors.New("boom")
	}
	n := copy(p, r.chunks[r.idx])
	r.idx++
	return n, nil
}

func TestStreamingLexerPropagatesReadError(t *testing.T) {
	lex := NewStreamingLexer(errReader{})
	lval := &yySymType{}
	if tok := lex.Lex(lval); tok != 0 {
		t.Fatalf("expected tok=0, got %d", tok)
	}
	if lex.err == nil || lex.err.Error() != "boom" {
		t.Fatalf("expected read error 'boom', got %v", lex.err)
	}
}

func TestStreamingLexerOperators(t *testing.T) {
	cases := []struct {
		name     string
		input    string
		expected []int
	}{
		{"IS", "a=?=b", []int{IDENTIFIER, IS, IDENTIFIER}},
		// A '=' followed by '?'/'!' that is not '=?='/'=!=' must put back the
		// second character AND keep the one after it: "=?x"/"=!x" lex as
		// '=', '?'/'!', then the identifier x (the trailing char must not be
		// dropped, which it was before the peekRuneRaw fix).
		{"UnreadQuestion", "=?x", []int{int('='), int('?'), IDENTIFIER}},
		{"UnreadBang", "=!x", []int{int('='), int('!'), IDENTIFIER}},
		{"URSHIFT", "1>>>2", []int{INTEGER_LITERAL, URSHIFT, INTEGER_LITERAL}},
		{"LSHIFT", "1<<2", []int{INTEGER_LITERAL, LSHIFT, INTEGER_LITERAL}},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			lex := NewStreamingLexer(strings.NewReader(tc.input))
			lex.stopAfterClassAd = false
			lval := &yySymType{}
			var tokens []int
			for {
				tok := lex.Lex(lval)
				if tok == 0 {
					break
				}
				tokens = append(tokens, tok)
			}
			if lex.err != nil {
				t.Fatalf("unexpected error: %v", lex.err)
			}
			if len(tokens) != len(tc.expected) {
				t.Fatalf("tokens len=%d want=%d: %v", len(tokens), len(tc.expected), tokens)
			}
			for i, tok := range tc.expected {
				if tokens[i] != tok {
					t.Fatalf("token %d = %d want %d", i, tokens[i], tok)
				}
			}
		})
	}
}

func TestParseClassAdReturnsNilForNonClassAd(t *testing.T) {
	ad, err := ParseClassAd("true")
	if err == nil {
		t.Fatalf("expected parse error for bare expression, got nil")
	}
	if ad != nil {
		t.Fatalf("expected nil ClassAd result for expression input")
	}
}

func TestReaderParserEOF(t *testing.T) {
	p := NewReaderParser(strings.NewReader("   \n\t"))
	ad, err := p.ParseClassAd()
	if err != io.EOF {
		t.Fatalf("expected io.EOF, got %v (ad=%v)", err, ad)
	}
}

func TestReaderParserNonClassAd(t *testing.T) {
	p := NewReaderParser(strings.NewReader("true"))
	ad, err := p.ParseClassAd()
	if err == nil {
		t.Fatalf("expected error for non-ClassAd input, got nil (ad=%v)", ad)
	}
}

func TestReaderParserReadError(t *testing.T) {
	p := NewReaderParser(errReader{})
	_, err := p.ParseClassAd()
	if err == nil {
		t.Fatalf("expected read error, got nil")
	}
}

func TestConvertOldToNewFormatBranches(t *testing.T) {
	// Semicolon already present
	out, _ := convertOldToNewFormat("Foo = 1;\n// comment")
	if !strings.Contains(out, "Foo = 1;\n") {
		t.Fatalf("expected semicolon branch to preserve suffix, got %q", out)
	}
	// Non-assignment line preserved
	out, _ = convertOldToNewFormat("Req = A\n  && B")
	if !strings.Contains(out, "  && B\n") {
		t.Fatalf("expected non-assignment line to be kept, got %q", out)
	}
}

func TestParseOldClassAdError(t *testing.T) {
	_, err := ParseOldClassAd("Foo =")
	if err == nil {
		t.Fatalf("expected parse error for malformed old ClassAd")
	}
}

func TestStreamingLexerSingleCharAndOr(t *testing.T) {
	cases := []struct {
		name  string
		input string
		want  int
	}{
		{"SingleAmpersand", "&", int('&')},
		{"SinglePipe", "|", int('|')},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			lex := NewStreamingLexer(strings.NewReader(tc.input))
			lex.stopAfterClassAd = false

			tok := lex.Lex(&yySymType{})
			if tok != tc.want {
				t.Fatalf("first token = %d want %d", tok, tc.want)
			}
			if lex.err != nil {
				t.Fatalf("unexpected error: %v", lex.err)
			}
			if tok := lex.Lex(&yySymType{}); tok != 0 {
				t.Fatalf("expected second token 0, got %d", tok)
			}
		})
	}
}

func TestStreamingLexerSkipsComments(t *testing.T) {
	cases := []struct {
		name     string
		input    string
		expected []int
	}{
		{"LineComment", "// comment\n[a=1]", []int{int('['), IDENTIFIER, int('='), INTEGER_LITERAL, int(']')}},
		{"BlockComment", "/*block*/[b=2]", []int{int('['), IDENTIFIER, int('='), INTEGER_LITERAL, int(']')}},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			lex := NewStreamingLexer(strings.NewReader(tc.input))
			tokens := collectTokens(t, lex)
			if lex.err != nil {
				t.Fatalf("unexpected error: %v", lex.err)
			}
			if len(tokens) != len(tc.expected) {
				t.Fatalf("token count %d want %d: %v", len(tokens), len(tc.expected), tokens)
			}
			for i, tok := range tc.expected {
				if tokens[i] != tok {
					t.Fatalf("token %d = %d want %d", i, tokens[i], tok)
				}
			}
		})
	}
}

func collectTokens(t *testing.T, lex *StreamingLexer) []int {
	t.Helper()
	var tokens []int
	lval := &yySymType{}
	for {
		tok := lex.Lex(lval)
		if tok == 0 {
			break
		}
		tokens = append(tokens, tok)
	}
	return tokens
}

func TestStreamingLexerUnreadRuneNoSeen(t *testing.T) {
	lex := NewStreamingLexer(strings.NewReader(""))
	lex.unreadRune(1)
	if lex.hasPending {
		t.Fatalf("expected no pending rune after unread with empty history")
	}
}

func TestStreamingLexerInvalidNumbers(t *testing.T) {
	cases := []struct {
		name        string
		input       string
		wantMessage string
	}{
		{"InvalidReal", "1e", "invalid real number: 1e"},
		{"InvalidOctal", "08", "invalid octal integer: 08"},
		{"LeadingZero", "007", "leading zero in integer literal: 007"},
		{"InvalidHex", "0xg", "invalid hexadecimal integer: 0x"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			lex := NewStreamingLexer(strings.NewReader(tc.input))
			lex.stopAfterClassAd = false
			tok := lex.Lex(&yySymType{})
			if tok != 0 {
				t.Fatalf("expected tok=0 after error, got %d", tok)
			}
			if lex.err == nil || !strings.Contains(lex.err.Error(), tc.wantMessage) {
				t.Fatalf("expected error containing %q, got %v", tc.wantMessage, lex.err)
			}
		})
	}
}

func TestParseScopedIdentifierNoScope(t *testing.T) {
	name, scope := ParseScopedIdentifier("Attr")
	if name != "Attr" || scope != ast.NoScope {
		t.Fatalf("expected unchanged identifier and NoScope, got %q and %v", name, scope)
	}
}

func TestParseScopedIdentifierParent(t *testing.T) {
	name, scope := ParseScopedIdentifier("PARENT.child")
	if name != "child" || scope != ast.ParentScope {
		t.Fatalf("expected child/ParentScope, got %q and %v", name, scope)
	}
}

func TestStreamingLexerLineCommentError(t *testing.T) {
	lex := NewStreamingLexer(&failAfterReader{chunks: [][]byte{[]byte("// no newline")}})
	tok := lex.Lex(&yySymType{})
	if tok != 0 {
		t.Fatalf("expected token 0 on error, got %d", tok)
	}
	if lex.err == nil || !strings.Contains(lex.err.Error(), "boom") {
		t.Fatalf("expected propagated read error, got %v", lex.err)
	}
}

func TestStreamingLexerBlockCommentError(t *testing.T) {
	lex := NewStreamingLexer(&failAfterReader{chunks: [][]byte{[]byte("/* unterminated")}})
	if tok := lex.Lex(&yySymType{}); tok != 0 {
		t.Fatalf("expected token 0 on error, got %d", tok)
	}
	if lex.err == nil || !strings.Contains(lex.err.Error(), "boom") {
		t.Fatalf("expected propagated read error, got %v", lex.err)
	}
}

func TestStreamingLexerUnterminatedEscape(t *testing.T) {
	lex := NewStreamingLexer(strings.NewReader("\"abc\\"))
	lex.stopAfterClassAd = false
	tok := lex.Lex(&yySymType{})
	if tok != STRING_LITERAL {
		t.Fatalf("expected STRING_LITERAL, got %d", tok)
	}
	if lex.err == nil || !strings.Contains(lex.err.Error(), "unterminated escape sequence") {
		t.Fatalf("expected unterminated escape error, got %v", lex.err)
	}
}

// TestStreamingLexerUndefinedEscape: an escape the language does not define is accepted,
// with the backslash dropped, as convert_escapes() does in the reference ("pass char after
// \ unmodified"). It used to be an error here, which rejected expressions the schedd parses.
func TestStreamingLexerUndefinedEscape(t *testing.T) {
	for _, tc := range []struct{ src, want string }{
		{`"\y"`, "y"},
		{`"a\.b"`, "a.b"},
		{`"\?"`, "?"},
		{`"\a"`, "\a"},
		{`"\v"`, "\v"},
	} {
		lex := NewStreamingLexer(strings.NewReader(tc.src))
		lex.stopAfterClassAd = false
		var sym yySymType
		tok := lex.Lex(&sym)
		if tok != STRING_LITERAL {
			t.Fatalf("%s: expected STRING_LITERAL, got %d", tc.src, tok)
		}
		if lex.err != nil {
			t.Fatalf("%s: unexpected error: %v", tc.src, lex.err)
		}
		if sym.str != tc.want {
			t.Errorf("%s: got %q, want %q", tc.src, sym.str, tc.want)
		}
	}
}

func TestStreamingLexerLineCommentEOF(t *testing.T) {
	lex := NewStreamingLexer(strings.NewReader("// trailing comment"))
	if tok := lex.Lex(&yySymType{}); tok != 0 {
		t.Fatalf("expected no tokens, got %d", tok)
	}
	if lex.err != nil {
		t.Fatalf("unexpected error for comment at EOF: %v", lex.err)
	}
}

func TestStreamingLexerScopedIdentifierEOF(t *testing.T) {
	lex := NewStreamingLexer(strings.NewReader("MY.attr"))
	tok := lex.Lex(&yySymType{})
	if tok != IDENTIFIER {
		t.Fatalf("expected IDENTIFIER token, got %d", tok)
	}
	if lex.err != nil {
		t.Fatalf("unexpected error: %v", lex.err)
	}
}

func TestParserComplexExpressionCoverage(t *testing.T) {
	input := `[
A = (1 + 2 * 3 >= 4) ? strcat("x", "y") : {5, 6};
B = [C = {1, 2}];
D = (1 << 2) >> 1;
E = !true || false && ~0;
F = (1 % 2) + (-3);
]`
	lex := NewLexer(input)
	yyParse(lex)
	if _, err := lex.Result(); err != nil {
		t.Fatalf("unexpected parse error: %v", err)
	}
}

func TestParserSyntaxErrorPath(t *testing.T) {
	lex := NewLexer("[A = ]")
	yyParse(lex)
	if _, err := lex.Result(); err == nil {
		t.Fatalf("expected syntax error, got nil")
	}
}

func TestStreamingLexerSingleCharOperators(t *testing.T) {
	cases := []struct {
		input string
		token int
	}{
		{"+", int('+')},
		{"-", int('-')},
		{"*", int('*')},
		{"/", int('/')},
		{"%", int('%')},
		{"?", int('?')},
		{":", int(':')},
		{"^", int('^')},
		{"~", int('~')},
		{".", int('.')},
	}

	for _, tc := range cases {
		lex := NewStreamingLexer(strings.NewReader(tc.input))
		lex.stopAfterClassAd = false
		lval := &yySymType{}
		tok := lex.Lex(lval)
		if tok != tc.token {
			t.Fatalf("input %q: got token %d want %d", tc.input, tok, tc.token)
		}
		if next := lex.Lex(lval); next != 0 {
			t.Fatalf("input %q: expected EOF token 0, got %d", tc.input, next)
		}
		if lex.err != nil {
			t.Fatalf("input %q: unexpected error %v", tc.input, lex.err)
		}
	}
}

// TestQuotedAttributeNames covers single-quoted attribute names, which may
// contain spaces and reserved words and accept backslash escapes. Previously
// the lexer skipped the quotes as unknown characters, so 'a b' failed to parse
// and ” vanished entirely (making ”(0) lex as (0) == 0).
func TestQuotedAttributeNames(t *testing.T) {
	cases := []struct {
		src      string
		wantName string
	}{
		{`[ 'foo' = 5 ]`, "foo"},
		{`[ 'a b' = 5 ]`, "a b"},
		{`[ 'true' = 5 ]`, "true"},
		{`[ 'a\'b' = 5 ]`, "a'b"},
	}
	for _, tc := range cases {
		n, err := Parse(tc.src)
		if err != nil {
			t.Fatalf("%s: parse: %v", tc.src, err)
		}
		ad := n.(*ast.ClassAd)
		if len(ad.Attributes) != 1 || ad.Attributes[0].Name != tc.wantName {
			t.Errorf("%s: name = %q, want %q", tc.src, ad.Attributes[0].Name, tc.wantName)
		}
	}

	// An empty quoted name used as a call target is an (unknown) function call,
	// not a vanished token: ''(0) must not parse as the integer 0.
	n, err := Parse(`[ A = ''(0) ]`)
	if err != nil {
		t.Fatalf("''(0): parse: %v", err)
	}
	v := n.(*ast.ClassAd).Attributes[0].Value
	if _, ok := v.(*ast.FunctionCall); !ok {
		t.Errorf("''(0): value = %T, want *ast.FunctionCall", v)
	}
}

// TestParseExpr checks that ParseExpr accepts standalone expressions and
// rejects input that is not a single well-formed expression. (Fixes #8.)
func TestParseExpr(t *testing.T) {
	tests := []struct {
		name    string
		input   string
		wantErr bool
	}{
		{"integer", "42", false},
		{"arithmetic", "2 + 3", false},
		{"precedence", "2 + 3 * 4", false},
		{"boolean", "(x > 5) && (y < 10)", false},
		{"string", `"hello world"`, false},
		{"list", "{1, 2, 3, 4, 5}", false},
		{"function call", `strcat("Hello", " ", "World")`, false},
		{"conditional", `x > 0 ? "positive" : "non-positive"`, false},
		{"scoped ref", "MY.attr", false},
		{"true", "true", false},
		{"undefined", "undefined", false},
		{"error", "error", false},
		{"record literal", "[a = 1; b = 2]", false},
		{"nested", "((1 + 2) * (3 + 4))", false},
		{"empty", "", true},
		{"syntax error", "2 + +", true},
		{"trailing junk", "1 2", true},
		{"two statements", "a = 1; b = 2", true},
		{"unterminated", "1 +", true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			expr, err := ParseExpr(tt.input)
			if tt.wantErr {
				if err == nil {
					t.Fatalf("ParseExpr(%q): expected error, got %T", tt.input, expr)
				}
				return
			}
			if err != nil {
				t.Fatalf("ParseExpr(%q): unexpected error: %v", tt.input, err)
			}
			if expr == nil {
				t.Fatalf("ParseExpr(%q): returned nil expression", tt.input)
			}
		})
	}
}

// TestParseExprType checks that ParseExpr returns the genuine expression AST
// node (not a wrapper), so callers can type-switch on the result.
func TestParseExprType(t *testing.T) {
	tests := []struct {
		input string
		want  string
	}{
		{"42", "*ast.IntegerLiteral"},
		{"3.14", "*ast.RealLiteral"},
		{`"hello"`, "*ast.StringLiteral"},
		{"true", "*ast.BooleanLiteral"},
		{"{1, 2}", "*ast.ListLiteral"},
		{"1 + 2", "*ast.BinaryOp"},
		{"x", "*ast.AttributeReference"},
		{"func()", "*ast.FunctionCall"},
	}
	for _, tt := range tests {
		t.Run(tt.input, func(t *testing.T) {
			expr, err := ParseExpr(tt.input)
			if err != nil {
				t.Fatalf("ParseExpr(%q): unexpected error: %v", tt.input, err)
			}
			if got := fmt.Sprintf("%T", expr); got != tt.want {
				t.Errorf("ParseExpr(%q): type = %s, want %s", tt.input, got, tt.want)
			}
		})
	}
}
