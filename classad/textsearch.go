package classad

import (
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/PelicanPlatform/classad/ast"
)

// Full-text search: the tokenizer, the query language and the matcher behind the textMatch and
// textMatchAll built-ins. A store's text index (collections) posts exactly the tokens TextTokenize
// produces, and plans a query from exactly the terms ParseTextQuery produces, so the index and the
// evaluator cannot disagree about what a word is. The evaluator is the authority: the index only
// ever narrows to a candidate superset that is re-verified by calling the function.
//
// A TOKEN is a maximal run of Unicode letters and digits, lower-cased. Everything else separates
// tokens, so "/home/alice/run_42.sh" is home, alice, run, 42, sh. A token longer than
// TextMaxTokenLen bytes is cut to that length (at a rune boundary) on both sides, so a long hash is
// still searchable by itself.
//
// A QUERY is a whitespace-separated list of terms, all of which must match (AND):
//
//	word      the token appears in some field
//	word*     some token in some field begins with word
//	*word     some token in some field ends with word
//	*word*    some token in some field contains word
//	"a b c"   the tokens appear consecutively in one field (a phrase); the first may begin with *
//	          (it matches a token ending with it) and the last may end with * (a token beginning
//	          with it); the tokens between must match exactly
//	-term     the term must NOT match (any of the forms above)
//
// A bare word that tokenizes into several tokens is a phrase: run_42 means "run 42", and
// *ap2140@uw* means "*ap2140 uw*" -- a token ending in ap2140 followed by a token beginning with uw,
// which is how a substring spanning punctuation is searched. A * applies to the token nearest it
// whatever separators lie between (*.edu is *edu), and a * between words is a separator. A term
// with no token -- *, **, *-* -- is dropped, so a query of nothing else has no positive term.
//
// A query with no positive term matches nothing, so every match carries at least one requirement
// an index can look up: a token, or a prefix, suffix or substring of one.
//
// A query word is a token too, cut at TextMaxTokenLen like the text it is matched against, so
// *word cannot find the end of a token longer than that: only its first TextMaxTokenLen bytes are
// kept.

// TextMaxTokenLen is the longest token, in bytes, that full-text search distinguishes.
const TextMaxTokenLen = 64

// TextTokenize calls fn with each token of s, in order, until fn returns false.
func TextTokenize(s string, fn func(tok string) bool) {
	i := 0
	for i < len(s) {
		// Skip separators.
		for i < len(s) {
			c := s[i]
			if c < utf8.RuneSelf {
				if isASCIIWordByte(c) {
					break
				}
				i++
				continue
			}
			r, n := utf8.DecodeRuneInString(s[i:])
			if unicode.IsLetter(r) || unicode.IsDigit(r) {
				break
			}
			i += n
		}
		if i >= len(s) {
			return
		}
		start := i
		ascii, lower := true, true
		for i < len(s) {
			c := s[i]
			if c < utf8.RuneSelf {
				if !isASCIIWordByte(c) {
					break
				}
				if c >= 'A' && c <= 'Z' {
					lower = false
				}
				i++
				continue
			}
			r, n := utf8.DecodeRuneInString(s[i:])
			if !unicode.IsLetter(r) && !unicode.IsDigit(r) {
				break
			}
			ascii = false
			i += n
		}
		tok := s[start:i]
		if !ascii || !lower {
			tok = strings.ToLower(tok)
		}
		if len(tok) > TextMaxTokenLen {
			tok = truncateRunes(tok, TextMaxTokenLen)
		}
		if !fn(tok) {
			return
		}
	}
}

func isASCIIWordByte(c byte) bool {
	return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9')
}

// truncateRunes cuts s to at most n bytes without splitting a rune.
func truncateRunes(s string, n int) string {
	if len(s) <= n {
		return s
	}
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n]
}

// TextTokens returns the tokens of s.
func TextTokens(s string) []string {
	var out []string
	TextTokenize(s, func(t string) bool {
		out = append(out, t)
		return true
	})
	return out
}

// TextTerm is one term of a parsed full-text query.
type TextTerm struct {
	// Tokens are the term's tokens, in order. More than one makes it a phrase.
	Tokens []string
	// Prefix makes the LAST token match any token beginning with it.
	Prefix bool
	// Suffix makes the FIRST token match any token ending with it. With a single token and Prefix
	// also set, the token matches any token containing it.
	Suffix bool
	// Negate makes the term a must-not.
	Negate bool
}

