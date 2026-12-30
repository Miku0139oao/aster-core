package route

import (
	"crypto/ecdh"
	"crypto/rand"
	"encoding/base64"
	"strconv"
	"strings"
	"testing"

	"github.com/Miku0139oao/aster-core/adapter"
	"github.com/Miku0139oao/aster-core/common/yaml"
	asterManager "github.com/Miku0139oao/aster-core/component/aster"
	C "github.com/Miku0139oao/aster-core/constant"
	"github.com/Miku0139oao/aster-core/listener"
	LI "github.com/Miku0139oao/aster-core/listener/inbound"

	"github.com/metacubex/http"
	"github.com/metacubex/http/httptest"
	"github.com/stretchr/testify/require"
)

const (
	asterSubscriptionTestBaseURL = "https://controller.example"
	asterSubscriptionTestUUID    = "6d27a52f-4539-4ac1-9bd4-b8e05e53c197"
)

// asterSubscriptionTestListener is a managed listener with a real option, which
// share links are built from.
type asterSubscriptionTestListener struct {
	*asterRouteTestListener
	schema  C.ManagedUserSchema
	config  C.InboundConfig
	address string
}

func (l *asterSubscriptionTestListener) ManagedUserSchema() C.ManagedUserSchema { return l.schema }
func (l *asterSubscriptionTestListener) Config() C.InboundConfig                { return l.config }
func (l *asterSubscriptionTestListener) Address() string                        { return l.address }

func newAsterVLESSTestListener(option *LI.VlessOption, address string) *asterSubscriptionTestListener {
	option.NameStr = "vless-in"
	return &asterSubscriptionTestListener{
		asterRouteTestListener: &asterRouteTestListener{
			name:       option.NameStr,
			configured: []C.ManagedUser{{PrincipalID: "alice", Name: "alice", UUID: asterSubscriptionTestUUID}},
		},
		schema:  C.ManagedUserSchema{Protocol: "vless", Credential: "uuid", Flow: true},
		config:  option,
		address: address,
	}
}

func newAsterAnyTLSTestListener(option *LI.AnyTLSOption, address string) *asterSubscriptionTestListener {
	option.NameStr = "anytls-in"
	return &asterSubscriptionTestListener{
		asterRouteTestListener: &asterRouteTestListener{
			name:       option.NameStr,
			configured: []C.ManagedUser{{PrincipalID: "alice", Name: "alice", Password: "correct horse battery staple"}},
		},
		schema:  C.ManagedUserSchema{Protocol: "anytls", Credential: "password"},
		config:  option,
		address: address,
	}
}

// setupAsterSubscriptionTest manages a single listener and returns its only user
// together with the subscription token.
func setupAsterSubscriptionTest(t *testing.T, managed *asterSubscriptionTestListener, publicBaseURL string) (handler http.Handler, userID, token string) {
	t.Helper()
	require.NoError(t, listener.PatchInboundListeners(map[string]C.InboundListener{managed.name: managed}, nil, true))
	t.Cleanup(func() {
		_ = listener.PatchInboundListeners(map[string]C.InboundListener{}, nil, true)
	})
	require.NoError(t, asterManager.Default.Configure(&asterManager.Config{
		Secret:           "0123456789abcdef0123456789abcdef",
		PublicBaseURL:    publicBaseURL,
		StorePath:        asterTestStorePath(t),
		ManagedListeners: []string{managed.name},
	}))
	t.Cleanup(func() { _ = asterManager.Default.Configure(nil) })

	records, err := asterManager.Default.ListUserRecords(managed.name)
	require.NoError(t, err)
	require.Len(t, records, 1)
	token, err = asterManager.Default.SubscriptionToken(records[0].User.ID)
	require.NoError(t, err)
	return router(false, "", "", Cors{}, asterRoutePolicy{adminAllowed: true}), records[0].User.ID, token
}

func requestAsterSubscription(handler http.Handler, method, token, query string) *httptest.ResponseRecorder {
	request := httptest.NewRequest(method, "http://controller.example/sub/aster/"+token+query, nil)
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	return response
}

