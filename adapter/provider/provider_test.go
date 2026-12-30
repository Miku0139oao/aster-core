package provider

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Miku0139oao/aster-core/component/profile/cachefile"
	"github.com/Miku0139oao/aster-core/component/resource"
	C "github.com/Miku0139oao/aster-core/constant"
	P "github.com/Miku0139oao/aster-core/constant/provider"
	"github.com/Miku0139oao/aster-core/log"

	"github.com/dlclark/regexp2"
	"github.com/stretchr/testify/require"
)

func TestMain(m *testing.M) {
	// Providers open the process-wide cache file in the current home directory
	// and keep it open. Give it a directory of its own, so that the home
	// directories of the tests can be removed on Windows.
	cacheHome, err := os.MkdirTemp("", "aster-provider-cache-")
	if err != nil {
		fmt.Fprintf(os.Stderr, "create cache directory: %v\n", err)
		os.Exit(1)
	}
	originalHome := C.Path.HomeDir()
	C.SetHomeDir(cacheHome)
	cache := cachefile.Cache()
	C.SetHomeDir(originalHome)

	code := m.Run()

	if cache.DB != nil {
		_ = cache.Close()
	}
	_ = os.RemoveAll(cacheHome)
	os.Exit(code)
}

var testProviderCount atomic.Int32

// testProviderName returns a name that no other provider of the process uses,
// because the reuse registry and the recent log entries outlive a test.
func testProviderName(t *testing.T) string {
	t.Helper()
	return fmt.Sprintf("%s-%d", t.Name(), testProviderCount.Add(1))
}

func useTempHome(t *testing.T) string {
	t.Helper()
	home := t.TempDir()
	previous := C.Path.HomeDir()
	C.SetHomeDir(home)
	t.Cleanup(func() { C.SetHomeDir(previous) })
	return home
}

func mustParseProvider(t *testing.T, name string, mapping map[string]any) P.ProxyProvider {
	t.Helper()
	provider, err := ParseProxyProvider(name, mapping, nil)
	require.NoError(t, err)
	closeAfterTest(t, provider)
	return provider
}

func closeAfterTest(t *testing.T, provider P.ProxyProvider) {
	t.Helper()
	closer, ok := provider.(io.Closer)
	require.True(t, ok)
	t.Cleanup(func() { _ = closer.Close() })
}

func parseTestContent(t *testing.T, option ProxiesParserOption, content string) ([]C.Proxy, error) {
	t.Helper()
	parser, err := NewProxiesParser(option)
	require.NoError(t, err)
	return parser([]byte(content))
}

func proxyNames(proxies []C.Proxy) []string {
	names := make([]string, 0, len(proxies))
	for _, proxy := range proxies {
		names = append(names, proxy.Name())
	}
	return names
}

// skipLogs returns what was logged about the content of the provider name.
func skipLogs(name string) []string {
	prefix := "[Provider] " + name + ": "
	messages := []string{}
	for _, entry := range log.Recent() {
		if message, ok := strings.CutPrefix(entry.Message, prefix); ok {
			messages = append(messages, message)
		}
	}
	return messages
}

// apiFields returns what the API reports about provider.
func apiFields(t *testing.T, provider P.ProxyProvider) map[string]any {
	t.Helper()
	data, err := json.Marshal(provider)
	require.NoError(t, err)
	fields := map[string]any{}
	require.NoError(t, json.Unmarshal(data, &fields))
	return fields
}

