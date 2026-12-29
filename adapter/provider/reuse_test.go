package provider

import (
	"errors"
	"fmt"
	"io"
	"maps"
	"math/rand"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Miku0139oao/aster-core/adapter"
	"github.com/Miku0139oao/aster-core/common/structure"
	"github.com/Miku0139oao/aster-core/common/utils"
	"github.com/Miku0139oao/aster-core/component/age"
	"github.com/Miku0139oao/aster-core/component/ca"
	"github.com/Miku0139oao/aster-core/component/dialer"
	"github.com/Miku0139oao/aster-core/component/resolver"
	"github.com/Miku0139oao/aster-core/component/resource"
	C "github.com/Miku0139oao/aster-core/constant"
	P "github.com/Miku0139oao/aster-core/constant/provider"
	"github.com/Miku0139oao/aster-core/log"
	"github.com/Miku0139oao/aster-core/tunnel/statistic"

	"github.com/stretchr/testify/require"
)

// resetReuseRegistry isolates a test from the providers of other tests.
func resetReuseRegistry(t *testing.T) {
	t.Helper()
	RetainReusableProxyProviders(nil)
	t.Cleanup(func() { RetainReusableProxyProviders(nil) })
}

// inlineMapping describes a provider whose proxies reject connections, so their
// health checks end without network access.
func inlineMapping(nodes ...string) map[string]any {
	payload := make([]any, 0, len(nodes))
	for _, node := range nodes {
		payload = append(payload, map[string]any{"name": node, "type": "reject"})
	}
	return map[string]any{"type": "inline", "payload": payload}
}

func healthCheckOf(t *testing.T, provider P.ProxyProvider) *HealthCheck {
	t.Helper()
	switch provider := provider.(type) {
	case *ProxySetProvider:
		return provider.healthCheck
	case *InlineProvider:
		return provider.healthCheck
	default:
		t.Fatalf("unexpected provider %T", provider)
		return nil
	}
}

// tasksInEffect describes what hc checks for the groups. Tasks that were only
// registered are not part of it.
func tasksInEffect(hc *HealthCheck) []string {
	hc.mu.Lock()
	defer hc.mu.Unlock()
	tasks := []string{"interval " + hc.interval.String()}
	for url, option := range hc.extra {
		tasks = append(tasks, fmt.Sprintf("%s status %s filters %q", url, option.expectedStatus, slices.Sorted(maps.Keys(option.filters))))
	}
	slices.Sort(tasks)
	return tasks
}

// testConnection is an open connection through a proxy of a provider.
type testConnection struct {
	statistic.Tracker
	info   *statistic.TrackerInfo
	chain  C.Chain
	closed atomic.Int32
}

func (c *testConnection) ID() string                   { return c.info.UUID.String() }
func (c *testConnection) Info() *statistic.TrackerInfo { return c.info }
func (c *testConnection) ProviderChains() C.Chain      { return c.chain }

func (c *testConnection) Close() error {
	c.closed.Add(1)
	return nil
}

func openTestConnection(t *testing.T, providerName string) *testConnection {
	t.Helper()
	connection := &testConnection{
		info:  &statistic.TrackerInfo{UUID: utils.NewUUIDV4()},
		chain: C.Chain{providerName},
	}
	statistic.DefaultManager.Join(connection)
	t.Cleanup(func() { statistic.DefaultManager.Leave(connection) })
	return connection
}

func TestProxyProviderReuse(t *testing.T) {
	t.Run("keeps the running provider", testReuseKeepsRunningProvider)
	t.Run("does not load again", testReuseDoesNotLoadAgain)
	t.Run("retries a download that never succeeded", testReuseRetriesDownload)
	t.Run("leaves retries to the pull loop", testReuseLeavesRetriesToPullLoop)
	t.Run("reports unused keys every time", testReuseReportsUnusedKeys)
	t.Run("not after close", testNoReuseAfterClose)
	t.Run("only while retained", testReuseOnlyWhileRetained)
	t.Run("evicts the least recently used", testReuseEvictsLeastRecentlyUsed)
}

