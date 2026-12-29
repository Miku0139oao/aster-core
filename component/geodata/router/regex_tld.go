package router

import (
	"regexp/syntax"
	"strings"
)

// regexTLD extracts the final ".tld" label from a geosite regex when the
// pattern structurally guarantees that the matched string ends with that label.
//
// Every regex in the shipped geosite lists has the shape
// "(^|\\.)....\\.tld$": an end-of-text anchor behind a fixed TLD. The extraction
// only accepts that shape, so "host does not end with tld" is a sound reason to
// skip the regex. Patterns without a real end-of-text anchor, with top-level
// alternation, or without a literal final label return ok=false and the matcher
// stays in the always-tried list, costing nothing but a lost optimisation.
//
// Inspecting the parsed syntax tree rather than the raw bytes accounts for
// inline flags and \Q...\E quoting: "(?m)...$" ends with OpEndLine (which also
// matches before a newline), and a quoted "$" is a literal, not an anchor.
func regexTLD(pattern string) (string, bool) {
	re, err := syntax.Parse(pattern, syntax.Perl)
	if err != nil {
		return "", false
	}
	if re.Op != syntax.OpConcat || len(re.Sub) < 2 {
		return "", false
	}
	if re.Sub[len(re.Sub)-1].Op != syntax.OpEndText {
		return "", false
	}
	// The literal immediately before the anchor must end with ".tld".
	lit := re.Sub[len(re.Sub)-2]
	if lit.Op != syntax.OpLiteral {
		return "", false
	}
	i := len(lit.Rune)
	for i > 0 && isTLDLabelRune(lit.Rune[i-1]) {
		i--
	}
	if i == len(lit.Rune) || i == 0 || lit.Rune[i-1] != '.' {
		return "", false
	}
	return strings.ToLower(string(lit.Rune[i:])), true
}

func isTLDLabelRune(r rune) bool {
	return r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '-'
}
