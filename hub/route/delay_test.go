package route

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/url"
	"testing"
	"time"

	"github.com/Miku0139oao/aster-core/adapter"
	"github.com/Miku0139oao/aster-core/adapter/outbound"
	"github.com/Miku0139oao/aster-core/common/utils"
	C "github.com/Miku0139oao/aster-core/constant"

	"github.com/metacubex/http"
	"github.com/metacubex/http/httptest"
	"github.com/stretchr/testify/require"
)

const (
	delayFailedMessage  = "An error occurred in the delay test"
	invalidTimeoutError = `{"message":"Body invalid","detail":"query parameter \"timeout\" is required and must be 1-2147483647 (milliseconds)"}`
)

// stubDelayProxy answers delay tests without any network access.
type stubDelayProxy struct {
	C.Proxy
	test func(ctx context.Context) (uint16, error)
}

func (p stubDelayProxy) URLTest(ctx context.Context, _ string, _ utils.IntRanges[uint16]) (uint16, error) {
	return p.test(ctx)
}

func delayResult(delay uint16, err error) stubDelayProxy {
	return stubDelayProxy{test: func(context.Context) (uint16, error) { return delay, err }}
}

// serveProxy calls handler for a proxy that has already been looked up.
func serveProxy(handler http.HandlerFunc, proxy C.Proxy, request *http.Request) *httptest.ResponseRecorder {
	request = request.WithContext(context.WithValue(request.Context(), CtxKeyProxy, proxy))
	recorder := httptest.NewRecorder()
	handler(recorder, request)
	return recorder
}

func serveProxyDelay(proxy C.Proxy, query url.Values) *httptest.ResponseRecorder {
	return serveProxy(getProxyDelay, proxy, httptest.NewRequest(http.MethodGet, "/proxies/node/delay?"+query.Encode(), nil))
}

func decodeHTTPError(t *testing.T, recorder *httptest.ResponseRecorder) HTTPError {
	t.Helper()
	var decoded HTTPError
	require.NoError(t, json.Unmarshal(recorder.Body.Bytes(), &decoded), recorder.Body.String())
	return decoded
}

func TestDelayErrorDetail(t *testing.T) {
	const testURL = "https://user:secret-password@example.com/secret-path?token=secret-token"
	query := url.Values{"timeout": {"20000"}, "url": {testURL}}

	for name, delay := range map[string]uint16{"zero delay": 0, "non-zero delay": 12} {
		t.Run(name, func(t *testing.T) {
			recorder := serveProxyDelay(delayResult(delay, errors.New("authentication failed")), query)

			require.Equal(t, http.StatusServiceUnavailable, recorder.Code)
			require.Equal(t, HTTPError{Message: delayFailedMessage, Detail: "authentication failed"}, decodeHTTPError(t, recorder))
		})
	}

	t.Run("no cause", func(t *testing.T) {
		recorder := serveProxyDelay(delayResult(0, nil), query)

		require.Equal(t, http.StatusServiceUnavailable, recorder.Code)
		require.JSONEq(t, `{"message":"An error occurred in the delay test"}`, recorder.Body.String())
	})

	t.Run("address is redacted", func(t *testing.T) {
		cause := &url.Error{Op: "Head", URL: testURL, Err: errors.New("unexpected EOF")}
		recorder := serveProxyDelay(delayResult(0, cause), query)

		require.Equal(t, http.StatusServiceUnavailable, recorder.Code)
		detail := decodeHTTPError(t, recorder).Detail
		require.Contains(t, detail, "example.com")
		require.Contains(t, detail, "unexpected EOF")
		require.NotContains(t, detail, "secret")
	})

	t.Run("address of an unsupported scheme is redacted", func(t *testing.T) {
		recorder := serveProxyDelay(adapter.NewProxy(outbound.NewDirect()), url.Values{
			"timeout": {"20000"},
			"url":     {"ftp://example.com/secret-path?token=secret-token"},
		})

		require.Equal(t, http.StatusServiceUnavailable, recorder.Code)
		detail := decodeHTTPError(t, recorder).Detail
		require.Contains(t, detail, "ftp://example.com")
		require.NotContains(t, detail, "secret")
	})

	t.Run("connection refused", func(t *testing.T) {
		listener, err := net.Listen("tcp", "127.0.0.1:0")
		require.NoError(t, err)
		address := listener.Addr().String()
		require.NoError(t, listener.Close())

		recorder := serveProxyDelay(adapter.NewProxy(outbound.NewDirect()), url.Values{
			"timeout": {"20000"},
			"url":     {"http://" + address + "/"},
		})

		require.Equal(t, http.StatusServiceUnavailable, recorder.Code, recorder.Body.String())
		decoded := decodeHTTPError(t, recorder)
		require.Equal(t, delayFailedMessage, decoded.Message)
		require.Contains(t, decoded.Detail, address)
	})

	t.Run("timeout", func(t *testing.T) {
		proxy := stubDelayProxy{test: func(ctx context.Context) (uint16, error) {
			<-ctx.Done()
			return 0, ctx.Err()
		}}
		recorder := serveProxyDelay(proxy, url.Values{"timeout": {"1"}, "url": {testURL}})

		require.Equal(t, http.StatusGatewayTimeout, recorder.Code)
		require.JSONEq(t, `{"message":"Timeout"}`, recorder.Body.String())
	})

	t.Run("success", func(t *testing.T) {
		recorder := serveProxyDelay(delayResult(25, nil), query)

		require.Equal(t, http.StatusOK, recorder.Code)
		require.JSONEq(t, `{"delay":25}`, recorder.Body.String())
	})
}

