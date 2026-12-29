package trojan

import (
	"bufio"
	"bytes"
	"context"
	"io"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Miku0139oao/aster-core/adapter/inbound"
	N "github.com/Miku0139oao/aster-core/common/net"
	C "github.com/Miku0139oao/aster-core/constant"
	LC "github.com/Miku0139oao/aster-core/listener/config"
	"github.com/Miku0139oao/aster-core/transport/gun"
	"github.com/Miku0139oao/aster-core/transport/shadowsocks/core"
	"github.com/Miku0139oao/aster-core/transport/socks5"
	"github.com/Miku0139oao/aster-core/transport/trojan"
	mihomoVMess "github.com/Miku0139oao/aster-core/transport/vmess"

	"github.com/metacubex/http"
	"github.com/metacubex/smux"
	"github.com/stretchr/testify/require"
)

const (
	testPassword    = "password"
	testTarget      = "192.0.2.1:80"
	testWsPath      = "/ws"
	testServiceName = "GunService"
	testCipher      = "aes-128-gcm"

	// testIdleTimeout is used where the server only has to close a connection.
	// It is far below the header and idle timeouts, so none of those can close
	// the connection first.
	testIdleTimeout = 200 * time.Millisecond

	// testProgressTimeout is used where a client has to get something done before
	// the timeout, which may take a while on a busy machine.
	testProgressTimeout = time.Second

	// testWaitLimit bounds every wait. It stays below N.ReadHeaderTimeout.
	testWaitLimit = 5 * time.Second

	// testClientPreface is the complete preface of an HTTP/2 client: the fixed
	// string followed by an empty SETTINGS frame.
	testClientPreface = "PRI * HTTP/2.0\r\n\r\nSM\r\n\r\n" + "\x00\x00\x00\x04\x00\x00\x00\x00\x00"
)

// testTransports lists the transports that carry a Trojan request. open returns
// the stream for the request on top of conn.
var testTransports = []struct {
	name   string
	config LC.TrojanServer
	open   func(t *testing.T, conn net.Conn) net.Conn
}{
	{
		name:   "tcp",
		config: LC.TrojanServer{AllowInsecure: true},
		open:   func(_ *testing.T, conn net.Conn) net.Conn { return conn },
	},
	{
		name:   "shadowsocks",
		config: LC.TrojanServer{TrojanSSOption: LC.TrojanSSOption{Enabled: true, Method: testCipher, Password: testPassword}},
		open:   openTestShadowsocks,
	},
	{
		name:   "websocket",
		config: LC.TrojanServer{AllowInsecure: true, WsPath: testWsPath},
		open:   openTestWebsocket,
	},
	{
		name:   "grpc",
		config: LC.TrojanServer{AllowInsecure: true, GrpcServiceName: testServiceName},
		open:   openTestGrpc,
	},
}

func openTestShadowsocks(t *testing.T, conn net.Conn) net.Conn {
	t.Helper()
	cipher, err := core.PickCipher(testCipher, nil, testPassword)
	require.NoError(t, err)
	return cipher.StreamConn(conn)
}

func openTestWebsocket(t *testing.T, conn net.Conn) net.Conn {
	t.Helper()
	host, port, err := net.SplitHostPort(conn.RemoteAddr().String())
	require.NoError(t, err)
	ctx, cancel := context.WithTimeout(context.Background(), testWaitLimit)
	defer cancel()
	stream, err := mihomoVMess.StreamWebsocketConn(ctx, conn, &mihomoVMess.WebsocketConfig{
		Host:    host,
		Port:    port,
		Path:    testWsPath,
		Headers: http.Header{},
	})
	require.NoError(t, err)
	return stream
}

func openTestGrpc(t *testing.T, conn net.Conn) net.Conn {
	t.Helper()
	stream, err := gun.StreamGunWithConn(conn, nil, &gun.Config{ServiceName: testServiceName, Host: "localhost"})
	require.NoError(t, err)
	return stream
}

// echoTunnel sends everything a relayed connection receives back to it.
type echoTunnel struct{ relayed atomic.Int32 }

func (e *echoTunnel) HandleTCPConn(conn net.Conn, _ *C.Metadata) {
	e.relayed.Add(1)
	defer conn.Close()
	_, _ = io.Copy(conn, conn)
}

func (*echoTunnel) HandleUDPPacket(packet C.UDPPacket, _ *C.Metadata) { packet.Drop() }
func (*echoTunnel) NatTable() C.NatTable                              { return nil }

