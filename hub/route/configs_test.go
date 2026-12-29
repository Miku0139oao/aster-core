package route

import (
	"encoding/json"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"
	"unicode"
	"unicode/utf8"

	asterManager "github.com/Miku0139oao/aster-core/component/aster"
	"github.com/Miku0139oao/aster-core/component/resolver"
	"github.com/Miku0139oao/aster-core/component/updater"
	C "github.com/Miku0139oao/aster-core/constant"
	"github.com/Miku0139oao/aster-core/hub/executor"
	"github.com/Miku0139oao/aster-core/listener"
	LC "github.com/Miku0139oao/aster-core/listener/config"
	"github.com/Miku0139oao/aster-core/log"
	"github.com/Miku0139oao/aster-core/tunnel"

	"github.com/metacubex/http"
	"github.com/metacubex/http/httptest"
	"github.com/stretchr/testify/require"
)

const (
	// plainTestConfig needs no DNS, no geo files and no state of an earlier run.
	plainTestConfig = "mode: rule\nlog-level: warning\nprofile:\n  store-selected: false\ndns:\n  enable: false\n"
	asterTestConfig = plainTestConfig + "aster:\n  secret: fedcba9876543210fedcba9876543210\n  managed-listeners: []\n"
	brokenConfig    = "mode: [\n"
)

// useConfigFile makes a new file with content the current configuration file and
// puts the state that applying and patching configurations changes back at the
// end of the test. It returns the path of the file.
func useConfigFile(t *testing.T, content string) string {
	t.Helper()
	previousHome, previousConfig := C.Path.HomeDir(), C.Path.Config()
	previousState := savePatchConfigState()
	previousLevel := log.Level()
	// Applying a configuration changes the settings of the shared updater in place.
	previousUpdater := updater.DefaultUiUpdater
	updater.DefaultUiUpdater = &updater.UIUpdater{}
	proxies, providers := tunnel.Proxies(), tunnel.Providers()
	rules, ruleProviders := tunnel.Rules(), tunnel.RuleProviders()
	hostMapper, service := resolver.DefaultHostMapper, resolver.DefaultService
	defaultResolver := resolver.DefaultResolver
	proxyResolver, directResolver := resolver.ProxyServerHostResolver, resolver.DirectHostResolver
	t.Cleanup(func() {
		restorePatchConfigState(previousState)
		tunnel.UpdateProxies(proxies, providers)
		tunnel.UpdateRules(rules, nil, ruleProviders)
		resolver.DefaultHostMapper, resolver.DefaultService = hostMapper, service
		resolver.DefaultResolver = defaultResolver
		resolver.ProxyServerHostResolver, resolver.DirectHostResolver = proxyResolver, directResolver
		updater.DefaultUiUpdater = previousUpdater
		log.SetLevel(previousLevel)
		C.SetHomeDir(previousHome)
		C.SetConfig(previousConfig)
	})

	home := t.TempDir()
	path := filepath.Join(home, "config.yaml")
	require.NoError(t, os.WriteFile(path, []byte(content), 0o600))
	C.SetHomeDir(home)
	C.SetConfig(path)
	listener.LastTunConf = LC.Tun{}
	listener.SetAllowLan(false)
	listener.SetBindAddress("*")
	return path
}

func putConfigs(t *testing.T, handler http.Handler, path, payload, secret string) *httptest.ResponseRecorder {
	t.Helper()
	body, err := json.Marshal(map[string]string{"path": path, "payload": payload})
	require.NoError(t, err)
	request := httptest.NewRequest(http.MethodPut, "http://controller.example/configs", strings.NewReader(string(body)))
	if secret != "" {
		request.Header.Set("Authorization", "Bearer "+secret)
	}
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	return response
}

func patchConfigsWith(query, body string) *httptest.ResponseRecorder {
	request := httptest.NewRequest(http.MethodPatch, "http://controller.example/configs"+query, strings.NewReader(body))
	response := httptest.NewRecorder()
	patchConfigs(response, request)
	return response
}

