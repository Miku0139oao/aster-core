package router

import (
	"strings"
)

// regexTLD extracts the final ".tld" label from a geosite regex when the
// pattern structurally guarantees that the matched string ends with that label.
//
// Every regex in the shipped geosite lists has the shape
// "(^|\\.)....\\.tld$": an end anchor behind a fixed TLD. The extraction only
// accepts that shape, so "host does not end with tld" is a sound reason to skip
// the regex. Patterns without a real trailing $, with top-level alternation, or
// without a literal final label return ok=false and the matcher stays in the
// always-tried list, costing nothing but a lost optimisation.
func regexTLD(pattern string) (string, bool) {
	if !strings.HasSuffix(pattern, "$") || isEscapedByte(pattern, len(pattern)-1) {
		return "", false
	}
	p := pattern[:len(pattern)-1]

	// Reject alternation outside any group: the extracted label is only
	// required by the last branch, so another branch could match a host with a
	// different TLD. Parentheses inside escapes or character classes are not
	// grouping, so scan the pattern properly.
	depth := 0
	inClass := false
	classFirst := false
	for i := 0; i < len(p); i++ {
		c := p[i]
		if c == '\\' {
			i++ // skip the escaped byte
			if inClass {
				classFirst = false
			}
			continue
		}
		if inClass {
			switch {
			case c == ']' && !classFirst:
				inClass = false
			case c == '^' && classFirst:
				// leading '^' negates the class; a ']' right after it is literal
			default:
				classFirst = false
			}
			continue
		}
		switch c {
		case '[':
			inClass = true
			classFirst = true
		case '(':
			depth++
		case ')':
			if depth > 0 {
				depth--
			}
		case '|':
			if depth == 0 {
				return "", false
			}
		}
	}
	if depth != 0 || inClass {
		return "", false
	}

	// Walk back over the trailing label: letters, digits, hyphen.
	i := len(p)
	for i > 0 {
		c := p[i-1]
		if c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '-' {
			i--
			continue
		}
		break
	}
	if i == len(p) || i == 0 {
		return "", false
	}
	// The label must follow a literal escaped dot ("\."). A plain '.' is a
	// wildcard in Go regexp: it matches any byte, so a matching host need not
	// carry the label as its final dot-separated component.
	if i < 2 || p[i-2] != '\\' || p[i-1] != '.' {
		return "", false
	}
	// The backslash itself must not be escaped: "\\." is a literal backslash
	// followed by the wildcard '.'.
	if isEscapedByte(p, i-2) {
		return "", false
	}
	return strings.ToLower(p[i:]), true
}

// isEscapedByte reports whether the byte at s[i] is escaped by an odd number of
// preceding backslashes.
func isEscapedByte(s string, i int) bool {
	backslashes := 0
	for j := i - 1; j >= 0 && s[j] == '\\'; j-- {
		backslashes++
	}
	return backslashes%2 == 1
}
