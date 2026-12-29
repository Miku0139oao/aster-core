package logic_test

import (
	"testing"

	C "github.com/Miku0139oao/aster-core/constant"
	P "github.com/Miku0139oao/aster-core/constant/provider"
	. "github.com/Miku0139oao/aster-core/rules/logic"
)

type bindTestRuleProvider struct {
	match bool
}

func (*bindTestRuleProvider) Name() string               { return "rules" }
func (*bindTestRuleProvider) VehicleType() P.VehicleType { return P.Inline }
func (*bindTestRuleProvider) Type() P.ProviderType       { return P.Rule }
func (*bindTestRuleProvider) Initial() error             { return nil }
func (*bindTestRuleProvider) Update() error              { return nil }
func (*bindTestRuleProvider) Behavior() P.RuleBehavior   { return P.Domain }
func (*bindTestRuleProvider) Count() int                 { return 1 }
func (p *bindTestRuleProvider) Match(*C.Metadata, C.RuleMatchHelper) bool {
	return p.match
}
func (*bindTestRuleProvider) Strategy() any { return nil }

func TestNestedSubRuleBindRuleProviders(t *testing.T) {
	subRules := map[string][]C.Rule{
		"a": {},
		"b": {},
	}

	bRule, err := ParseRule("DOMAIN", "example.com", "DIRECT", nil, subRules)
	if err != nil {
		t.Fatalf("parse sub-rule b: %v", err)
	}
	subRules["b"] = []C.Rule{bRule}

	aLogic, err := NewSubRule("(RULE-SET,rules)", "b", subRules, ParseRule)
	if err != nil {
		t.Fatalf("parse sub-rule a: %v", err)
	}
	subRules["a"] = []C.Rule{aLogic}

	outer, err := NewSubRule("(DOMAIN,example.com)", "a", subRules, ParseRule)
	if err != nil {
		t.Fatalf("parse outer sub-rule: %v", err)
	}

	providers := map[string]P.RuleProvider{"rules": &bindTestRuleProvider{match: true}}
	// Both calls must terminate: walking the shared subRules map would recurse
	// into aLogic from subRules["a"] without bound.
	outer.BindRuleProviders(providers)
	aLogic.BindRuleProviders(providers)

	matched, adapter := outer.Match(&C.Metadata{Host: "example.com"}, C.RuleMatchHelper{})
	if !matched || adapter != "DIRECT" {
		t.Fatalf("nested sub-rule match=%v adapter=%q, want true DIRECT", matched, adapter)
	}
}