func testReuseKeepsRunningProvider(t *testing.T) {
	resetReuseRegistry(t)
	home := useTempHome(t)
	require.NoError(t, os.WriteFile(filepath.Join(home, "nodes.yaml"), []byte("proxies:\n  - {name: JP-1, type: reject}\n"), 0o600))
	name := testProviderName(t)
	mapping := func() map[string]any {
		return map[string]any{
			"type": "file",
			"path": "nodes.yaml",
			"override": map[string]any{
				"udp":        true,
				"proxy-name": []any{map[string]any{"pattern": "JP", "target": "Japan"}},
			},
		}
	}

	first := mustParseProvider(t, name, mapping())
	require.NoError(t, first.Initial())
	require.Equal(t, []string{"Japan-1"}, proxyNames(first.Proxies()))
	proxy, version := first.Proxies()[0], first.Version()
	connection := openTestConnection(t, name)

	second := mustParseProvider(t, name, mapping())
	require.Same(t, first, second)
	require.NoError(t, second.Initial())
	require.Zero(t, connection.closed.Load(), "an unchanged provider must keep its connections")
	require.Same(t, proxy, second.Proxies()[0])
	require.Equal(t, version, second.Version())

	changed := mapping()
	changed["exclude-filter"] = "expired"
	third := mustParseProvider(t, name, changed)
	require.NotSame(t, first, third)
	require.NoError(t, third.Initial())
	require.EqualValues(t, 1, connection.closed.Load(), "a changed provider closes the connections of the previous one")
}

func testReuseDoesNotLoadAgain(t *testing.T) {
	resetReuseRegistry(t)
	useTempHome(t)
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests.Add(1)
		_, _ = io.WriteString(w, "proxies:\n  - {name: JP-1, type: reject}\n")
	}))
	t.Cleanup(server.Close)
	name := testProviderName(t)
	mapping := func() map[string]any {
		return map[string]any{"type": "http", "url": server.URL, "interval": 3600}
	}

	first, ok := mustParseProvider(t, name, mapping()).(*ProxySetProvider)
	require.True(t, ok)
	require.NoError(t, first.Initial())
	updatedAt := first.UpdatedAt()
	// Loading the file takes over its modification time.
	old := time.Now().Add(-48 * time.Hour)
	require.NoError(t, os.Chtimes(first.Vehicle().Path(), old, old))

	second := mustParseProvider(t, name, mapping())
	require.Same(t, first, second)
	require.NoError(t, second.Initial())
	require.Equal(t, updatedAt, first.UpdatedAt())
	require.EqualValues(t, 1, requests.Load())
}

// newRecoveringServer serves an invalid subscription until recovered is set.
func newRecoveringServer(t *testing.T) (url string, requests *atomic.Int32, recovered *atomic.Bool) {
	t.Helper()
	requests, recovered = new(atomic.Int32), new(atomic.Bool)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests.Add(1)
		if recovered.Load() {
			_, _ = io.WriteString(w, "proxies:\n  - {name: JP-1, type: reject}\n")
			return
		}
		_, _ = io.WriteString(w, "maintenance")
	}))
	t.Cleanup(server.Close)
	return server.URL, requests, recovered
}

func testReuseRetriesDownload(t *testing.T) {
	resetReuseRegistry(t)
	useTempHome(t)
	url, requests, recovered := newRecoveringServer(t)
	name := testProviderName(t)
	mapping := map[string]any{"type": "http", "url": url}

	provider := mustParseProvider(t, name, mapping)
	require.Error(t, provider.Initial())
	require.Zero(t, provider.Count())
	require.Same(t, provider, mustParseProvider(t, name, mapping))
	require.Error(t, provider.Initial(), "a failed retry has to be reported")
	require.EqualValues(t, 2, requests.Load())

	recovered.Store(true)
	require.Same(t, provider, mustParseProvider(t, name, mapping))
	require.NoError(t, provider.Initial())
	require.Equal(t, 1, provider.Count())
	require.EqualValues(t, 3, requests.Load())

	require.NoError(t, provider.Initial())
	require.EqualValues(t, 3, requests.Load(), "a loaded provider must not be downloaded again")
}