func TestDelayTimeoutRange(t *testing.T) {
	endpoints := map[string]func(query string) *httptest.ResponseRecorder{
		"proxy": func(query string) *httptest.ResponseRecorder {
			return serveProxy(getProxyDelay, delayResult(25, nil), httptest.NewRequest(http.MethodGet, "/proxies/node/delay"+query, nil))
		},
		"group": func(query string) *httptest.ResponseRecorder {
			// A Selector keeps its selection, so this does not involve the cache.
			group := &stubSelectableGroup{name: "manual", groupType: C.Selector, fixed: "node-a"}
			return serveProxy(getGroupDelay, adapter.NewProxy(group), httptest.NewRequest(http.MethodGet, "/group/manual/delay"+query, nil))
		},
	}
	for name, serve := range endpoints {
		t.Run(name, func(t *testing.T) {
			for _, query := range []string{"", "?timeout=", "?timeout=0", "?timeout=-1", "?timeout=abc", "?timeout=2147483648"} {
				recorder := serve(query)
				require.Equal(t, http.StatusBadRequest, recorder.Code, query)
				require.JSONEq(t, invalidTimeoutError, recorder.Body.String(), query)
			}

			// longer than a 16 bit number of milliseconds
			recorder := serve("?timeout=40000")
			require.Equal(t, http.StatusOK, recorder.Code, recorder.Body.String())

			recorder = serve("?timeout=5000&expected=not-a-status")
			require.Equal(t, http.StatusBadRequest, recorder.Code)
			decoded := decodeHTTPError(t, recorder)
			require.Equal(t, ErrBadRequest.Message, decoded.Message)
			require.Contains(t, decoded.Detail, `"expected"`)
			require.NotContains(t, decoded.Detail, "not-a-status")
		})
	}
}

func TestParseDelayQuery(t *testing.T) {
	for query, want := range map[string]time.Duration{
		"timeout=1":          time.Millisecond,
		"timeout=2147483647": 2147483647 * time.Millisecond,
	} {
		_, timeout, expected, err := parseDelayQuery(httptest.NewRequest(http.MethodGet, "/proxies/node/delay?"+query, nil))
		require.Nil(t, err, query)
		require.Equal(t, want, timeout, query)
		require.True(t, expected.Check(http.StatusNotFound), "any status is accepted by default")
	}

	target, timeout, expected, err := parseDelayQuery(httptest.NewRequest(http.MethodGet, "/proxies/node/delay?timeout=5000&url=https%3A%2F%2Fexample.com%2Fcheck&expected=200%2F300-399", nil))
	require.Nil(t, err)
	require.Equal(t, "https://example.com/check", target)
	require.Equal(t, 5*time.Second, timeout)
	require.True(t, expected.Check(http.StatusOK))
	require.True(t, expected.Check(http.StatusFound))
	require.False(t, expected.Check(http.StatusNotFound))
}
