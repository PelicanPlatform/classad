package db

import (
	"fmt"
	"strings"
	"unicode/utf8"

	"github.com/PelicanPlatform/classad/ast"
	"github.com/PelicanPlatform/classad/classad"
)

// Reading a version-1 snapshot's ads.
//
// A version-1 snapshot (snapMagicV1) holds each ad as MarshalOldWithPrivate wrote it: one
// "Name = value" per line, the value in old-ClassAd form, whose string literals escape only the
// delimiter -- every other byte, a newline included, is written as it is. ParseOld splits its input
// at every newline, so a string holding one came back with a ';' spliced in, or failed the whole
// restore ("error parsing old ClassAd format") when a later line of it looked like an assignment.
//
// parseSnapshotV1Ad reads such an ad as it was written: it splits the text into attributes only at
// newlines outside string literals, and parses each attribute with the newlines inside its strings
// carried through, and a string that is an attribute's whole value and ends in a backslash (which
// version 1 wrote as `\"` at the end of the line, the old-ClassAd convention for it).
//
// What version 1 could not write unambiguously stays unrecoverable, and fails the restore naming
// the ad rather than restoring something else: a string holding a double quote followed by a
// newline (it reads as a string ending in a backslash), a string ending in a backslash inside a
// list, a nested ad or an expression (its closing quote reads as escaped), and an attribute NAME
// holding a newline or a quote.

// parseSnapshotV1Ad parses one ad of a version-1 snapshot.
//
// Whatever reads it, the result must be exactly the ad that was written, so it is checked the only
// way a version-1 ad can be: written out again with MarshalOldWithPrivate -- the encoder that
// wrote it -- it must give back the same text, byte for byte, and no attribute name in it may hold
// a quote, a newline or a private-use rune (a placeholder that escaped into a name). An ad whose
// text two different ads would have written fails that check and is refused.
func parseSnapshotV1Ad(text string) (*classad.ClassAd, error) {
	records, special, closed := splitV1Records(text)
	if !special {
		// Nothing ParseOld misreads: the path every version-1 restore has always taken. A text it
		// refuses, or reads as something else, is retried an attribute at a time below.
		if ad, err := classad.ParseOld(text); err == nil && verifyV1Ad(ad, text) == nil {
			return ad, nil
		}
	}
	if !closed {
		return nil, fmt.Errorf("a string literal is not closed by the end of the ad, so its lines cannot be told apart")
	}
	out := classad.New()
	for _, rec := range records {
		if strings.TrimSpace(rec.text) == "" {
			continue
		}
		ad, err := parseV1Record(rec)
		if err != nil {
			return nil, err
		}
		attrs := ad.AST().Attributes
		if len(attrs) != 1 {
			return nil, fmt.Errorf("a line read as %d attributes, not one: %q", len(attrs), rec.text)
		}
		out.Insert(attrs[0].Name, attrs[0].Value)
	}
	if err := verifyV1Ad(out, text); err != nil {
		return nil, err
	}
	return out, nil
}

// verifyV1Ad reports why ad is not certainly the ad version 1 wrote as text, or nil when it is.
func verifyV1Ad(ad *classad.ClassAd, text string) error {
	for _, a := range ad.AST().Attributes {
		if badV1Name(a.Name) {
			return fmt.Errorf("attribute name %q cannot have been written by version 1; the text is ambiguous", a.Name)
		}
		if name, bad := badV1NameIn(a.Value); bad {
			return fmt.Errorf("attribute %q refers to the name %q, which version 1 cannot have written; the text is ambiguous", a.Name, name)
		}
	}
	if ad.MarshalOldWithPrivate() != text {
		return fmt.Errorf("it does not read back as the text version 1 wrote; the text is ambiguous")
	}
	return nil
}

