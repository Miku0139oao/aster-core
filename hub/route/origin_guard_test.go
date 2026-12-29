package route

import (
	"encoding/json"
	"strconv"
	"strings"
	"testing"

	"github.com/metacubex/http"
	"github.com/metacubex/http/httptest"
	"github.com/stretchr/testify/require"
)

// requireGuardResult sends r through middleware. An accepted request must reach
// the wrapped handler, a refused one must get a 403 whose message is returned.
func requireGuardResult(t *testing.T, middleware func(http.Handler) http.Handler, r *http.Request, allowed bool) string {
	t.Helper()
	reached := false
	next := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		reached = true
		w.WriteHeader(http.StatusNoContent)
	})
	recorder := httptest.NewRecorder()
	middleware(next).ServeHTTP(recorder, r)

	require.Equal(t, allowed, reached)
	if allowed {
		require.Equal(t, http.StatusNoContent, recorder.Code)
		return ""
	}
	require.Equal(t, http.StatusForbidden, recorder.Code)
	var response HTTPError
	require.NoError(t, json.Unmarshal(recorder.Body.Bytes(), &response))
	require.NotEmpty(t, response.Message)
	return response.Message
}

// originGuardRequests returns the requests browsers send without a preflight: a
// websocket handshake and a plain POST.
func originGuardRequests(host string, origins []string, fetchSite string) map[string]*http.Request {
	websocket := httptest.NewRequest(http.MethodGet, "/connections", nil)
	websocket.Header.Set("Connection", "Upgrade")
	websocket.Header.Set("Upgrade", "websocket")
	websocket.Header.Set("Sec-WebSocket-Version", "13")
	websocket.Header.Set("Sec-WebSocket-Key", "dGhlIHNhbXBsZSBub25jZQ==")

	requests := map[string]*http.Request{
		"websocket": websocket,
		"post":      httptest.NewRequest(http.MethodPost, "/cache/dns/flush", nil),
	}
	for _, request := range requests {
		request.Host = host
		for _, origin := range origins {
			request.Header.Add("Origin", origin)
		}
		if fetchSite != "" {
			request.Header.Set("Sec-Fetch-Site", fetchSite)
		}
	}
	return requests
}

func TestHostGuard(t *testing.T) {
	middleware := hostGuard("", Cors{AllowOrigins: []string{
		"*",
		"https://*",
		"https://Dash.Example:8443",
		"https://*.panel.example",
		"http://tools.example:*",
		"http://any.example*",
		"http://192.168.1.*",
		"https://*.two.*.example",
	}})

	for _, host := range []string{
		"",
		"127.0.0.1",
		"127.0.0.1:9090",
		"203.0.113.7:9090",
		"[::1]",
		"[::1]:9090",
		"localhost",
		"localhost:9090",
		"LOCALHOST.",
		"mihomo",
		"mihomo:9090",
		"router.lan",
		"ROUTER.LAN",
		"router.lan.:9090",
		"dashboard.localhost:9090",
		"nas.local",
		"router.home.arpa",
		"core.internal",
		"dash.example",
		"DASH.EXAMPLE:443",
		"dash.example.",
		"home.panel.example",
		"tools.example:9090",
		"any.example:9090",
	} {
		t.Run("allowed "+host, func(t *testing.T) {
			request := httptest.NewRequest(http.MethodGet, "/configs", nil)
			request.Host = host
			requireGuardResult(t, middleware, request, true)
		})
	}

	for _, host := range []string{
		"evil.example",
		"evil.example.",
		"evil.example:9090",
		"localhost.evil.example",
		"router.lan.evil.example",
		"10.0.0.1.evil.example",
		"192.168.1.evil.example",
		"[::1].evil.example",
		"[::1].evil.example:9090",
		"router.lan..",
		".",
		"dash.example.evil.example",
		"other.dash.example",
		"panel.example",
		"home.panel.example.evil.example",
		"any.example.evil.example",
		"a.two.b.example",
	} {
		t.Run("refused "+host, func(t *testing.T) {
			request := httptest.NewRequest(http.MethodGet, "/configs", nil)
			request.Host = host
			message := requireGuardResult(t, middleware, request, false)
			require.Contains(t, message, strconv.Quote(host))
			require.Contains(t, message, "set secret")
			require.Contains(t, message, "external-controller-cors.allow-origins")
		})
	}

	t.Run("without listed origins", func(t *testing.T) {
		request := httptest.NewRequest(http.MethodGet, "/configs", nil)
		request.Host = "dash.example"
		requireGuardResult(t, hostGuard("", Cors{}), request, false)
	})
}

func TestHostGuardSkippedWithSecret(t *testing.T) {
	request := httptest.NewRequest(http.MethodGet, "/configs", nil)
	request.Host = "evil.example"
	requireGuardResult(t, hostGuard("controller-secret", Cors{}), request, true)
}