func TestSubscriptionUnavailableReason(t *testing.T) {
	disableUser := func(t *testing.T, userID string) {
		_, revision, err := asterManager.Default.GetUser(userID)
		require.NoError(t, err)
		enabled := false
		_, _, err = asterManager.Default.UpdateUser(userID, asterManager.UpdateUserInput{Enabled: &enabled}, revision)
		require.NoError(t, err)
	}
	removeListener := func(t *testing.T, _ string) {
		require.NoError(t, listener.PatchInboundListeners(map[string]C.InboundListener{}, nil, true))
	}
	const address = "127.0.0.1:443"
	tests := []struct {
		want          string
		managed       *asterSubscriptionTestListener
		publicBaseURL string
		prepare       func(t *testing.T, userID string)
	}{
		{
			want:    "no_public_base_url",
			managed: newAsterVLESSTestListener(&LI.VlessOption{}, address),
		},
		{
			want:          "user_disabled",
			managed:       newAsterVLESSTestListener(&LI.VlessOption{}, address),
			publicBaseURL: asterSubscriptionTestBaseURL,
			prepare:       disableUser,
		},
		{
			want:          "not_managed",
			managed:       newAsterVLESSTestListener(&LI.VlessOption{}, address),
			publicBaseURL: asterSubscriptionTestBaseURL,
			prepare:       removeListener,
		},
		{
			want: "unsupported_protocol",
			managed: newAsterVLESSTestListener(&LI.VlessOption{
				XHTTPConfig: LI.XHTTPConfig{Path: "/x", SessionKey: "session"},
			}, address),
			publicBaseURL: asterSubscriptionTestBaseURL,
		},
		{
			want:          "unsupported_security",
			managed:       newAsterAnyTLSTestListener(&LI.AnyTLSOption{}, address),
			publicBaseURL: asterSubscriptionTestBaseURL,
		},
		{
			want:          "no_port",
			managed:       newAsterVLESSTestListener(&LI.VlessOption{}, ""),
			publicBaseURL: asterSubscriptionTestBaseURL,
		},
	}
	for _, test := range tests {
		t.Run(test.want, func(t *testing.T) {
			handler, userID, _ := setupAsterSubscriptionTest(t, test.managed, test.publicBaseURL)
			if test.prepare != nil {
				test.prepare(t, userID)
			}

			response := serveAsterAdmin(handler, http.MethodGet, "/api/admin/users/"+userID, "")
			require.Equal(t, http.StatusOK, response.Code, response.Body.String())
			require.Equal(t, test.want, decodeAsterMutation(t, response).SubscriptionURLUnavailable)
			require.NotContains(t, response.Body.String(), `"subscription_url":`)

			response = serveAsterAdmin(handler, http.MethodPost, "/api/admin/users/"+userID+"/rotate-subscription", "")
			require.Equal(t, http.StatusOK, response.Code, response.Body.String())
			rotated := decodeAsterMutation(t, response)
			require.Positive(t, rotated.Revision)
			require.Equal(t, test.want, rotated.SubscriptionURLUnavailable)
			require.Contains(t, response.Body.String(), `"subscription_url":""`)

			// The holder of the token must not learn the reason.
			token, err := asterManager.Default.SubscriptionToken(userID)
			require.NoError(t, err)
			for _, query := range []string{"", "?format=clash"} {
				response = requestAsterSubscription(handler, http.MethodGet, token, query)
				require.Equal(t, http.StatusNotFound, response.Code)
				require.NotContains(t, response.Body.String(), test.want)
			}
		})
	}
}

