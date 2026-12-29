package route

import (
	"bufio"
	"io"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/Miku0139oao/aster-core/adapter"
	"github.com/Miku0139oao/aster-core/adapter/outbound"
	C "github.com/Miku0139oao/aster-core/constant"
	"github.com/Miku0139oao/aster-core/log"
	"github.com/Miku0139oao/aster-core/tunnel"

	"github.com/metacubex/chi"
	"github.com/metacubex/http"
	"github.com/metacubex/http/httptest"
	"github.com/stretchr/testify/require"
)

const plainNotFound = "404 page not found\n"

func TestSetUIPathEmptyDisablesUI(t *testing.T) {
	SetUIPath("")
	require.Empty(t, uiPath)
}

// useUIHome creates a home directory with a configuration file and a dashboard in
// its ui directory, and restores the previous paths after the test.
func useUIHome(t *testing.T) string {
	t.Helper()
	previousHome, previousConfig, previousUI := C.Path.HomeDir(), C.Path.Config(), uiPath
	t.Cleanup(func() {
		C.SetHomeDir(previousHome)
		C.SetConfig(previousConfig)
		uiPath = previousUI
	})

	home := filepath.Join(t.TempDir(), "home")
	require.NoError(t, os.MkdirAll(filepath.Join(home, "ui"), 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(home, "config.yaml"), []byte("secret: hidden"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(home, "ui", "page.txt"), []byte("dashboard"), 0o600))
	C.SetHomeDir(home)
	C.SetConfig(filepath.Join(home, "config.yaml"))
	return home
}

func serveRequest(handler http.Handler, method, target string, headers ...string) *httptest.ResponseRecorder {
	request := httptest.NewRequest(method, target, nil)
	for i := 0; i+1 < len(headers); i += 2 {
		request.Header.Set(headers[i], headers[i+1])
	}
	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, request)
	return recorder
}

func TestUIPathInsideConfigDirIsDisabled(t *testing.T) {
	home := useUIHome(t)
	for _, path := range []string{".", "./", "ui/..", home, filepath.Dir(home)} {
		// An earlier UI must not stay available either.
		SetUIPath("ui")
		require.NotEmpty(t, uiPath)
		SetUIPath(path)
		require.Empty(t, uiPath, path)

		handler := router(false, "controller-secret", "", Cors{}, asterRoutePolicy{})
		for _, target := range []string{"/ui", "/ui/", "/ui/config.yaml", "/ui/home/config.yaml"} {
			response := serveRequest(handler, http.MethodGet, target)
			require.Equal(t, http.StatusNotFound, response.Code, target)
			require.NotContains(t, response.Body.String(), "hidden")
		}
	}
}

func TestUIPathOfItsOwnIsServed(t *testing.T) {
	home := useUIHome(t)
	for _, path := range []string{"ui", filepath.Join(home, "ui")} {
		SetUIPath(path)
		require.Equal(t, filepath.Join(home, "ui"), uiPath)

		// The dashboard has to load before the user can enter the secret.
		handler := router(false, "controller-secret", "", Cors{}, asterRoutePolicy{})
		response := serveRequest(handler, http.MethodGet, "/ui/page.txt")
		require.Equal(t, http.StatusOK, response.Code)
		require.Equal(t, "dashboard", response.Body.String())

		response = serveRequest(handler, http.MethodGet, "/ui/missing.txt")
		require.Equal(t, http.StatusNotFound, response.Code)
		require.Equal(t, plainNotFound, response.Body.String())
	}
}