func TestSkipInvalid(t *testing.T) {
	const content = `proxies:
  - {name: JP-1, type: reject}
  - {name: JP-naive, type: naive}
  - {name: US-1, type: reject}
  - {name: US-broken}
`

	t.Run("off by default", func(t *testing.T) {
		name := testProviderName(t)
		proxies, err := parseTestContent(t, ProxiesParserOption{ProviderName: name}, content)
		require.ErrorContains(t, err, "[JP-naive]")
		require.Empty(t, proxies)
		require.Empty(t, skipLogs(name))
	})

	t.Run("keeps the usable proxies", func(t *testing.T) {
		name := testProviderName(t)
		// JP-naive matches two filters and is still reported once
		option := ProxiesParserOption{ProviderName: name, Filter: "JP`naive`US", SkipInvalid: true}
		proxies, err := parseTestContent(t, option, content)
		require.NoError(t, err)
		require.Equal(t, []string{"JP-1", "US-1"}, proxyNames(proxies))
		require.Equal(t, []string{
			"2 proxies loaded, 2 skipped",
			"skipped proxy 1 [JP-naive] type naive error: unsupport proxy type: naive",
			"skipped proxy 3 [US-broken] error: missing type",
		}, skipLogs(name))
	})

	t.Run("fails without a usable proxy", func(t *testing.T) {
		name := testProviderName(t)
		option := ProxiesParserOption{ProviderName: name, Filter: "naive|broken", SkipInvalid: true}
		proxies, err := parseTestContent(t, option, content)
		require.EqualError(t, err, "all 2 selected proxies are invalid, the first one: proxy 1 [JP-naive] type naive error: unsupport proxy type: naive")
		require.Empty(t, proxies)
		require.Contains(t, skipLogs(name), "0 proxies loaded, 2 skipped")
	})

	t.Run("invalid proxy does not reserve its name", func(t *testing.T) {
		option := ProxiesParserOption{ProviderName: testProviderName(t), SkipInvalid: true}
		proxies, err := parseTestContent(t, option, "proxies:\n  - {name: same, type: naive}\n  - {name: same, type: reject}\n")
		require.NoError(t, err)
		require.Equal(t, []string{"same"}, proxyNames(proxies))
		require.Equal(t, C.Reject, proxies[0].Type())
	})

	t.Run("failed override", func(t *testing.T) {
		option := ProxiesParserOption{
			ProviderName: testProviderName(t),
			Override:     overrideSchema{OverrideExpr: mustOverrideExprs(t, `.number = (.name | tonumber)`)},
			SkipInvalid:  true,
		}
		proxies, err := parseTestContent(t, option, "proxies:\n  - {name: JP, type: reject}\n  - {name: \"1\", type: reject}\n")
		require.NoError(t, err)
		require.Equal(t, []string{"1"}, proxyNames(proxies))
	})

	t.Run("limits the details", func(t *testing.T) {
		name := testProviderName(t)
		var b strings.Builder
		b.WriteString("proxies:\n  - {name: usable, type: reject}\n")
		const invalid = maxSkipDetails + 5
		for i := range invalid {
			fmt.Fprintf(&b, "  - {name: naive-%d, type: naive}\n", i)
		}
		_, err := parseTestContent(t, ProxiesParserOption{ProviderName: name, SkipInvalid: true}, b.String())
		require.NoError(t, err)
		logs := skipLogs(name)
		require.Len(t, logs, 1+maxSkipDetails)
		require.Equal(t, fmt.Sprintf("1 proxies loaded, %d skipped", invalid), logs[0])
	})

	t.Run("configuration key", func(t *testing.T) {
		mapping := func() map[string]any {
			return map[string]any{
				"type": "inline",
				"payload": []any{
					map[string]any{"name": "usable", "type": "reject"},
					map[string]any{"name": "broken", "type": "naive"},
				},
			}
		}
		name := testProviderName(t)
		_, err := ParseProxyProvider(name, mapping(), nil)
		require.ErrorContains(t, err, "[broken]")

		enabled := mapping()
		enabled["skip-invalid"] = true
		provider := mustParseProvider(t, name, enabled)
		require.Equal(t, []string{"usable"}, proxyNames(provider.Proxies()))
	})
}