// badV1Name reports whether name holds a byte a version-1 name cannot be trusted with: a quote, a
// newline or carriage return, or a private-use rune.
func badV1Name(name string) bool {
	for _, r := range name {
		switch {
		case r == '"', r == '\'', r == '\n', r == '\r':
			return true
		case r >= 0xE000 && r <= 0xF8FF:
			return true
		}
	}
	return false
}

// badV1NameIn reports the first name under e -- an attribute reference, a select, a nested ad's
// attribute -- that badV1Name refuses.
func badV1NameIn(e ast.Expr) (string, bool) {
	var found string
	var walk func(ast.Expr) bool
	walk = func(e ast.Expr) bool {
		switch v := e.(type) {
		case *ast.AttributeReference:
			if badV1Name(v.Name) {
				found = v.Name
				return false
			}
		case *ast.SelectExpr:
			if badV1Name(v.Attr) {
				found = v.Attr
				return false
			}
			return walk(v.Record)
		case *ast.ParenExpr:
			return walk(v.Inner)
		case *ast.UnaryOp:
			return walk(v.Expr)
		case *ast.BinaryOp:
			return walk(v.Left) && walk(v.Right)
		case *ast.ElvisExpr:
			return walk(v.Left) && walk(v.Right)
		case *ast.ConditionalExpr:
			return walk(v.Condition) && walk(v.TrueExpr) && walk(v.FalseExpr)
		case *ast.SubscriptExpr:
			return walk(v.Container) && walk(v.Index)
		case *ast.FunctionCall:
			for _, a := range v.Args {
				if !walk(a) {
					return false
				}
			}
		case *ast.ListLiteral:
			for _, el := range v.Elements {
				if !walk(el) {
					return false
				}
			}
		case *ast.RecordLiteral:
			return walk(v.ClassAd)
		case *ast.ClassAd:
			if v == nil {
				return true
			}
			for _, a := range v.Attributes {
				if badV1Name(a.Name) {
					found = a.Name
					return false
				}
				if !walk(a.Value) {
					return false
				}
			}
		}
		return true
	}
	if walk(e) {
		return "", false
	}
	return found, true
}

// v1Record is one attribute's line of a version-1 ad, with the positions of the bytes inside its
// string literals that ParseOld would misread: a newline, and a backslash that ends a string.
type v1Record struct {
	text      string
	newlines  []int // offsets of raw newlines inside a string literal
	backslash []int // offsets of a backslash that is a string's last byte (written before its closing delimiter)
}

// splitV1Records splits a version-1 ad into its attributes' lines, at newlines outside string
// literals, the way the old-ClassAd lexer delimits a string: a backslash before the delimiter
// escapes it, unless a newline or the end of the text follows, which makes it the string's last
// byte. special reports whether any record holds something whole-text ParseOld misreads; closed,
// whether every string literal ends before the text does.
func splitV1Records(text string) (records []v1Record, special, closed bool) {
	var out []v1Record
	start := 0
	var cur v1Record
	var delim byte // the open literal's delimiter, 0 outside one
	flush := func(end int) {
		cur.text = text[start:end]
		out = append(out, cur)
		cur = v1Record{}
		start = end + 1
	}
	for i := 0; i < len(text); i++ {
		c := text[i]
		if delim == 0 {
			switch c {
			case '"', '\'':
				delim = c
			case '\n':
				flush(i)
			}
			continue
		}
		switch c {
		case delim:
			delim = 0
		case '\\':
			if i+1 < len(text) && text[i+1] == delim {
				if i+2 == len(text) || text[i+2] == '\n' {
					cur.backslash = append(cur.backslash, i-start)
					special = true
					delim = 0
				}
				i++ // the delimiter, escaped or closing
			}
		case '\n':
			cur.newlines = append(cur.newlines, i-start)
			special = true
		}
	}
	if start <= len(text) {
		cur.text = text[start:]
		out = append(out, cur)
	}
	return out, special, delim == 0
}