func TestUnauthenticatedControllerWarnings(t *testing.T) {
	const network = "accepts connections from the network"

	for _, test := range []struct {
		name string
		cfg  Config
		want [][]string // texts each warning contains, network first if it applies
	}{
		{name: "nothing listens", cfg: Config{}},
		{name: "secret", cfg: Config{Addr: "0.0.0.0:9090", TLSAddr: "0.0.0.0:9443", Secret: "controller-secret", AsterConfigured: true}},
		{name: "socket and pipe", cfg: Config{UnixAddr: "mihomo.sock", PipeAddr: `\\.\pipe\mihomo`, AsterConfigured: true}},

		{name: "loopback", cfg: Config{Addr: "127.0.0.1:9090"}, want: [][]string{{"external-controller 127.0.0.1:9090"}}},
		{name: "loopback IPv6", cfg: Config{Addr: "[::1]:9090"}, want: [][]string{{"external-controller [::1]:9090"}}},
		{name: "loopback name", cfg: Config{Addr: "localhost:9090"}, want: [][]string{{"external-controller localhost:9090"}}},
		{name: "loopback TLS", cfg: Config{TLSAddr: "127.0.0.1:9443"}, want: [][]string{{"external-controller-tls 127.0.0.1:9443"}}},

		{name: "all addresses", cfg: Config{Addr: "0.0.0.0:9091"}, want: [][]string{{network, "0.0.0.0:9091", `"external-controller: 127.0.0.1:9091"`, `"secret: `}}},
		{name: "no host", cfg: Config{Addr: ":9090"}, want: [][]string{{network, `"external-controller: 127.0.0.1:9090"`}}},
		{name: "all IPv6 addresses", cfg: Config{Addr: "[::]:9090"}, want: [][]string{{network}}},
		{name: "LAN address", cfg: Config{Addr: "192.168.1.1:9090"}, want: [][]string{{network}}},
		{name: "no port", cfg: Config{Addr: "192.168.1.1"}, want: [][]string{{network, `"external-controller: 127.0.0.1:9090"`}}},
		{name: "both listeners", cfg: Config{Addr: "127.0.0.1:9090", TLSAddr: ":9443"}, want: [][]string{
			{"external-controller 127.0.0.1:9090"},
			{network, `"external-controller-tls: 127.0.0.1:9443"`},
		}},

		{name: "client certificate required", cfg: Config{TLSAddr: ":9443", ClientAuthType: "require-and-verify", ClientAuthCert: "ca.pem", AsterConfigured: true}},
		{name: "client certificate by default", cfg: Config{TLSAddr: ":9443", ClientAuthCert: "ca.pem"}},
		{name: "client certificate optional", cfg: Config{TLSAddr: ":9443", ClientAuthType: "verify-if-given", ClientAuthCert: "ca.pem"}, want: [][]string{{network}}},
		{name: "client certificate not verified", cfg: Config{TLSAddr: ":9443", ClientAuthType: "require-any"}, want: [][]string{{network}}},
		{name: "client certificate on the other listener", cfg: Config{Addr: ":9090", TLSAddr: ":9443", ClientAuthCert: "ca.pem"}, want: [][]string{{network, "external-controller :9090"}}},

		{name: "aster", cfg: Config{Addr: "127.0.0.1:9090", AsterConfigured: true}, want: [][]string{
			{"external-controller 127.0.0.1:9090"},
			{"aster", "Set secret"},
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			warnings := unauthenticatedControllerWarnings(&test.cfg)
			require.Len(t, warnings, len(test.want))
			for i, texts := range test.want {
				for _, text := range texts {
					require.Contains(t, warnings[i], text)
				}
				if texts[0] != network {
					require.NotContains(t, warnings[i], network)
				}
			}
		})
	}

	loopback := unauthenticatedControllerWarnings(&Config{Addr: "127.0.0.1:9090"})
	exposed := unauthenticatedControllerWarnings(&Config{Addr: "0.0.0.0:9090"})
	require.Greater(t, len(exposed[0]), len(loopback[0]))
}