// TextQuery is a parsed full-text query: every positive term must match and no negated one may.
type TextQuery struct {
	Terms []TextTerm
}

// ParseTextQuery parses a full-text query. It never fails: anything that is not a word is a
// separator, an unterminated quote runs to the end, and a term with no tokens is dropped.
func ParseTextQuery(q string) TextQuery {
	var out TextQuery
	i := 0
	for i < len(q) {
		for i < len(q) && isQuerySpace(q[i]) {
			i++
		}
		if i >= len(q) {
			break
		}
		neg := false
		if q[i] == '-' {
			neg = true
			i++
			if i >= len(q) || isQuerySpace(q[i]) {
				continue // a lone '-'
			}
		}
		var raw string
		if q[i] == '"' {
			i++
			end := strings.IndexByte(q[i:], '"')
			if end < 0 {
				raw, i = q[i:], len(q)
			} else {
				raw, i = q[i:i+end], i+end+1
			}
		} else {
			start := i
			for i < len(q) && !isQuerySpace(q[i]) && q[i] != '"' {
				i++
			}
			raw = q[start:i]
		}
		suffix, prefix := starsOutsideTokens(raw)
		toks := TextTokens(raw)
		if len(toks) == 0 {
			continue
		}
		out.Terms = append(out.Terms, TextTerm{Tokens: toks, Prefix: prefix, Suffix: suffix, Negate: neg})
	}
	return out
}

func isQuerySpace(c byte) bool { return c == ' ' || c == '\t' || c == '\n' || c == '\r' }

// starsOutsideTokens reports whether raw has a * before its first token (leading) and after its
// last (trailing), whatever separators lie between: .*edu and *.edu both lead with a *.
func starsOutsideTokens(raw string) (leading, trailing bool) {
	first, last := -1, -1
	for i, r := range raw {
		if (r < utf8.RuneSelf && isASCIIWordByte(byte(r))) || (r >= utf8.RuneSelf && (unicode.IsLetter(r) || unicode.IsDigit(r))) {
			if first < 0 {
				first = i
			}
			last = i
		}
	}
	if first < 0 {
		return false, false
	}
	return strings.Contains(raw[:first], "*"), strings.Contains(raw[last:], "*")
}

// HasPositive reports whether the query has a term that must match. A query without one matches
// nothing.
func (q TextQuery) HasPositive() bool {
	for _, t := range q.Terms {
		if !t.Negate {
			return true
		}
	}
	return false
}

// Required returns the tokens every matching document must contain exactly, and the prefixes some
// token of it must begin with. It leaves out the suffix and substring requirements of *word and
// *word* terms, which it predates; Requirements reports every kind.
func (q TextQuery) Required() (exact, prefixes []string) {
	r := q.Requirements()
	return r.Exact, r.Prefixes
}

// TextRequirements are what every document matching a query must contain. They are necessary
// conditions -- a phrase also needs its tokens adjacent, and negated terms are left out -- which
// is what a candidate index needs.
type TextRequirements struct {
	// Exact are tokens that must appear.
	Exact []string
	// Prefixes, Suffixes and Substrings each need some token beginning with, ending with, or
	// containing them.
	Prefixes   []string
	Suffixes   []string
	Substrings []string
}

// Empty reports whether there is no requirement at all.
func (r TextRequirements) Empty() bool {
	return len(r.Exact) == 0 && len(r.Prefixes) == 0 && len(r.Suffixes) == 0 && len(r.Substrings) == 0
}

// Requirements returns what every matching document must contain.
func (q TextQuery) Requirements() TextRequirements {
	var r TextRequirements
	for _, t := range q.Terms {
		if t.Negate {
			continue
		}
		last := len(t.Tokens) - 1
		for i, tok := range t.Tokens {
			suffix, prefix := t.Suffix && i == 0, t.Prefix && i == last
			switch {
			case suffix && prefix:
				r.Substrings = append(r.Substrings, tok)
			case suffix:
				r.Suffixes = append(r.Suffixes, tok)
			case prefix:
				r.Prefixes = append(r.Prefixes, tok)
			default:
				r.Exact = append(r.Exact, tok)
			}
		}
	}
	return r
}

// Match reports whether a document made of the given fields satisfies the query. A phrase must
// lie within one field.
func (q TextQuery) Match(fields []string) bool {
	if !q.HasPositive() {
		return false
	}
	toks := make([][]string, len(fields))
	for i, f := range fields {
		toks[i] = TextTokens(f)
	}
	return q.MatchTokens(toks)
}