func testReuseLeavesRetriesToPullLoop(t *testing.T) {
	resetReuseRegistry(t)
	useTempHome(t)
	url, requests, _ := newRecoveringServer(t)
	provider := mustParseProvider(t, testProviderName(t), map[string]any{"type": "http", "url": url, "interval": 3600})
	require.Error(t, provider.Initial())
	require.NoError(t, provider.Initial())
	require.EqualValues(t, 1, requests.Load())
}

func testReuseReportsUnusedKeys(t *testing.T) {
	resetReuseRegistry(t)
	name := testProviderName(t)
	mapping := inlineMapping("JP-1")
	mapping["intervall"] = 300
	var providers []P.ProxyProvider
	for range 2 {
		reported := 0
		provider, err := ParseProxyProvider(name, mapping, nil, WithUnusedKeyReporter(func(string, string, []string) { reported++ }))
		require.NoError(t, err)
		closeAfterTest(t, provider)
		require.Equal(t, 1, reported)
		providers = append(providers, provider)
	}
	require.Same(t, providers[0], providers[1])
}

func testNoReuseAfterClose(t *testing.T) {
	resetReuseRegistry(t)
	useTempHome(t)
	for _, providerType := range []string{"inline", "file"} {
		name := testProviderName(t)
		mapping := inlineMapping("JP-1")
		mapping["type"] = providerType
		mapping["path"] = "nodes.yaml"
		first := mustParseProvider(t, name, mapping)
		require.Same(t, first, mustParseProvider(t, name, mapping))
		closer, ok := first.(io.Closer)
		require.True(t, ok)
		require.NoError(t, closer.Close())
		require.NotSame(t, first, mustParseProvider(t, name, mapping), "a closed %s provider was reused", providerType)
	}
}

func testReuseOnlyWhileRetained(t *testing.T) {
	resetReuseRegistry(t)
	keptName, droppedName := testProviderName(t), testProviderName(t)
	mapping := inlineMapping("JP-1")
	kept := mustParseProvider(t, keptName, mapping)
	dropped := mustParseProvider(t, droppedName, mapping)
	require.NotSame(t, kept, dropped, "providers with different names must not be shared")
	require.Same(t, dropped, mustParseProvider(t, droppedName, mapping))

	RetainReusableProxyProviders(map[string]P.ProxyProvider{keptName: kept})
	require.Same(t, kept, mustParseProvider(t, keptName, mapping))
	require.NotSame(t, dropped, mustParseProvider(t, droppedName, mapping))
}

func testReuseEvictsLeastRecentlyUsed(t *testing.T) {
	resetReuseRegistry(t)
	name := testProviderName(t)
	parse := func(i int) P.ProxyProvider {
		t.Helper()
		return mustParseProvider(t, name, inlineMapping(fmt.Sprintf("node-%d", i)))
	}
	providers := make([]P.ProxyProvider, maxReusableProxyProviders)
	for i := range providers {
		providers[i] = parse(i)
	}
	require.Same(t, providers[0], parse(0))
	parse(maxReusableProxyProviders) // takes the place of the second one
	require.Same(t, providers[0], parse(0))
	require.NotSame(t, providers[1], parse(1))
}

