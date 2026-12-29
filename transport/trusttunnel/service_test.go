package trusttunnel

import (
	"bufio"
	"context"
	"encoding/base64"
	"errors"
	"io"
	"net"
	"testing"
	"time"

	N "github.com/Miku0139oao/aster-core/common/net"

	"github.com/metacubex/http"
	"github.com/metacubex/sing/common/logger"
	M "github.com/metacubex/sing/common/metadata"
	"github.com/metacubex/sing/common/network"
	"github.com/stretchr/testify/require"
)

const (
	// testHandshakeTimeout is used where the server only has to close a
	// connection. It is far below the header, idle and settings timeouts, so
	// none of those can close the connection first.
	testHandshakeTimeout = 200 * time.Millisecond

	// testRequestTimeout is the handshake timeout used where a request has to be
	// answered before it expires, which may take a while on a busy machine.
	testRequestTimeout = time.Second

	// testWaitLimit bounds every wait. It stays below ReadHeaderTimeout.
	testWaitLimit = 5 * time.Second

	// testClientPreface is the complete preface of an HTTP/2 client: the fixed
	// string followed by an empty SETTINGS frame.
	testClientPreface = "PRI * HTTP/2.0\r\n\r\nSM\r\n\r\n" + "\x00\x00\x00\x04\x00\x00\x00\x00\x00"
)

// echoHandler sends everything it receives back to the client.
type echoHandler struct{}

func (echoHandler) NewConnection(_ context.Context, conn net.Conn, _ M.Metadata) error {
	_, err := io.Copy(conn, conn)
	return err
}

func (echoHandler) NewPacketConnection(_ context.Context, conn network.PacketConn, _ M.Metadata) error {
	return conn.Close()
}

// startTestService serves HTTP/1 and HTTP/2 without TLS and accepts the
// credentials used by newTestClient.
func startTestService(t *testing.T, handshakeTimeout time.Duration, handler Handler) (*Service, string) {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	service := NewService(ServiceOptions{
		Ctx:     context.Background(),
		Logger:  logger.NOP(),
		Handler: handler,
	})
	service.handshakeTimeout = handshakeTimeout
	service.UpdateUsers(map[string]string{
		"user":  "pass",
		"other": "different",
	})
	require.NoError(t, service.Start(listener, nil, nil))
	t.Cleanup(func() { _ = service.Close() })
	return service, listener.Addr().String()
}

func dialTestService(t *testing.T, address string) net.Conn {
	t.Helper()
	conn, err := net.DialTimeout("tcp", address, testWaitLimit)
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })
	return conn
}

// requireClosedByServer reads until the server closes conn.
func requireClosedByServer(t *testing.T, conn net.Conn) {
	t.Helper()
	require.NoError(t, conn.SetReadDeadline(time.Now().Add(testWaitLimit)))
	_, err := io.Copy(io.Discard, conn)
	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
		t.Fatalf("the server kept the connection open for %s", testWaitLimit)
	}
}

// requireEcho sends message and expects echoHandler to return it.
func requireEcho(t *testing.T, conn net.Conn, message string) {
	t.Helper()
	require.NoError(t, conn.SetDeadline(time.Now().Add(testWaitLimit)))
	_, err := conn.Write([]byte(message))
	require.NoError(t, err)
	reply := make([]byte, len(message))
	_, err = io.ReadFull(conn, reply)
	require.NoError(t, err)
	require.Equal(t, message, string(reply))
	require.NoError(t, conn.SetDeadline(time.Time{}))
}

// requireClosedAfterTimeout sends data on a new connection, then expects the
// server to close it, but not before the handshake timeout has passed.
func requireClosedAfterTimeout(t *testing.T, data string) {
	t.Helper()
	_, address := startTestService(t, testHandshakeTimeout, echoHandler{})
	start := time.Now()
	conn := dialTestService(t, address)
	if data != "" {
		_, err := conn.Write([]byte(data))
		require.NoError(t, err)
	}
	requireClosedByServer(t, conn)
	require.GreaterOrEqual(t, time.Since(start), testHandshakeTimeout)
}

func TestServerTimeouts(t *testing.T) {
	service, _ := startTestService(t, NewService(ServiceOptions{}).handshakeTimeout, echoHandler{})
	require.Equal(t, N.HandshakeTimeout, service.handshakeTimeout)
	require.Equal(t, N.ReadHeaderTimeout, service.httpServer.ReadHeaderTimeout)
	require.Equal(t, DefaultSessionTimeout, service.httpServer.IdleTimeout)
	require.Zero(t, service.httpServer.ReadTimeout, "a read timeout would cut long sessions")
	require.Zero(t, service.httpServer.WriteTimeout, "a write timeout would cut long sessions")
}