func TestInvalidProxyErrorNamesProxy(t *testing.T) {
	const hint = " (set skip-invalid: true to ignore invalid proxies)"
	prefix := "renamed "
	for _, tt := range []struct {
		name     string
		content  string
		override overrideSchema
		want     string
	}{
		{
			name:    "unknown type",
			content: "proxies:\n  - {name: JP-1, type: reject}\n  - {name: JP-naive, type: naive}\n",
			want:    "proxy 1 [JP-naive] type naive error: unsupport proxy type: naive" + hint,
		},
		{
			name:    "missing type",
			content: "proxies:\n  - {name: JP-1}\n",
			want:    "proxy 0 [JP-1] error: missing type" + hint,
		},
		{
			// The user looks for the proxy in the subscription, where it still
			// has its original name.
			name:     "renamed proxy",
			content:  "proxies:\n  - {name: JP-naive, type: naive}\n",
			override: overrideSchema{AdditionalPrefix: &prefix},
			want:     "proxy 0 [JP-naive] type naive error: unsupport proxy type: naive" + hint,
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			option := ProxiesParserOption{ProviderName: testProviderName(t), Override: tt.override}
			_, err := parseTestContent(t, option, tt.content)
			require.EqualError(t, err, tt.want)
		})
	}

	t.Run("failed override", func(t *testing.T) {
		option := ProxiesParserOption{
			ProviderName: testProviderName(t),
			Override:     overrideSchema{OverrideExpr: mustOverrideExprs(t, `.number = (.name | tonumber)`)},
		}
		_, err := parseTestContent(t, option, "proxies:\n  - {name: JP, type: reject}\n")
		require.ErrorContains(t, err, "proxy 0 [JP] type reject override error: override-expr[0]")
		require.ErrorContains(t, err, hint)
	})
}

// An override renames the proxy in place, so a second filter used to select it
// again under the new name and rename it twice.
func TestFiltersUseEachProxyOnce(t *testing.T) {
	prefix := "airport "
	option := ProxiesParserOption{
		ProviderName: testProviderName(t),
		Filter:       "US`JP`01",
		Override:     overrideSchema{AdditionalPrefix: &prefix},
	}
	proxies, err := parseTestContent(t, option, "proxies:\n  - {name: JP 01, type: reject}\n  - {name: US 01, type: reject}\n  - {name: HK 01, type: reject}\n")
	require.NoError(t, err)
	require.Equal(t, []string{"airport US 01", "airport JP 01", "airport HK 01"}, proxyNames(proxies))
}

func TestSkippedLinksAreLoggedWithoutSecrets(t *testing.T) {
	t.Run("some usable", func(t *testing.T) {
		name := testProviderName(t)
		proxies, err := parseTestContent(t, ProxiesParserOption{ProviderName: name}, strings.Join([]string{
			"socks5://user:secret-password@127.0.0.1:1080#usable",
			"snell://secret-password@127.0.0.1:443#unsupported",
			"secret-password",
		}, "\n"))
		require.NoError(t, err)
		require.Equal(t, []string{"usable"}, proxyNames(proxies))
		// The exact messages also show that no part of a link was logged.
		require.Equal(t, []string{
			"1 proxies loaded, 2 skipped",
			"skipped line 2 (snell): unsupported link scheme",
			"skipped line 3: missing link scheme",
		}, skipLogs(name))
	})

	t.Run("none usable", func(t *testing.T) {
		name := testProviderName(t)
		_, err := parseTestContent(t, ProxiesParserOption{ProviderName: name}, "snell://secret-password@127.0.0.1:443#unsupported")
		require.ErrorContains(t, err, "format invalid")
		require.NotContains(t, err.Error(), "secret-password")
		require.Equal(t, []string{
			"0 proxies loaded, 1 skipped",
			"skipped line 1 (snell): unsupported link scheme",
		}, skipLogs(name))
	})

	t.Run("text between links", func(t *testing.T) {
		name := testProviderName(t)
		_, err := parseTestContent(t, ProxiesParserOption{ProviderName: name}, "socks5://127.0.0.1:1080#usable\nexpires tomorrow")
		require.NoError(t, err)
		require.Equal(t, []string{
			"1 proxies loaded, 1 skipped",
			"skipped line 2: missing link scheme",
		}, skipLogs(name))
	})

	// The lines of a broken YAML document are not links that were skipped.
	t.Run("YAML syntax error", func(t *testing.T) {
		name := testProviderName(t)
		_, err := parseTestContent(t, ProxiesParserOption{ProviderName: name}, strings.Join([]string{
			"test-url: http://127.0.0.1/check",
			"proxies:",
			"  - {name: JP-1, type: reject}",
			"  - {name: US-1, type: reject",
		}, "\n"))
		require.ErrorContains(t, err, "yaml: ")
		require.Empty(t, skipLogs(name))
	})

	t.Run("YAML type error", func(t *testing.T) {
		name := testProviderName(t)
		_, err := parseTestContent(t, ProxiesParserOption{ProviderName: name}, "proxies: text")
		require.ErrorContains(t, err, "line 1: cannot unmarshal !!str `text`")
		require.Empty(t, skipLogs(name))
	})
}