func TestCanonicalValue(t *testing.T) {
	distinct := []any{
		nil, "", "0", "<nil>", 0, int64(0), 0.0, false,
		[]any{},
		[]any{nil},
		[]any{""},
		[]any{"a", "b"},
		[]any{"b", "a"},
		[]any{"ab"},
		[]any{[]any{"a"}, "b"},
		[]any{[]any{"a", "b"}},
		[]string{"a", "b"},
		map[string]any{},
		map[string]any{"a": nil},
		map[string]any{"a": 1},
		map[string]any{"a": "1"},
		map[string]any{"a": 1, "b": 2},
		map[string]any{"a": 2, "b": 1},
		map[string]any{"a": map[string]any{"b": 2}},
		map[any]any{"a": 1},
	}
	seen := map[string]any{}
	for _, value := range distinct {
		encoded := canonicalValue(value)
		if previous, ok := seen[encoded]; ok {
			t.Errorf("%#v and %#v have the same encoding %q", previous, value, encoded)
		}
		seen[encoded] = value
	}

	const entries = 100
	ascending, descending := map[string]any{}, map[string]any{}
	for i := range entries {
		ascending[fmt.Sprint(i)] = []any{i}
		descending[fmt.Sprint(entries-1-i)] = []any{entries - 1 - i}
	}
	require.Equal(t, canonicalValue(ascending), canonicalValue(descending))
}

type testTunnel struct {
	C.Tunnel
	id int
}

// optionKeys returns the configuration keys of a schema in sorted order.
func optionKeys(schema reflect.Type) []string {
	keys := make([]string, 0, schema.NumField())
	for i := range schema.NumField() {
		key, _, _ := strings.Cut(schema.Field(i).Tag.Get("provider"), ",")
		keys = append(keys, key)
	}
	slices.Sort(keys)
	return keys
}

