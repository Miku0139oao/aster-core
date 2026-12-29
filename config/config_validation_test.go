package config

import (
	"testing"

	C "github.com/Miku0139oao/aster-core/constant"
	P "github.com/Miku0139oao/aster-core/constant/provider"

	"github.com/stretchr/testify/require"
)

type testRuleProvider struct {
	name string
}

func (p testRuleProvider) Name() string               { return p.name }
func (p testRuleProvider) VehicleType() P.VehicleType { return P.Inline }
func (p testRuleProvider) Type() P.ProviderType       { return P.Rule }
func (p testRuleProvider) Initial() error             { return nil }
func (p testRuleProvider) Update() error              { return nil }
func (p testRuleProvider) Behavior() P.RuleBehavior   { return P.Domain }
func (p testRuleProvider) Count() int                 { return 1 }
func (p testRuleProvider) Match(metadata *C.Metadata, _ C.RuleMatchHelper) bool {
	return metadata.Host == "blocked.example"
}
func (p testRuleProvider) Strategy() any { return nil }

func TestParseFakeIPRulesBindsRuleProviders(t *testing.T) {
	const providerName = "fake-ip-filter-bound-set"
	ruleProviders := map[string]P.RuleProvider{
		providerName: testRuleProvider{name: providerName},
	}

	rules, err := parseFakeIPRules([]string{"RULE-SET," + providerName + ",fake-ip"}, ruleProviders, newParseContext(&General{}), &issueCollector{})
	require.NoError(t, err)
	require.Len(t, rules, 1)

	matched, _ := rules[0].Match(&C.Metadata{Host: "blocked.example"}, C.RuleMatchHelper{})
	require.True(t, matched, "fake-ip-filter rule-set must use the provider parsed with the config")
}

func TestParseHostsMixedCaseCycle(t *testing.T) {
	cfg := &RawConfig{Hosts: map[string]any{
		"a.com": "B.com",
		"b.com": "A.com",
	}}
	// repeat so that both map iteration orders are covered
	for i := 0; i < 20; i++ {
		_, err := parseHosts(cfg, &issueCollector{})
		require.ErrorContains(t, err, "there is a cycle in domain name mapping")
	}
}

func TestParseHostsMixedCaseAliasAccepted(t *testing.T) {
	cfg := &RawConfig{Hosts: map[string]any{
		"a.com": "B.com",
		"c.com": "A.com",
	}}
	_, err := parseHosts(cfg, &issueCollector{})
	require.NoError(t, err)
}

func TestParseProxiesRejectsGlobalProxy(t *testing.T) {
	cfg := &RawConfig{Proxy: []map[string]any{
		{"name": "GLOBAL", "type": "socks5", "server": "127.0.0.1", "port": 1080},
	}}
	_, _, err := parseProxies(cfg, &issueCollector{})
	require.ErrorContains(t, err, "proxy GLOBAL is the reserved name")
}

func TestParseProxiesAllowsGlobalProxyGroup(t *testing.T) {
	cfg := &RawConfig{
		Proxy: []map[string]any{
			{"name": "proxy-a", "type": "socks5", "server": "127.0.0.1", "port": 1080},
		},
		ProxyGroup: []map[string]any{
			{"name": "GLOBAL", "type": "select", "proxies": []string{"proxy-a"}},
		},
	}
	proxies, _, err := parseProxies(cfg, &issueCollector{})
	require.NoError(t, err)
	require.Contains(t, proxies, "GLOBAL")
}
