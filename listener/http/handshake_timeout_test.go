package http

import (
	"bufio"
	"io"
	"net"
	stdhttp "net/http"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Miku0139oao/aster-core/adapter/inbound"
	"github.com/Miku0139oao/aster-core/component/auth"
	C "github.com/Miku0139oao/aster-core/constant"
	authStore "github.com/Miku0139oao/aster-core/listener/auth"

	"github.com/stretchr/testify/require"
)

// echoTunnel sends everything it receives back to the client.
type echoTunnel struct{}

func (echoTunnel) HandleTCPConn(conn net.Conn, _ *C.Metadata) {
	defer conn.Close()
	_, _ = io.Copy(conn, conn)
}

func (echoTunnel) HandleUDPPacket(C.UDPPacket, *C.Metadata) {}
func (echoTunnel) NatTable() C.NatTable                     { return nil }

// setHandshakeTimeout must run before the test starts a listener, so the
// original value is restored after the listener has been closed.
func setHandshakeTimeout(t *testing.T, timeout time.Duration) {
	t.Helper()
	previous := handshakeTimeout
	handshakeTimeout = timeout
	t.Cleanup(func() { handshakeTimeout = previous })
}

// startPipeProxyConn runs HandleConn over an in-memory connection. Call it
// inside a synctest bubble; the deadline on the client side only ends a broken
// test.
func startPipeProxyConn(t *testing.T, tunnel C.Tunnel, store auth.AuthStore) (net.Conn, *bufio.Reader, <-chan struct{}) {
	t.Helper()
	client, server := net.Pipe()
	t.Cleanup(func() { _ = client.Close() })
	require.NoError(t, client.SetDeadline(time.Now().Add(time.Hour)))
	done := make(chan struct{})
	go func() {
		defer close(done)
		HandleConn(server, tunnel, store, inbound.WithInName("http-in"))
	}()
	return client, bufio.NewReader(client), done
}

func TestHandshakeTimeoutClosesIdleConn(t *testing.T) {
	for _, tc := range []struct {
		name  string
		store auth.AuthStore
	}{
		{name: "without users", store: authStore.Nil},
		{name: "with users", store: newAuthTestStore()},
	} {
		t.Run(tc.name, func(t *testing.T) {
			setHandshakeTimeout(t, 200*time.Millisecond)
			tunnel := &authRecordingTunnel{}
			_, br, done := startHTTPProxyConn(t, tunnel, tc.store)
			require.Empty(t, requireConnEnded(t, br, done))
			require.Empty(t, tunnel.snapshot())
		})
	}
}

func TestHandshakeTimeoutClosesPartialHandshake(t *testing.T) {
	for _, tc := range []struct {
		name  string
		input string
	}{
		{name: "request line", input: "GET http://a.exa"},
		{name: "headers", input: "GET http://a.example/ HTTP/1.1\r\nHost: a.example\r\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			setHandshakeTimeout(t, 200*time.Millisecond)
			tunnel := &authRecordingTunnel{}
			conn, br, done := startHTTPProxyConn(t, tunnel, authStore.Nil)
			_, err := io.WriteString(conn, tc.input)
			require.NoError(t, err)
			require.Empty(t, requireConnEnded(t, br, done))
			require.Empty(t, tunnel.snapshot())
		})
	}

	t.Run("rejected requests share one deadline", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			start := time.Now()
			conn, br, done := startPipeProxyConn(t, stubTunnel{}, newAuthTestStore())
			for i := 0; i < 2; i++ {
				resp := writeHTTPProxyRequest(t, conn, br, plainKeepAliveRequest)
				require.Equal(t, stdhttp.StatusProxyAuthRequired, resp.StatusCode)
				time.Sleep(handshakeTimeout / 3)
			}

			_, err := br.ReadByte()
			require.ErrorIs(t, err, io.EOF)
			<-done
			require.Equal(t, handshakeTimeout, time.Since(start))
		})
	})

	t.Run("reply that is never read", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			start := time.Now()
			conn, _, done := startPipeProxyConn(t, stubTunnel{}, newAuthTestStore())
			_, err := io.WriteString(conn, plainKeepAliveRequest)
			require.NoError(t, err)

			select {
			case <-done:
			case <-time.After(time.Hour):
				t.Fatal("proxy connection handler did not exit")
			}
			require.Equal(t, handshakeTimeout, time.Since(start))
		})
	})
}

func TestAuthenticatedConnOutlivesHandshakeTimeout(t *testing.T) {
	for _, tc := range []struct {
		name          string
		store         auth.AuthStore
		authorization string
	}{
		{name: "tunnel without users", store: authStore.Nil},
		{name: "tunnel with users", store: newAuthTestStore(), authorization: "Proxy-Authorization: " + basicProxyAuthHeader("alice", "good") + "\r\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				conn, br, done := startPipeProxyConn(t, echoTunnel{}, tc.store)
				_, err := io.WriteString(conn, "CONNECT example.com:443 HTTP/1.1\r\nHost: example.com:443\r\n"+tc.authorization+"\r\n")
				require.NoError(t, err)
				resp, err := stdhttp.ReadResponse(br, &stdhttp.Request{Method: stdhttp.MethodConnect})
				require.NoError(t, err)
				require.Equal(t, stdhttp.StatusOK, resp.StatusCode)

				time.Sleep(10 * handshakeTimeout)
				_, err = io.WriteString(conn, "ping")
				require.NoError(t, err)
				echoed := make([]byte, 4)
				_, err = io.ReadFull(br, echoed)
				require.NoError(t, err)
				require.Equal(t, "ping", string(echoed))

				require.NoError(t, conn.Close())
				<-done
			})
		})
	}

	t.Run("idle between requests", func(t *testing.T) {
		setHandshakeTimeout(t, 500*time.Millisecond)
		conn, br, done := startHTTPProxyConn(t, measuringTunnel{}, newAuthTestStore())
		resp := writeHTTPProxyRequest(t, conn, br,
			"GET http://a.example/ HTTP/1.1\r\nHost: a.example\r\nProxy-Connection: keep-alive\r\nProxy-Authorization: "+basicProxyAuthHeader("alice", "good")+"\r\n\r\n")
		require.Equal(t, stdhttp.StatusOK, resp.StatusCode)

		// Not a guess: the connection has to stay idle for longer than the timeout.
		time.Sleep(2 * handshakeTimeout)
		resp = writeHTTPProxyRequest(t, conn, br, plainKeepAliveRequest)
		require.Equal(t, stdhttp.StatusOK, resp.StatusCode)
		waitHTTPProxyDone(t, conn, done)
	})
}
