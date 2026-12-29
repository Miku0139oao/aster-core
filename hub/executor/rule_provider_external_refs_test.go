package executor

import (
	"testing"

	"github.com/Miku0139oao/aster-core/config"
	T "github.com/Miku0139oao/aster-core/tunnel"
)

const externalRuleProviderConfig = `
rule-providers:
  sniffer-set:
    type: inline
    behavior: domain
    payload:
      - full.example.com
  fakeip-set:
    type: inline
    behavior: domain
    payload:
      - full.example.org
  policy-set:
    type: inline
    behavior: domain
    payload:
      - full.example.net
  unused-set:
    type: inline
    behavior: domain
    payload:
      - full.example.io
`

// Rule providers consumed by sniffer matchers or DNS policies are not part of
// the tunnel rules snapshot. Parsing a config that binds them must publish
// their names so provider refreshes still flush learned kernel-direct state.
func TestParseRawConfigPublishesExternalRuleProviderReferences(t *testing.T) {
	t.Cleanup(func() { T.UpdateExternalRuleProviderReferences(nil) })

	tests := []struct {
		name       string
		config     string
		referenced string
	}{
		{
			name: "sniffer force-domain",
			config: externalRuleProviderConfig + `
sniffer:
  enable: true
  force-domain:
    - rule-set:sniffer-set
`,
			referenced: "sniffer-set",
		},
		{
			name: "dns fake-ip-filter",
			config: externalRuleProviderConfig + `
dns:
  enhanced-mode: fake-ip
  fake-ip-filter:
    - rule-set:fakeip-set
`,
			referenced: "fakeip-set",
		},
		{
			name: "dns nameserver-policy",
			config: externalRuleProviderConfig + `
dns:
  nameserver-policy:
    "rule-set:policy-set":
      - 1.1.1.1
`,
			referenced: "policy-set",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			rawCfg, err := config.UnmarshalRawConfig([]byte(tc.config))
			if err != nil {
				t.Fatal(err)
			}
			if _, err := config.ParseRawConfig(rawCfg); err != nil {
				t.Fatalf("ParseRawConfig: %v", err)
			}
			if !T.RuleProviderReferenced(tc.referenced) {
				t.Fatalf("rule provider %q referenced by %s is not reported as referenced", tc.referenced, tc.name)
			}
			if T.RuleProviderReferenced("unused-set") {
				t.Fatal("unreferenced rule provider reported as referenced")
			}
			for _, other := range []string{"sniffer-set", "fakeip-set", "policy-set"} {
				if other != tc.referenced && T.RuleProviderReferenced(other) {
					t.Fatalf("rule provider %q from another consumer leaked into this config's references", other)
				}
			}
		})
	}
}