func TestNotFoundIsJSON(t *testing.T) {
	proxies, providers := tunnel.Proxies(), tunnel.Providers()
	t.Cleanup(func() { tunnel.UpdateProxies(proxies, providers) })
	tunnel.UpdateProxies(map[string]C.Proxy{"node": adapter.NewProxy(outbound.NewDirect())}, providers)

	handler := router(true, "", "", Cors{}, asterRoutePolicy{})
	for _, test := range []struct {
		method string
		path   string
		status int
		allow  string
	}{
		{method: http.MethodGet, path: "/missing", status: http.StatusNotFound},
		{method: http.MethodPost, path: "/missing/below", status: http.StatusNotFound},
		{method: http.MethodGet, path: "/ui/", status: http.StatusNotFound},
		{method: http.MethodGet, path: "/configs/missing", status: http.StatusNotFound},
		{method: http.MethodGet, path: "/proxies/missing", status: http.StatusNotFound},
		{method: http.MethodGet, path: "/proxies/node/missing", status: http.StatusNotFound},

		{method: http.MethodPost, path: "/", status: http.StatusMethodNotAllowed, allow: "GET"},
		{method: http.MethodPost, path: "/version", status: http.StatusMethodNotAllowed, allow: "GET"},
		{method: http.MethodPost, path: "/sub/aster/token", status: http.StatusMethodNotAllowed, allow: "GET, HEAD"},
		{method: http.MethodDelete, path: "/configs", status: http.StatusMethodNotAllowed, allow: "GET, PUT, PATCH"},
		{method: http.MethodDelete, path: "/configs/", status: http.StatusMethodNotAllowed, allow: "GET, PUT, PATCH"},
		{method: http.MethodGet, path: "/configs/geo", status: http.StatusMethodNotAllowed, allow: "POST"},
		{method: http.MethodPost, path: "/proxies", status: http.StatusMethodNotAllowed, allow: "GET"},
		{method: http.MethodPost, path: "/proxies/node", status: http.StatusMethodNotAllowed, allow: "GET, PUT, DELETE"},
		{method: http.MethodPost, path: "/proxies/node/", status: http.StatusMethodNotAllowed, allow: "GET, PUT, DELETE"},
		{method: http.MethodPost, path: "/proxies/%6Eode/delay", status: http.StatusMethodNotAllowed, allow: "GET"},
		{method: http.MethodGet, path: "/debug/gc", status: http.StatusMethodNotAllowed, allow: "PUT"},
		{method: "PROPFIND", path: "/configs", status: http.StatusMethodNotAllowed},
	} {
		t.Run(test.method+" "+test.path, func(t *testing.T) {
			response := serveRequest(handler, test.method, test.path, "Origin", "https://dash.example")
			require.Equal(t, test.status, response.Code, response.Body.String())
			require.Equal(t, "application/json", response.Header().Get("Content-Type"))
			require.Equal(t, test.allow, response.Header().Get("Allow"))
			if test.method != "PROPFIND" { // not a method the CORS configuration allows
				require.Equal(t, "*", response.Header().Get("Access-Control-Allow-Origin"))
			}

			message := ErrNotFound.Message
			if test.status == http.StatusMethodNotAllowed {
				message = "Method not allowed"
			}
			require.Equal(t, HTTPError{Message: message}, decodeHTTPError(t, response))
		})
	}

	// Subscription clients do not read JSON.
	response := serveRequest(handler, http.MethodGet, "/sub/aster/token")
	require.Equal(t, http.StatusNotFound, response.Code)
	require.Equal(t, plainNotFound, response.Body.String())
}

func TestAllowCoversRoutesBesideRootMount(t *testing.T) {
	done := func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) }
	r := chi.NewRouter()
	r.MethodNotAllowed(routeMethodNotAllowed)
	r.Route("/items/{id}", func(r chi.Router) {
		r.Get("/", done)
		r.Put("/", done)
		nested := chi.NewRouter()
		nested.Post("/run", done)
		nested.Route("/parts/{part}", func(r chi.Router) {
			r.Get("/", done)
			r.Delete("/", done)
		})
		r.Mount("/", nested)
	})

	for _, test := range []struct{ method, path, allow string }{
		{method: http.MethodDelete, path: "/items/1", allow: "GET, PUT"},
		{method: http.MethodDelete, path: "/items/1/", allow: "GET, PUT"},
		{method: http.MethodGet, path: "/items/1/run", allow: "POST"},
		{method: http.MethodPut, path: "/items/1/parts/2", allow: "GET, DELETE"},
	} {
		response := serveRequest(r, test.method, test.path)
		require.Equal(t, http.StatusMethodNotAllowed, response.Code, test.path)
		require.Equal(t, test.allow, response.Header().Get("Allow"), test.path)
	}
	require.Equal(t, http.StatusNoContent, serveRequest(r, http.MethodPost, "/items/1/run").Code)
}

func TestCorsHeaders(t *testing.T) {
	const origin = "https://dash.example"
	for _, test := range []struct {
		name  string
		allow []string
		want  string
	}{
		{name: "unset", want: "*"},
		{name: "any", allow: []string{"*"}, want: "*"},
		{name: "listed", allow: []string{origin}, want: origin},
		{name: "not listed", allow: []string{"https://other.example"}},
		{name: "empty", allow: []string{}},
	} {
		t.Run(test.name, func(t *testing.T) {
			handler := router(false, "", "", Cors{AllowOrigins: test.allow}, asterRoutePolicy{})

			response := serveRequest(handler, http.MethodGet, "/version", "Origin", origin)
			require.Equal(t, test.want, response.Header().Get("Access-Control-Allow-Origin"))
			if test.want == "" {
				require.Equal(t, http.StatusForbidden, response.Code)
			} else {
				require.Equal(t, http.StatusOK, response.Code)
				require.Equal(t, "X-Aster-Restart-Required, X-Aster-Warning", response.Header().Get("Access-Control-Expose-Headers"))
			}

			response = serveRequest(handler, http.MethodOptions, "/version", "Origin", origin, "Access-Control-Request-Method", http.MethodGet)
			require.Equal(t, http.StatusOK, response.Code)
			require.Equal(t, test.want, response.Header().Get("Access-Control-Allow-Origin"))
		})
	}
}