func TestProxyProviderFingerprintFields(t *testing.T) {
	useTempHome(t)
	secretKey, _, err := age.GenX25519KeyPair()
	require.NoError(t, err)

	base := func() map[string]any {
		return map[string]any{
			"type":           "http",
			"path":           "nodes.yaml",
			"url":            "http://127.0.0.1/nodes",
			"proxy":          "DIRECT",
			"interval":       3600,
			"filter":         "JP",
			"exclude-filter": "expired",
			"exclude-type":   "ss",
			"dialer-proxy":   "entry",
			"size-limit":     1024,
			"payload":        []any{map[string]any{"name": "JP-1", "type": "reject"}},
			"override": map[string]any{
				"additional-prefix": "a ",
				"proxy-name":        []any{map[string]any{"pattern": "1", "target": "one"}},
			},
			"header": map[string]any{"User-Agent": []any{"client/1"}},
			"health-check": map[string]any{
				"enable":          true,
				"url":             "http://127.0.0.1/check",
				"interval":        300,
				"timeout":         2000,
				"lazy":            true,
				"expected-status": "200",
			},
		}
	}
	changes := map[string][]any{
		"type":           {"file", "inline"},
		"path":           {"other.yaml"},
		"url":            {"http://127.0.0.1/other"},
		"proxy":          {"REJECT"},
		"interval":       {7200, 0},
		"filter":         {"JP|US", ""},
		"exclude-filter": {"expired|traffic", ""},
		"exclude-type":   {"ss|vmess", ""},
		"dialer-proxy":   {"exit", ""},
		"size-limit":     {2048, 0},
		"age-secret-key": {secretKey},
		"skip-invalid":   {true},
		"payload": {
			[]any{map[string]any{"name": "JP-2", "type": "reject"}},
			[]any{map[string]any{"name": "JP-1", "type": "reject", "interface-name": "eth0"}},
		},
		"override": {
			map[string]any{"additional-prefix": "a "},
			map[string]any{
				"additional-prefix": "a ",
				"proxy-name":        []any{map[string]any{"pattern": "[1]", "target": "one"}},
			},
		},
		"header": {
			map[string]any{"User-Agent": []any{"client/2"}},
			map[string]any{"User-Agent": []any{"client/1", "client/2"}},
		},
		"health-check": {map[string]any{"enable": false}},
	}
	healthCheckChanges := map[string]any{
		"enable":          false,
		"url":             "http://127.0.0.1/other",
		"interval":        600,
		"timeout":         1000,
		"lazy":            false,
		"expected-status": "204",
	}
	// An option without an entry here is probably missing in the fingerprint.
	require.Equal(t, optionKeys(reflect.TypeFor[proxyProviderSchema]()), slices.Sorted(maps.Keys(changes)))
	require.Equal(t, optionKeys(reflect.TypeFor[healthCheckSchema]()), slices.Sorted(maps.Keys(healthCheckChanges)))

	expectReplaced := func(t *testing.T, changed map[string]any) {
		t.Helper()
		resetReuseRegistry(t)
		name := testProviderName(t)
		original := mustParseProvider(t, name, base())
		require.NotSame(t, original, mustParseProvider(t, name, changed))
		require.Same(t, original, mustParseProvider(t, name, base()))
	}
	for key, values := range changes {
		for i, value := range values {
			t.Run(fmt.Sprintf("%s %d", key, i), func(t *testing.T) {
				changed := base()
				changed[key] = value
				expectReplaced(t, changed)
			})
		}
	}
	for key, value := range healthCheckChanges {
		t.Run("health-check "+key, func(t *testing.T) {
			changed := base()
			healthCheck, ok := changed["health-check"].(map[string]any)
			require.True(t, ok)
			healthCheck[key] = value
			expectReplaced(t, changed)
		})
	}

	for _, tt := range []struct {
		name   string
		change func(t *testing.T)
	}{
		{"certificates", func(*testing.T) { ca.ResetCertificate() }},
		{"interface-name", func(t *testing.T) {
			previous := dialer.DefaultInterface.Load()
			dialer.DefaultInterface.Store(previous + "changed")
			t.Cleanup(func() { dialer.DefaultInterface.Store(previous) })
		}},
		{"routing-mark", func(t *testing.T) {
			previous := dialer.DefaultRoutingMark.Load()
			dialer.DefaultRoutingMark.Store(previous + 1)
			t.Cleanup(func() { dialer.DefaultRoutingMark.Store(previous) })
		}},
		{"ipv6", func(t *testing.T) {
			previous := resolver.DisableIPv6()
			resolver.SetDisableIPv6(!previous)
			t.Cleanup(func() { resolver.SetDisableIPv6(previous) })
		}},
		{"unified-delay", func(t *testing.T) {
			previous := adapter.UnifiedDelay.Load()
			adapter.UnifiedDelay.Store(!previous)
			t.Cleanup(func() { adapter.UnifiedDelay.Store(previous) })
		}},
		{"home directory", func(t *testing.T) { useTempHome(t) }},
	} {
		t.Run(tt.name, func(t *testing.T) {
			resetReuseRegistry(t)
			name := testProviderName(t)
			original := mustParseProvider(t, name, base())
			require.Same(t, original, mustParseProvider(t, name, base()))
			tt.change(t)
			require.NotSame(t, original, mustParseProvider(t, name, base()))
		})
	}

	t.Run("tunnel", func(t *testing.T) {
		resetReuseRegistry(t)
		name := testProviderName(t)
		parse := func(tunnel C.Tunnel) P.ProxyProvider {
			t.Helper()
			provider, err := ParseProxyProvider(name, base(), tunnel)
			require.NoError(t, err)
			closeAfterTest(t, provider)
			return provider
		}
		original := parse(testTunnel{id: 1})
		require.NotSame(t, original, parse(testTunnel{id: 2}))
		require.Same(t, original, parse(testTunnel{id: 1}))
	})
}