func TestSubscriptionURLHasNoUnavailableReason(t *testing.T) {
	managed := newAsterVLESSTestListener(&LI.VlessOption{}, "127.0.0.1:443")
	handler, userID, token := setupAsterSubscriptionTest(t, managed, asterSubscriptionTestBaseURL)

	response := serveAsterAdmin(handler, http.MethodGet, "/api/admin/users/"+userID, "")
	require.Equal(t, http.StatusOK, response.Code)
	require.Equal(t, asterSubscriptionTestBaseURL+"/sub/aster/"+token, decodeAsterMutation(t, response).SubscriptionURL)
	require.NotContains(t, response.Body.String(), "subscription_url_unavailable")

	response = serveAsterAdmin(handler, http.MethodPost, "/api/admin/users/"+userID+"/rotate-subscription", "")
	require.Equal(t, http.StatusOK, response.Code)
	rotated := decodeAsterMutation(t, response).SubscriptionURL
	require.True(t, strings.HasPrefix(rotated, asterSubscriptionTestBaseURL+"/sub/aster/"), rotated)
	require.NotContains(t, rotated, token)
	require.NotContains(t, response.Body.String(), "subscription_url_unavailable")

	response = serveAsterAdmin(handler, http.MethodPost, "/api/admin/users", `{"inbound":"vless-in","name":"bob","enabled":false}`)
	require.Equal(t, http.StatusCreated, response.Code, response.Body.String())
	require.Equal(t, "user_disabled", decodeAsterMutation(t, response).SubscriptionURLUnavailable)
}

func TestSubscriptionClashFormat(t *testing.T) {
	privateKey, err := ecdh.X25519().GenerateKey(rand.Reader)
	require.NoError(t, err)
	publicKey := base64.RawURLEncoding.EncodeToString(privateKey.PublicKey().Bytes())
	reality := LI.RealityConfig{
		PrivateKey:  base64.RawURLEncoding.EncodeToString(privateKey.Bytes()),
		ShortID:     []string{"0123456789abcdef"},
		ServerNames: []string{"reality.example.com"},
	}
	vless := newAsterVLESSTestListener(&LI.VlessOption{RealityConfig: reality}, "0.0.0.0:8443")
	vless.configured[0].Flow = "xtls-rprx-vision"

	for _, test := range []struct {
		managed   *asterSubscriptionTestListener
		proxyType C.AdapterType
		sniKey    string
	}{
		{managed: vless, proxyType: C.Vless, sniKey: "servername"},
		{managed: newAsterAnyTLSTestListener(&LI.AnyTLSOption{RealityConfig: reality}, "0.0.0.0:8443"), proxyType: C.AnyTLS, sniKey: "sni"},
	} {
		t.Run(test.managed.name, func(t *testing.T) {
			handler, userID, token := setupAsterSubscriptionTest(t, test.managed, asterSubscriptionTestBaseURL)
			asterManager.Default.RecordTraffic(test.managed.name, userID, 1024, 4096)

			response := requestAsterSubscription(handler, http.MethodGet, token, "?format=clash")
			require.Equal(t, http.StatusOK, response.Code, response.Body.String())
			require.Equal(t, "text/yaml; charset=utf-8", response.Header().Get("Content-Type"))
			require.Equal(t, "no-store", response.Header().Get("Cache-Control"))
			require.Equal(t, "upload=1024; download=4096", response.Header().Get("Subscription-Userinfo"))
			require.Equal(t, "base64:YWxpY2U=", response.Header().Get("Profile-Title"))
			require.Equal(t, strconv.Itoa(response.Body.Len()), response.Header().Get("Content-Length"))

			var document struct {
				Proxies []map[string]any `yaml:"proxies"`
			}
			require.NoError(t, yaml.Unmarshal(response.Body.Bytes(), &document))
			require.Len(t, document.Proxies, 1)
			node := document.Proxies[0]
			require.Equal(t, "reality.example.com", node[test.sniKey])
			realityOpts, ok := node["reality-opts"].(map[string]any)
			require.True(t, ok)
			require.Equal(t, publicKey, realityOpts["public-key"])
			require.Equal(t, "0123456789abcdef", realityOpts["short-id"])

			proxy, err := adapter.ParseProxy(node)
			require.NoError(t, err)
			t.Cleanup(func() { _ = proxy.Close() })
			require.Equal(t, test.managed.name+" - alice", proxy.Name())
			require.Equal(t, test.proxyType, proxy.Type())
			require.Equal(t, "controller.example:8443", proxy.Addr())
		})
	}
}

