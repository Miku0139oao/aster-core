package logic_test

import (
	"testing"

	C "github.com/Miku0139oao/aster-core/constant"
	P "github.com/Miku0139oao/aster-core/constant/provider"
	"github.com/Miku0139oao/aster-core/rules"
	// https://github.com/golang/go/wiki/CodeReviewComments#import-dot
	. "github.com/Miku0139oao/aster-core/rules/logic"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var ParseRule = rules.ParseRule

func TestAND(t *testing.T) {
	and, err := NewAND("((DOMAIN,baidu.com),(NETWORK,TCP),(DST-PORT,10001-65535))", "DIRECT", ParseRule)
	assert.Equal(t, nil, err)
	assert.Equal(t, "DIRECT", and.Adapter())
	m, _ := and.Match(&C.Metadata{
		Host:    "baidu.com",
		NetWork: C.TCP,
		DstPort: 20000,
	}, C.RuleMatchHelper{})
	assert.Equal(t, true, m)

	_, err = NewAND("(DOMAIN,baidu.com),(NETWORK,TCP),(DST-PORT,10001-65535))", "DIRECT", ParseRule)
	assert.NotEqual(t, nil, err)

	_, err = NewAND("((AND,(DOMAIN,baidu.com),(NETWORK,TCP)),(NETWORK,TCP),(DST-PORT,10001-65535))", "DIRECT", ParseRule)
	assert.Equal(t, nil, err)
}

func TestNOT(t *testing.T) {
	not, err := NewNOT("((DST-PORT,6000-6500))", "REJECT", ParseRule)
	assert.Equal(t, nil, err)
	m, _ := not.Match(&C.Metadata{
		DstPort: 6100,
	}, C.RuleMatchHelper{})
	assert.Equal(t, false, m)

	_, err = NewNOT("(DST-PORT,5600-6666)", "DIRECT", ParseRule)
	assert.NotEqual(t, nil, err)

	_, err = NewNOT("DST-PORT,5600-6666", "DIRECT", ParseRule)
	assert.NotEqual(t, nil, err)

	_, err = NewNOT("((DST-PORT,5600-6666),(DOMAIN,baidu.com))", "DIRECT", ParseRule)
	assert.NotEqual(t, nil, err)

	_, err = NewNOT("(())", "DIRECT", ParseRule)
	assert.NotEqual(t, nil, err)
}

func TestOR(t *testing.T) {
	or, err := NewOR("((DOMAIN,baidu.com),(NETWORK,TCP),(DST-PORT,10001-65535))", "DIRECT", ParseRule)
	assert.Equal(t, nil, err)
	m, _ := or.Match(&C.Metadata{
		NetWork: C.TCP,
	}, C.RuleMatchHelper{})
	assert.Equal(t, true, m)
}

// stubRuleProvider matches everything or nothing. Rules only call Match.
type stubRuleProvider struct {
	P.RuleProvider
	match bool
}

func (p *stubRuleProvider) Match(*C.Metadata, C.RuleMatchHelper) bool { return p.match }

func TestSubRuleBindsOnlyItsOwnCondition(t *testing.T) {
	type binder interface {
		BindRuleProviders(map[string]P.RuleProvider)
	}
	// Both generations use the same name, so the match result tells which one a
	// rule is bound to.
	previous := map[string]P.RuleProvider{"rules": &stubRuleProvider{match: true}}
	current := map[string]P.RuleProvider{"rules": &stubRuleProvider{match: false}}

	// Like the config parser: every rule gets the same map, which is filled in
	// later, and is bound right after it is parsed.
	subRules := map[string][]C.Rule{}
	parse := func(tp, payload, target string) C.Rule {
		t.Helper()
		rule, err := ParseRule(tp, payload, target, nil, subRules)
		require.NoError(t, err)
		require.Implements(t, (*binder)(nil), rule)
		rule.(binder).BindRuleProviders(previous)
		return rule
	}
	outer := parse("SUB-RULE", "(RULE-SET,rules)", "inner")
	inner := parse("RULE-SET", "rules", "DIRECT")
	subRules["outer"] = []C.Rule{outer}
	subRules["inner"] = []C.Rule{inner}
	// The map now holds a SUB-RULE that refers to the map itself. Binding a rule
	// that uses it has to return.
	top := parse("SUB-RULE", "(RULE-SET,rules)", "outer")

	metadata := &C.Metadata{Host: "example.com"}
	matched, adapter := top.Match(metadata, C.RuleMatchHelper{})
	require.True(t, matched)
	require.Equal(t, "DIRECT", adapter)

	top.(binder).BindRuleProviders(current)

	matched, _ = top.Match(metadata, C.RuleMatchHelper{})
	assert.False(t, matched, "the condition of the rule is not bound to the given providers")
	matched, adapter = inner.Match(metadata, C.RuleMatchHelper{})
	assert.True(t, matched, "the RULE-SET in the inner sub-rule was bound again")
	assert.Equal(t, "DIRECT", adapter)
	// This needs the condition of outer and the rule in inner to match.
	matched, adapter = outer.Match(metadata, C.RuleMatchHelper{})
	assert.True(t, matched, "the condition in the outer sub-rule was bound again")
	assert.Equal(t, "DIRECT", adapter)
}
