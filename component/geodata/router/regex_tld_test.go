package router

import "testing"

func TestRegexTLDExtraction(t *testing.T) {
	cases := []struct {
		pattern string
		want    string
		ok      bool
	}{
		{`(^|\.)13mei[5-7]\.buzz$`, "buzz", true},
		{`(^|\.)18jmttios[0-9]{2}\.com$`, "com", true},
		{`(^|\.)783([a-z][a-z]?)?\.tv$`, "tv", true},
		{`(^|\.)a\.b\.example\.co-uk$`, "co-uk", true},
		{`foo\|bar\.com$`, "com", true},
		// No trailing end anchor: the regexp matcher is unanchored, so the
		// final label is not a necessary condition on the host.
		{`(^|\.)example\.org`, "", false},
		{`.*\.googlevideo\.com`, "", false},
		{`^https?://.*\.example\.com/`, "", false},
		// Top-level alternation: only the last branch ends with the label.
		{`a\.com$|b\.net$`, "", false},
		// A plain '.' is a regexp wildcard, not a literal dot.
		{`(^|\.)91cg([1-9]|[0-9][1-9])?.com$`, "", false},
		{`(^|\.)foo\\.com$`, "", false},
		// Escaped '$' is not an end anchor.
		{`(^|\.)example\.com\$`, "", false},
		{`(^|\.)example\.[a-z]+$`, "", false},
		{`.*`, "", false},
		{`(^|\.)foo\.(com|net)$`, "", false},
		// Inline multiline flag: $ also matches before a newline.
		{`(?m)(^|\.)foo\.com$`, "", false},
		{`(?im)(^|\.)foo\.com$`, "", false},
		{`(?m:^foo\.com$)`, "", false},
		// \Q quotes the remaining text, so "$" is a literal dollar.
		{`\Qfoo\.com$`, "", false},
		// A terminated quote before the real anchor is sound.
		{`\Qfoo\E\.com$`, "com", true},
		{`(?i)(^|\.)foo\.com$`, "com", true},
	}
	for _, c := range cases {
		got, ok := regexTLD(c.pattern)
		if ok != c.ok {
			t.Errorf("regexTLD(%q) ok=%v want %v (got %q)", c.pattern, ok, c.ok, got)
			continue
		}
		if ok && got != c.want {
			t.Errorf("regexTLD(%q) = %q, want %q", c.pattern, got, c.want)
		}
	}
}
