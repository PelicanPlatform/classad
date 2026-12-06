package parser

import (
	"fmt"
	"strings"

	"github.com/PelicanPlatform/classad/ast"
)

// ParseOldClassAd parses a ClassAd in the "old" HTCondor format.
// Old ClassAds have attributes separated by newlines without surrounding brackets.
// Example:
//
//	Foo = 3
//	Bar = "hello"
//	Moo = Foo =!= Undefined
//
// This implementation converts the old format to new format and reuses
// the existing parser.
func ParseOldClassAd(input string) (*ast.ClassAd, error) {
	// Convert old format to new format
	newFormat, err := convertOldToNewFormat(input)
	if err != nil {
		return nil, fmt.Errorf("error parsing old ClassAd format: %w", err)
	}

	// Parse with old-ClassAd string semantics: an unrecognized escape (e.g. OSIssue =
	// "\S", the agetty escapes /etc/issue carries) is kept literally rather than rejected,
	// matching the C++ old-ClassAd tokenizer. Otherwise one such attribute would fail the
	// whole ad -- which silently drops every startd ad a collector forwards.
	result, err := parsePooled(newFormat, true)
	if err != nil {
		return nil, fmt.Errorf("error parsing old ClassAd format: %w", err)
	}

	// The result should be a ClassAd
	classAd, ok := result.(*ast.ClassAd)
	if !ok {
		return nil, fmt.Errorf("expected ClassAd, got %T", result)
	}

	return classAd, nil
}

// convertOldToNewFormat converts old ClassAd format to new format
// Old format:
//
//	Foo = 3
//	Bar = "hello"
//
// New format:
//
//	[
//	Foo = 3;
//	Bar = "hello"
//	]
//
// The old format is line-oriented, as the C++ reader is: each line is one attribute, read on its own.
// Comments are removed from each line outside its string literals, and a comment that opens after
// code ends with its line -- a "/*" left open there drops the rest of that line and nothing after
// it. A line that ends inside a string literal is refused, as C++ refuses it, rather than run on
// into the next line.
//
// Unlike C++, which refuses an ad with a line of comment alone, this reader skips such lines ("//
// c", "# c", "/* c */"), and lets a block comment that opens on a line of its own run over the
// following lines to its "*/", as it always has; that one is handed to the lexer as it stands, so
// one never closed fails the ad.
func convertOldToNewFormat(input string) (string, error) {
	var result strings.Builder
	result.WriteString("[\n")

	inBlockComment := false // inside a block comment that opened on a line of its own
	for i, raw := range strings.Split(input, "\n") {
		line := strings.TrimSuffix(raw, "\r")
		if inBlockComment {
			result.WriteString(line)
			result.WriteString("\n")
			inBlockComment = !strings.Contains(line, "*/")
			continue
		}
		lead := strings.TrimSpace(line)
		// "#" starts a comment line. Checked before the line is scanned, so a quote in the
		// comment is not read as an unclosed string.
		if strings.HasPrefix(lead, "#") {
			continue
		}
		if strings.HasPrefix(lead, "/*") && !strings.Contains(lead[2:], "*/") {
			result.WriteString(line)
			result.WriteString("\n")
			inBlockComment = true
			continue
		}
		sc := scanOldLine(line)
		if sc.openString {
			return "", fmt.Errorf("line %d: a string literal is not closed by the end of the line", i+1)
		}
		trimmed := strings.TrimSpace(sc.code)
		if trimmed == "" {
			if sc.openComment {
				return "", fmt.Errorf("line %d: a comment is not closed by the end of the line", i+1)
			}
			continue // empty, or a comment alone
		}

		// Check if line has an assignment operator
		// Old ClassAd lines should be: AttributeName = Expression
		if strings.Contains(trimmed, "=") {
			// The old format takes the attribute name verbatim (everything before the
			// first '='), so it can contain characters -- ':', '.', etc. -- that are not
			// valid BARE attribute names in the new-format grammar the lexer below uses.
			// Real ads carry these: per-user schedd stats like "user:condor_tail_X".
			// Quote such a name so it lexes as a quoted attribute name (matching the C++
			// parser, which stores the literal name). A bare name is returned unchanged, so
			// this is byte-identical for the common case.
			stmt := trimmed
			if eq := strings.IndexByte(trimmed, '='); eq > 0 {
				name := strings.TrimSpace(trimmed[:eq])
				stmt = ast.QuoteAttributeName(name) + " " + trimmed[eq:]
			}
			// Add the line with a semicolon if it doesn't already have one. A line whose last
			// string ends in a backslash -- the old format escapes only the delimiter, so it is
			// written `"x\"` at the very end of the line, which the lexer reads as that -- gets
			// its semicolon on the next line, so the quote is still at the end of one.
			switch {
			case sc.backslashEnd:
				result.WriteString(stmt)
				result.WriteString("\n;\n")
			case !strings.HasSuffix(stmt, ";"):
				result.WriteString(stmt)
				result.WriteString(";\n")
			default:
				result.WriteString(stmt)
				result.WriteString("\n")
			}
		} else {
			// Non-assignment line, keep as is (might be part of multi-line expression)
			result.WriteString(sc.code)
			result.WriteString("\n")
		}
	}

	result.WriteString("]")
	return result.String(), nil
}