func TestOriginGuard(t *testing.T) {
	list := []string{
		"https://a.example",
		"http://Panel.Example:3000",
		"https://*.wild.example",
		"https://a*a.short.example",
	}
	const controller = "127.0.0.1:9090"

	for _, test := range []struct {
		name      string
		allow     []string
		host      string
		origins   []string
		fetchSite string
		allowed   bool
		message   string
	}{
		{name: "listed", allow: list, host: controller, origins: []string{"https://a.example"}, allowed: true},
		{name: "listed cross-site", allow: list, host: controller, origins: []string{"https://a.example"}, fetchSite: "cross-site", allowed: true},
		{name: "listed in other case", allow: list, host: controller, origins: []string{"HTTPS://A.EXAMPLE"}, allowed: true},
		{name: "list entry in other case", allow: list, host: controller, origins: []string{"http://panel.example:3000"}, allowed: true},
		{name: "wildcard", allow: list, host: controller, origins: []string{"https://home.wild.example"}, allowed: true},
		{name: "wildcard needs its whole suffix", allow: list, host: controller, origins: []string{"https://wild.example"}, message: `"https://wild.example"`},
		{name: "wildcard parts must not overlap", allow: list, host: controller, origins: []string{"https://a.short.example"}, message: `"https://a.short.example"`},
		{name: "not listed", allow: list, host: controller, origins: []string{"https://evil.example"}, message: `"https://evil.example"`},
		{name: "not listed cross-site", allow: list, host: controller, origins: []string{"https://evil.example"}, fetchSite: "cross-site", message: `"https://evil.example"`},
		{name: "listed name as prefix", allow: list, host: controller, origins: []string{"https://a.example.evil.example"}, message: `"https://a.example.evil.example"`},
		{name: "listed name with other scheme", allow: list, host: controller, origins: []string{"http://a.example"}, message: `"http://a.example"`},
		{name: "listed name with other port", allow: list, host: controller, origins: []string{"http://panel.example:3001"}, message: `"http://panel.example:3001"`},

		{name: "same host", allow: list, host: controller, origins: []string{"http://127.0.0.1:9090"}, allowed: true},
		{name: "same host in other case", allow: list, host: "router.lan:9090", origins: []string{"http://ROUTER.LAN:9090"}, allowed: true},
		{name: "same IPv6 host", allow: list, host: "[::1]:9090", origins: []string{"http://[::1]:9090"}, allowed: true},
		{name: "same host with default http port", allow: list, host: "router.lan:80", origins: []string{"http://router.lan"}, allowed: true},
		{name: "same host with default https port", allow: list, host: "router.lan:443", origins: []string{"https://router.lan"}, allowed: true},
		{name: "same host without port", allow: list, host: "router.lan", origins: []string{"https://router.lan"}, allowed: true},
		{name: "same host with other port", allow: list, host: controller, origins: []string{"http://127.0.0.1:3000"}, message: `"http://127.0.0.1:3000"`},
		{name: "default port of the other scheme", allow: list, host: "router.lan:443", origins: []string{"http://router.lan"}, message: `"http://router.lan"`},
		{name: "same-origin behind a proxy", allow: list, host: controller, origins: []string{"https://proxied.example"}, fetchSite: "same-origin", allowed: true},

		{name: "no origin", allow: list, host: controller, allowed: true},
		{name: "no origin same-origin", allow: list, host: controller, fetchSite: "same-origin", allowed: true},
		{name: "no origin same-site", allow: list, host: controller, fetchSite: "same-site", allowed: true},
		{name: "no origin user navigation", allow: list, host: controller, fetchSite: "none", allowed: true},
		{name: "no origin cross-site", allow: list, host: controller, fetchSite: "cross-site", message: "cross-site request"},

		{name: "null", allow: list, host: controller, origins: []string{"null"}, message: `"null"`},
		{name: "null cross-site", allow: list, host: controller, origins: []string{"null"}, fetchSite: "cross-site", message: `"null"`},
		{name: "null in the list", allow: []string{"null"}, host: controller, origins: []string{"null"}, message: `"null"`},
		{name: "several origins", allow: list, host: controller, origins: []string{"https://a.example", "https://evil.example"}, message: `"https://a.example, https://evil.example"`},

		{name: "any origin", allow: []string{"https://a.example", "*"}, host: controller, origins: []string{"https://evil.example"}, fetchSite: "cross-site", allowed: true},
		{name: "any origin null", allow: []string{"*"}, host: controller, origins: []string{"null"}, allowed: true},
		{name: "any origin cross-site without origin", allow: []string{"*"}, host: controller, fetchSite: "cross-site", allowed: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			guard := Cors{AllowOrigins: test.allow}.guard
			for kind, request := range originGuardRequests(test.host, test.origins, test.fetchSite) {
				t.Run(kind, func(t *testing.T) {
					message := requireGuardResult(t, guard, request, test.allowed)
					require.Contains(t, message, test.message)
				})
			}
		})
	}

	t.Run("long origin is shortened", func(t *testing.T) {
		origin := "https://" + strings.Repeat("a", 2*maxReportedHeaderLength) + ".example"
		for _, request := range originGuardRequests(controller, []string{origin}, "") {
			message := requireGuardResult(t, Cors{AllowOrigins: list}.guard, request, false)
			require.Contains(t, message, strconv.Quote(origin[:maxReportedHeaderLength]))
		}
	})
}

func TestEmptyOriginListAllowsSameOriginOnly(t *testing.T) {
	for _, test := range []struct {
		name         string
		origins      []string
		fetchSite    string
		allowedEmpty bool
	}{
		{name: "same host", origins: []string{"http://127.0.0.1:9090"}, allowedEmpty: true},
		{name: "same-origin", origins: []string{"https://proxied.example"}, fetchSite: "same-origin", allowedEmpty: true},
		{name: "no origin", allowedEmpty: true},
		{name: "other origin", origins: []string{"https://evil.example"}},
		{name: "null", origins: []string{"null"}},
		{name: "cross-site without origin", fetchSite: "cross-site"},
	} {
		t.Run(test.name, func(t *testing.T) {
			for kind, request := range originGuardRequests("127.0.0.1:9090", test.origins, test.fetchSite) {
				t.Run("empty "+kind, func(t *testing.T) {
					requireGuardResult(t, Cors{AllowOrigins: []string{}}.guard, request, test.allowedEmpty)
				})
			}
			for kind, request := range originGuardRequests("127.0.0.1:9090", test.origins, test.fetchSite) {
				t.Run("nil "+kind, func(t *testing.T) {
					requireGuardResult(t, Cors{}.guard, request, true)
				})
			}
		})
	}
}
