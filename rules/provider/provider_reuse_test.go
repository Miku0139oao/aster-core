package provider

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/Miku0139oao/aster-core/component/resource"
	C "github.com/Miku0139oao/aster-core/constant"
	P "github.com/Miku0139oao/aster-core/constant/provider"
	tunnelPkg "github.com/Miku0139oao/aster-core/tunnel"

	"github.com/stretchr/testify/require"
)

type reuseTestRule struct {
	payload string
}

func (r reuseTestRule) RuleType() C.RuleType                                { return C.IPCIDR }
func (r reuseTestRule) Match(*C.Metadata, C.RuleMatchHelper) (bool, string) { return false, "" }
func (r reuseTestRule) Adapter() string                                     { return "DIRECT" }
func (r reuseTestRule) Payload() string                                     { return r.payload }
func (r reuseTestRule) ProviderNames() []string                             { return nil }

func TestParseRuleProviderReusesUnchangedProvider(t *testing.T) {
	SetTunnel(tunnelPkg.Tunnel)
	t.Cleanup(func() { SetTunnel(nil) })

	oldHome := C.Path.HomeDir()
	home := t.TempDir()
	C.SetHomeDir(home)
	t.Cleanup(func() { C.SetHomeDir(oldHome) })

	if err := os.WriteFile(filepath.Join(home, "rules.yaml"), []byte(
		"payload:\n  - IP-CIDR,10.0.0.0/8,DIRECT\n  - IP-CIDR,11.0.0.0/8,DIRECT\n",
	), 0o600); err != nil {
		t.Fatalf("write rules.yaml: %v", err)
	}

	var parseCalls atomic.Int32
	countingParse := func(tp, payload, target string, params []string, subRules map[string][]C.Rule) (C.Rule, error) {
		parseCalls.Add(1)
		return reuseTestRule{payload: payload}, nil
	}
	noBundle := func(string) resource.BundleFile { return nil }
	mapping := func() map[string]any {
		return map[string]any{
			"type":     "file",
			"behavior": "classical",
			"format":   "yaml",
			"path":     "rules.yaml",
			"interval": 1,
		}
	}
	name := "reuse-" + strings.ReplaceAll(t.Name(), "/", "-")

	p1Raw, err := ParseRuleProvider(name, mapping(), countingParse, noBundle)
	require.NoError(t, err)
	p1 := p1Raw.(*RuleSetProvider)
	t.Cleanup(func() { _ = p1.Close() })

	p2Raw, err := ParseRuleProvider(name, mapping(), countingParse, noBundle)
	require.NoError(t, err)
	p2 := p2Raw.(*RuleSetProvider)
	require.Same(t, p1, p2, "identical rule provider config should be reused")

	require.NoError(t, p1.Initial())
	require.Equal(t, int32(2), parseCalls.Load())
	require.Equal(t, 2, p1.Count())
	require.Equal(t, 2, p2.Count())

	// Reload path calls Initial again on the reused provider; it must not
	// re-read/re-parse the unchanged file or restart its watcher.
	require.NoError(t, p2.Initial())
	require.Equal(t, int32(2), parseCalls.Load(), "reused provider Initial must skip re-parse")

	// A changed config produces a new provider instead of reusing.
	changed := mapping()
	changed["interval"] = 2
	p3Raw, err := ParseRuleProvider(name, changed, countingParse, noBundle)
	require.NoError(t, err)
	p3 := p3Raw.(*RuleSetProvider)
	t.Cleanup(func() { _ = p3.Close() })
	require.NotSame(t, p1, p3)

	// Closing a retired provider releases it so a later parse builds fresh.
	require.NoError(t, p1.Close())
	p4Raw, err := ParseRuleProvider(name, mapping(), countingParse, noBundle)
	require.NoError(t, err)
	p4 := p4Raw.(*RuleSetProvider)
	t.Cleanup(func() { _ = p4.Close() })
	require.NotSame(t, p1, p4)
	require.NoError(t, p4.Initial())
	require.Equal(t, P.Rule, p4.Type())
}

func TestReusableRuleProviderRetainsOnlyActiveProviders(t *testing.T) {
	SetTunnel(tunnelPkg.Tunnel)
	t.Cleanup(func() { SetTunnel(nil) })

	oldHome := C.Path.HomeDir()
	home := t.TempDir()
	C.SetHomeDir(home)
	t.Cleanup(func() { C.SetHomeDir(oldHome) })

	if err := os.WriteFile(filepath.Join(home, "retain-rules.yaml"), []byte(
		"payload:\n  - IP-CIDR,12.0.0.0/8,DIRECT\n",
	), 0o600); err != nil {
		t.Fatalf("write retain-rules.yaml: %v", err)
	}

	noBundle := func(string) resource.BundleFile { return nil }
	parse := func(tp, payload, target string, params []string, subRules map[string][]C.Rule) (C.Rule, error) {
		return reuseTestRule{payload: payload}, nil
	}
	mapping := map[string]any{
		"type":     "file",
		"behavior": "classical",
		"format":   "yaml",
		"path":     "retain-rules.yaml",
	}
	name := "retain-" + strings.ReplaceAll(t.Name(), "/", "-")

	p1Raw, err := ParseRuleProvider(name, mapping, parse, noBundle)
	require.NoError(t, err)
	p1 := p1Raw.(*RuleSetProvider)
	require.NoError(t, p1.Initial())
	t.Cleanup(func() { _ = p1.Close() })

	// Re-parsing before pruning still reuses the active provider.
	p2Raw, err := ParseRuleProvider(name, mapping, parse, noBundle)
	require.NoError(t, err)
	require.Same(t, p1, p2Raw.(*RuleSetProvider))

	// Retaining a new active set that no longer contains p1 releases the
	// registry reference, so a later parse builds a fresh provider.
	RetainReusableRuleProviders(map[string]P.RuleProvider{})
	p3Raw, err := ParseRuleProvider(name, mapping, parse, noBundle)
	require.NoError(t, err)
	p3 := p3Raw.(*RuleSetProvider)
	t.Cleanup(func() { _ = p3.Close() })
	require.NotSame(t, p1, p3)
	require.NoError(t, p3.Initial())
	require.Equal(t, 1, p3.Count())
}