func TestOriginIsCheckedBeforeAuthentication(t *testing.T) {
	handler := router(false, "controller-secret", "", Cors{AllowOrigins: []string{"https://dash.example"}}, asterRoutePolicy{})
	const token = "Bearer controller-secret"

	require.Equal(t, http.StatusForbidden, serveRequest(handler, http.MethodGet, "/version", "Origin", "https://evil.example").Code)
	require.Equal(t, http.StatusForbidden, serveRequest(handler, http.MethodGet, "/version", "Origin", "https://evil.example", "Authorization", token).Code)
	require.Equal(t, http.StatusUnauthorized, serveRequest(handler, http.MethodGet, "/version", "Origin", "https://dash.example").Code)
	require.Equal(t, http.StatusOK, serveRequest(handler, http.MethodGet, "/version", "Origin", "https://dash.example", "Authorization", token).Code)

	// Subscriptions are not part of the guarded API.
	require.Equal(t, http.StatusNotFound, serveRequest(handler, http.MethodGet, "/sub/aster/token", "Origin", "https://evil.example").Code)
}

func TestHostIsCheckedForOrdinaryAPIOnly(t *testing.T) {
	useUIHome(t)
	SetUIPath("ui")
	const foreign, local = "http://evil.example", "http://127.0.0.1:9090"

	handler := router(false, "", "/dns-query", Cors{}, asterRoutePolicy{checkHost: true})
	for _, path := range []string{"/", "/version", "/configs", "/proxies", "/api/aster/capabilities"} {
		require.Equal(t, http.StatusForbidden, serveRequest(handler, http.MethodGet, foreign+path).Code, path)
		require.Equal(t, http.StatusOK, serveRequest(handler, http.MethodGet, local+path).Code, path)
	}

	response := serveRequest(handler, http.MethodGet, foreign+"/sub/aster/token")
	require.Equal(t, http.StatusNotFound, response.Code)
	require.Equal(t, plainNotFound, response.Body.String())
	response = serveRequest(handler, http.MethodGet, foreign+"/ui/page.txt")
	require.Equal(t, http.StatusOK, response.Code)
	require.Equal(t, "dashboard", response.Body.String())
	require.NotEqual(t, http.StatusForbidden, serveRequest(handler, http.MethodGet, foreign+"/dns-query").Code)

	// Listeners protected in another way, and controllers with a secret, answer
	// every name.
	handler = router(false, "", "", Cors{}, asterRoutePolicy{})
	require.Equal(t, http.StatusOK, serveRequest(handler, http.MethodGet, foreign+"/version").Code)
	handler = router(false, "controller-secret", "", Cors{}, asterRoutePolicy{checkHost: true})
	require.Equal(t, http.StatusOK, serveRequest(handler, http.MethodGet, foreign+"/version", "Authorization", "Bearer controller-secret").Code)
}

func TestCompressedRoutes(t *testing.T) {
	useUIHome(t)
	SetUIPath("ui")
	handler := router(false, "", "", Cors{}, asterRoutePolicy{})

	encoding := func(path string) string {
		response := serveRequest(handler, http.MethodGet, "http://controller"+path, "Accept-Encoding", "gzip")
		require.Equal(t, http.StatusOK, response.Code, path)
		return response.Header().Get("Content-Encoding")
	}
	// The configuration contains secrets, the others are small or live data.
	for _, path := range []string{"/configs", "/connections", "/version", "/api/aster/capabilities"} {
		require.Empty(t, encoding(path), path)
	}
	want := ""
	if compressionEnabled {
		want = "gzip"
	}
	for _, path := range []string{"/proxies", "/group", "/rules", "/providers/proxies", "/providers/rules", "/ui/page.txt"} {
		require.Equal(t, want, encoding(path), path)
	}
}

func TestLogsRejectUnknownLevel(t *testing.T) {
	handler := router(false, "", "", Cors{}, asterRoutePolicy{})
	response := serveRequest(handler, http.MethodGet, "/logs?level=loud")
	require.Equal(t, http.StatusBadRequest, response.Code)
	decoded := decodeHTTPError(t, response)
	require.Equal(t, ErrBadRequest.Message, decoded.Message)

	_, listed, found := strings.Cut(decoded.Detail, "must be one of ")
	require.True(t, found, decoded.Detail)
	levels := strings.Split(listed, ", ")
	require.Len(t, levels, int(log.SILENT)+1)
	for _, level := range levels {
		require.Contains(t, log.LogLevelMapping, level)
	}
}

