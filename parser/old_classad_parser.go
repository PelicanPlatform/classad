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
	newFormat := convertOldToNewFormat(input)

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
func convertOldToNewFormat(input string) string {
	var result strings.Builder
	result.WriteString("[\n")

	inBlockComment := false
	for _, line := range strings.Split(input, "\n") {
		// Comments are removed before the line is looked at, and only where they are comments: a
		// "/*", "*/" or "//" inside a string literal is part of the string. Deciding by
		// strings.Contains read `A = "/* x"` as opening a block comment, which swallowed the ';'
		// of every line after it.
		var code string
		code, inBlockComment = stripOldComments(line, inBlockComment)
		trimmed := strings.TrimSpace(code)

		// Skip empty and comment-only lines ("#" starts one in the old format).
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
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
			// Add the line with a semicolon if it doesn't already have one. A line ending in a
			// backslash and the closing quote is a string ending in a backslash (the old format
			// escapes only the delimiter, and the lexer reads `\"` at the end of a line as that);
			// the semicolon goes on the next line, so the quote is still at the end of one.
			switch {
			case strings.HasSuffix(stmt, `\"`), strings.HasSuffix(stmt, `\'`):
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
			result.WriteString(code)
			result.WriteString("\n")
		}
	}

	result.WriteString("]")
	return result.String()
}

// stripOldComments returns line with its comments removed -- a block comment, which may have begun
// on an earlier line (inBlock) and may run past this one (the second result), and a "//" comment
// to the end of the line -- leaving string literals and quoted names whole. A literal is delimited
// as the old-format lexer delimits it (scanStringOld): a backslash before the delimiter escapes it
// unless the line ends there, and a literal still open at the end of the line holds the rest of it.
func stripOldComments(line string, inBlock bool) (string, bool) {
	if !inBlock && strings.IndexByte(line, '/') < 0 {
		return line, false // no comment can start here: the common case, unchanged
	}
	var b strings.Builder
	for i := 0; i < len(line); {
		if inBlock {
			end := strings.Index(line[i:], "*/")
			if end < 0 {
				return b.String(), true
			}
			i += end + 2
			inBlock = false
			b.WriteByte(' ') // a comment separates the tokens either side of it
			continue
		}
		switch c := line[i]; {
		case c == '"' || c == '\'':
			j := i + 1
			for j < len(line) {
				if line[j] == '\\' && j+1 < len(line) && line[j+1] == c && j+2 < len(line) {
					j += 2
					continue
				}
				if line[j] == c {
					break
				}
				j++
			}
			if j < len(line) {
				j++ // the closing delimiter
			}
			b.WriteString(line[i:j])
			i = j
		case c == '/' && i+1 < len(line) && line[i+1] == '/':
			return b.String(), false
		case c == '/' && i+1 < len(line) && line[i+1] == '*':
			inBlock = true
			i += 2
		default:
			b.WriteByte(c)
			i++
		}
	}
	return b.String(), inBlock
}