// oldLine is one old-format line as scanOldLine reads it.
type oldLine struct {
	code         string // the line with its comments removed and its literals whole
	openString   bool   // the line ends inside a string literal or quoted name
	openComment  bool   // a "/*" on the line has no "*/" after it there
	backslashEnd bool   // the line ends with a literal whose last byte is a backslash (`\"`)
}

// scanOldLine removes the comments from one old-format line, leaving string literals and quoted
// names whole. A literal is delimited as the old-format lexer delimits it (scanStringOld): a
// backslash before the delimiter escapes it, unless the line ends right after the delimiter, which
// then closes a literal ending in a backslash. A block comment ends at its "*/" or at the end of
// the line; a "//" comment at the end of the line.
func scanOldLine(line string) oldLine {
	if strings.IndexByte(line, '/') < 0 && strings.IndexByte(line, '"') < 0 && strings.IndexByte(line, '\'') < 0 {
		return oldLine{code: line} // nothing to find: the common case, unchanged
	}
	var out oldLine
	// The code is copied only once a comment is found; until then it is line[:i].
	var b strings.Builder
	copied := false
	last := 0 // line[last:i] is code not yet copied
	cut := func(i int) {
		if !copied {
			b.Grow(len(line))
			copied = true
		}
		b.WriteString(line[last:i])
	}
	finish := func(i int) oldLine {
		if copied {
			cut(i)
			out.code = b.String()
		} else {
			out.code = line[:i]
		}
		return out
	}
	for i := 0; i < len(line); {
		switch c := line[i]; {
		case c == '"' || c == '\'':
			j, closed := i+1, false
			for j < len(line) {
				if line[j] == '\\' && j+1 < len(line) && line[j+1] == c {
					j += 2
					if j == len(line) {
						out.backslashEnd = true // `\"` ending the line closes the literal
						closed = true
						break
					}
					continue // an escaped delimiter
				}
				j++
				if line[j-1] == c {
					closed = true
					break
				}
			}
			if !closed {
				out.openString = true
			}
			i = j
		case c == '/' && i+1 < len(line) && line[i+1] == '/':
			return finish(i)
		case c == '/' && i+1 < len(line) && line[i+1] == '*':
			end := strings.Index(line[i+2:], "*/")
			if end < 0 {
				out.openComment = true
				return finish(i)
			}
			cut(i)
			b.WriteByte(' ') // a comment separates the tokens either side of it
			i += 2 + end + 2
			last = i
		default:
			i++
		}
	}
	return finish(len(line))
}
