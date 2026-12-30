package executor

import (
	"archive/zip"
	"bytes"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	N "github.com/Miku0139oao/aster-core/common/net"
	"github.com/Miku0139oao/aster-core/component/ca"
	"github.com/Miku0139oao/aster-core/component/updater"
	"github.com/Miku0139oao/aster-core/config"
	C "github.com/Miku0139oao/aster-core/constant"
	"github.com/Miku0139oao/aster-core/listener"
	"github.com/Miku0139oao/aster-core/log"
	"github.com/Miku0139oao/aster-core/tunnel"

	"github.com/stretchr/testify/require"
)

// eventTimeout bounds every wait for something that is expected to happen.
const eventTimeout = 10 * time.Second

// testGeneral starts every configuration of these tests. It needs no DNS, no
// geo files and no state of an earlier run.
const testGeneral = `mode: rule
log-level: warning
profile:
  store-selected: false
dns:
  enable: false
`

const matchDirect = `rules:
  - MATCH,DIRECT
`

// suspendTunnel makes the next apply a first start, and leaves the tunnel
// suspended for the tests that follow.
func suspendTunnel(t *testing.T) {
	t.Helper()
	tunnel.OnSuspend()
	t.Cleanup(tunnel.OnSuspend)
}

// newApplyTest prepares an empty home directory and puts the global state that
// applying a configuration changes back at the end of the test.
func newApplyTest(t *testing.T) string {
	t.Helper()
	home := t.TempDir()
	originalHome := C.Path.HomeDir()
	C.SetHomeDir(home)
	t.Cleanup(func() { C.SetHomeDir(originalHome) })
	suspendTunnel(t)

	general := GetGeneral()
	proxies, providers := tunnel.Proxies(), tunnel.Providers()
	rules, ruleProviders := tunnel.Rules(), tunnel.RuleProviders()
	uiUpdater := updater.DefaultUiUpdater
	applyResult := lastApply.Load()
	controllerMu.Lock()
	baseline, pending := controllerBaseline, controllerPending
	controllerMu.Unlock()
	t.Cleanup(func() {
		tunnel.OnSuspend()
		tunnel.UpdateProxies(proxies, providers)
		tunnel.UpdateRules(rules, nil, ruleProviders)
		updateGeneral(general, false)
		log.SetLevel(general.LogLevel)
		updater.SetGeoAutoUpdate(general.GeoAutoUpdate)
		updater.SetGeoUpdateInterval(general.GeoUpdateInterval)
		updater.DefaultUiUpdater = uiUpdater
		lastApply.Store(applyResult)
		controllerMu.Lock()
		controllerBaseline, controllerPending = baseline, pending
		controllerMu.Unlock()
	})
	return home
}

func parseYAML(t *testing.T, content string) *config.Config {
	t.Helper()
	cfg, err := ParseWithBytes([]byte(content))
	require.NoError(t, err)
	return cfg
}

func applyYAML(t *testing.T, content string) {
	t.Helper()
	require.NoError(t, ApplyConfig(parseYAML(t, content), false))
}

func applyInBackground(cfg *config.Config) <-chan error {
	done := make(chan error, 1)
	go func() { done <- ApplyConfig(cfg, false) }()
	return done
}

func awaitApply(t *testing.T, done <-chan error) error {
	t.Helper()
	select {
	case err := <-done:
		return err
	case <-time.After(eventTimeout):
		t.Fatal("the configuration was not applied in time")
		return nil
	}
}

// gatedServer holds every request back until release is called.
type gatedServer struct {
	url     string
	entered chan struct{} // closed by the first request
	release func()
	hits    atomic.Int32
}

func newGatedServer(t *testing.T, body []byte) *gatedServer {
	t.Helper()
	gate := make(chan struct{})
	server := &gatedServer{entered: make(chan struct{}), release: sync.OnceFunc(func() { close(gate) })}
	enter := sync.OnceFunc(func() { close(server.entered) })
	httpServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		server.hits.Add(1)
		enter()
		<-gate
		_, _ = w.Write(body)
	}))
	t.Cleanup(httpServer.Close)
	t.Cleanup(server.release) // before Close, which waits for the requests
	server.url = httpServer.URL
	return server
}