// waitForStop fails the test when a listener does not return in time.
func waitForStop(t *testing.T, stopped <-chan struct{}) {
	t.Helper()
	select {
	case <-stopped:
	case <-time.After(testControllerLimit):
		t.Error("timed out waiting for the listener to stop")
	}
}

// runUnixController starts the unix listener for path. The returned channel is
// closed when it has stopped, which the end of the test causes at the latest.
func runUnixController(t *testing.T, path string) <-chan struct{} {
	t.Helper()
	serverMu.Lock()
	// Pending changes of earlier tests belong to an older generation.
	serverGen++
	generation := serverGen
	serverMu.Unlock()

	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		startUnix(&Config{UnixAddr: path}, generation)
	}()
	t.Cleanup(func() {
		ReCreateServer(&Config{})
		waitForStop(t, stopped)
	})
	return stopped
}

func TestUnixListenerKeepsRegularFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	content := []byte("mixed-port: 7890\n")
	require.NoError(t, os.WriteFile(path, content, 0o600))

	waitForStop(t, runUnixController(t, path))
	kept, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, content, kept)
	serverMu.Lock()
	defer serverMu.Unlock()
	require.Nil(t, unixListen)
	require.Nil(t, unixServer)
}

func TestRemoveStaleSocketKeepsOtherFiles(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, removeStaleSocket(filepath.Join(dir, "missing.sock")))

	// An empty directory could be removed as well, but is not a socket.
	require.ErrorContains(t, removeStaleSocket(dir), "not a socket")
	require.DirExists(t, dir)
}

func TestUnixListenerReplacesStaleSocket(t *testing.T) {
	// The path of a socket is limited to about 100 bytes, which the directory of
	// t.TempDir can exceed.
	dir, err := os.MkdirTemp("", "ctl")
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	path := filepath.Join(dir, "c.sock")

	stale, err := net.Listen("unix", path)
	require.NoError(t, err)
	stale.(*net.UnixListener).SetUnlinkOnClose(false)
	require.NoError(t, stale.Close())
	_, err = os.Lstat(path)
	require.NoError(t, err, "the test needs a socket that nobody listens on")

	runUnixController(t, path)
	var conn net.Conn
	for deadline := time.Now().Add(testControllerLimit); ; time.Sleep(10 * time.Millisecond) {
		if conn, err = net.Dial("unix", path); err == nil {
			break
		}
		require.True(t, time.Now().Before(deadline), "the listener did not start: %v", err)
	}
	defer conn.Close()
	require.NoError(t, conn.SetDeadline(time.Now().Add(testControllerLimit)))

	// Names are not checked on a unix socket.
	_, err = io.WriteString(conn, "GET /version HTTP/1.1\r\nHost: evil.example\r\n\r\n")
	require.NoError(t, err)
	response, err := http.ReadResponse(bufio.NewReader(conn), nil)
	require.NoError(t, err)
	require.NoError(t, response.Body.Close())
	require.Equal(t, http.StatusOK, response.StatusCode)

	if runtime.GOOS != "windows" {
		info, err := os.Lstat(path)
		require.NoError(t, err)
		require.Equal(t, os.FileMode(0o600), info.Mode().Perm())
	}
}

func TestRecreatedControllerKeepsEmptyOriginList(t *testing.T) {
	address := func() string {
		serverMu.Lock()
		defer serverMu.Unlock()
		if httpListen == nil {
			return ""
		}
		return httpListen.Addr().String()
	}
	t.Cleanup(func() {
		ReCreateServer(&Config{})
		require.Eventually(t, func() bool { return address() == "" }, testControllerLimit, 10*time.Millisecond)
	})
	ReCreateServer(&Config{Addr: "127.0.0.1:0", Cors: Cors{AllowOrigins: []string{}}})
	require.Eventually(t, func() bool { return address() != "" }, testControllerLimit, 10*time.Millisecond)

	host := address()
	for origin, status := range map[string]int{
		"http://" + host:       http.StatusOK,
		"https://evil.example": http.StatusForbidden,
	} {
		conn, err := net.Dial("tcp", host)
		require.NoError(t, err)
		require.NoError(t, conn.SetDeadline(time.Now().Add(testControllerLimit)))
		_, err = io.WriteString(conn, "GET /version HTTP/1.1\r\nHost: "+host+"\r\nOrigin: "+origin+"\r\n\r\n")
		require.NoError(t, err)
		response, err := http.ReadResponse(bufio.NewReader(conn), nil)
		require.NoError(t, err)
		require.NoError(t, response.Body.Close())
		require.NoError(t, conn.Close())
		require.Equal(t, status, response.StatusCode, origin)
	}
}