func TestSubscriptionDefaultFormatIsUnchanged(t *testing.T) {
	managed := newAsterVLESSTestListener(&LI.VlessOption{}, "0.0.0.0:8443")
	handler, _, token := setupAsterSubscriptionTest(t, managed, asterSubscriptionTestBaseURL)
	want := base64.StdEncoding.EncodeToString([]byte(
		"vless://" + asterSubscriptionTestUUID + "@controller.example:8443?encryption=none&type=tcp#vless-in%20-%20alice",
	))

	for _, query := range []string{"", "?format="} {
		response := requestAsterSubscription(handler, http.MethodGet, token, query)
		require.Equal(t, http.StatusOK, response.Code)
		require.Equal(t, want, response.Body.String())
		require.Equal(t, "text/plain; charset=utf-8", response.Header().Get("Content-Type"))
		require.Equal(t, "no-store", response.Header().Get("Cache-Control"))
		require.Equal(t, "upload=0; download=0", response.Header().Get("Subscription-Userinfo"))
		require.Equal(t, "base64:YWxpY2U=", response.Header().Get("Profile-Title"))
	}
}

func TestSubscriptionRejectsUnknownFormat(t *testing.T) {
	managed := newAsterVLESSTestListener(&LI.VlessOption{}, "0.0.0.0:8443")
	handler, _, token := setupAsterSubscriptionTest(t, managed, asterSubscriptionTestBaseURL)

	for _, candidate := range []string{token, "invalid"} {
		response := requestAsterSubscription(handler, http.MethodGet, candidate, "?format=surge")
		require.Equal(t, http.StatusBadRequest, response.Code)
		require.Equal(t, "unknown subscription format\n", response.Body.String())
		require.Equal(t, "text/plain; charset=utf-8", response.Header().Get("Content-Type"))
		require.Empty(t, response.Header().Get("Subscription-Userinfo"))
	}
	require.Equal(t, http.StatusNotFound, requestAsterSubscription(handler, http.MethodGet, "invalid", "?format=clash").Code)
}

func TestSubscriptionHeadMatchesGet(t *testing.T) {
	// The link converter adds a random user agent to WebSocket nodes, which must
	// not show up as a different document.
	managed := newAsterVLESSTestListener(&LI.VlessOption{WsPath: "/ws"}, "0.0.0.0:8443")
	handler, _, token := setupAsterSubscriptionTest(t, managed, asterSubscriptionTestBaseURL)

	for _, query := range []string{"", "?format=clash"} {
		first := requestAsterSubscription(handler, http.MethodGet, token, query)
		require.Equal(t, http.StatusOK, first.Code)
		require.Equal(t, strconv.Itoa(first.Body.Len()), first.Header().Get("Content-Length"))
		for range 5 {
			again := requestAsterSubscription(handler, http.MethodGet, token, query)
			require.Equal(t, first.Body.String(), again.Body.String())
			head := requestAsterSubscription(handler, http.MethodHead, token, query)
			require.Equal(t, http.StatusOK, head.Code)
			require.Zero(t, head.Body.Len())
			require.Equal(t, first.Header(), head.Header())
		}
	}
}

func TestSubscriptionWithoutClashNodeIsNotFound(t *testing.T) {
	// The listener has no address yet and its configured port range is not a port
	// a node can use.
	option := &LI.VlessOption{}
	option.Port = "443-445"
	handler, _, token := setupAsterSubscriptionTest(t, newAsterVLESSTestListener(option, ""), asterSubscriptionTestBaseURL)

	require.Equal(t, http.StatusOK, requestAsterSubscription(handler, http.MethodGet, token, "").Code)
	messages := captureAsterLog(t, func() {
		response := requestAsterSubscription(handler, http.MethodGet, token, "?format=clash")
		require.Equal(t, http.StatusNotFound, response.Code)
		require.Empty(t, response.Header().Get("Subscription-Userinfo"))
	})
	logged := strings.Join(messages, "\n")
	require.Contains(t, logged, "Encode Aster subscription")
	require.NotContains(t, logged, token)
	require.NotContains(t, logged, asterSubscriptionTestUUID)
}