func (s *gatedServer) awaitRequest(t *testing.T) {
	t.Helper()
	select {
	case <-s.entered:
	case <-time.After(eventTimeout):
		t.Fatal("the download was not started in time")
	}
}

// startEchoServer returns the address of a server that sends everything back.
func startEchoServer(t *testing.T) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = l.Close() })
	go func() {
		for {
			conn, err := l.Accept()
			if err != nil {
				return
			}
			go func() {
				defer conn.Close()
				_, _ = io.Copy(conn, conn)
			}()
		}
	}()
	return l.Addr().String()
}

// openInboundConn opens a connection the way an inbound listener does, so it is
// subject to the status of the tunnel.
func openInboundConn(t *testing.T, address string) net.Conn {
	t.Helper()
	metadata := &C.Metadata{NetWork: C.TCP, Type: C.HTTP}
	require.NoError(t, metadata.SetRemoteAddress(address))
	client, server := N.Pipe()
	t.Cleanup(func() { _ = client.Close() })
	go tunnel.Tunnel.HandleTCPConn(server, metadata)
	return client
}

func exchange(conn net.Conn, message string) error {
	if err := conn.SetDeadline(time.Now().Add(eventTimeout)); err != nil {
		return err
	}
	if _, err := io.WriteString(conn, message); err != nil {
		return err
	}
	reply := make([]byte, len(message))
	if _, err := io.ReadFull(conn, reply); err != nil {
		return err
	}
	if string(reply) != message {
		return fmt.Errorf("unexpected reply %q", reply)
	}
	return nil
}

func TestReloadKeepsProviderConnections(t *testing.T) {
	newApplyTest(t)
	echo := startEchoServer(t)

	var downloads atomic.Int32
	subscription := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		downloads.Add(1)
		_, _ = io.WriteString(w, "proxies:\n  - name: node\n    type: direct\n")
	}))
	t.Cleanup(subscription.Close)

	content := func(sizeLimit int, firstRule string) string {
		return testGeneral + fmt.Sprintf(`proxy-providers:
  subscription:
    type: http
    url: %s
    interval: 3600
    size-limit: %d
proxy-groups:
  - name: PROXY
    type: select
    use:
      - subscription
rules:
  - %s
  - MATCH,PROXY
`, subscription.URL, sizeLimit, firstRule)
	}

	applyYAML(t, content(1<<20, "DOMAIN,one.example.com,DIRECT"))
	provider := tunnel.Providers()["subscription"]
	require.NotNil(t, provider)
	require.Equal(t, 1, provider.Count())
	node := provider.Proxies()[0]

	conn := openInboundConn(t, echo)
	require.NoError(t, exchange(conn, "before the reload"))

	applyYAML(t, content(1<<20, "DOMAIN,two.example.com,DIRECT"))
	require.Same(t, provider, tunnel.Providers()["subscription"])
	require.Same(t, node, tunnel.Providers()["subscription"].Proxies()[0])
	require.NoError(t, exchange(conn, "after the reload"), "an unchanged provider must keep its connections")
	require.EqualValues(t, 1, downloads.Load(), "an unchanged provider must not be downloaded again")

	applyYAML(t, content(2<<20, "DOMAIN,two.example.com,DIRECT"))
	require.NotSame(t, provider, tunnel.Providers()["subscription"])
	err := exchange(conn, "after the provider changed")
	require.Error(t, err, "a replaced provider must close its connections")
	require.False(t, errors.Is(err, os.ErrDeadlineExceeded), "the connection was left open: %v", err)
}

