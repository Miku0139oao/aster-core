package sing_vmess

import (
	"bufio"
	"context"
	"io"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Miku0139oao/aster-core/adapter/inbound"
	N "github.com/Miku0139oao/aster-core/common/net"
	C "github.com/Miku0139oao/aster-core/constant"
	LC "github.com/Miku0139oao/aster-core/listener/config"
	"github.com/Miku0139oao/aster-core/transport/gun"
	"github.com/Miku0139oao/aster-core/transport/mekya"
	"github.com/Miku0139oao/aster-core/transport/mkcp"
	mihomoVMess "github.com/Miku0139oao/aster-core/transport/vmess"

	"github.com/metacubex/http"
	vmess "github.com/metacubex/sing-vmess"
	"github.com/metacubex/sing/common/metadata"
	"github.com/stretchr/testify/require"
)

const (
	testUserID      = "b831381d-6324-4d53-ad4f-8cda48b30811"
	testTarget      = "192.0.2.1:80"
	testWsPath      = "/ws"
	testServiceName = "GunService"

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

var (
	testUsers       = []LC.VmessUser{{Username: "user", UUID: testUserID}}
	testMKCPConfig  = LC.MKCPConfig{Enable: true, Seed: "seed"}
	testMekyaConfig = LC.MekyaConfig{
		Enable:                         true,
		URL:                            "https://localhost/mekya",
		MaxSimultaneousWriteConnection: 16,
		KCP:                            LC.MKCPConfig{TTI: 15},
	}
)

// testTransport is a transport that carries a VMess request. open returns the
// stream for the request on top of conn.
type testTransport struct {
	name   string
	config LC.VmessServer
	open   func(t *testing.T, conn net.Conn) net.Conn
}

var testTCPTransports = []testTransport{
	{
		name: "tcp",
		open: func(_ *testing.T, conn net.Conn) net.Conn { return conn },
	},
	{
		name:   "websocket",
		config: LC.VmessServer{WsPath: testWsPath},
		open:   openTestWebsocket,
	},
	{
		name:   "grpc",
		config: LC.VmessServer{GrpcServiceName: testServiceName},
		open:   openTestGrpc,
	},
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

func openTestMKCP(t *testing.T, conn net.Conn) net.Conn {
	t.Helper()
	stream, err := mkcp.Dial(context.Background(), conn, testMKCPConfig.Build())
	require.NoError(t, err)
	return stream
}

// echoTunnel sends everything it receives back to the client.
type echoTunnel struct{ relayed atomic.Int32 }

func (e *echoTunnel) HandleTCPConn(conn net.Conn, _ *C.Metadata) {
	e.relayed.Add(1)
	defer conn.Close()
	_, _ = io.Copy(conn, conn)
}

func (e *echoTunnel) HandleUDPPacket(packet C.UDPPacket, metadata *C.Metadata) {
	e.relayed.Add(1)
	_, _ = packet.WriteBack(packet.Data(), metadata.UDPAddr())
	packet.Drop()
}

func (*echoTunnel) NatTable() C.NatTable { return nil }

// lateTunnel answers like echoTunnel, but stays silent at first.
type lateTunnel struct {
	echoTunnel
	silence time.Duration
}

func (l *lateTunnel) HandleTCPConn(conn net.Conn, metadata *C.Metadata) {
	time.Sleep(l.silence)
	l.echoTunnel.HandleTCPConn(conn, metadata)
}

// trackingListenConfig remembers the accepted TCP connections, so that a test
// can wait until the server is done with them. Their handlers read
// handshakeTimeout, which must not be restored before that.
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

// startTestServer starts a server that accepts testUserID.
func startTestServer(t *testing.T, config LC.VmessServer, tunnel C.Tunnel) *Listener {
	t.Helper()
	config.Listen = "127.0.0.1:0"
	config.Users = testUsers
	listenConfig := &trackingListenConfig{}
	listener, err := New(config, listenConfig, tunnel, inbound.WithInName("vmess-in"))
	require.NoError(t, err)
	t.Cleanup(func() {
		_ = listener.Close()
		listenConfig.waitClosed(t)
	})
	return listener
}

func dialTestServer(t *testing.T, listener *Listener) net.Conn {
	t.Helper()
	addr := listener.AddrList()[0]
	conn, err := net.DialTimeout(addr.Network(), addr.String(), testWaitLimit)
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })
	return conn
}

func newTestClient(t *testing.T) *vmess.Client {
	t.Helper()
	client, err := vmess.NewClient(testUserID, "aes-128-gcm", 0)
	require.NoError(t, err)
	return client
}

// recordConn keeps what is written instead of sending it.
type recordConn struct {
	net.Conn
	written []byte
}

func (c *recordConn) Write(p []byte) (int, error) {
	c.written = append(c.written, p...)
	return len(p), nil
}