// trackingListenConfig remembers the accepted connections, so that a test can
// wait until the server is done with them. Their handlers read handshakeTimeout,
// which must not be restored before that.
type trackingListenConfig struct {
	mu    sync.Mutex
	conns []*trackedConn
}

func (c *trackingListenConfig) Listen(ctx context.Context, network, address string) (net.Listener, error) {
	listener, err := new(net.ListenConfig).Listen(ctx, network, address)
	if err != nil {
		return nil, err
	}
	return &trackingListener{Listener: listener, config: c}, nil
}

func (*trackingListenConfig) ListenPacket(ctx context.Context, network, address string) (net.PacketConn, error) {
	return new(net.ListenConfig).ListenPacket(ctx, network, address)
}

func (c *trackingListenConfig) waitClosed(t *testing.T) {
	t.Helper()
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, conn := range c.conns {
		select {
		case <-conn.closed:
		case <-time.After(testWaitLimit):
			t.Error("the server did not close a connection")
			return
		}
	}
}

type trackingListener struct {
	net.Listener
	config *trackingListenConfig
}

func (l *trackingListener) Accept() (net.Conn, error) {
	conn, err := l.Listener.Accept()
	if err != nil {
		return nil, err
	}
	tracked := &trackedConn{Conn: conn, closed: make(chan struct{})}
	l.config.mu.Lock()
	l.config.conns = append(l.config.conns, tracked)
	l.config.mu.Unlock()
	return tracked, nil
}

type trackedConn struct {
	net.Conn
	closeOnce sync.Once
	closed    chan struct{}
}

func (c *trackedConn) Close() error {
	err := c.Conn.Close()
	c.closeOnce.Do(func() { close(c.closed) })
	return err
}

// setHandshakeTimeout must run before the test starts a server, so the original
// value is restored after the server has been closed.
func setHandshakeTimeout(t *testing.T, timeout time.Duration) {
	t.Helper()
	previous := handshakeTimeout
	handshakeTimeout = timeout
	t.Cleanup(func() { handshakeTimeout = previous })
}

// startTestServer returns the address of a server that accepts testPassword.
func startTestServer(t *testing.T, config LC.TrojanServer, tunnel C.Tunnel) string {
	t.Helper()
	config.Listen = "127.0.0.1:0"
	config.Users = []LC.TrojanUser{{Username: "user", Password: testPassword}}
	listenConfig := &trackingListenConfig{}
	listener, err := New(config, listenConfig, tunnel, inbound.WithInName("trojan-in"))
	require.NoError(t, err)
	t.Cleanup(func() {
		_ = listener.Close()
		listenConfig.waitClosed(t)
	})
	return listener.AddrList()[0].String()
}

func dialTestServer(t *testing.T, address string) net.Conn {
	t.Helper()
	conn, err := net.DialTimeout("tcp", address, testWaitLimit)
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })
	return conn
}

func writeTestRequest(t *testing.T, stream net.Conn, command trojan.Command) {
	t.Helper()
	require.NoError(t, trojan.WriteHeader(stream, trojan.Key(testPassword), command, socks5.ParseAddr(testTarget)))
}

// requireClosedAtTimeout waits for the server to end stream, which runs over
// conn. start is a time before conn was opened.
func requireClosedAtTimeout(t *testing.T, conn, stream net.Conn, start time.Time) {
	t.Helper()
	require.NoError(t, conn.SetReadDeadline(start.Add(testWaitLimit)))
	_, _ = io.Copy(io.Discard, stream)
	elapsed := time.Since(start)
	require.GreaterOrEqual(t, elapsed, handshakeTimeout, "closed before the handshake timeout")
	require.Less(t, elapsed, testWaitLimit, "still open after the handshake timeout")
}

// requireEcho sends message through stream, which runs over conn, and expects
// echoTunnel to return it.
func requireEcho(t *testing.T, conn, stream net.Conn, message string) {
	t.Helper()
	require.NoError(t, conn.SetDeadline(time.Now().Add(testWaitLimit)))
	_, err := stream.Write([]byte(message))
	require.NoError(t, err)
	reply := make([]byte, len(message))
	_, err = io.ReadFull(stream, reply)
	require.NoError(t, err)
	require.Equal(t, message, string(reply))
}

func TestHandshakeTimeoutDefault(t *testing.T) {
	require.Equal(t, N.HandshakeTimeout, handshakeTimeout)
}