func TestReloadStaysRunningDuringDownload(t *testing.T) {
	newApplyTest(t)
	echo := startEchoServer(t)
	server := newGatedServer(t, []byte("payload:\n  - slow.example.com\n"))

	applyYAML(t, testGeneral+matchDirect)
	require.Equal(t, tunnel.Running, tunnel.Status())

	done := applyInBackground(parseYAML(t, testGeneral+fmt.Sprintf(`rule-providers:
  slow:
    type: http
    behavior: domain
    format: yaml
    url: %s
    interval: 3600
rules:
  - RULE-SET,slow,DIRECT
  - MATCH,DIRECT
`, server.url)))
	server.awaitRequest(t)

	require.Equal(t, tunnel.Running, tunnel.Status())
	require.NoError(t, exchange(openInboundConn(t, echo), "during the download"), "new connections must work during the download")
	require.Empty(t, tunnel.RuleProviders(), "the new configuration must not be active yet")

	server.release()
	require.NoError(t, awaitApply(t, done))
	require.Equal(t, 1, tunnel.RuleProviders()["slow"].Count())
	require.EqualValues(t, 1, server.hits.Load(), "the downloaded file must be used")
}

func TestReloadDoesNotRepeatFailedDownload(t *testing.T) {
	newApplyTest(t)
	statuses := make(chan tunnel.TunnelStatus, 16)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		statuses <- tunnel.Status()
		w.WriteHeader(http.StatusInternalServerError)
	}))
	t.Cleanup(server.Close)

	applyYAML(t, testGeneral+matchDirect)
	applyYAML(t, testGeneral+fmt.Sprintf(`rule-providers:
  broken:
    type: http
    behavior: domain
    format: yaml
    url: %s
    interval: 3600
rules:
  - RULE-SET,broken,DIRECT
  - MATCH,DIRECT
`, server.URL))

	require.Len(t, statuses, 1, "the download must not be repeated while new connections wait")
	require.Equal(t, tunnel.Running, <-statuses)
	require.Equal(t, tunnel.Running, tunnel.Status())
	require.Len(t, tunnel.Rules(), 2, "the rest of the configuration must be applied")
}

// Some downloads depend on settings of the new configuration, so they cannot be
// made in advance.
func TestReloadLoadsDependentProvidersLater(t *testing.T) {
	type request struct {
		status    tunnel.TunnelStatus
		userAgent string
	}

	tests := []struct {
		name      string
		body      string
		content   string // %s is the URL of the provider
		count     func() int
		userAgent string // not checked when empty
	}{
		{
			name: "user agent changes",
			body: "proxies:\n  - name: node\n    type: direct\n",
			content: `global-ua: new-agent
proxy-providers:
  target:
    type: http
    url: %s
    interval: 3600
rules:
  - MATCH,DIRECT
`,
			count:     func() int { return tunnel.Providers()["target"].Count() },
			userAgent: "new-agent",
		},
		{
			name: "proxy is new",
			body: "payload:\n  - rule.example.com\n",
			content: `proxies:
  - name: added
    type: direct
rule-providers:
  target:
    type: http
    behavior: domain
    format: yaml
    url: %s
    proxy: added
    interval: 3600
rules:
  - RULE-SET,target,DIRECT
  - MATCH,DIRECT
`,
			count: func() int { return tunnel.RuleProviders()["target"].Count() },
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			newApplyTest(t)
			requests := make(chan request, 16)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				requests <- request{status: tunnel.Status(), userAgent: r.UserAgent()}
				_, _ = io.WriteString(w, test.body)
			}))
			t.Cleanup(server.Close)

			applyYAML(t, testGeneral+matchDirect)
			applyYAML(t, testGeneral+fmt.Sprintf(test.content, server.URL))

			require.Len(t, requests, 1)
			got := <-requests
			require.Equal(t, tunnel.Inner, got.status)
			if test.userAgent != "" {
				require.Equal(t, test.userAgent, got.userAgent)
			}
			require.Equal(t, 1, test.count())
		})
	}
}