func TestHandshakeTimeoutClosesIdleConn(t *testing.T) {
	requireClosedAfterTimeout(t, "")
}

func TestHandshakeTimeoutClosesPartialHandshake(t *testing.T) {
	t.Run("request header", func(t *testing.T) {
		requireClosedAfterTimeout(t, "CONNECT example.com:443 HTTP/1.1\r\nHost: example.com:443\r\nProxy-Author")
	})
	t.Run("client preface", func(t *testing.T) {
		requireClosedAfterTimeout(t, testClientPreface[:10])
	})
}

func TestIdleH2CConnIsClosed(t *testing.T) {
	requireClosedAfterTimeout(t, testClientPreface)
}

// TestHandshakeTimeoutClosesRejectedConn ensures that an answered request does
// not end the handshake unless its credentials were valid.
func TestHandshakeTimeoutClosesRejectedConn(t *testing.T) {
	_, address := startTestService(t, testRequestTimeout, echoHandler{})
	start := time.Now()
	conn := dialTestService(t, address)
	_, err := io.WriteString(conn, "GET / HTTP/1.1\r\nHost: example.com\r\nProxy-Authorization: "+buildAuth("user", "wrong")+"\r\n\r\n")
	require.NoError(t, err)
	require.NoError(t, conn.SetReadDeadline(time.Now().Add(testWaitLimit)))
	response, err := http.ReadResponse(bufio.NewReader(conn), nil)
	require.NoError(t, err)
	_ = response.Body.Close()
	require.Equal(t, http.StatusProxyAuthRequired, response.StatusCode)

	requireClosedByServer(t, conn)
	require.GreaterOrEqual(t, time.Since(start), testRequestTimeout)
}

func TestAuthenticatedConnOutlivesHandshakeTimeout(t *testing.T) {
	_, address := startTestService(t, testRequestTimeout, echoHandler{})
	client := newPlainTestClient(t, func(ctx context.Context) (net.Conn, error) {
		return new(net.Dialer).DialContext(ctx, "tcp", address)
	})
	ctx, cancel := context.WithTimeout(context.Background(), testWaitLimit)
	defer cancel()
	conn, err := client.Dial(ctx, "example.com:443")
	require.NoError(t, err)
	defer func() { _ = conn.Close() }()
	requireEcho(t, conn, "before the timeout")

	// This connection is accepted later and never authenticates. Once the server
	// has closed it, the timeout has passed for the first connection as well.
	requireClosedByServer(t, dialTestService(t, address))

	requireEcho(t, conn, "after the timeout")
}

func TestServiceAuthenticatesUsers(t *testing.T) {
	service, address := startTestService(t, N.HandshakeTimeout, echoHandler{})
	client := newPlainTestClient(t, func(ctx context.Context) (net.Conn, error) {
		return new(net.Dialer).DialContext(ctx, "tcp", address)
	})

	tests := []struct {
		name          string
		authorization string
		username      string // empty when the request must be rejected
	}{
		{name: "correct password", authorization: buildAuth("user", "pass"), username: "user"},
		{name: "second user", authorization: buildAuth("other", "different"), username: "other"},
		{name: "wrong password", authorization: buildAuth("user", "word")},
		{name: "shortened password", authorization: buildAuth("user", "pas")},
		{name: "extended password", authorization: buildAuth("user", "password")},
		{name: "empty password", authorization: buildAuth("user", "")},
		{name: "password of another user", authorization: buildAuth("user", "different")},
		{name: "unknown user", authorization: buildAuth("nobody", "pass")},
		{name: "unknown user without password", authorization: buildAuth("nobody", "")},
		{name: "no header", authorization: ""},
		{name: "other scheme", authorization: "Bearer dXNlcjpwYXNz"},
		{name: "invalid base64", authorization: "Basic !!!"},
		{name: "no separator", authorization: "Basic " + base64.StdEncoding.EncodeToString([]byte("userpass"))},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			username, loaded := service.verify(test.authorization)
			require.Equal(t, test.username, username)
			require.Equal(t, test.username != "", loaded)

			ctx, cancel := context.WithTimeout(context.Background(), testWaitLimit)
			defer cancel()
			request := client.newConnectRequest(HealthCheckMagicAddress, HealthCheckUserAgent)
			request.Header.Del("Proxy-Authorization")
			if test.authorization != "" {
				request.Header.Set("Proxy-Authorization", test.authorization)
			}
			response, err := client.roundTripper.RoundTrip(request.WithContext(ctx))
			require.NoError(t, err)
			_ = response.Body.Close()
			expected := http.StatusProxyAuthRequired
			if test.username != "" {
				expected = http.StatusOK
			}
			require.Equal(t, expected, response.StatusCode)
		})
	}
}