// newTestRequest returns the bytes a client sends to open a connection.
func newTestRequest(t *testing.T) []byte {
	t.Helper()
	recorder := &recordConn{}
	_, err := newTestClient(t).DialConn(recorder, metadata.ParseSocksaddr(testTarget))
	require.NoError(t, err)
	return recorder.written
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
	for _, transport := range testTCPTransports {
		t.Run(transport.name, func(t *testing.T) {
			tunnel := &echoTunnel{}
			listener := startTestServer(t, transport.config, tunnel)
			start := time.Now()
			conn := dialTestServer(t, listener)
			requireClosedAtTimeout(t, conn, conn, start)
			require.Zero(t, tunnel.relayed.Load())
		})
	}
}

func TestHandshakeTimeoutClosesPartialHandshake(t *testing.T) {
	setHandshakeTimeout(t, testProgressTimeout)
	for _, transport := range testTCPTransports {
		for _, tc := range []struct {
			name string
			cut  func(request []byte) []byte
		}{
			{"nothing", func([]byte) []byte { return nil }},
			{"user id", func(request []byte) []byte { return request[:10] }},
			{"last byte", func(request []byte) []byte { return request[:len(request)-1] }},
		} {
			t.Run(transport.name+"/"+tc.name, func(t *testing.T) {
				t.Parallel()
				tunnel := &echoTunnel{}
				listener := startTestServer(t, transport.config, tunnel)
				start := time.Now()
				conn := dialTestServer(t, listener)
				stream := transport.open(t, conn)
				if sent := tc.cut(newTestRequest(t)); len(sent) > 0 {
					_, err := stream.Write(sent)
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
			listener := startTestServer(t, LC.VmessServer{GrpcServiceName: testServiceName}, &echoTunnel{})
			start := time.Now()
			conn := dialTestServer(t, listener)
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
			listener := startTestServer(t, LC.VmessServer{WsPath: testWsPath}, tunnel)
			start := time.Now()
			conn := dialTestServer(t, listener)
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
	config := LC.VmessServer{WsPath: testWsPath}

	t.Run("rejected", func(t *testing.T) {
		t.Parallel()
		tunnel := &echoTunnel{}
		conn := dialTestServer(t, startTestServer(t, config, tunnel))
		require.Equal(t, http.StatusBadRequest, exchangeTestHTTP(t, conn,
			"POST "+testWsPath+" HTTP/1.1\r\nHost: localhost\r\nContent-Length: 5\r\n\r\nhello"))

		time.Sleep(2 * handshakeTimeout)
		require.NoError(t, conn.SetDeadline(time.Now().Add(testWaitLimit)))
		stream, err := newTestClient(t).DialConn(openTestWebsocket(t, conn), metadata.ParseSocksaddr(testTarget))
		require.NoError(t, err)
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
		stream, err := newTestClient(t).DialConn(conn, metadata.ParseSocksaddr(testTarget))
		require.NoError(t, err)
		requireEcho(t, conn, stream, "before the timeout")

		time.Sleep(2 * handshakeTimeout)
		requireEcho(t, conn, stream, "after the timeout")
		require.EqualValues(t, 1, tunnel.relayed.Load())
	})
}

func TestAuthenticatedConnOutlivesHandshakeTimeout(t *testing.T) {
	setHandshakeTimeout(t, testProgressTimeout)
	transports := append([]testTransport{{
		name:   "mkcp",
		config: LC.VmessServer{MKCPConfig: testMKCPConfig},
		open:   openTestMKCP,
	}}, testTCPTransports...)
	for _, transport := range transports {
		t.Run(transport.name, func(t *testing.T) {
			t.Parallel()
			tunnel := &echoTunnel{}
			conn := dialTestServer(t, startTestServer(t, transport.config, tunnel))
			stream, err := newTestClient(t).DialConn(transport.open(t, conn), metadata.ParseSocksaddr(testTarget))
			require.NoError(t, err)
			requireEcho(t, conn, stream, "before the timeout")

			// Not a guess: the connection has to stay idle for longer than the timeout.
			time.Sleep(2 * handshakeTimeout)
			requireEcho(t, conn, stream, "after the timeout")
			require.EqualValues(t, 1, tunnel.relayed.Load())
		})
	}

	t.Run("udp", func(t *testing.T) {
		t.Parallel()
		tunnel := &echoTunnel{}
		conn := dialTestServer(t, startTestServer(t, LC.VmessServer{}, tunnel))
		require.NoError(t, conn.SetDeadline(time.Now().Add(2*handshakeTimeout+testWaitLimit)))
		packetConn, err := newTestClient(t).DialPacketConn(conn, metadata.ParseSocksaddr(testTarget))
		require.NoError(t, err)

		buffer := make([]byte, 2048)
		for i, message := range []string{"before the timeout", "after the timeout"} {
			if i > 0 {
				time.Sleep(2 * handshakeTimeout)
			}
			_, err = packetConn.Write([]byte(message))
			require.NoError(t, err)
			n, _, err := packetConn.ReadFrom(buffer)
			require.NoError(t, err)
			require.Equal(t, message, string(buffer[:n]))
		}
		require.EqualValues(t, 2, tunnel.relayed.Load())
	})
}

// deadlineRecordConn records the read deadlines that are set on it. It has TCP
// addresses because net.Pipe does not provide any.
type deadlineRecordConn struct {
	net.Conn
	mu        sync.Mutex
	deadlines []time.Time
}

func (*deadlineRecordConn) LocalAddr() net.Addr {
	return &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 1080}
}

func (*deadlineRecordConn) RemoteAddr() net.Addr {
	return &net.TCPAddr{IP: net.IPv4(192, 0, 2, 10), Port: 12345}
}

func (c *deadlineRecordConn) SetReadDeadline(deadline time.Time) error {
	c.mu.Lock()
	c.deadlines = append(c.deadlines, deadline)
	c.mu.Unlock()
	return c.Conn.SetReadDeadline(deadline)
}

func (c *deadlineRecordConn) snapshot() []time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]time.Time(nil), c.deadlines...)
}

// observingTunnel reports the deadlines conn has seen when relaying starts.
type observingTunnel struct {
	echoTunnel
	conn     *deadlineRecordConn
	observed chan []time.Time
}

func (o *observingTunnel) HandleTCPConn(conn net.Conn, _ *C.Metadata) {
	o.observed <- o.conn.snapshot()
	_ = conn.Close()
}

// mKCP and Mekya drop a connection that does not look authenticated after a few
// seconds. The sign they rely on is the removal of the read deadline, which has
// to happen even when the target never sends anything.
func TestHandshakeDeadlineIsRemovedBeforeRelaying(t *testing.T) {
	clientConn, serverConn := net.Pipe()
	t.Cleanup(func() { _ = clientConn.Close() })
	recorder := &deadlineRecordConn{Conn: serverConn}
	tunnel := &observingTunnel{conn: recorder, observed: make(chan []time.Time, 1)}
	listener := startTestServer(t, LC.VmessServer{}, tunnel)

	done := make(chan struct{})
	go func() {
		defer close(done)
		listener.HandleConn(recorder, tunnel)
	}()
	require.NoError(t, clientConn.SetDeadline(time.Now().Add(testWaitLimit)))
	_, err := newTestClient(t).DialConn(clientConn, metadata.ParseSocksaddr(testTarget))
	require.NoError(t, err)

	select {
	case deadlines := <-tunnel.observed:
		require.Len(t, deadlines, 2)
		require.False(t, deadlines[0].IsZero())
		require.True(t, deadlines[1].IsZero())
	case <-time.After(testWaitLimit):
		t.Fatal("the request did not reach the tunnel")
	}
	select {
	case <-done:
	case <-time.After(testWaitLimit):
		t.Fatal("the connection handler did not return")
	}
}

// pipeListenConfig hands out one end of a net.Pipe as the UDP socket, so that a
// server can run on the fake clock of a synctest bubble.
type pipeListenConfig struct {
	C.InboundListenConfig
	conn net.Conn
}

func (c pipeListenConfig) ListenPacket(context.Context, string, string) (net.PacketConn, error) {
	return pipePacketConn{Conn: c.conn}, nil
}

// pipePacketConn is a net.PacketConn with a single peer. The pipe keeps the
// boundaries of the packets.
type pipePacketConn struct{ net.Conn }

func (pipePacketConn) LocalAddr() net.Addr {
	return &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 1080}
}