func TestUIDownloadDoesNotBlockApply(t *testing.T) {
	home := newApplyTest(t)

	var archive bytes.Buffer
	writer := zip.NewWriter(&archive)
	file, err := writer.Create("index.html")
	require.NoError(t, err)
	_, err = io.WriteString(file, "dashboard")
	require.NoError(t, err)
	require.NoError(t, writer.Close())
	server := newGatedServer(t, archive.Bytes())

	done := applyInBackground(parseYAML(t, testGeneral+matchDirect+fmt.Sprintf(`external-ui: ui
external-ui-url: %s/ui.zip
`, server.url)))
	server.awaitRequest(t)
	require.NoError(t, awaitApply(t, done), "applying must not wait for the UI")
	require.Equal(t, tunnel.Running, tunnel.Status())

	server.release()
	// Updates run one after another, so this returns after the one in progress.
	updater.DefaultUiUpdater.AutoDownloadUI()
	content, err := os.ReadFile(filepath.Join(home, "ui", "index.html"))
	require.NoError(t, err)
	require.Equal(t, "dashboard", string(content))
	require.EqualValues(t, 1, server.hits.Load())
}

func TestFailedParseKeepsRuleProvider(t *testing.T) {
	home := newApplyTest(t)
	require.NoError(t, os.WriteFile(filepath.Join(home, "set.yaml"), []byte("payload:\n  - set.example.com\n"), 0o600))

	withProvider := testGeneral + `rule-providers:
  set:
    type: file
    behavior: domain
    format: yaml
    path: set.yaml
rules:
  - RULE-SET,set,DIRECT
  - MATCH,DIRECT
`
	applyYAML(t, withProvider)
	active := tunnel.RuleProviders()["set"]
	require.NotNil(t, active)

	_, err := ParseWithBytes([]byte(testGeneral + "rules:\n  - NOT-A-RULE,example.com,DIRECT\n"))
	require.Error(t, err)
	require.Same(t, active, parseYAML(t, withProvider).RuleProviders["set"], "a rejected configuration must not affect the provider in use")

	applyYAML(t, testGeneral+matchDirect)
	require.NotSame(t, active, parseYAML(t, withProvider).RuleProviders["set"], "a removed provider must be released")
}

func TestApplyConfiguresGeoUpdater(t *testing.T) {
	newApplyTest(t)
	type settings struct {
		enabled  bool
		interval int
	}
	var calls []settings
	previousConfigure, previousEnabled := configureGeoUpdater, geoUpdaterEnabled.Load()
	configureGeoUpdater = func(enabled bool, interval int) { calls = append(calls, settings{enabled, interval}) }
	t.Cleanup(func() {
		configureGeoUpdater = previousConfigure
		geoUpdaterEnabled.Store(previousEnabled)
	})

	enabled := testGeneral + matchDirect + "geo-auto-update: true\ngeo-update-interval: 12\n"
	geoUpdaterEnabled.Store(false)
	applyYAML(t, enabled)
	require.Empty(t, calls, "programs that embed the core must not update by themselves")

	EnableGeoUpdater()
	applyYAML(t, enabled)
	applyYAML(t, testGeneral+matchDirect+"geo-auto-update: false\ngeo-update-interval: 6\n")
	require.Equal(t, []settings{{true, 12}, {false, 6}}, calls)
}

func TestPortInUseDoesNotFailApply(t *testing.T) {
	newApplyTest(t)
	occupied, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = occupied.Close() })
	t.Cleanup(func() { _ = listener.ReCreateMixed(0, tunnel.Tunnel) })

	cfg := parseYAML(t, testGeneral+matchDirect+fmt.Sprintf("mixed-port: %d\n", occupied.Addr().(*net.TCPAddr).Port))
	require.NoError(t, ApplyConfig(cfg, true))
	require.True(t, LastApply().OK)
}

func TestInvalidCertificateIsSkippedWithWarning(t *testing.T) {
	newApplyTest(t)
	t.Cleanup(func() { ca.ReplaceCertificates(nil) })

	start := time.Now()
	applyYAML(t, testGeneral+matchDirect+"tls:\n  custom-certifactes:\n    - broken-certificate-content\n")

	warnings := messagesSince(start, "Ignoring invalid certificate")
	require.Len(t, warnings, 1)
	require.NotContains(t, warnings[0], "broken-certificate-content")
}

// messagesSince returns the warnings and errors logged since start that contain
// text.
func messagesSince(start time.Time, text string) []string {
	var messages []string
	for _, entry := range log.Recent() {
		if !entry.Time.Before(start) && strings.Contains(entry.Message, text) {
			messages = append(messages, entry.Message)
		}
	}
	return messages
}
