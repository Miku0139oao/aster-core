package executor

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/Miku0139oao/aster-core/component/profile/cachefile"
	C "github.com/Miku0139oao/aster-core/constant"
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
