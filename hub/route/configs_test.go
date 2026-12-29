package route

import (
	"strings"
	"testing"

	"github.com/Miku0139oao/aster-core/component/resolver"
	"github.com/Miku0139oao/aster-core/listener"
	LC "github.com/Miku0139oao/aster-core/listener/config"

	"github.com/metacubex/http"
	"github.com/metacubex/http/httptest"
	"github.com/stretchr/testify/require"
)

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
	previous := savePatchConfigState()
	t.Cleanup(func() { restorePatchConfigState(previous) })
	previousHostMapper := resolver.DefaultHostMapper
	previousService := resolver.DefaultService
	previousProxyResolver := resolver.ProxyServerHostResolver
	previousDirectResolver := resolver.DirectHostResolver
	t.Cleanup(func() {
		resolver.DefaultHostMapper = previousHostMapper
		resolver.DefaultService = previousService
		resolver.ProxyServerHostResolver = previousProxyResolver
		resolver.DirectHostResolver = previousDirectResolver
	})
	listener.LastTunConf = LC.Tun{}
	listener.SetAllowLan(false)
	listener.SetBindAddress("*")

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