func TestFailedParseKeepsHealthCheck(t *testing.T) {
	resetReuseRegistry(t)
	const (
		activeURL = "http://127.0.0.1/active"
		failedURL = "http://127.0.0.1/failed"
		nextURL   = "http://127.0.0.1/next"
	)
	name := testProviderName(t)
	parse := func() P.ProxyProvider {
		t.Helper()
		return mustParseProvider(t, name, inlineMapping("JP-1", "US-1"))
	}

	provider := parse()
	provider.RegisterHealthCheckTask(activeURL, nil, "JP", 300)
	active := map[string]P.ProxyProvider{name: provider}
	require.NoError(t, provider.Initial())
	CommitHealthCheckTasks(active)
	hc := healthCheckOf(t, provider)
	activeTasks := []string{activeURL + ` status * filters ["JP"]`, "interval 5m0s"}
	require.Equal(t, activeTasks, tasksInEffect(hc))

	// The groups of a new configuration were created, then it was rejected.
	require.Same(t, provider, parse())
	provider.RegisterHealthCheckTask(failedURL, nil, "US", 60)
	provider.RegisterHealthCheckTask(activeURL, nil, "US", 60)
	require.Equal(t, activeTasks, tasksInEffect(hc))

	// The next configuration is valid. Nothing of the rejected one is left.
	require.Same(t, provider, parse())
	provider.RegisterHealthCheckTask(nextURL, nil, "US", 120)
	require.Equal(t, activeTasks, tasksInEffect(hc))
	CommitHealthCheckTasks(active)
	require.Equal(t, []string{nextURL + ` status * filters ["US"]`, "interval 2m0s"}, tasksInEffect(hc))
}

// referenceParseProxyProvider builds a new provider every time, the way
// ParseProxyProvider did before it reused them.
func referenceParseProxyProvider(name string, mapping map[string]any, tunnel C.Tunnel) (P.ProxyProvider, error) {
	decoder := structure.NewDecoder(structure.Option{TagName: "provider", WeaklyTypedInput: true})
	schema := &proxyProviderSchema{HealthCheck: healthCheckSchema{Lazy: true}}
	if err := decoder.Decode(mapping, schema); err != nil {
		return nil, err
	}
	if schema.Interval < 0 || schema.HealthCheck.Interval < 0 || schema.HealthCheck.TestTimeout < 0 || schema.SizeLimit < 0 {
		return nil, errors.New("provider interval, health-check timeout, and size-limit cannot be negative")
	}
	expectedStatus, err := utils.NewUnsignedRanges[uint16](schema.HealthCheck.ExpectedStatus)
	if err != nil {
		return nil, err
	}
	var hcInterval uint
	if schema.HealthCheck.Enable {
		if schema.HealthCheck.Interval == 0 {
			schema.HealthCheck.Interval = 300
		}
		hcInterval = uint(schema.HealthCheck.Interval)
	}
	hc := NewHealthCheck([]C.Proxy{}, schema.HealthCheck.URL, uint(schema.HealthCheck.TestTimeout), hcInterval, schema.HealthCheck.Lazy, expectedStatus)
	parser, err := NewProxiesParser(ProxiesParserOption{
		ProviderName:  name,
		Tunnel:        tunnel,
		Filter:        schema.Filter,
		ExcludeFilter: schema.ExcludeFilter,
		ExcludeType:   schema.ExcludeType,
		DialerProxy:   schema.DialerProxy,
		Override:      schema.Override,
		AgeSecretKey:  schema.AgeSecretKey,
		SkipInvalid:   schema.SkipInvalid,
	})
	if err != nil {
		return nil, err
	}
	var vehicle P.Vehicle
	switch schema.Type {
	case "http":
		path := C.Path.GetPathByHash("proxies", schema.URL)
		if schema.Path != "" {
			path = C.Path.Resolve(schema.Path)
			if !C.Path.IsSafePath(path) {
				return nil, C.Path.ErrNotSafePath(path)
			}
		}
		vehicle = resource.NewHTTPVehicle(schema.URL, path, schema.Proxy, schema.Header, resource.DefaultHttpTimeout, schema.SizeLimit)
	case "inline":
		return NewInlineProvider(name, schema.Payload, parser, hc)
	default:
		return nil, fmt.Errorf("%w: %s", errVehicleType, schema.Type)
	}
	interval := time.Duration(uint(schema.Interval)) * time.Second
	return NewProxySetProvider(name, interval, schema.Payload, parser, vehicle, hc)
}

