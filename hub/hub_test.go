package hub

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/Miku0139oao/aster-core/component/profile/cachefile"
	"github.com/Miku0139oao/aster-core/config"
	C "github.com/Miku0139oao/aster-core/constant"
	"github.com/Miku0139oao/aster-core/hub/executor"
	"github.com/Miku0139oao/aster-core/hub/route"
	"github.com/Miku0139oao/aster-core/log"
	"github.com/Miku0139oao/aster-core/tunnel"

	"github.com/stretchr/testify/require"
)

// eventTimeout bounds every wait for something that is expected to happen.
const eventTimeout = 15 * time.Second

const testGeneral = `mode: rule
log-level: warning
profile:
  store-selected: false
dns:
  enable: false
`

func TestMain(m *testing.M) {
	// The cache file is opened once per process and stays open, so it must not be
	// in the temporary directory of a single test.
	cacheHome, err := os.MkdirTemp("", "aster-hub-cache-")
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

// newHubTest makes the next ApplyConfig call the first one of the program and
// puts the global state back at the end of the test.
func newHubTest(t *testing.T) string {
	t.Helper()
	home := t.TempDir()
	originalHome := C.Path.HomeDir()
	C.SetHomeDir(home)
	t.Cleanup(func() { C.SetHomeDir(originalHome) })

	applied.Store(false)
	tunnel.OnSuspend()
	level, mode := log.Level(), tunnel.Mode()
	proxies, providers := tunnel.Proxies(), tunnel.Providers()
	rules, ruleProviders := tunnel.Rules(), tunnel.RuleProviders()
	t.Cleanup(func() {
		route.ReCreateServer(&route.Config{})
		tunnel.OnSuspend()
		tunnel.UpdateProxies(proxies, providers)
		tunnel.UpdateRules(rules, nil, ruleProviders)
		tunnel.SetMode(mode)
		log.SetLevel(level)
		applied.Store(false)
	})
	return home
}

func parseYAML(t *testing.T, content string) *config.Config {
	t.Helper()
	cfg, err := executor.ParseWithBytes([]byte(content))
	require.NoError(t, err)
	return cfg
}

// unusedAddress returns a local address nothing listens on.
func unusedAddress(t *testing.T) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	address := l.Addr().String()
	require.NoError(t, l.Close())
	return address
}

func getController(ctx context.Context, address, path, secret string) (*http.Response, error) {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+address+path, nil)
	if err != nil {
		return nil, err
	}
	request.Header.Set("Authorization", "Bearer "+secret)
	return http.DefaultClient.Do(request)
}

// awaitController waits until the controller accepts secret.
func awaitController(t *testing.T, address, secret string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), eventTimeout)
	defer cancel()
	retry := time.NewTicker(20 * time.Millisecond)
	defer retry.Stop()
	for {
		response, err := getController(ctx, address, "/version", secret)
		if err == nil {
			_ = response.Body.Close()
			if response.StatusCode == http.StatusOK {
				return
			}
			err = fmt.Errorf("status %s", response.Status)
		}
		select {
		case <-retry.C:
		case <-ctx.Done():
			t.Fatalf("the controller is not available: %v", err)
		}
	}
}

func TestControllerStartsBeforeProviders(t *testing.T) {
	newHubTest(t)

	entered, gate := make(chan struct{}), make(chan struct{})
	enter := sync.OnceFunc(func() { close(entered) })
	release := sync.OnceFunc(func() { close(gate) })
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		enter()
		<-gate
		_, _ = io.WriteString(w, "payload:\n  - slow.example.com\n")
	}))
	t.Cleanup(server.Close)
	t.Cleanup(release) // before Close, which waits for the requests

	address := unusedAddress(t)
	content := func(secret string) string {
		return testGeneral + fmt.Sprintf(`external-controller: %s
secret: %s
rule-providers:
  slow:
    type: http
    behavior: domain
    format: yaml
    url: %s
    interval: 3600
rules:
  - RULE-SET,slow,DIRECT
  - MATCH,DIRECT
`, address, secret, server.URL)
	}

	cfg := parseYAML(t, content("first"))
	done := make(chan error, 1)
	go func() { done <- ApplyConfig(cfg) }()
	select {
	case <-entered:
	case <-time.After(eventTimeout):
		t.Fatal("the provider was not downloaded in time")
	}
	awaitController(t, address, "first")

	// A client that connects now must not be disconnected later.
	ctx, cancel := context.WithTimeout(context.Background(), eventTimeout)
	defer cancel()
	stream, err := getController(ctx, address, "/traffic", "first")
	require.NoError(t, err)
	defer stream.Body.Close()
	lines := bufio.NewReader(stream.Body)
	_, err = lines.ReadString('\n')
	require.NoError(t, err)

	select {
	case err := <-done:
		t.Fatalf("the configuration was applied without the provider: %v", err)
	default:
	}
	release()
	select {
	case err := <-done:
		require.NoError(t, err)
	case <-time.After(eventTimeout):
		t.Fatal("the configuration was not applied in time")
	}
	require.Equal(t, 1, tunnel.RuleProviders()["slow"].Count())
	for range 2 { // the first line may have been sent before the end of the apply
		_, err = lines.ReadString('\n')
		require.NoError(t, err, "the controller must not be created a second time")
	}

	// Later configurations replace the controller.
	require.NoError(t, ApplyConfig(parseYAML(t, content("second"))))
	awaitController(t, address, "second")
	response, err := getController(ctx, address, "/version", "first")
	require.NoError(t, err)
	require.NoError(t, response.Body.Close())
	require.Equal(t, http.StatusUnauthorized, response.StatusCode)
}

func TestParseReportsParseErrors(t *testing.T) {
	newHubTest(t)
	invalid := []byte("port: [not-an-int\n")
	_, want := executor.ParseWithBytes(invalid)
	require.Error(t, want)

	err := Parse(invalid)
	var parseErr *executor.ParseError
	require.ErrorAs(t, err, &parseErr)
	require.Equal(t, want.Error(), err.Error(), "the text of the error must not change")
	require.False(t, executor.LastApply().OK)
	require.Equal(t, err.Error(), executor.LastApply().Error)
	require.Equal(t, tunnel.Suspend, tunnel.Status(), "nothing may be applied")
	require.False(t, applied.Load(), "the next configuration is still the first one")
}

func TestParseReportsApplyErrors(t *testing.T) {
	home := newHubTest(t)
	// The store cannot be opened because its path is a directory.
	require.NoError(t, os.Mkdir(filepath.Join(home, "tc-store"), 0o700))

	err := Parse([]byte(testGeneral + "traffic-control:\n  enabled: true\n  store: tc-store\n"))
	require.ErrorContains(t, err, "traffic-control")
	var parseErr *executor.ParseError
	require.NotErrorAs(t, err, &parseErr)
	require.False(t, executor.LastApply().OK)
	require.Equal(t, err.Error(), executor.LastApply().Error)
}

func TestParseOptionsAreNotPendingChanges(t *testing.T) {
	newHubTest(t)
	content := testGeneral + "secret: file\n"
	require.NoError(t, Parse([]byte(content), WithSecret("command-line"), WithExternalUI("ui")))
	require.True(t, executor.LastApply().OK)

	require.NoError(t, executor.ApplyFromBytes([]byte(content), false))
	require.Empty(t, executor.PendingControllerChanges())

	require.NoError(t, executor.ApplyFromBytes([]byte(testGeneral+"secret: changed\n"), false))
	require.Equal(t, []string{"secret"}, executor.PendingControllerChanges())
}