// MatchTokens is Match over fields already tokenized.
func (q TextQuery) MatchTokens(fields [][]string) bool {
	if !q.HasPositive() {
		return false
	}
	for _, t := range q.Terms {
		if termMatches(t, fields) == t.Negate {
			return false
		}
	}
	return true
}

func termMatches(t TextTerm, fields [][]string) bool {
	n := len(t.Tokens)
	for _, f := range fields {
		for i := 0; i+n <= len(f); i++ {
			ok := true
			for j := 0; j < n; j++ {
				if !textTokenMatches(t.Tokens[j], f[i+j], t.Suffix && j == 0, t.Prefix && j == n-1) {
					ok = false
					break
				}
			}
			if ok {
				return true
			}
		}
	}
	return false
}

// textTokenMatches reports whether the document token have satisfies the query token want: equal,
// or with suffix and prefix, ending with it, beginning with it, or (both) containing it.
func textTokenMatches(want, have string, suffix, prefix bool) bool {
	switch {
	case suffix && prefix:
		return strings.Contains(have, want)
	case suffix:
		return strings.HasSuffix(have, want)
	case prefix:
		return strings.HasPrefix(have, want)
	}
	return have == want
}

// builtinTextMatch implements textMatch(subject, query). subject is a string or a list whose string
// elements are the fields (other elements are ignored); query is a full-text query.
//
// UNDEFINED for an undefined subject or query, ERROR for a query that is not a string or a subject
// that is neither a string nor a list. A list with no string element is a document with no fields,
// which matches nothing.
func builtinTextMatch(ev *Evaluator, args []Value) Value {
	if len(args) != 2 {
		return NewErrorValue()
	}
	if args[0].IsUndefined() || args[1].IsUndefined() {
		return NewUndefinedValue()
	}
	if args[0].IsError() || args[1].IsError() {
		return NewErrorValue()
	}
	qs, err := args[1].StringValue()
	if err != nil {
		return NewErrorValue()
	}
	var fields []string
	switch {
	case args[0].IsString():
		s, err := args[0].StringValue()
		if err != nil {
			return NewErrorValue()
		}
		fields = []string{s}
	case args[0].IsList():
		elems, err := args[0].listValueIn(ev)
		if err != nil {
			return NewErrorValue()
		}
		for _, el := range elems {
			if s, err := el.StringValue(); err == nil && el.IsString() {
				fields = append(fields, s)
			}
		}
	default:
		return NewErrorValue()
	}
	return NewBoolValue(ParseTextQuery(qs).Match(fields))
}

// evaluateTextMatchAll implements textMatchAll(query): a full-text match over every attribute of
// the current ad whose value is a string LITERAL, leaving out private attributes. An attribute
// holding an expression is not evaluated -- its text is not searched -- and attributes reached
// through a parent scope are not part of the ad.
func (e *Evaluator) evaluateTextMatchAll(args []ast.Expr) Value {
	if len(args) != 1 {
		return NewErrorValue()
	}
	qv := e.Evaluate(args[0])
	if qv.IsUndefined() {
		return NewUndefinedValue()
	}
	qs, err := qv.StringValue()
	if err != nil || !qv.IsString() {
		return NewErrorValue()
	}
	q := ParseTextQuery(qs)
	if !q.HasPositive() || e.classad == nil {
		return NewBoolValue(false)
	}
	return NewBoolValue(q.Match(TextFieldsOf(e.classad)))
}

// TextFieldsOf returns the fields textMatchAll searches in ad: the values of its non-private
// attributes whose value is a bare string literal (not parenthesized), in the ad's attribute order.
func TextFieldsOf(ad *ClassAd) []string {
	if ad == nil {
		return nil
	}
	var fields []string
	for _, a := range ad.attrs() {
		if a == nil || IsPrivateAttribute(a.Name) {
			continue
		}
		// A bare literal only: a parenthesized string is an expression, as the index sees it.
		if s, ok := a.Value.(*ast.StringLiteral); ok {
			fields = append(fields, s.Value)
		}
	}
	return fields
}

// ReadsWholeAd reports whether a call to the named function reads attributes it does not name --
// eval, which parses a runtime string, and textMatchAll, which searches every attribute. A read
// plan, a projection closure or an authorization walk must treat such a call as reading the whole
// ad (or as opaque), never as reading only its arguments.
func ReadsWholeAd(name string) bool {
	return strings.EqualFold(name, "eval") || strings.EqualFold(name, "textmatchall")
}