// Links are not valid YAML either, and the YAML error quotes short values, keys
// and anchors in full.
func TestUnusableLinksErrorOmitsContent(t *testing.T) {
	for _, tt := range []struct {
		name    string
		content string
	}{
		{name: "short link", content: "snell://pw"},
		{name: "base64", content: base64.StdEncoding.EncodeToString([]byte("snell://secret-password@127.0.0.1:443"))},
		{name: "repeated key", content: "snell://secret-password: 1\nsnell://secret-password: 1"},
		{name: "anchor", content: "*secret-password\nsnell://secret-password@127.0.0.1:443"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			_, err := parseTestContent(t, ProxiesParserOption{ProviderName: testProviderName(t)}, tt.content)
			require.EqualError(t, err, "convert v2ray subscribe error: format invalid")
		})
	}
}

// A link can be converted and still be rejected by the outbound, whose error may
// repeat a value of the link.
func TestInvalidLinksAreReportedWithoutSecrets(t *testing.T) {
	const (
		secret = "secret-encryption-value"
		usable = "socks5://user:socks-password@127.0.0.1:1080#usable"
		broken = "vless://11111111-1111-1111-1111-111111111111@127.0.0.1:443?encryption=" + secret + "#broken"
		hint   = " (set skip-invalid: true to ignore invalid proxies)"
	)

	t.Run("skipped", func(t *testing.T) {
		name := testProviderName(t)
		proxies, err := parseTestContent(t, ProxiesParserOption{ProviderName: name, SkipInvalid: true}, usable+"\n"+broken)
		require.NoError(t, err)
		require.Equal(t, []string{"usable"}, proxyNames(proxies))
		// The exact messages also show that the value was not logged.
		require.Equal(t, []string{
			"1 proxies loaded, 1 skipped",
			"skipped proxy 1 [broken] type vless error: invalid options",
		}, skipLogs(name))
	})

	t.Run("rejected", func(t *testing.T) {
		option := ProxiesParserOption{ProviderName: testProviderName(t)}
		_, err := parseTestContent(t, option, usable+"\n"+broken)
		require.EqualError(t, err, "proxy 1 [broken] type vless error: invalid options"+hint)
	})

	t.Run("all invalid", func(t *testing.T) {
		name := testProviderName(t)
		_, err := parseTestContent(t, ProxiesParserOption{ProviderName: name, SkipInvalid: true}, broken)
		require.EqualError(t, err, "all 1 selected proxies are invalid, the first one: proxy 0 [broken] type vless error: invalid options")
		require.NotContains(t, strings.Join(skipLogs(name), "\n"), secret)
	})

	t.Run("failed override", func(t *testing.T) {
		option := ProxiesParserOption{
			ProviderName: testProviderName(t),
			// The value is gone from the mapping when the error is reported.
			Override: overrideSchema{OverrideExpr: mustOverrideExprs(t, `.name = .encryption`, `.encryption = "none"`, `.number = (.name | tonumber)`)},
		}
		_, err := parseTestContent(t, option, broken)
		require.EqualError(t, err, "proxy 0 [broken] type vless override error: invalid options"+hint)
	})

	t.Run("harmless error is kept", func(t *testing.T) {
		option := ProxiesParserOption{
			ProviderName: testProviderName(t),
			Override:     overrideSchema{OverrideExpr: mustOverrideExprs(t, `.number = (.name | tonumber)`)},
		}
		_, err := parseTestContent(t, option, usable)
		require.ErrorContains(t, err, `cannot convert "usable" to number`)
	})
}