func (c pipePacketConn) ReadFrom(b []byte) (int, net.Addr, error) {
	n, err := c.Conn.Read(b)
	return n, &net.UDPAddr{IP: net.IPv4(192, 0, 2, 10), Port: 12345}, err
}

func (c pipePacketConn) WriteTo(b []byte, _ net.Addr) (int, error) {
	return c.Conn.Write(b)
}

// requireEchoAfterSilence opens a connection through stream and expects it to
// work after nothing was sent in either direction for silence.
func requireEchoAfterSilence(t *testing.T, stream net.Conn, silence time.Duration) {
	t.Helper()
	conn, err := newTestClient(t).DialConn(stream, metadata.ParseSocksaddr(testTarget))
	require.NoError(t, err)
	time.Sleep(silence)
	requireEcho(t, stream, conn, "after the silence")
}

// The first write of the server also tells mKCP that the peer has authenticated,
// but it only happens once the target has sent something. mKCP must not drop the
// connection while the target stays silent.
func TestSilentTargetKeepsMKCPConn(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		// Longer than both the handshake timeout and the time mKCP waits for the
		// authentication. The clock of the bubble moves on by itself.
		const silence = time.Minute
		near, far := net.Pipe()
		tunnel := &lateTunnel{silence: silence}
		listener, err := New(LC.VmessServer{
			Listen:     "127.0.0.1:0",
			Users:      testUsers,
			MKCPConfig: testMKCPConfig,
		}, pipeListenConfig{conn: far}, tunnel, inbound.WithInName("vmess-in"))
		require.NoError(t, err)
		t.Cleanup(func() {
			_ = listener.Close()
			// The clock stops with the test. mKCP connections need some time to end.
			time.Sleep(time.Minute)
		})
		stream := openTestMKCP(t, near)
		t.Cleanup(func() { _ = stream.Close() })

		requireEchoAfterSilence(t, stream, silence)
		require.EqualValues(t, 1, tunnel.relayed.Load())
	})
}