func TestUnauthenticatedPayloadCannotReplaceAster(t *testing.T) {
	requireRefused := func(t *testing.T, handler http.Handler, configPath string) {
		t.Helper()
		other := filepath.Join(filepath.Dir(configPath), "other.yaml")
		require.NoError(t, os.WriteFile(other, []byte(plainTestConfig), 0o600))
		for _, test := range []struct{ name, path, payload string }{
			{name: "payload", payload: plainTestConfig},
			{name: "payload with aster", payload: asterTestConfig},
			{name: "payload next to the current file", path: configPath, payload: plainTestConfig},
			{name: "another file", path: other},
		} {
			response := putConfigs(t, handler, test.path, test.payload, "")
			require.Equal(t, http.StatusForbidden, response.Code, "%s: %s", test.name, response.Body)
			require.Contains(t, decodeHTTPError(t, response).Message, "requires a controller secret", test.name)
		}
	}
	// Passing the check with a broken file ends in a parse error, which leaves
	// Aster as it is.
	requireCurrentFileAccepted := func(t *testing.T, handler http.Handler, configPath string, status int) {
		t.Helper()
		paths := []string{"", configPath, filepath.Dir(configPath) + "/./config.yaml"}
		if runtime.GOOS == "windows" {
			paths = append(paths, strings.ToUpper(configPath))
		}
		for _, path := range paths {
			response := putConfigs(t, handler, path, "", "")
			require.Equal(t, status, response.Code, "%q: %s", path, response.Body)
		}
	}

	t.Run("Aster enabled", func(t *testing.T) {
		managed := setupAsterRouteTest(t)
		configPath := useConfigFile(t, brokenConfig)
		users := managed.CurrentManagedUsers()
		handler := router(false, "", "", Cors{}, asterRoutePolicy{adminAllowed: true})

		requireRefused(t, handler, configPath)
		requireCurrentFileAccepted(t, handler, configPath, http.StatusBadRequest)
		require.Equal(t, http.StatusOK, serveAsterAdmin(handler, http.MethodGet, "/api/admin/overview", "").Code, "the Aster secret must stay valid")
		require.Equal(t, users, managed.CurrentManagedUsers())
	})

	t.Run("Aster failed closed", func(t *testing.T) {
		managed := setupAsterRouteTest(t)
		configPath := useConfigFile(t, plainTestConfig)
		require.NoError(t, asterManager.Default.FailClosed([]string{managed.name}))
		require.False(t, asterManager.Default.Enabled())
		handler := router(false, "", "", Cors{}, asterRoutePolicy{adminAllowed: true, asterConfigured: true})

		requireRefused(t, handler, configPath)
		requireCurrentFileAccepted(t, handler, configPath, http.StatusNoContent)
	})

	t.Run("controller secret", func(t *testing.T) {
		const secret = "controller-secret"
		setupAsterRouteTest(t)
		useConfigFile(t, brokenConfig)
		handler := router(false, secret, "", Cors{}, asterRoutePolicy{adminAllowed: true, asterConfigured: true})

		require.Equal(t, http.StatusUnauthorized, putConfigs(t, handler, "", plainTestConfig, "").Code)
		require.True(t, asterManager.Default.Enabled())
		response := putConfigs(t, handler, "", plainTestConfig, secret)
		require.Equal(t, http.StatusNoContent, response.Code, response.Body.String())
		require.False(t, asterManager.Default.Enabled(), "the payload has no aster section")
	})

	t.Run("Aster disabled", func(t *testing.T) {
		useConfigFile(t, brokenConfig)
		require.False(t, asterManager.Default.Enabled())
		handler := router(false, "", "", Cors{}, asterRoutePolicy{adminAllowed: true})

		response := putConfigs(t, handler, "", plainTestConfig, "")
		require.Equal(t, http.StatusNoContent, response.Code, response.Body.String())
		require.Equal(t, http.StatusBadRequest, putConfigs(t, handler, "", brokenConfig, "").Code)

		response = putConfigs(t, handler, "", asterTestConfig, "")
		require.Equal(t, http.StatusForbidden, response.Code, response.Body.String())
		require.False(t, asterManager.Default.Enabled())
	})

	t.Run("Aster disabled with another file", func(t *testing.T) {
		// The invalid rule ends every accepted request in a parse error, so that
		// Aster is never activated by this test.
		const asterWithInvalidRule = asterTestConfig + "rules:\n  - not-a-valid-rule\n"
		configPath := useConfigFile(t, asterWithInvalidRule)
		require.False(t, asterManager.Default.Enabled())
		handler := router(false, "", "", Cors{}, asterRoutePolicy{adminAllowed: true})
		other := filepath.Join(filepath.Dir(configPath), "other.yaml")
		putOther := func(content string) *httptest.ResponseRecorder {
			t.Helper()
			require.NoError(t, os.WriteFile(other, []byte(content), 0o600))
			return putConfigs(t, handler, other, "", "")
		}

		for _, content := range []string{asterTestConfig, asterWithInvalidRule} {
			response := putOther(content)
			require.Equal(t, http.StatusForbidden, response.Code, response.Body.String())
			require.Contains(t, decodeHTTPError(t, response).Message, "requires a controller secret")
			require.False(t, asterManager.Default.Enabled())
		}

		// Neither the current file nor a request with the secret is restricted.
		for _, path := range []string{"", configPath} {
			response := putConfigs(t, handler, path, "", "")
			require.Equal(t, http.StatusBadRequest, response.Code, response.Body.String())
		}
		response := putConfigs(t, http.HandlerFunc(updateConfigs), other, "", "")
		require.Equal(t, http.StatusBadRequest, response.Code, response.Body.String())

		response = putOther(plainTestConfig)
		require.Equal(t, http.StatusNoContent, response.Code, response.Body.String())
		require.True(t, executor.LastApply().OK)

		response = putOther("")
		require.Equal(t, http.StatusBadRequest, response.Code, response.Body.String())
		require.Contains(t, decodeHTTPError(t, response).Message, "is empty")
		require.False(t, executor.LastApply().OK)
		require.Equal(t, http.StatusBadRequest, putOther(brokenConfig).Code)

		require.NoError(t, os.Remove(other))
		require.Equal(t, http.StatusBadRequest, putConfigs(t, handler, other, "", "").Code)
	})
}