func TestProxyProviderReportsLastError(t *testing.T) {
	useTempHome(t)
	var valid atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if valid.Load() {
			_, _ = io.WriteString(w, "proxies:\n  - {name: JP-1, type: reject}\n")
			return
		}
		_, _ = io.WriteString(w, "proxies:\n  - {name: JP-naive, type: naive}\n")
	}))
	t.Cleanup(server.Close)

	provider := mustParseProvider(t, testProviderName(t), map[string]any{"type": "http", "url": server.URL})
	require.NotContains(t, apiFields(t, provider), "lastError")

	err := provider.Initial()
	require.ErrorContains(t, err, "[JP-naive]")
	require.Equal(t, err.Error(), apiFields(t, provider)["lastError"])

	valid.Store(true)
	require.NoError(t, provider.Update())
	require.NotContains(t, apiFields(t, provider), "lastError")
}

// The API reads the subscription info while a background update replaces it. The
// race detector reports unprotected access.
func TestSubscriptionInfoIsReplacedWhileRead(t *testing.T) {
	useTempHome(t)
	var requests atomic.Int64
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		n := requests.Add(1)
		w.Header().Set("subscription-userinfo", fmt.Sprintf("upload=%d; download=2; total=3; expire=4", n))
		_, _ = fmt.Fprintf(w, "# %d\nproxies:\n  - {name: JP-1, type: reject}\n", n)
	}))
	t.Cleanup(server.Close)

	provider := mustParseProvider(t, testProviderName(t), map[string]any{"type": "http", "url": server.URL})
	require.NoError(t, provider.Initial())

	done := make(chan struct{})
	var reader sync.WaitGroup
	reader.Go(func() {
		for {
			select {
			case <-done:
				return
			default:
			}
			if _, err := json.Marshal(provider); err != nil {
				t.Errorf("marshal provider: %v", err)
				return
			}
		}
	})
	for range 10 {
		if err := provider.Update(); err != nil {
			t.Errorf("update provider: %v", err)
			break
		}
	}
	close(done)
	reader.Wait()

	require.Equal(t, map[string]any{
		"Upload":   float64(requests.Load()),
		"Download": float64(2),
		"Total":    float64(3),
		"Expire":   float64(4),
	}, apiFields(t, provider)["subscriptionInfo"])
}

func TestNewProxiesParserMultiFilterAppliesOverrideOnce(t *testing.T) {
	prefix := "US-"
	parser, err := NewProxiesParser(ProxiesParserOption{
		ProviderName: "provider",
		Filter:       "HK`US",
		Override:     overrideSchema{AdditionalPrefix: &prefix},
	})
	require.NoError(t, err)

	proxies, err := parser([]byte(`
proxies:
  - {name: HK-01, type: direct}
  - {name: JP-01, type: direct}
`))
	require.NoError(t, err)
	require.Len(t, proxies, 1)
	require.Equal(t, "US-HK-01", proxies[0].Name())
}

func TestNewProxiesParserDeduplicatesRenamedProxies(t *testing.T) {
	parser, err := NewProxiesParser(ProxiesParserOption{
		ProviderName: "provider",
		Override: overrideSchema{
			ProxyName: []overrideProxyNameSchema{{
				Pattern: regexp2.MustCompile("HK|JP", regexp2.None),
				Target:  "node",
			}},
		},
	})
	require.NoError(t, err)

	proxies, err := parser([]byte(`
proxies:
  - {name: HK-01, type: direct}
  - {name: JP-01, type: direct}
`))
	require.NoError(t, err)
	require.Len(t, proxies, 1)
	require.Equal(t, "node-01", proxies[0].Name())
}

