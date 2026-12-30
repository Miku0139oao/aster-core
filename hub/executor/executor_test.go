package executor

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/Miku0139oao/aster-core/component/profile/cachefile"
	C "github.com/Miku0139oao/aster-core/constant"
	LC "github.com/Miku0139oao/aster-core/listener/config"
	RC "github.com/Miku0139oao/aster-core/rules/common"
	"github.com/Miku0139oao/aster-core/tunnel"

	"github.com/stretchr/testify/require"
)

func TestMain(m *testing.M) {
	// Provider initialization opens the process-wide cachefile DB under the
	// current home directory. Initialize that singleton in a directory owned by
	// the test process so per-test TempDir home directories stay removable on
	// Windows, then release it after all tests complete.
	cacheHome, err := os.MkdirTemp("", "aster-executor-cache-")
	if err != nil {
		panic(err)
	}
	originalHome := C.Path.HomeDir()
	C.SetHomeDir(cacheHome)
	cache := cachefile.Cache()
	C.SetHomeDir(originalHome)
	code := m.Run()
	if cache != nil && cache.DB != nil {
		_ = cache.Close()
	}
	_ = os.RemoveAll(cacheHome)
	os.Exit(code)
}

func TestApplyFromBytesReportsParseError(t *testing.T) {
	err := ApplyFromBytes([]byte("port: [not-an-int\n"), true)
	require.Error(t, err)
	var parseErr *ParseError
	require.ErrorAs(t, err, &parseErr)
}

func TestApplyConfigContinuesAfterTrafficControlFailure(t *testing.T) {
	home := t.TempDir()
	originalHome := C.Path.HomeDir()
	C.SetHomeDir(home)
	t.Cleanup(func() { C.SetHomeDir(originalHome) })
	suspendTunnel(t)

	// OpenStore rejects a non-regular file, so pointing the store at a
	// directory makes TrafficControl.Configure fail deterministically.
	require.NoError(t, os.Mkdir(filepath.Join(home, "tc-store"), 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(home, "providers.yaml"), []byte(`proxies:
  - name: test-proxy
    type: socks5
    server: 127.0.0.1
    port: 1080
`), 0o600))

	previousMode := tunnel.Mode()
	previousProxies := tunnel.Proxies()
	previousProviders := tunnel.Providers()
	previousRules := tunnel.Rules()
	previousRuleProviders := tunnel.RuleProviders()
	t.Cleanup(func() {
		tunnel.UpdateProxies(previousProxies, previousProviders)
		tunnel.UpdateRules(previousRules, nil, previousRuleProviders)
		tunnel.SetMode(previousMode)
	})

	cfg, err := ParseWithBytes([]byte(`mode: global
log-level: warning
profile:
  store-selected: false
dns:
  enable: false
traffic-control:
  enabled: true
  store: tc-store
proxy-providers:
  file-provider:
    type: file
    path: providers.yaml
`))
	require.NoError(t, err)
	require.NotNil(t, cfg.TrafficControl)

	err = ApplyConfig(cfg, true)
	require.Error(t, err)
	require.ErrorContains(t, err, "traffic-control")
	require.Equal(t, tunnel.Global, tunnel.Mode(), "a traffic-control failure must not skip updateGeneral")

	provider := tunnel.Providers()["file-provider"]
	require.NotNil(t, provider)
	require.Greater(t, provider.Count(), 0, "a traffic-control failure must not skip loadProvider")
}