// randomProviderMapping returns the same content in a new mapping whenever it is
// called with the same arguments. The proxies of a testable provider can be
// health checked without network access.
func randomProviderMapping(variant int64, testable bool) map[string]any {
	rng := rand.New(rand.NewSource(variant))
	oneIn := func(n int) bool { return rng.Intn(n) == 0 }
	pick := func(values ...any) any { return values[rng.Intn(len(values))] }

	payload := []any{}
	for i := range 1 + rng.Intn(4) {
		node := map[string]any{"name": fmt.Sprintf("%s %d", pick("JP", "US", "HK"), i), "type": "reject"}
		if !testable {
			node["type"] = pick("socks5", "http")
			node["server"] = fmt.Sprintf("127.0.0.%d", 1+rng.Intn(9))
			node["port"] = 1 + rng.Intn(65535)
			node["udp"] = oneIn(2)
		}
		if i > 0 && oneIn(8) {
			node["type"] = "naive"
		}
		payload = append(payload, node)
	}

	mapping := map[string]any{"type": "inline", "payload": payload, "skip-invalid": oneIn(2)}
	if !testable && oneIn(2) {
		mapping["type"] = "http"
		mapping["url"] = pick("http://127.0.0.1/a", "http://127.0.0.1/b")
		mapping["proxy"] = pick("", "DIRECT")
		mapping["interval"] = pick(0, 3600)
		mapping["size-limit"] = pick(0, 1024)
		mapping["header"] = map[string]any{"User-Agent": []any{pick("a", "b")}}
		if oneIn(2) {
			mapping["path"] = pick("a.yaml", "b.yaml")
		}
	}
	if oneIn(2) {
		mapping["filter"] = pick("JP|US`HK", "[0-9]`JP", "US")
	}
	if oneIn(3) {
		mapping["exclude-filter"] = pick("3", "[23]`expired")
	}
	if oneIn(6) {
		mapping["exclude-type"] = pick("http", "ss|socks5")
	}
	if oneIn(3) {
		mapping["dialer-proxy"] = pick("entry", "exit")
	}
	if oneIn(2) {
		override := map[string]any{"udp": oneIn(2), "tfo": oneIn(2), "mptcp": oneIn(2)}
		if oneIn(2) {
			override["interface-name"] = pick("eth0", "wlan0")
			override["routing-mark"] = pick(1, 2)
		}
		if oneIn(2) {
			override["additional-prefix"] = pick("a ", "b ")
			override["proxy-name"] = []any{map[string]any{"pattern": pick("JP", "[A-Z]+"), "target": "node"}}
		}
		if oneIn(3) {
			override["override-expr"] = []any{pick(`.name = .name + "!"`, `.udp = true`)}
		}
		mapping["override"] = override
	}
	if !oneIn(3) {
		mapping["health-check"] = map[string]any{
			"enable":          oneIn(2),
			"url":             pick("", "http://127.0.0.1/0"),
			"interval":        pick(0, 60),
			"timeout":         pick(0, 1000),
			"lazy":            oneIn(2),
			"expected-status": pick("", "204"),
		}
	}
	return mapping
}

// registerRandomTasks does what the groups of a configuration do.
func registerRandomTasks(t *testing.T, provider P.ProxyProvider, seed int64) {
	t.Helper()
	rng := rand.New(rand.NewSource(seed))
	for range rng.Intn(4) {
		status, err := utils.NewUnsignedRanges[uint16]([]string{"", "200", "200-299/404"}[rng.Intn(3)])
		require.NoError(t, err)
		filter := []string{"", "JP", "US`HK"}[rng.Intn(3)]
		provider.RegisterHealthCheckTask(fmt.Sprintf("http://127.0.0.1/%d", rng.Intn(3)), status, filter, uint(rng.Intn(3)*300))
	}
}