// parseV1Record parses one attribute's line. A newline inside a string, and a backslash ending
// one, are swapped for runes the line does not hold before ParseOld reads it, and swapped back in
// the string literals of what it returns.
func parseV1Record(rec v1Record) (*classad.ClassAd, error) {
	if len(rec.newlines) == 0 && len(rec.backslash) == 0 {
		return classad.ParseOld(rec.text)
	}
	nl, bs := v1Placeholders(rec.text)
	var b strings.Builder
	last := 0
	ni, bi := 0, 0
	for ni < len(rec.newlines) || bi < len(rec.backslash) {
		var at int
		var ph rune
		if bi >= len(rec.backslash) || (ni < len(rec.newlines) && rec.newlines[ni] < rec.backslash[bi]) {
			at, ph = rec.newlines[ni], nl
			ni++
		} else {
			at, ph = rec.backslash[bi], bs
			bi++
		}
		b.WriteString(rec.text[last:at])
		b.WriteRune(ph)
		last = at + 1
	}
	b.WriteString(rec.text[last:])
	ad, err := classad.ParseOld(b.String())
	if err != nil {
		return nil, err
	}
	r := strings.NewReplacer(string(nl), "\n", string(bs), "\\")
	for _, a := range ad.AST().Attributes {
		if !restoreV1Strings(a.Value, r) {
			return nil, fmt.Errorf("db: version-1 snapshot attribute %q holds a construct this reader cannot restore", a.Name)
		}
	}
	return ad, nil
}

// v1Placeholders picks two private-use runes text does not contain.
func v1Placeholders(text string) (nl, bs rune) {
	var got []rune
	for r := rune(0xE000); len(got) < 2; r++ {
		var buf [utf8.UTFMax]byte
		n := utf8.EncodeRune(buf[:], r)
		if !strings.Contains(text, string(buf[:n])) {
			got = append(got, r)
		}
	}
	return got[0], got[1]
}

// restoreV1Strings rewrites every string literal under e through r, in place. It reports false
// for a node it does not know, which might hold a string it would leave rewritten.
func restoreV1Strings(e ast.Expr, r *strings.Replacer) bool {
	switch v := e.(type) {
	case nil:
		return true
	case *ast.StringLiteral:
		v.Value = r.Replace(v.Value)
		return true
	case *ast.IntegerLiteral, *ast.RealLiteral, *ast.BooleanLiteral, *ast.UndefinedLiteral,
		*ast.ErrorLiteral, *ast.AttributeReference:
		return true
	case *ast.ParenExpr:
		return restoreV1Strings(v.Inner, r)
	case *ast.UnaryOp:
		return restoreV1Strings(v.Expr, r)
	case *ast.BinaryOp:
		return restoreV1Strings(v.Left, r) && restoreV1Strings(v.Right, r)
	case *ast.ElvisExpr:
		return restoreV1Strings(v.Left, r) && restoreV1Strings(v.Right, r)
	case *ast.ConditionalExpr:
		return restoreV1Strings(v.Condition, r) && restoreV1Strings(v.TrueExpr, r) && restoreV1Strings(v.FalseExpr, r)
	case *ast.SelectExpr:
		return restoreV1Strings(v.Record, r)
	case *ast.SubscriptExpr:
		return restoreV1Strings(v.Container, r) && restoreV1Strings(v.Index, r)
	case *ast.FunctionCall:
		for _, a := range v.Args {
			if !restoreV1Strings(a, r) {
				return false
			}
		}
		return true
	case *ast.ListLiteral:
		for _, el := range v.Elements {
			if !restoreV1Strings(el, r) {
				return false
			}
		}
		return true
	case *ast.RecordLiteral:
		return restoreV1Strings(v.ClassAd, r)
	case *ast.ClassAd:
		if v == nil {
			return true
		}
		for _, a := range v.Attributes {
			if !restoreV1Strings(a.Value, r) {
				return false
			}
		}
		return true
	}
	return false
}
