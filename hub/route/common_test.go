package route

import (
	"strings"
	"testing"

	"github.com/metacubex/http"
	"github.com/metacubex/http/httptest"
	"github.com/stretchr/testify/require"
)

// The controller must not buffer an unbounded request body into memory.
func TestDecodeRequestJSONRejectsOversizedBody(t *testing.T) {
	body := `{"path":"` + strings.Repeat("a", requestBodyLimit) + `"}`
	request := httptest.NewRequest(http.MethodPut, "/configs", strings.NewReader(body))
	recorder := httptest.NewRecorder()

	var decoded struct {
		Path string `json:"path"`
	}
	require.Error(t, decodeRequestJSON(recorder, request, &decoded))
}

func TestDecodeRequestJSONAcceptsBodyWithinLimit(t *testing.T) {
	request := httptest.NewRequest(http.MethodPut, "/configs", strings.NewReader(`{"path":"/etc/config.yaml"}`))
	recorder := httptest.NewRecorder()

	var decoded struct {
		Path string `json:"path"`
	}
	require.NoError(t, decodeRequestJSON(recorder, request, &decoded))
	require.Equal(t, "/etc/config.yaml", decoded.Path)
}

func TestBadBodyErrorDetail(t *testing.T) {
	const sentValue = "secret-value"
	for _, test := range []struct {
		name string
		body string
		want string
	}{
		{name: "field type", body: `{"mtu":"` + sentValue + `"}`, want: `field "mtu" must be of type uint32`},
		{name: "nested field type", body: `{"tun":{"device":["` + sentValue + `"]}}`, want: `field "tun.device" must be of type string`},
		{name: "not an object", body: `["` + sentValue + `"]`, want: "request body must be a JSON object"},
		{name: "empty", body: "", want: "request body is empty"},
		{name: "only white space", body: " \n", want: "request body is empty"},
		{name: "too large", body: `{"path":"` + sentValue + strings.Repeat("a", requestBodyLimit) + `"}`, want: "request body exceeds 1048576 bytes"},
		{name: "syntax", body: `{"path":` + sentValue + `}`, want: "request body is not valid JSON near byte "},
		{name: "truncated", body: `{"path":"` + sentValue, want: "request body ends before the JSON document is complete"},
	} {
		t.Run(test.name, func(t *testing.T) {
			request := httptest.NewRequest(http.MethodPut, "/configs", strings.NewReader(test.body))
			var decoded struct {
				Path string `json:"path"`
				MTU  uint32 `json:"mtu"`
				Tun  struct {
					Device string `json:"device"`
				} `json:"tun"`
			}
			err := decodeRequestJSON(httptest.NewRecorder(), request, &decoded)
			require.Error(t, err)

			httpErr := badBodyError(err)
			require.Equal(t, ErrBadRequest.Message, httpErr.Message)
			require.True(t, strings.HasPrefix(httpErr.Detail, test.want), httpErr.Detail)
			require.NotContains(t, httpErr.Detail, sentValue)
		})
	}
}