func TestReusedRuleProviderRetriesFailedInitial(t *testing.T) {
	SetTunnel(tunnelPkg.Tunnel)
	t.Cleanup(func() { SetTunnel(nil) })

	oldHome := C.Path.HomeDir()
	home := t.TempDir()
	C.SetHomeDir(home)
	t.Cleanup(func() { C.SetHomeDir(oldHome) })

	var serveValid atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !serveValid.Load() {
			_, _ = w.Write([]byte("not-a-rule-provider"))
			return
		}
		_, _ = w.Write([]byte("payload:\n  - IP-CIDR,13.0.0.0/8,DIRECT\n"))
	}))
	t.Cleanup(server.Close)

	noBundle := func(string) resource.BundleFile { return nil }
	parse := func(tp, payload, target string, params []string, subRules map[string][]C.Rule) (C.Rule, error) {
		return reuseTestRule{payload: payload}, nil
	}
	name := "retry-" + strings.ReplaceAll(t.Name(), "/", "-")
	mapping := map[string]any{
		"type":     "http",
		"behavior": "classical",
		"format":   "yaml",
		"url":      server.URL + "/rules.yaml",
		"interval": 0,
	}
	p1Raw, err := ParseRuleProvider(name, mapping, parse, noBundle)
	require.NoError(t, err)
	p1 := p1Raw.(*RuleSetProvider)
	t.Cleanup(func() { _ = p1.Close() })

	require.Error(t, p1.Initial())
	require.Equal(t, 0, p1.Count())

	serveValid.Store(true)
	// A reused one-shot provider whose first Initial failed retries one
	// Update instead of reporting success with an empty strategy.
	p2Raw, err := ParseRuleProvider(name, mapping, parse, noBundle)
	require.NoError(t, err)
	p2 := p2Raw.(*RuleSetProvider)
	require.Same(t, p1, p2)
	require.NoError(t, p2.Initial())
	require.Equal(t, 1, p2.Count())
}

// A parse function bound to configuration state (candidate geodata settings)
// must not be reused across different state, even though the bound closure has
// the same code pointer.
func TestParseRuleProviderWithParseKeySeparatesBoundParsers(t *testing.T) {
	SetTunnel(tunnelPkg.Tunnel)
	t.Cleanup(func() { SetTunnel(nil) })

	oldHome := C.Path.HomeDir()
	home := t.TempDir()
	C.SetHomeDir(home)
	t.Cleanup(func() { C.SetHomeDir(oldHome) })

	if err := os.WriteFile(filepath.Join(home, "parsekey-rules.yaml"), []byte(
		"payload:\n  - IP-CIDR,14.0.0.0/8,DIRECT\n",
	), 0o600); err != nil {
		t.Fatalf("write parsekey-rules.yaml: %v", err)
	}

	boundParse := func(key string) func(string, string, string, []string, map[string][]C.Rule) (C.Rule, error) {
		return func(tp, payload, target string, params []string, subRules map[string][]C.Rule) (C.Rule, error) {
			return reuseTestRule{payload: key + ":" + payload}, nil
		}
	}
	noBundle := func(string) resource.BundleFile { return nil }
	mapping := map[string]any{
		"type":     "file",
		"behavior": "classical",
		"format":   "yaml",
		"path":     "parsekey-rules.yaml",
	}
	name := "parsekey-" + strings.ReplaceAll(t.Name(), "/", "-")

	p1Raw, err := ParseRuleProviderWithParseKey(name, mapping, boundParse("a"), "a", noBundle)
	require.NoError(t, err)
	p1 := p1Raw.(*RuleSetProvider)
	t.Cleanup(func() { _ = p1.Close() })
	require.NoError(t, p1.Initial())

	// Same parse key reuses the provider.
	p2Raw, err := ParseRuleProviderWithParseKey(name, mapping, boundParse("a"), "a", noBundle)
	require.NoError(t, err)
	require.Same(t, p1, p2Raw)

	// Different bound state builds a fresh provider with the new parser.
	p3Raw, err := ParseRuleProviderWithParseKey(name, mapping, boundParse("b"), "b", noBundle)
	require.NoError(t, err)
	p3 := p3Raw.(*RuleSetProvider)
	t.Cleanup(func() { _ = p3.Close() })
	require.NotSame(t, p1, p3)
	require.NoError(t, p3.Initial())
	require.Equal(t, 1, p3.Count())
}