func TestReloadReportsRestartRequired(t *testing.T) {
	useConfigFile(t, plainTestConfig)
	withController := func(secret, origin string) string {
		return plainTestConfig + "secret: " + secret + "\nexternal-controller-cors:\n  allow-origins:\n    - " + origin + "\n"
	}
	started := withController("first-secret-value", "https://first.example.com")
	setBaseline := func(content string) {
		cfg, err := executor.ParseWithBytes([]byte(content))
		require.NoError(t, err)
		executor.SetControllerBaseline(cfg)
	}
	t.Cleanup(func() { setBaseline(plainTestConfig) })
	setBaseline(started)
	put := func(payload string) *httptest.ResponseRecorder {
		return putConfigs(t, http.HandlerFunc(updateConfigs), "", payload, "")
	}

	response := put(started)
	require.Equal(t, http.StatusNoContent, response.Code, response.Body.String())
	require.Empty(t, response.Header().Values(headerRestartRequired))

	response = put(withController("second-secret-value", "https://second.example.com"))
	require.Equal(t, http.StatusNoContent, response.Code, response.Body.String())
	require.Equal(t, []string{"secret,external-controller-cors"}, response.Header().Values(headerRestartRequired), "only names may be reported")
	require.Empty(t, response.Body.String())

	response = put(brokenConfig)
	require.Equal(t, http.StatusBadRequest, response.Code)
	require.Empty(t, response.Header().Values(headerRestartRequired))

	response = put(started)
	require.Equal(t, http.StatusNoContent, response.Code, response.Body.String())
	require.Empty(t, response.Header().Values(headerRestartRequired))
}