func describeProvider(t *testing.T, provider P.ProxyProvider) string {
	t.Helper()
	var b strings.Builder
	fmt.Fprintf(&b, "%s %s %d\n", provider.Name(), provider.VehicleType(), provider.Count())
	if set, ok := provider.(*ProxySetProvider); ok {
		vehicle := set.Vehicle()
		fmt.Fprintf(&b, "path=%s url=%s proxy=%s\n", vehicle.Path(), vehicle.Url(), vehicle.Proxy())
	}
	for _, proxy := range provider.Proxies() {
		fmt.Fprintf(&b, "%s %s %s %+v udp=%t uot=%t\n", proxy.Name(), proxy.Type(), proxy.Addr(), proxy.ProxyInfo(), proxy.SupportUDP(), proxy.SupportUOT())
	}
	hc := healthCheckOf(t, provider)
	fmt.Fprintf(&b, "check=%s timeout=%s lazy=%t status=%s\n", hc.url, hc.timeout, hc.lazy, hc.expectedStatus)
	b.WriteString(strings.Join(tasksInEffect(hc), "\n"))
	return b.String()
}

// TestReusedProviderMatchesFresh reloads random configurations, some of which
// are rejected half way. Whether a provider is reused or not, it has to behave
// like one that was built for the configuration in effect.
func TestReusedProviderMatchesFresh(t *testing.T) {
	const (
		seed       = 1
		iterations = 2000
	)
	resetReuseRegistry(t)
	useTempHome(t)
	previousLevel := log.Level()
	log.SetLevel(log.SILENT) // skipped proxies are expected
	t.Cleanup(func() { log.SetLevel(previousLevel) })

	closeProvider := func(provider P.ProxyProvider) {
		if closer, ok := provider.(io.Closer); ok {
			_ = closer.Close()
		}
	}
	active := map[string]P.ProxyProvider{}
	t.Cleanup(func() {
		for _, provider := range active {
			closeProvider(provider)
		}
	})

	rng := rand.New(rand.NewSource(seed))
	prefix := testProviderName(t)
	variants := map[string]int64{}
	compared, reused, replaced := 0, 0, 0
	for i := range iterations {
		where := fmt.Sprintf("seed %d, iteration %d", seed, i)
		slot := rng.Intn(6)
		name := fmt.Sprintf("%s-%d", prefix, slot)
		running := slot < 2

		if rng.Intn(3) == 0 {
			before := ""
			if provider := active[name]; provider != nil {
				before = describeProvider(t, provider)
			}
			variant := variants[name]
			if rng.Intn(2) == 0 {
				variant = rng.Int63n(30)
			}
			taskSeed := rng.Int63()
			if provider, err := ParseProxyProvider(name, randomProviderMapping(variant, running), nil); err == nil {
				registerRandomTasks(t, provider, taskSeed)
			}
			if provider := active[name]; provider != nil {
				require.Equal(t, before, describeProvider(t, provider), "a rejected configuration had an effect, %s", where)
			}
		}

		if rng.Intn(2) == 0 {
			variants[name] = rng.Int63n(30)
		}
		variant, taskSeed := variants[name], rng.Int63()
		provider, err := ParseProxyProvider(name, randomProviderMapping(variant, running), nil)
		reference, referenceErr := referenceParseProxyProvider(name, randomProviderMapping(variant, running), nil)
		if referenceErr != nil {
			require.EqualError(t, err, referenceErr.Error(), where)
			continue
		}
		require.NoError(t, err, where)

		for _, p := range []P.ProxyProvider{provider, reference} {
			registerRandomTasks(t, p, taskSeed)
			if running {
				require.NoError(t, p.Initial(), where)
			}
			CommitHealthCheckTasks(map[string]P.ProxyProvider{name: p})
		}
		require.Equal(t, describeProvider(t, reference), describeProvider(t, provider), where)
		compared++
		closeProvider(reference)

		if previous := active[name]; previous == provider {
			reused++
		} else if previous != nil {
			replaced++
			closeProvider(previous)
		}
		active[name] = provider
		RetainReusableProxyProviders(active)
	}

	require.GreaterOrEqual(t, compared, 1000)
	require.Greater(t, reused, 300)
	require.Greater(t, replaced, 300)
}
