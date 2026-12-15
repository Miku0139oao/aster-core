package logic_test

import (
	"testing"

	C "github.com/Miku0139oao/aster-core/constant"
	"github.com/Miku0139oao/aster-core/rules"
	RC "github.com/Miku0139oao/aster-core/rules/common"
)

func parseOptLogicRule(t *testing.T, line string) C.Rule {
	t.Helper()
	tp, payload, target, params := RC.ParseRulePayload(line, true)
	parsed, err := rules.ParseRule(tp, payload, target, params, nil)
	if err != nil {
		t.Fatalf("parse %q: %v", line, err)
	}
	return parsed
}

func TestLogicRegexPayloadParentheses(t *testing.T) {
	cases := []struct {
		name  string
		rule  string
		host  string
		net   C.NetWork
		match bool
	}{
		{
			name:  "escaped close paren in AND",
			rule:  `AND,((DOMAIN-REGEX,^foo\)$),(NETWORK,TCP)),DIRECT`,
			host:  "foo)",
			net:   C.TCP,
			match: true,
		},
		{
			name:  "escaped close paren no match",
			rule:  `AND,((DOMAIN-REGEX,^foo\)$),(NETWORK,TCP)),DIRECT`,
			host:  "foo(",
			net:   C.TCP,
			match: false,
		},
		{
			name:  "escaped open paren in AND",
			rule:  `AND,((DOMAIN-REGEX,^foo\(bar$),(NETWORK,TCP)),DIRECT`,
			host:  "foo(bar",
			net:   C.TCP,
			match: true,
		},
		{
			name:  "char class close paren in OR",
			rule:  `OR,((DOMAIN-REGEX,^foo[)]$),(NETWORK,UDP)),DIRECT`,
			host:  "foo)",
			net:   C.TCP,
			match: true,
		},
		{
			name:  "char class open paren in AND",
			rule:  `AND,((DOMAIN-REGEX,^foo[(]bar$),(NETWORK,TCP)),DIRECT`,
			host:  "foo(bar",
			net:   C.TCP,
			match: true,
		},
		{
			name:  "balanced regex group in OR",
			rule:  `OR,((DOMAIN-REGEX,^(foo|bar)\.com$),(NETWORK,UDP)),DIRECT`,
			host:  "bar.com",
			net:   C.TCP,
			match: true,
		},
		{
			name:  "balanced regex group miss",
			rule:  `OR,((DOMAIN-REGEX,^(foo|bar)\.com$),(NETWORK,UDP)),DIRECT`,
			host:  "baz.com",
			net:   C.TCP,
			match: false,
		},
		{
			name:  "comma in regex quantifier",
			rule:  `AND,((DOMAIN-REGEX,^fo{2,3}\)$),(NETWORK,TCP)),DIRECT`,
			host:  "fooo)",
			net:   C.TCP,
			match: true,
		},
		{
			name:  "nested NOT with escaped paren",
			rule:  `AND,((NOT,((DOMAIN-REGEX,^foo\)$))),(NETWORK,TCP)),DIRECT`,
			host:  "bar)",
			net:   C.TCP,
			match: true,
		},
		{
			name:  "nested NOT with escaped paren negated",
			rule:  `AND,((NOT,((DOMAIN-REGEX,^foo\)$))),(NETWORK,TCP)),DIRECT`,
			host:  "foo)",
			net:   C.TCP,
			match: false,
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			parsed := parseOptLogicRule(t, c.rule)
			got, _ := parsed.Match(&C.Metadata{
				Host:    c.host,
				NetWork: c.net,
			}, C.RuleMatchHelper{})
			if got != c.match {
				t.Fatalf("Match(%q, %v) = %v, want %v", c.host, c.net, got, c.match)
			}
		})
	}
}

func TestLogicMalformedGroupingStillFails(t *testing.T) {
	lines := []string{
		`AND,((DOMAIN-REGEX,^foo\)$),(NETWORK,TCP),DIRECT`,
		`AND,((DOMAIN-REGEX,^foo\)$),(NETWORK,TCP))),DIRECT`,
		`AND,((DOMAIN-REGEX,^foo[)]$),(NETWORK,TCP),DIRECT`,
	}
	for _, line := range lines {
		tp, payload, target, params := RC.ParseRulePayload(line, true)
		if _, err := rules.ParseRule(tp, payload, target, params, nil); err == nil {
			t.Errorf("parse %q: expected error", line)
		}
	}
}