func TestNewProxiesParserMultiFilterOrder(t *testing.T) {
	parser, err := NewProxiesParser(ProxiesParserOption{ProviderName: "provider", Filter: "US`HK"})
	require.NoError(t, err)

	proxies, err := parser([]byte(`
proxies:
  - {name: JP-01, type: direct}
  - {name: HK-01, type: direct}
  - {name: US-01, type: direct}
`))
	require.NoError(t, err)
	names := make([]string, 0, len(proxies))
	for _, proxy := range proxies {
		names = append(names, proxy.Name())
	}
	require.Equal(t, []string{"US-01", "HK-01"}, names)
}

func TestInlineProviderMarshalJSONConcurrentUpdate(t *testing.T) {
	parser, err := NewProxiesParser(ProxiesParserOption{ProviderName: "inline"})
	require.NoError(t, err)
	hc := NewHealthCheck(nil, "", 0, 0, true, nil)
	inlineProvider, err := NewInlineProvider("inline", []map[string]any{{"name": "node", "type": "direct"}}, parser, hc)
	require.NoError(t, err)
	defer inlineProvider.Close()

	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		for i := 0; i < 100; i++ {
			if err := inlineProvider.Update(); err != nil {
				t.Errorf("update: %v", err)
				return
			}
		}
	}()
	go func() {
		defer wg.Done()
		for i := 0; i < 100; i++ {
			if _, err := inlineProvider.MarshalJSON(); err != nil {
				t.Errorf("marshal: %v", err)
				return
			}
		}
	}()
	wg.Wait()
}

func TestProxySetProviderMarshalJSONConcurrentSubscriptionInfo(t *testing.T) {
	parser, err := NewProxiesParser(ProxiesParserOption{ProviderName: "subscription"})
	require.NoError(t, err)
	path := filepath.Join(t.TempDir(), "proxies.yaml")
	require.NoError(t, os.WriteFile(path, []byte("proxies:\n  - {name: node, type: direct}\n"), 0o600))
	hc := NewHealthCheck(nil, "", 0, 0, true, nil)
	proxySetProvider, err := NewProxySetProvider("subscription", time.Hour, nil, parser, resource.NewFileVehicle(path), hc)
	require.NoError(t, err)
	defer proxySetProvider.Close()

	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		for i := 0; i < 100; i++ {
			proxySetProvider.subscriptionInfo.Store(NewSubscriptionInfo("upload=1; total=2"))
		}
	}()
	go func() {
		defer wg.Done()
		for i := 0; i < 100; i++ {
			if _, err := proxySetProvider.MarshalJSON(); err != nil {
				t.Errorf("marshal: %v", err)
				return
			}
		}
	}()
	wg.Wait()
}

// A proxy that an override renames to a used name is a duplicate, while an
// invalid one leaves its final name to the next proxy.
func TestSkipInvalidUsesFinalNames(t *testing.T) {
	name := testProviderName(t)
	proxies, err := parseTestContent(t, ProxiesParserOption{
		ProviderName: name,
		Override: overrideSchema{ProxyName: []overrideProxyNameSchema{{
			Pattern: regexp2.MustCompile("HK|JP|US", regexp2.None),
			Target:  "node",
		}}},
		SkipInvalid: true,
	}, "proxies:\n  - {name: HK, type: naive}\n  - {name: JP, type: reject}\n  - {name: US, type: reject}\n")
	require.NoError(t, err)
	require.Equal(t, []string{"node"}, proxyNames(proxies))
	require.Equal(t, C.Reject, proxies[0].Type())
	require.Equal(t, []string{
		"1 proxies loaded, 1 skipped",
		"skipped proxy 0 [HK] type naive error: unsupport proxy type: naive",
	}, skipLogs(name))
}