// TestApplyConfigPublishesRulesAfterRuleProvidersLoaded pins the reload
// ordering: while a rule provider is still loading, the old rules snapshot
// remains active; the new rules are swapped in only after providers have
// parsed their strategies, so RULE-SET rules never evaluate empty providers.
func TestApplyConfigPublishesRulesAfterRuleProvidersLoaded(t *testing.T) {
	home := t.TempDir()
	originalHome := C.Path.HomeDir()
	C.SetHomeDir(home)
	t.Cleanup(func() { C.SetHomeDir(originalHome) })
	suspendTunnel(t)

	previousMode := tunnel.Mode()
	previousProxies := tunnel.Proxies()
	previousProviders := tunnel.Providers()
	previousRules := tunnel.Rules()
	previousRuleProviders := tunnel.RuleProviders()
	t.Cleanup(func() {
		tunnel.UpdateProxies(previousProxies, previousProviders)
		tunnel.UpdateRules(previousRules, nil, previousRuleProviders)
		tunnel.SetMode(previousMode)
	})

	oldRules := []C.Rule{RC.NewMatch("DIRECT")}
	tunnel.UpdateRules(oldRules, nil, nil)

	entered := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		once.Do(func() { close(entered) })
		<-release
		_, _ = io.WriteString(w, "payload:\n  - slow.example.com\n")
	}))
	t.Cleanup(server.Close)

	cfg, err := ParseWithBytes([]byte(fmt.Sprintf(`mode: rule
log-level: warning
profile:
  store-selected: false
dns:
  enable: false
rule-providers:
  slow:
    type: http
    behavior: domain
    format: yaml
    url: %s/rules.yaml
    interval: 3600
rules:
  - RULE-SET,slow,DIRECT
  - MATCH,DIRECT
`, server.URL)))
	require.NoError(t, err)

	applyDone := make(chan error, 1)
	go func() { applyDone <- ApplyConfig(cfg, true) }()

	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("rule provider was not fetched during apply")
	}

	// Provider loading is blocked: the new rules must not be visible yet.
	require.Len(t, tunnel.Rules(), 1, "new rules published before rule provider initialized")
	require.Empty(t, tunnel.RuleProviders(), "new rule provider published before initialization")

	close(release)
	select {
	case err := <-applyDone:
		require.NoError(t, err)
	case <-time.After(5 * time.Second):
		t.Fatal("apply did not complete after provider load was released")
	}

	require.Len(t, tunnel.Rules(), 2)
	provider := tunnel.RuleProviders()["slow"]
	require.NotNil(t, provider)
	require.Equal(t, 1, provider.Count(), "published rule provider must already have its strategy")
	matches := provider.Match(&C.Metadata{Host: "slow.example.com"}, C.RuleMatchHelper{})
	require.True(t, matches, "RULE-SET must match immediately after the new rules are published")
}

// TestApplyConfigCreatesTunAfterRuleProvidersPublished pins that TUN
// route-address-set setup sees the new initialized rule-provider snapshot:
// sing_tun.New fails with "rule-set not found" when updateTun runs first.
func TestApplyConfigCreatesTunAfterRuleProvidersPublished(t *testing.T) {
	home := t.TempDir()
	originalHome := C.Path.HomeDir()
	C.SetHomeDir(home)
	t.Cleanup(func() { C.SetHomeDir(originalHome) })
	suspendTunnel(t)

	require.NoError(t, os.WriteFile(filepath.Join(home, "tun-routes.yaml"), []byte(
		"payload:\n  - 10.42.0.0/16\n",
	), 0o600))

	previousMode := tunnel.Mode()
	previousProxies := tunnel.Proxies()
	previousProviders := tunnel.Providers()
	previousRules := tunnel.Rules()
	previousRuleProviders := tunnel.RuleProviders()
	previousReCreateTun := reCreateTun
	t.Cleanup(func() {
		reCreateTun = previousReCreateTun
		tunnel.UpdateProxies(previousProxies, previousProviders)
		tunnel.UpdateRules(previousRules, nil, previousRuleProviders)
		tunnel.SetMode(previousMode)
	})

	cfg, err := ParseWithBytes([]byte(`mode: rule
log-level: warning
profile:
  store-selected: false
dns:
  enable: false
rule-providers:
  tun-routes:
    type: file
    behavior: ipcidr
    format: yaml
    path: tun-routes.yaml
tun:
  enable: true
  auto-route: true
  auto-redirect: true
  route-address-set:
    - tun-routes
rules:
  - RULE-SET,tun-routes,DIRECT
  - MATCH,DIRECT
`))
	require.NoError(t, err)

	tunCalls := 0
	reCreateTun = func(tunConfig LC.Tun, _ C.Tunnel) error {
		tunCalls++
		require.True(t, tunConfig.Enable)
		require.Equal(t, []string{"tun-routes"}, tunConfig.RouteAddressSet)
		providers := tunnel.RuleProviders()
		provider, loaded := providers["tun-routes"]
		require.True(t, loaded, "TUN creation must see the published rule providers")
		require.NotNil(t, provider)
		require.Equal(t, 1, provider.Count(), "route-address-set provider must already be initialized")
		require.Len(t, tunnel.Rules(), 2, "TUN creation must see the new rules snapshot")
		return nil
	}

	require.NoError(t, ApplyConfig(cfg, true))
	require.Equal(t, 1, tunCalls)
}
