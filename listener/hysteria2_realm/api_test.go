package hysteria2_realm

import (
	"strings"
	"testing"

	"github.com/metacubex/http"
	"github.com/metacubex/http/httptest"
	"github.com/stretchr/testify/require"
)

func TestAPIAuthenticatesToken(t *testing.T) {
	const token = "realm-token"
	const registerBody = `{"addresses":["192.0.2.1:443"]}`
	connectBody := `{"addresses":["192.0.2.1:443"],"nonce":"` + strings.Repeat("ab", nonceHexLength/2) +
		`","obfs":"` + strings.Repeat("cd", obfsHexLength/2) + `"}`

	for _, test := range []struct {
		name          string
		realmToken    string
		authorization string
		authorized    bool
	}{
		{name: "correct token", realmToken: token, authorization: "Bearer realm-token", authorized: true},
		{name: "wrong token with the same length", realmToken: token, authorization: "Bearer realm-t0ken"},
		{name: "shorter token", realmToken: token, authorization: "Bearer realm-toke"},
		{name: "longer token", realmToken: token, authorization: "Bearer realm-token1"},
		{name: "empty token", realmToken: token, authorization: "Bearer "},
		{name: "missing header", realmToken: token},
		{name: "other scheme", realmToken: token, authorization: "Basic realm-token"},
		{name: "missing scheme", realmToken: token, authorization: "realm-token"},
		{name: "nothing configured", authorization: "Bearer realm-token"},
		{name: "nothing configured with an empty token", authorization: "Bearer "},
		{name: "nothing configured without a header"},
	} {
		t.Run(test.name, func(t *testing.T) {
			s := newServer(serverConfig{
				realmToken:     test.realmToken,
				maxRealms:      DefaultMaxRealms,
				maxRealmsPerIP: DefaultMaxRealmsPerIP,
			})
			post := func(path, body string) *httptest.ResponseRecorder {
				request := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
				if test.authorization != "" {
					request.Header.Set("Authorization", test.authorization)
				}
				recorder := httptest.NewRecorder()
				s.routes().ServeHTTP(recorder, request)
				return recorder
			}

			register := post("/v1/registered", registerBody)
			// Nobody registered this realm, so an accepted token ends in 404.
			connect := post("/v1/unregistered/connect", connectBody)

			if test.authorized {
				require.Equal(t, http.StatusOK, register.Code)
				require.Contains(t, register.Body.String(), "session_id")
				require.Len(t, s.realms, 1)
				require.Equal(t, http.StatusNotFound, connect.Code)
				require.Contains(t, connect.Body.String(), errRealmNotFound)
				return
			}
			require.Equal(t, http.StatusUnauthorized, register.Code)
			require.Contains(t, register.Body.String(), errInvalidToken)
			require.Empty(t, s.realms)
			require.Equal(t, http.StatusUnauthorized, connect.Code)
			require.Contains(t, connect.Body.String(), errInvalidToken)
		})
	}
}