func occupyLoopbackPort(t *testing.T) (net.Listener, int) {
	t.Helper()
	occupied, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = occupied.Close() })
	return occupied, occupied.Addr().(*net.TCPAddr).Port
}

func requireLoopbackPortOpen(t *testing.T, port int) {
	t.Helper()
	conn, err := net.DialTimeout("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(port)), 5*time.Second)
	require.NoError(t, err)
	require.NoError(t, conn.Close())
}

func TestPatchReportsPortConflict(t *testing.T) {
	useConfigFile(t, plainTestConfig)
	port := reserveLoopbackPort(t)
	response := patchConfigsWith("", fmt.Sprintf(`{"port":%d}`, port))
	require.Equal(t, http.StatusNoContent, response.Code, response.Body.String())
	require.Empty(t, response.Header().Values(headerWarning))

	_, occupiedPort := occupyLoopbackPort(t)
	requireConflict := func(message string) {
		t.Helper()
		require.True(t, strings.HasPrefix(message, "port: "), message)
		require.Contains(t, message, strconv.Itoa(occupiedPort))
	}

	response = patchConfigsWith("", fmt.Sprintf(`{"port":%d,"mode":"global"}`, occupiedPort))
	require.Equal(t, http.StatusNoContent, response.Code, response.Body.String())
	requireConflict(response.Header().Get(headerWarning))
	require.Equal(t, tunnel.Global, tunnel.Mode(), "the other fields must still be applied")
	require.Equal(t, port, executor.GetGeneral().Port)
	requireLoopbackPortOpen(t, port)

	response = patchConfigsWith("?strict=true", fmt.Sprintf(`{"port":%d,"mode":"direct"}`, occupiedPort))
	require.Equal(t, http.StatusInternalServerError, response.Code)
	requireConflict(decodeHTTPError(t, response).Message)
	require.Equal(t, tunnel.Direct, tunnel.Mode(), "the other fields must still be applied")
	require.Equal(t, port, executor.GetGeneral().Port)
	requireLoopbackPortOpen(t, port)
}

func TestPatchAfterFailureKeepsPort(t *testing.T) {
	useConfigFile(t, plainTestConfig)
	occupied, port := occupyLoopbackPort(t)

	response := patchConfigsWith("", fmt.Sprintf(`{"port":%d}`, port))
	require.Equal(t, http.StatusNoContent, response.Code, response.Body.String())
	require.NotEmpty(t, response.Header().Get(headerWarning))
	require.Zero(t, executor.GetGeneral().Port)

	// The port fails again, but this request has nothing to do with it.
	response = patchConfigsWith("?strict=true", `{"mode":"global"}`)
	require.Equal(t, http.StatusNoContent, response.Code, response.Body.String())
	require.Empty(t, response.Header().Values(headerWarning))
	require.Equal(t, port, listener.GetRequestedPorts().Port)

	// These settings decide where every port listens.
	for _, body := range []string{`{"allow-lan":false}`, `{"bind-address":"*"}`} {
		response = patchConfigsWith("", body)
		require.Equal(t, http.StatusNoContent, response.Code, response.Body.String())
		require.True(t, strings.HasPrefix(response.Header().Get(headerWarning), "port: "), body)
	}

	require.NoError(t, occupied.Close())
	response = patchConfigsWith("", `{"mode":"direct"}`)
	require.Equal(t, http.StatusNoContent, response.Code, response.Body.String())
	require.Equal(t, port, executor.GetGeneral().Port, "the port must be opened as soon as it is free")
	requireLoopbackPortOpen(t, port)

	response = patchConfigsWith("", `{"port":0}`)
	require.Equal(t, http.StatusNoContent, response.Code, response.Body.String())
	response = patchConfigsWith("", `{"mode":"direct"}`)
	require.Equal(t, http.StatusNoContent, response.Code, response.Body.String())
	require.Zero(t, executor.GetGeneral().Port, "a port that was turned off must stay off")
}

func TestPatchStrictRejectsUnknownFields(t *testing.T) {
	useConfigFile(t, plainTestConfig)
	tunnel.SetMode(tunnel.Rule)

	for field, body := range map[string]string{
		"dns":   `{"mode":"global","dns":{}}`,
		"bogus": `{"mode":"global","tun":{"bogus":1}}`,
	} {
		response := patchConfigsWith("?strict=true", body)
		require.Equal(t, http.StatusBadRequest, response.Code)
		require.Equal(t, HTTPError{
			Message: "Body invalid",
			Detail:  fmt.Sprintf("unknown field %q; use PUT /configs to replace the full configuration", field),
		}, decodeHTTPError(t, response))
		require.Equal(t, tunnel.Rule, tunnel.Mode(), "a rejected request must not change anything")
	}

	response := patchConfigsWith("?strict=true", `{"mode":"global"}`)
	require.Equal(t, http.StatusNoContent, response.Code, response.Body.String())
	require.Equal(t, tunnel.Global, tunnel.Mode())

	response = patchConfigsWith("", `{"mode":"direct","dns":{}}`)
	require.Equal(t, http.StatusNoContent, response.Code, response.Body.String())
	require.Equal(t, tunnel.Direct, tunnel.Mode())
}

func TestConfigsBodyErrorDetail(t *testing.T) {
	useConfigFile(t, plainTestConfig)
	oversized := `{"bind-address":"` + strings.Repeat("a", requestBodyLimit) + `"}`
	for _, query := range []string{"", "?strict=true"} {
		for _, test := range []struct{ body, detail string }{
			{body: `{"port":"7890"}`, detail: `field "port" must be of type int`},
			{body: `{"tun":{"enable":1}}`, detail: `field "tun.enable" must be of type bool`},
			{body: "", detail: "request body is empty"},
		} {
			response := patchConfigsWith(query, test.body)
			require.Equal(t, http.StatusBadRequest, response.Code)
			require.Equal(t, HTTPError{Message: "Body invalid", Detail: test.detail}, decodeHTTPError(t, response))
		}

		response := patchConfigsWith(query, "null")
		require.Equal(t, http.StatusBadRequest, response.Code)
		require.Equal(t, HTTPError{Message: "Body invalid", Detail: "request body must be a JSON object"}, decodeHTTPError(t, response))

		response = patchConfigsWith(query, oversized)
		require.Equal(t, http.StatusRequestEntityTooLarge, response.Code)
		require.Equal(t, "request body exceeds 1048576 bytes", decodeHTTPError(t, response).Detail)
	}

	request := httptest.NewRequest(http.MethodPut, "http://controller.example/configs", strings.NewReader(`{"payload":1}`))
	response := httptest.NewRecorder()
	updateConfigs(response, request)
	require.Equal(t, http.StatusBadRequest, response.Code)
	require.Equal(t, HTTPError{Message: "Body invalid", Detail: `field "payload" must be of type string`}, decodeHTTPError(t, response))
}

func TestWarningText(t *testing.T) {
	require.Equal(t, "port: taken; mixed-port: taken", warningText([]string{"port: taken", "mixed-port: taken"}))
	require.Equal(t, "first  X-Other: 1 second third", warningText([]string{"first\r\nX-Other: 1\nsecond\x00third"}))

	limit := strings.Repeat("a", 512)
	require.Equal(t, limit, warningText([]string{limit}))
	require.Equal(t, limit, warningText([]string{limit + "b"}))

	// Three bytes per character, so the limit falls inside of one.
	long := warningText([]string{strings.Repeat("埠", 300), "second\nline"})
	require.Equal(t, strings.Repeat("埠", 170), long)
	require.True(t, utf8.ValidString(long))
	require.Equal(t, -1, strings.IndexFunc(long, unicode.IsControl))
}

func TestPatchConfigsRejectsNullBody(t *testing.T) {
	request := httptest.NewRequest(http.MethodPatch, "http://controller.example/configs", strings.NewReader("null"))
	response := httptest.NewRecorder()

	require.NotPanics(t, func() { patchConfigs(response, request) })
	require.Equal(t, http.StatusBadRequest, response.Code)
}

func TestPatchConfigsRejectsOversizedBodyWith413(t *testing.T) {
	body := `{"bind-address":"` + strings.Repeat("a", requestBodyLimit) + `"}`
	request := httptest.NewRequest(http.MethodPatch, "http://controller.example/configs", strings.NewReader(body))
	response := httptest.NewRecorder()

	patchConfigs(response, request)
	require.Equal(t, http.StatusRequestEntityTooLarge, response.Code)
}

func TestPatchConfigsRejectsUnsupportedGSOMaxSize(t *testing.T) {
	previous := listener.LastTunConf
	t.Cleanup(func() { listener.LastTunConf = previous })
	listener.LastTunConf = LC.Tun{}

	request := httptest.NewRequest(http.MethodPatch, "http://controller.example/configs", strings.NewReader(`{"tun":{"gso-max-size":32768}}`))
	response := httptest.NewRecorder()

	patchConfigs(response, request)

	require.Equal(t, http.StatusBadRequest, response.Code)
	require.Contains(t, response.Body.String(), "gso-max-size")
	require.Zero(t, listener.LastTunConf.GSOMaxSize, "rejected gso-max-size must not persist")
}

func TestPatchConfigsAcceptsGSOMaxSize65536(t *testing.T) {
	previous := listener.LastTunConf
	t.Cleanup(func() { listener.LastTunConf = previous })
	listener.LastTunConf = LC.Tun{}

	request := httptest.NewRequest(http.MethodPatch, "http://controller.example/configs", strings.NewReader(`{"tun":{"gso-max-size":65536}}`))
	response := httptest.NewRecorder()

	patchConfigs(response, request)

	require.Equal(t, http.StatusNoContent, response.Code, response.Body.String())
	require.Equal(t, uint32(65536), listener.LastTunConf.GSOMaxSize)
}

func TestUpdateConfigsAcceptsPayloadLargerThanSmallBodyLimit(t *testing.T) {
	useConfigFile(t, plainTestConfig)

	// A large comment keeps the YAML valid while pushing the JSON payload past
	// the 1 MiB limit used for small control-plane commands.
	payload := "mode: direct\nipv6: true\nlog-level: warning\nprofile:\n  store-selected: false\ndns:\n  enable: false\n#" +
		strings.Repeat("a", requestBodyLimit) + "\n"
	body, err := jsonStringBody(payload)
	require.NoError(t, err)
	require.Greater(t, len(body), requestBodyLimit)

	request := httptest.NewRequest(http.MethodPut, "http://controller.example/configs", strings.NewReader(body))
	response := httptest.NewRecorder()
	updateConfigs(response, request)

	require.Equal(t, http.StatusNoContent, response.Code, response.Body.String())
}

func TestUpdateConfigsRejectsOversizedPayloadWith413(t *testing.T) {
	body := `{"path":"` + strings.Repeat("a", configPayloadBodyLimit) + `"}`
	request := httptest.NewRequest(http.MethodPut, "http://controller.example/configs", strings.NewReader(body))
	response := httptest.NewRecorder()

	updateConfigs(response, request)
	require.Equal(t, http.StatusRequestEntityTooLarge, response.Code)
}