func TestHandshakeTimeoutClosesIdleConn(t *testing.T) {
	setHandshakeTimeout(t, testIdleTimeout)
	for _, transport := range testTransports {
		t.Run(transport.name, func(t *testing.T) {
			tunnel := &echoTunnel{}
			address := startTestServer(t, transport.config, tunnel)
			start := time.Now()
			conn := dialTestServer(t, address)
			requireClosedAtTimeout(t, conn, conn, start)
			require.Zero(t, tunnel.relayed.Load())
		})
	}
}

func TestHandshakeTimeoutClosesPartialHandshake(t *testing.T) {
	setHandshakeTimeout(t, testProgressTimeout)
	var buffer bytes.Buffer
	require.NoError(t, trojan.WriteHeader(&buffer, trojan.Key(testPassword), trojan.CommandTCP, socks5.ParseAddr(testTarget)))
	request := buffer.Bytes()

	for _, transport := range testTransports {
		for _, tc := range []struct {
			name string
			sent []byte
		}{
			{"nothing", nil},
			{"key", request[:trojan.KeyLength/2]},
			{"command", request[:trojan.KeyLength+2]},
			{"target", request[:trojan.KeyLength+5]},
			{"line end", request[:len(request)-1]},
		} {
			t.Run(transport.name+"/"+tc.name, func(t *testing.T) {
				t.Parallel()
				tunnel := &echoTunnel{}
				address := startTestServer(t, transport.config, tunnel)
				start := time.Now()
				conn := dialTestServer(t, address)
				stream := transport.open(t, conn)
				if len(tc.sent) > 0 {
					_, err := stream.Write(tc.sent)
					require.NoError(t, err)
				}
				requireClosedAtTimeout(t, conn, stream, start)
				require.Zero(t, tunnel.relayed.Load())
			})
		}
	}
}

func TestIdleH2CConnIsClosed(t *testing.T) {
	setHandshakeTimeout(t, testIdleTimeout)
	for _, tc := range []struct {
		name string
		sent string
	}{
		{"nothing", ""},
		{"partial preface", testClientPreface[:10]},
		{"no request", testClientPreface},
	} {
		t.Run(tc.name, func(t *testing.T) {
			address := startTestServer(t, LC.TrojanServer{AllowInsecure: true, GrpcServiceName: testServiceName}, &echoTunnel{})
			start := time.Now()
			conn := dialTestServer(t, address)
			if tc.sent != "" {
				_, err := io.WriteString(conn, tc.sent)
				require.NoError(t, err)
			}
			requireClosedAtTimeout(t, conn, conn, start)
		})
	}
}

// exchangeTestHTTP sends request, the raw text of an HTTP/1.1 request, and
// returns the status of the answer.
func exchangeTestHTTP(t *testing.T, conn net.Conn, request string) int {
	t.Helper()
	require.NoError(t, conn.SetDeadline(time.Now().Add(testWaitLimit)))
	_, err := io.WriteString(conn, request)
	require.NoError(t, err)
	reader := bufio.NewReader(conn)
	response, err := http.ReadResponse(reader, nil)
	require.NoError(t, err)
	_, err = io.Copy(io.Discard, response.Body)
	require.NoError(t, err)
	require.NoError(t, response.Body.Close())
	require.Zero(t, reader.Buffered(), "unexpected data after the answer")
	return response.StatusCode
}

// The server reads the body of a request even when it rejects the request, so a
// client that never sends the body must not keep the connection.
func TestUnsentBodyIsClosedAtTimeout(t *testing.T) {
	setHandshakeTimeout(t, testProgressTimeout)
	const (
		wsRequest      = "POST " + testWsPath + " HTTP/1.1\r\nHost: localhost\r\n"
		unknownRequest = "POST /unknown HTTP/1.1\r\nHost: localhost\r\n"
	)
	for _, tc := range []struct {
		name    string
		request string
		status  int
	}{
		{"nothing", wsRequest + "Content-Length: 5\r\n\r\n", http.StatusBadRequest},
		{"partial", wsRequest + "Content-Length: 5\r\n\r\nhe", http.StatusBadRequest},
		{"chunked", wsRequest + "Transfer-Encoding: chunked\r\n\r\n", http.StatusBadRequest},
		{"expect continue", wsRequest + "Expect: 100-continue\r\nContent-Length: 5\r\n\r\n", http.StatusBadRequest},
		{"unknown path", unknownRequest + "Content-Length: 5\r\n\r\n", http.StatusNotFound},
		{"upgrade", wsRequest + "Connection: Upgrade\r\nUpgrade: websocket\r\nContent-Length: 5\r\n\r\n", http.StatusSwitchingProtocols},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			tunnel := &echoTunnel{}
			address := startTestServer(t, LC.TrojanServer{AllowInsecure: true, WsPath: testWsPath}, tunnel)
			start := time.Now()
			conn := dialTestServer(t, address)
			require.Equal(t, tc.status, exchangeTestHTTP(t, conn, tc.request))
			requireClosedAtTimeout(t, conn, conn, start)
			require.Zero(t, tunnel.relayed.Load())
		})
	}
}