func TestSilentTargetKeepsMekyaConn(t *testing.T) {
	setHandshakeTimeout(t, testProgressTimeout)
	silence := 2 * handshakeTimeout
	tunnel := &lateTunnel{silence: silence}
	listener := startTestServer(t, LC.VmessServer{MekyaConfig: testMekyaConfig}, tunnel)
	client, err := mekya.NewClient(context.Background(), func(ctx context.Context) (net.Conn, error) {
		return new(net.Dialer).DialContext(ctx, "tcp", listener.AddrList()[0].String())
	}, testMekyaConfig.Build())
	require.NoError(t, err)
	t.Cleanup(func() { _ = client.Close() })
	stream, err := client.Dial(context.Background())
	require.NoError(t, err)
	t.Cleanup(func() { _ = stream.Close() })

	requireEchoAfterSilence(t, stream, silence)
	require.EqualValues(t, 1, tunnel.relayed.Load())
}

// HandleVmess has to keep reaching the running server when another one cannot be
// started in its place.
func TestFailedStartKeepsDefaultServer(t *testing.T) {
	previous := _listener
	t.Cleanup(func() { _listener = previous })

	tunnel := &echoTunnel{}
	running, err := New(LC.VmessServer{Listen: "127.0.0.1:0", Users: testUsers}, &trackingListenConfig{}, tunnel)
	require.NoError(t, err)
	t.Cleanup(func() { _ = running.Close() })
	require.Same(t, running, _listener)

	for _, tc := range []struct {
		name   string
		config LC.VmessServer
	}{
		{"rejected options", LC.VmessServer{
			Listen:      "127.0.0.1:0",
			Users:       testUsers,
			WsPath:      testWsPath,
			MekyaConfig: testMekyaConfig,
		}},
		{"address in use", LC.VmessServer{
			Listen: running.AddrList()[0].String(),
			Users:  testUsers,
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			failed, err := New(tc.config, &trackingListenConfig{}, &echoTunnel{})
			require.Error(t, err)
			require.Nil(t, failed)
			require.Same(t, running, _listener)

			clientConn, serverConn := net.Pipe()
			t.Cleanup(func() { _ = clientConn.Close() })
			require.True(t, HandleVmess(&deadlineRecordConn{Conn: serverConn}, tunnel))
			require.NoError(t, clientConn.SetDeadline(time.Now().Add(testWaitLimit)))
			stream, err := newTestClient(t).DialConn(clientConn, metadata.ParseSocksaddr(testTarget))
			require.NoError(t, err)
			requireEcho(t, clientConn, stream, "still running")
		})
	}
}

func TestPlainGetReturnsBadRequest(t *testing.T) {
	tunnel := &echoTunnel{}
	conn := dialTestServer(t, startTestServer(t, LC.VmessServer{WsPath: testWsPath}, tunnel))
	require.NoError(t, conn.SetDeadline(time.Now().Add(testWaitLimit)))
	_, err := io.WriteString(conn, "GET "+testWsPath+" HTTP/1.1\r\nHost: localhost\r\n\r\n")
	require.NoError(t, err)
	response, err := http.ReadResponse(bufio.NewReader(conn), nil)
	require.NoError(t, err)
	_, err = io.Copy(io.Discard, response.Body)
	require.NoError(t, err)
	require.NoError(t, response.Body.Close())
	require.Equal(t, http.StatusBadRequest, response.StatusCode)
	require.Zero(t, tunnel.relayed.Load())

	// The rejected request leaves the connection usable for an upgrade.
	stream, err := newTestClient(t).DialConn(openTestWebsocket(t, conn), metadata.ParseSocksaddr(testTarget))
	require.NoError(t, err)
	requireEcho(t, conn, stream, "upgraded")
	require.EqualValues(t, 1, tunnel.relayed.Load())
}
