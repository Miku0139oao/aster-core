package mixed

import (
	"bufio"
	"io"
	"net"
	stdhttp "net/http"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Miku0139oao/aster-core/adapter/inbound"
	N "github.com/Miku0139oao/aster-core/common/net"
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

// addressedPipe gives an in-memory connection the TCP addresses that a SOCKS
// reply contains.
type addressedPipe struct {
	net.Conn
}

func (addressedPipe) LocalAddr() net.Addr {
	return &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 7890}
}

func (addressedPipe) RemoteAddr() net.Addr {
	return &net.TCPAddr{IP: net.IPv4(192, 0, 2, 1), Port: 12345}
}

// startPipeMixedConn runs handleConn over an in-memory connection. Call it
// inside a synctest bubble; the deadline on the client side only ends a broken
// test.
func startPipeMixedConn(t *testing.T, tunnel C.Tunnel, store auth.AuthStore) (net.Conn, *bufio.Reader, <-chan struct{}) {
	t.Helper()
	client, server := net.Pipe()
	t.Cleanup(func() { _ = client.Close() })
	require.NoError(t, client.SetDeadline(time.Now().Add(time.Hour)))
	done := make(chan struct{})
	go func() {
		defer close(done)
		handleConn(addressedPipe{Conn: server}, tunnel, store, inbound.WithInName("mixed-in"))
	}()
	return client, bufio.NewReader(client), done
}

func TestHandshakeTimeoutClosesIdleConn(t *testing.T) {
	// Registered before the listener is started, so the original value is
	// restored after the listener has been closed.
	previous := handshakeTimeout
	handshakeTimeout = 200 * time.Millisecond
	t.Cleanup(func() { handshakeTimeout = previous })

	tunnel := newMixedAuthTunnel()
	_, br, done := startMixedConn(t, tunnel, authStore.Nil)
	require.Empty(t, requireMixedConnEnded(t, br, done))
	require.Empty(t, tunnel.conns)
}

func TestHandshakeTimeoutClosesPartialHandshake(t *testing.T) {
	for _, tc := range []struct {
		name  string
		input string
	}{
		{name: "first byte", input: "G"},
		{name: "request line", input: "GET http://a.exa"},
		{name: "headers", input: "GET http://a.example/ HTTP/1.1\r\nHost: a.example\r\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				start := time.Now()
				conn, br, done := startPipeMixedConn(t, stubTunnel{}, authStore.Nil)
				_, err := io.WriteString(conn, tc.input)
				require.NoError(t, err)

				_, err = br.ReadByte()
				require.ErrorIs(t, err, io.EOF)
				<-done
				require.Equal(t, N.HandshakeTimeout, time.Since(start))
			})
		})
	}
}

func TestAuthenticatedConnOutlivesHandshakeTimeout(t *testing.T) {
	requireEcho := func(t *testing.T, conn net.Conn, br *bufio.Reader, done <-chan struct{}) {
		t.Helper()
		time.Sleep(10 * N.HandshakeTimeout)
		_, err := io.WriteString(conn, "ping")
		require.NoError(t, err)
		echoed := make([]byte, 4)
		_, err = io.ReadFull(br, echoed)
		require.NoError(t, err)
		require.Equal(t, "ping", string(echoed))
		require.NoError(t, conn.Close())
		<-done
	}

	t.Run("http", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			conn, br, done := startPipeMixedConn(t, echoTunnel{}, newAuthTestStore())
			_, err := io.WriteString(conn, "CONNECT example.com:443 HTTP/1.1\r\nHost: example.com:443\r\nProxy-Authorization: "+basicProxyAuthHeader("alice", "good")+"\r\n\r\n")
			require.NoError(t, err)
			resp, err := stdhttp.ReadResponse(br, &stdhttp.Request{Method: stdhttp.MethodConnect})
			require.NoError(t, err)
			require.Equal(t, stdhttp.StatusOK, resp.StatusCode)
			requireEcho(t, conn, br, done)
		})
	})

	t.Run("socks5", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			conn, br, done := startPipeMixedConn(t, echoTunnel{}, authStore.Nil)
			_, err := conn.Write([]byte{5, 1, 0})
			require.NoError(t, err)
			method := make([]byte, 2)
			_, err = io.ReadFull(br, method)
			require.NoError(t, err)
			require.Equal(t, []byte{5, 0}, method)

			_, err = conn.Write([]byte{5, 1, 0, 1, 1, 2, 3, 4, 0, 80})
			require.NoError(t, err)
			reply := make([]byte, 10)
			_, err = io.ReadFull(br, reply)
			require.NoError(t, err)
			require.Equal(t, []byte{5, 0, 0, 1}, reply[:4])
			requireEcho(t, conn, br, done)
		})
	})
}