// The deadline for the body must end with the request, no matter whether the
// connection is used for another request or upgraded.
func TestBodyDeadlineEndsWithRequest(t *testing.T) {
	setHandshakeTimeout(t, testProgressTimeout)
	config := LC.TrojanServer{AllowInsecure: true, WsPath: testWsPath}

	t.Run("rejected", func(t *testing.T) {
		t.Parallel()
		tunnel := &echoTunnel{}
		conn := dialTestServer(t, startTestServer(t, config, tunnel))
		require.Equal(t, http.StatusBadRequest, exchangeTestHTTP(t, conn,
			"POST "+testWsPath+" HTTP/1.1\r\nHost: localhost\r\nContent-Length: 5\r\n\r\nhello"))

		time.Sleep(2 * handshakeTimeout)
		require.NoError(t, conn.SetDeadline(time.Now().Add(testWaitLimit)))
		stream := openTestWebsocket(t, conn)
		writeTestRequest(t, stream, trojan.CommandTCP)
		requireEcho(t, conn, stream, "after the timeout")
		require.EqualValues(t, 1, tunnel.relayed.Load())
	})

	t.Run("upgraded", func(t *testing.T) {
		t.Parallel()
		tunnel := &echoTunnel{}
		conn := dialTestServer(t, startTestServer(t, config, tunnel))
		// Without a Sec-WebSocket-Key the upgraded connection carries plain bytes.
		require.Equal(t, http.StatusSwitchingProtocols, exchangeTestHTTP(t, conn,
			"GET "+testWsPath+" HTTP/1.1\r\nHost: localhost\r\nConnection: Upgrade\r\nUpgrade: websocket\r\nContent-Length: 5\r\n\r\nhello"))
		writeTestRequest(t, conn, trojan.CommandTCP)
		requireEcho(t, conn, conn, "before the timeout")

		time.Sleep(2 * handshakeTimeout)
		requireEcho(t, conn, conn, "after the timeout")
		require.EqualValues(t, 1, tunnel.relayed.Load())
	})
}

func TestAuthenticatedConnOutlivesHandshakeTimeout(t *testing.T) {
	setHandshakeTimeout(t, testProgressTimeout)
	for _, transport := range testTransports {
		t.Run(transport.name, func(t *testing.T) {
			t.Parallel()
			tunnel := &echoTunnel{}
			conn := dialTestServer(t, startTestServer(t, transport.config, tunnel))
			stream := transport.open(t, conn)
			writeTestRequest(t, stream, trojan.CommandTCP)
			requireEcho(t, conn, stream, "before the timeout")

			// Not a guess: the connection has to stay idle for longer than the timeout.
			time.Sleep(2 * handshakeTimeout)
			requireEcho(t, conn, stream, "after the timeout")
			require.EqualValues(t, 1, tunnel.relayed.Load())
		})
	}

	t.Run("mux", func(t *testing.T) {
		t.Parallel()
		tunnel := &echoTunnel{}
		conn := dialTestServer(t, startTestServer(t, LC.TrojanServer{AllowInsecure: true}, tunnel))
		writeTestRequest(t, conn, trojan.CommandMux)
		config := smux.DefaultConfig()
		config.KeepAliveDisabled = true
		session, err := smux.Client(conn, config)
		require.NoError(t, err)
		t.Cleanup(func() { _ = session.Close() })

		// The first stream gets its request only after the timeout has passed, the
		// second one is opened after it.
		first, err := session.OpenStream()
		require.NoError(t, err)
		time.Sleep(2 * handshakeTimeout)
		second, err := session.OpenStream()
		require.NoError(t, err)
		for _, stream := range []net.Conn{first, second} {
			_, err = stream.Write(append([]byte{trojan.CommandTCP}, socks5.ParseAddr(testTarget)...))
			require.NoError(t, err)
			requireEcho(t, conn, stream, "after the timeout")
		}
		require.EqualValues(t, 2, tunnel.relayed.Load())
	})
}
