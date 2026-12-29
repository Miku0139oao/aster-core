package common

import (
	"regexp"
	"strings"
	"unicode/utf8"

	"github.com/dlclark/regexp2"
)

// compiledRegex prefers Go's RE2 engine for Match() when the pattern is in a
// conservative subset that agrees with regexp2 on ASCII host/process names.
// .NET-only syntax keeps the regexp2 fallback (already compiled once), and the
// regexp2 instance is always retained for inputs outside the safe subset.
type compiledRegex struct {
	pattern string
	fast    *regexp.Regexp
	slow    *regexp2.Regexp
	// dollar records an unescaped '$' anchor: regexp2 also matches before a
	// trailing newline while RE2 only matches at the end of the text.
	dollar bool
}

func compileIgnoreCaseRegex(pattern string) (*compiledRegex, error) {
	slow, err := regexp2.Compile(pattern, regexp2.IgnoreCase)
	if err != nil {
		return nil, err
	}
	cr := &compiledRegex{pattern: pattern, slow: slow}
	if stdPattern, ok := stdlibIgnoreCasePattern(pattern); ok {
		if fast, err := regexp.Compile(stdPattern); err == nil {
			cr.fast = fast
			cr.dollar = hasUnescapedDollar(pattern)
		}
	}
	return cr, nil
}

func stdlibIgnoreCasePattern(pattern string) (string, bool) {
	for i := 0; i < len(pattern); i++ {
		if pattern[i] >= utf8.RuneSelf {
			// Non-ASCII case folding (Unicode SimpleFold in RE2 vs .NET
			// IgnoreCase in regexp2) can disagree. Keep regexp2.
			return "", false
		}
		switch pattern[i] {
		case '\\':
			if i+1 >= len(pattern) {
				return "", false
			}
			switch pattern[i+1] {
			case '.', '*', '+', '?', '(', ')', '[', ']', '{', '}', '|', '^', '$', '\\':
				i++
			default:
				return "", false
			}
		case '(':
			if i+1 < len(pattern) && pattern[i+1] == '?' {
				return "", false
			}
		case '[':
			// Character classes diverge (.NET POSIX/collation vs RE2). Keep regexp2.
			return "", false
		}
	}
	return "(?i:" + pattern + ")", true
}

func hasUnescapedDollar(pattern string) bool {
	for i := 0; i < len(pattern); i++ {
		switch pattern[i] {
		case '\\':
			i++
		case '$':
			return true
		}
	}
	return false
}

func (c *compiledRegex) Match(s string) bool {
	if c.fast != nil && isASCII(s) && (!c.dollar || !strings.HasSuffix(s, "\n")) {
		return c.fast.MatchString(s)
	}
	ok, _ := c.slow.MatchString(s)
	return ok
}

func (c *compiledRegex) String() string {
	return c.pattern
}
