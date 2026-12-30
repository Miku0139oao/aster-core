package sing_vless

import (
	"bufio"
	"bytes"
	"context"
	gotls "crypto/tls"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Miku0139oao/aster-core/adapter/inbound"
	N "github.com/Miku0139oao/aster-core/common/net"
	C "github.com/Miku0139oao/aster-core/constant"
	LC "github.com/Miku0139oao/aster-core/listener/config"
	"github.com/Miku0139oao/aster-core/listener/sing"
	"github.com/Miku0139oao/aster-core/transport/gun"
	"github.com/Miku0139oao/aster-core/transport/vless"
	"github.com/Miku0139oao/aster-core/transport/vless/encryption"
	mihomoVMess "github.com/Miku0139oao/aster-core/transport/vmess"
	"github.com/Miku0139oao/aster-core/transport/xhttp"

	"github.com/metacubex/http"
	vmess "github.com/metacubex/sing-vmess"
	M "github.com/metacubex/sing/common/metadata"
	"github.com/stretchr/testify/require"
)

const (
	handshakeTestUUID = "b831381d-6324-4d53-ad4f-8cda48b30811"

	// shortHandshakeTimeout is used where the server only has to close a
	// connection. It is far below every other timeout of the HTTP server, so none
	// of those can close the connection first.
	shortHandshakeTimeout = 200 * time.Millisecond

	// requestHandshakeTimeout is used where a request has to be accepted before
	// the timeout expires, which may take a while on a busy machine.
	requestHandshakeTimeout = time.Second

	// handshakeTestWaitLimit bounds every wait on a real connection. It stays
	// below N.ReadHeaderTimeout.
	handshakeTestWaitLimit = 5 * time.Second

	// http2ClientPreface is everything an HTTP/2 client sends before its first
	// request: the fixed string and an empty SETTINGS frame.
	http2ClientPreface = "PRI * HTTP/2.0\r\n\r\nSM\r\n\r\n" + "\x00\x00\x00\x04\x00\x00\x00\x00\x00"
)

var handshakeTestTarget = M.ParseSocksaddr("192.0.2.1:80")

func handshakeTestDestination() *vless.DstAddr {
	return &vless.DstAddr{AddrType: vless.AtypIPv4, Addr: []byte{192, 0, 2, 1}, Port: 80}
}

// echoTunnel sends everything it receives back to where it came from.
type echoTunnel struct{}

func (echoTunnel) HandleTCPConn(conn net.Conn, _ *C.Metadata) {
	defer conn.Close()
	buffer := make([]byte, 32*1024)
	for {
		n, err := conn.Read(buffer)
		if err != nil {
			return
		}
		if _, err = conn.Write(buffer[:n]); err != nil {
			return
		}
	}
}

func (echoTunnel) HandleUDPPacket(packet C.UDPPacket, _ *C.Metadata) {
	defer packet.Drop()
	_, _ = packet.WriteBack(packet.Data(), handshakeTestTarget.UDPAddr())
}

func (echoTunnel) NatTable() C.NatTable { return nil }

// recordConn keeps what a client writes instead of sending it. Nothing ever
// answers.
type recordConn struct {
	net.Conn
	written []byte
}

func (c *recordConn) Write(p []byte) (int, error) {
	c.written = append(c.written, p...)
	return len(p), nil
}

func (c *recordConn) Read([]byte) (int, error) { return 0, io.EOF }

// queuedConn sends in the background. An in-memory pipe has no send buffer, but
// both ends of the decryption handshake write before they have read everything.
type queuedConn struct {
	net.Conn
	queue     chan []byte
	closed    chan struct{}
	closeOnce sync.Once
}

func newQueuedConn(conn net.Conn) *queuedConn {
	c := &queuedConn{Conn: conn, queue: make(chan []byte, 64), closed: make(chan struct{})}
	go func() {
		for {
			select {
			case data := <-c.queue:
				if _, err := conn.Write(data); err != nil {
					return
				}
			case <-c.closed:
				return
			}
		}
	}()
	return c
}

func (c *queuedConn) Write(p []byte) (int, error) {
	select {
	case c.queue <- bytes.Clone(p):
		return len(p), nil
	case <-c.closed:
		return 0, net.ErrClosed
	}
}

func (c *queuedConn) Close() error {
	c.closeOnce.Do(func() { close(c.closed) })
	return c.Conn.Close()
}

// newTestDecryption returns a matching pair of settings for the server and the
// client. The padding has a fixed size and is sent without delays.
func newTestDecryption(t *testing.T) (decryption, clientEncryption string) {
	t.Helper()
	privateKey, password, _, err := encryption.GenX25519("")
	require.NoError(t, err)
	return "mlkem768x25519plus.native.0s.100-35-35." + privateKey,
		"mlkem768x25519plus.native.1rtt.100-35-35." + password
}

func newTestEncryption(t *testing.T, clientEncryption string) *encryption.ClientInstance {
	t.Helper()
	client, err := encryption.NewClient(clientEncryption)
	require.NoError(t, err)
	return client
}

type handshakeTestServer struct {
	decryption string
	flow       string
	tls        *gotls.Config
}

// serve handles one end of an in-memory connection. It returns the other end and
// a channel that is closed when the handler returns.
func (s handshakeTestServer) serve(t *testing.T) (net.Conn, <-chan struct{}) {
	t.Helper()
	handler, err := sing.NewListenerHandler(sing.ListenerConfig{Tunnel: echoTunnel{}, Type: C.VLESS})
	require.NoError(t, err)
	service := NewService[string](handler)
	require.NoError(t, service.UpdateUsers([]string{"user"}, []string{handshakeTestUUID}, []string{s.flow}))
	listener := &Listener{service: service}
	listener.decryption, err = encryption.NewServer(s.decryption)
	require.NoError(t, err)

	clientPipe, serverPipe := net.Pipe()
	client := newQueuedConn(clientPipe)
	var server net.Conn = newQueuedConn(serverPipe)
	if s.tls != nil {
		server = gotls.Server(server, s.tls)
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		listener.HandleConn(server, echoTunnel{})
	}()
	t.Cleanup(func() {
		_ = client.Close()
		<-done
	})
	return client, done
}

// openStream sends a VLESS request without any data.
func openStream(t *testing.T, conn net.Conn, flow string, destination *vless.DstAddr) net.Conn {
	t.Helper()
	var addons *vless.Addons
	if flow != "" {
		addons = &vless.Addons{Flow: flow}
	}
	client, err := vless.NewClient(handshakeTestUUID, addons)
	require.NoError(t, err)
	stream, err := client.StreamConn(conn, destination)
	require.NoError(t, err)
	_, err = stream.Write(nil)
	require.NoError(t, err)
	return stream
}

// exchangeFunc sends message and returns what the server answers.
type exchangeFunc func(message string) (string, error)

func streamExchange(stream net.Conn) exchangeFunc {
	return func(message string) (string, error) {
		if _, err := stream.Write([]byte(message)); err != nil {
			return "", err
		}
		reply := make([]byte, len(message))
		_, err := io.ReadFull(stream, reply)
		return string(reply), err
	}
}

func packetExchange(conn net.PacketConn) exchangeFunc {
	return func(message string) (string, error) {
		if _, err := conn.WriteTo([]byte(message), handshakeTestTarget.UDPAddr()); err != nil {
			return "", err
		}
		reply := make([]byte, 1500)
		n, _, err := conn.ReadFrom(reply)
		return string(reply[:n]), err
	}
}

// muxExchange opens a new stream inside of the mux connection for every message.
func muxExchange(conn net.Conn) exchangeFunc {
	var sessionID uint16
	return func(message string) (string, error) {
		sessionID++
		var address bytes.Buffer
		if err := vmess.AddressSerializer.WriteAddrPort(&address, handshakeTestTarget); err != nil {
			return "", err
		}
		// Session ID, status, option and network come before the address.
		frame := binary.BigEndian.AppendUint16(nil, uint16(5+address.Len()))
		frame = binary.BigEndian.AppendUint16(frame, sessionID)
		frame = append(frame, vmess.StatusNew, vmess.OptionData, vmess.NetworkTCP)
		frame = append(frame, address.Bytes()...)
		frame = binary.BigEndian.AppendUint16(frame, uint16(len(message)))
		frame = append(frame, message...)
		if _, err := conn.Write(frame); err != nil {
			return "", err
		}
		// The answer has the same layout, without network and address.
		const headerLen = 8
		reply := make([]byte, headerLen+len(message))
		if _, err := io.ReadFull(conn, reply); err != nil {
			return "", err
		}
		if id := binary.BigEndian.Uint16(reply[2:]); id != sessionID {
			return "", errors.New("answer for another mux stream")
		}
		return string(reply[headerLen:]), nil
	}
}

// requireClosedAtTimeout waits for the server to give up on a connection that
// was opened at start.
func requireClosedAtTimeout(t *testing.T, client net.Conn, done <-chan struct{}, start time.Time) {
	t.Helper()
	select {
	case <-done:
	case <-time.After(2 * handshakeTimeout):
		t.Fatal("connection is still open after the handshake timeout")
	}
	require.Equal(t, handshakeTimeout, time.Since(start))
	_, err := client.Read(make([]byte, 1))
	require.ErrorIs(t, err, io.EOF)
}

func TestHandshakeTimeoutClosesIdleConn(t *testing.T) {
	require.Equal(t, N.HandshakeTimeout, handshakeTimeout)
	decryption, _ := newTestDecryption(t)
	serverTLS, _ := tlsTestConfigs(t)
	tests := map[string]handshakeTestServer{
		"plain":      {},
		"decryption": {decryption: decryption},
		"tls":        {tls: serverTLS},
	}
	for name, server := range tests {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				start := time.Now()
				client, done := server.serve(t)
				requireClosedAtTimeout(t, client, done, start)
			})
		})
	}
}

func TestHandshakeTimeoutClosesPartialHandshake(t *testing.T) {
	decryption, clientEncryption := newTestDecryption(t)

	record := &recordConn{}
	openStream(t, record, "", handshakeTestDestination())
	partialRequest := record.written[:len(record.written)-1]

	record = &recordConn{}
	_, err := newTestEncryption(t, clientEncryption).Handshake(record)
	require.ErrorIs(t, err, io.EOF)
	partialHello := record.written[:len(record.written)/2]

	tests := map[string]struct {
		server handshakeTestServer
		send   func(t *testing.T, client net.Conn)
	}{
		"request": {
			send: func(t *testing.T, client net.Conn) {
				_, err := client.Write(partialRequest)
				require.NoError(t, err)
			},
		},
		"decryption handshake": {
			server: handshakeTestServer{decryption: decryption},
			send: func(t *testing.T, client net.Conn) {
				_, err := client.Write(partialHello)
				require.NoError(t, err)
			},
		},
		"request after the decryption handshake": {
			server: handshakeTestServer{decryption: decryption},
			send: func(t *testing.T, client net.Conn) {
				conn, err := newTestEncryption(t, clientEncryption).Handshake(client)
				require.NoError(t, err)
				_, err = conn.Write(partialRequest)
				require.NoError(t, err)
			},
		},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				start := time.Now()
				client, done := test.server.serve(t)
				test.send(t, client)
				requireClosedAtTimeout(t, client, done, start)
			})
		})
	}
}

func TestAuthenticatedConnOutlivesHandshakeTimeout(t *testing.T) {
	decryption, clientEncryption := newTestDecryption(t)
	serverTLS, clientTLS := tlsTestConfigs(t)

	tests := map[string]struct {
		server handshakeTestServer
		open   func(t *testing.T, client net.Conn) exchangeFunc
	}{
		"tcp": {
			open: func(t *testing.T, client net.Conn) exchangeFunc {
				return streamExchange(openStream(t, client, "", handshakeTestDestination()))
			},
		},
		"udp": {
			open: func(t *testing.T, client net.Conn) exchangeFunc {
				destination := handshakeTestDestination()
				destination.UDP = true
				stream := openStream(t, client, "", destination)
				vlessClient, err := vless.NewClient(handshakeTestUUID, nil)
				require.NoError(t, err)
				return packetExchange(vlessClient.PacketConn(stream, handshakeTestTarget.UDPAddr()))
			},
		},
		"mux": {
			open: func(t *testing.T, client net.Conn) exchangeFunc {
				return muxExchange(openStream(t, client, "", &vless.DstAddr{Mux: true}))
			},
		},
		"decryption": {
			server: handshakeTestServer{decryption: decryption},
			open: func(t *testing.T, client net.Conn) exchangeFunc {
				conn, err := newTestEncryption(t, clientEncryption).Handshake(client)
				require.NoError(t, err)
				return streamExchange(openStream(t, conn, "", handshakeTestDestination()))
			},
		},
		"vision over tls": {
			server: handshakeTestServer{flow: vless.XRV, tls: serverTLS},
			open: func(t *testing.T, client net.Conn) exchangeFunc {
				conn := gotls.Client(client, clientTLS)
				require.NoError(t, conn.Handshake())
				return streamExchange(openStream(t, conn, vless.XRV, handshakeTestDestination()))
			},
		},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				client, done := test.server.serve(t)
				exchange := test.open(t, client)

				for _, message := range []string{"first", "second"} {
					time.Sleep(10 * handshakeTimeout)
					select {
					case <-done:
						t.Fatal("connection was closed")
					default:
					}
					require.NoError(t, client.SetDeadline(time.Now().Add(time.Second)))
					reply, err := exchange(message)
					require.NoError(t, err)
					require.Equal(t, message, reply)
					require.NoError(t, client.SetDeadline(time.Time{}))
				}
			})
		})
	}
}

// setHandshakeTimeout changes the timeout for one test. Call it before
// startTestListener, so that the listener is closed before the old value
// returns.
func setHandshakeTimeout(t *testing.T, timeout time.Duration) {
	t.Helper()
	saved := handshakeTimeout
	t.Cleanup(func() { handshakeTimeout = saved })
	handshakeTimeout = timeout
}

// startTestListener starts a listener without TLS that echoes everything.
func startTestListener(t *testing.T, config LC.VlessServer) *Listener {
	t.Helper()
	config.Enable = true
	config.Listen = "127.0.0.1:0"
	config.AllowInsecure = true
	config.Users = []LC.VlessUser{{Username: "user", UUID: handshakeTestUUID}}
	listener, err := New(config, inbound.NewListenConfig(), echoTunnel{})
	require.NoError(t, err)
	t.Cleanup(func() { _ = listener.Close() })
	return listener
}

func dialTestListener(t *testing.T, address string) net.Conn {
	t.Helper()
	conn, err := net.DialTimeout("tcp", address, handshakeTestWaitLimit)
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })
	return conn
}

// requireClosedByServer reads until the server closes conn.
func requireClosedByServer(t *testing.T, conn net.Conn) {
	t.Helper()
	require.NoError(t, conn.SetReadDeadline(time.Now().Add(handshakeTestWaitLimit)))
	_, err := io.Copy(io.Discard, conn)
	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
		t.Fatalf("the server kept the connection open for %s", handshakeTestWaitLimit)
	}
}

func requireEcho(t *testing.T, stream net.Conn, message string) {
	t.Helper()
	require.NoError(t, stream.SetDeadline(time.Now().Add(handshakeTestWaitLimit)))
	reply, err := streamExchange(stream)(message)
	require.NoError(t, err)
	require.Equal(t, message, reply)
	require.NoError(t, stream.SetDeadline(time.Time{}))
}

// upgradeTestConn opens a WebSocket on conn.
func upgradeTestConn(t *testing.T, conn net.Conn) net.Conn {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), handshakeTestWaitLimit)
	defer cancel()
	stream, err := mihomoVMess.StreamWebsocketConn(ctx, conn, &mihomoVMess.WebsocketConfig{
		Host:    "example.com",
		Port:    "80",
		Path:    "/ws",
		Headers: http.Header{},
	})
	require.NoError(t, err)
	return stream
}

func dialTestXHTTP(t *testing.T, address string, config *xhttp.Config, alpn []string) net.Conn {
	t.Helper()
	dialRaw := func(ctx context.Context) (net.Conn, error) {
		return new(net.Dialer).DialContext(ctx, "tcp", address)
	}
	withoutTLS := func(_ context.Context, conn net.Conn, _ bool) (net.Conn, error) { return conn, nil }
	client, err := xhttp.NewClient(config, func() http.RoundTripper {
		return xhttp.NewTransport(dialRaw, withoutTLS, nil, alpn, 0, 0)
	}, nil, false)
	require.NoError(t, err)
	t.Cleanup(func() { _ = client.Close() })
	ctx, cancel := context.WithTimeout(context.Background(), handshakeTestWaitLimit)
	defer cancel()
	conn, err := client.Dial(ctx)
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })
	return conn
}

func TestIdleH2CConnIsClosed(t *testing.T) {
	tests := map[string]string{
		"nothing sent":     "",
		"partial preface":  http2ClientPreface[:10],
		"complete preface": http2ClientPreface,
	}
	for name, sent := range tests {
		t.Run(name, func(t *testing.T) {
			setHandshakeTimeout(t, shortHandshakeTimeout)
			listener := startTestListener(t, LC.VlessServer{GrpcServiceName: "vless"})
			start := time.Now()
			conn := dialTestListener(t, listener.AddrList()[0].String())
			_, err := io.WriteString(conn, sent)
			require.NoError(t, err)
			requireClosedByServer(t, conn)
			require.GreaterOrEqual(t, time.Since(start), shortHandshakeTimeout)
		})
	}
}

// TestHTTPConnOutlivesHandshakeTimeout covers both timeouts of an HTTP based
// transport: the one until the first request and the one of the VLESS request.
func TestHTTPConnOutlivesHandshakeTimeout(t *testing.T) {
	tests := map[string]struct {
		config LC.VlessServer
		dial   func(t *testing.T, address string) net.Conn
	}{
		"websocket": {
			config: LC.VlessServer{WsPath: "/ws"},
			dial: func(t *testing.T, address string) net.Conn {
				return upgradeTestConn(t, dialTestListener(t, address))
			},
		},
		"grpc": {
			config: LC.VlessServer{GrpcServiceName: "vless"},
			dial: func(t *testing.T, address string) net.Conn {
				conn, err := gun.StreamGunWithConn(dialTestListener(t, address), nil, &gun.Config{
					ServiceName: "vless",
					Host:        "example.com",
				})
				require.NoError(t, err)
				t.Cleanup(func() { _ = conn.Close() })
				return conn
			},
		},
		"xhttp": {
			config: LC.VlessServer{XHTTPConfig: LC.XHTTPConfig{Path: "/xhttp", Mode: "packet-up"}},
			dial: func(t *testing.T, address string) net.Conn {
				return dialTestXHTTP(t, address, &xhttp.Config{
					Host: "example.com",
					Path: "/xhttp",
					Mode: "packet-up",
				}, nil)
			},
		},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			setHandshakeTimeout(t, requestHandshakeTimeout)
			address := startTestListener(t, test.config).AddrList()[0].String()
			stream := openStream(t, test.dial(t, address), "", handshakeTestDestination())
			requireEcho(t, stream, "before the timeout")

			// This connection is accepted later and never sends a request. Once the
			// server has closed it, the timeout has passed for the stream as well.
			requireClosedByServer(t, dialTestListener(t, address))

			requireEcho(t, stream, "after the timeout")
		})
	}
}

func TestHTTPServerLimits(t *testing.T) {
	tests := map[string]struct {
		config          LC.VlessServer
		maxHeaderValues int
	}{
		"websocket":    {config: LC.VlessServer{WsPath: "/ws"}},
		"grpc":         {config: LC.VlessServer{GrpcServiceName: "vless"}},
		"xhttp":        {config: LC.VlessServer{XHTTPConfig: LC.XHTTPConfig{Path: "/xhttp"}}},
		"xhttp body":   {config: LC.VlessServer{XHTTPConfig: LC.XHTTPConfig{Path: "/xhttp", UplinkDataPlacement: xhttp.PlacementBody}}},
		"xhttp header": {config: LC.VlessServer{XHTTPConfig: LC.XHTTPConfig{Path: "/xhttp", UplinkDataPlacement: xhttp.PlacementHeader}}, maxHeaderValues: xhttpMaxHeaderValues},
		"xhttp cookie": {config: LC.VlessServer{XHTTPConfig: LC.XHTTPConfig{Path: "/xhttp", UplinkDataPlacement: xhttp.PlacementCookie}}, maxHeaderValues: xhttpMaxHeaderValues},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			server := startTestListener(t, test.config).httpServer
			require.Equal(t, N.ReadHeaderTimeout, server.ReadHeaderTimeout)
			require.Zero(t, server.ReadTimeout, "a read timeout would cut long sessions")
			require.Zero(t, server.WriteTimeout, "a write timeout would cut long sessions")
			require.Equal(t, test.maxHeaderValues, server.MaxHeaderValueCount)
			require.Zero(t, server.MaxHeaderBytes)
		})
	}
}

func TestPlainGetReturnsBadRequest(t *testing.T) {
	address := startTestListener(t, LC.VlessServer{WsPath: "/ws"}).AddrList()[0].String()
	for name, header := range map[string]string{
		"no upgrade":       "",
		"another protocol": "Connection: Upgrade\r\nUpgrade: h2c\r\n",
	} {
		t.Run(name, func(t *testing.T) {
			conn := dialTestListener(t, address)
			require.NoError(t, conn.SetDeadline(time.Now().Add(handshakeTestWaitLimit)))
			_, err := io.WriteString(conn, "GET /ws HTTP/1.1\r\nHost: example.com\r\n"+header+"\r\n")
			require.NoError(t, err)
			response, err := http.ReadResponse(bufio.NewReader(conn), nil)
			require.NoError(t, err)
			defer response.Body.Close()
			require.Equal(t, http.StatusBadRequest, response.StatusCode)
			require.Empty(t, response.Header.Get("Upgrade"))
			body, err := io.ReadAll(response.Body)
			require.NoError(t, err)
			require.Equal(t, "Bad Request\n", string(body))
		})
	}
}

// TestRefusedRequestDoesNotWaitForBody sends requests that belong to no stream
// and never finishes their bodies.
func TestRefusedRequestDoesNotWaitForBody(t *testing.T) {
	webSocket := LC.VlessServer{WsPath: "/ws"}
	xhttpConfig := LC.XHTTPConfig{Path: "/xhttp"}
	tests := map[string]struct {
		config LC.VlessServer
		path   string
		rest   string // what follows the Host header
		status int
	}{
		"no upgrade": {
			config: webSocket,
			path:   "/ws",
			rest:   "Content-Length: 10\r\n\r\n",
			status: http.StatusBadRequest,
		},
		"incomplete body": {
			config: webSocket,
			path:   "/ws",
			rest:   "Content-Length: 10\r\n\r\nhello",
			status: http.StatusBadRequest,
		},
		"chunked body": {
			config: webSocket,
			path:   "/ws",
			rest:   "Transfer-Encoding: chunked\r\n\r\n5\r\nhello\r\n",
			status: http.StatusBadRequest,
		},
		"unknown path": {
			config: webSocket,
			path:   "/other",
			rest:   "Content-Length: 10\r\n\r\n",
			status: http.StatusNotFound,
		},
		"websocket with grpc": {
			config: LC.VlessServer{WsPath: "/ws", GrpcServiceName: "vless"},
			path:   "/ws",
			rest:   "Content-Length: 10\r\n\r\n",
			status: http.StatusBadRequest,
		},
		"websocket with xhttp": {
			config: LC.VlessServer{WsPath: "/ws", XHTTPConfig: xhttpConfig},
			path:   "/ws",
			rest:   "Content-Length: 10\r\n\r\n",
			status: http.StatusBadRequest,
		},
		"grpc with xhttp": {
			config: LC.VlessServer{GrpcServiceName: "vless", XHTTPConfig: xhttpConfig},
			path:   "/other",
			rest:   "Content-Length: 10\r\n\r\n",
			status: http.StatusNotFound,
		},
	}
	setHandshakeTimeout(t, requestHandshakeTimeout)
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			conn := dialTestListener(t, startTestListener(t, test.config).AddrList()[0].String())
			require.NoError(t, conn.SetDeadline(time.Now().Add(handshakeTestWaitLimit)))
			_, err := io.WriteString(conn, "POST "+test.path+" HTTP/1.1\r\nHost: example.com\r\n"+test.rest)
			require.NoError(t, err)

			// The answer shows that the request was refused, and that the connection
			// was not just closed for sending no request in time.
			response, err := http.ReadResponse(bufio.NewReader(conn), nil)
			require.NoError(t, err)
			defer response.Body.Close()
			require.Equal(t, test.status, response.StatusCode)
			requireClosedByServer(t, conn)
		})
	}
}

// TestRefusedRequestKeepsConnection sends a complete body. The connection stays
// usable for longer than the body was allowed to take.
func TestRefusedRequestKeepsConnection(t *testing.T) {
	setHandshakeTimeout(t, requestHandshakeTimeout)
	address := startTestListener(t, LC.VlessServer{WsPath: "/ws"}).AddrList()[0].String()
	conn := dialTestListener(t, address)
	require.NoError(t, conn.SetDeadline(time.Now().Add(handshakeTestWaitLimit)))
	_, err := io.WriteString(conn, "POST /ws HTTP/1.1\r\nHost: example.com\r\nContent-Length: 5\r\n\r\nhello")
	require.NoError(t, err)
	response, err := http.ReadResponse(bufio.NewReader(conn), nil)
	require.NoError(t, err)
	defer response.Body.Close()
	require.Equal(t, http.StatusBadRequest, response.StatusCode)
	require.False(t, response.Close)
	_, err = io.Copy(io.Discard, response.Body)
	require.NoError(t, err)
	require.NoError(t, conn.SetDeadline(time.Time{}))

	// Each of these connections is accepted later and never sends a request. Once
	// the server has closed it, the timeout has passed for the first one as well.
	requireClosedByServer(t, dialTestListener(t, address))
	stream := openStream(t, upgradeTestConn(t, conn), "", handshakeTestDestination())
	requireEcho(t, stream, "before the timeout")
	requireClosedByServer(t, dialTestListener(t, address))
	requireEcho(t, stream, "after the timeout")
}

// TestEmptyBodyHasNoTimeout covers a request that takes long to handle. The
// server cancels the context of a request when it can no longer read from the
// connection.
func TestEmptyBodyHasNoTimeout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		client, conn := net.Pipe()
		listener := newVLESSFakeListener()
		listener.connections <- conn
		handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			select {
			case <-r.Context().Done():
				w.WriteHeader(http.StatusInternalServerError)
			case <-time.After(10 * handshakeTimeout):
				w.WriteHeader(http.StatusOK)
			}
		})
		server := &http.Server{Handler: limitRequestBody(handler, handshakeTimeout)}
		done := make(chan struct{})
		go func() {
			defer close(done)
			_ = server.Serve(listener)
		}()
		t.Cleanup(func() {
			_ = client.Close()
			_ = server.Close()
			<-done
		})

		_, err := io.WriteString(client, "GET / HTTP/1.1\r\nHost: example.com\r\n\r\n")
		require.NoError(t, err)
		response, err := http.ReadResponse(bufio.NewReader(client), nil)
		require.NoError(t, err)
		defer response.Body.Close()
		require.Equal(t, http.StatusOK, response.StatusCode)
	})
}

func TestXHTTPHeaderUplinkWithSmallChunks(t *testing.T) {
	const chunkSize = 64
	payload := packetTestPayload(40 * 1024)
	require.Greater(t, base64.RawURLEncoding.EncodedLen(len(payload))/chunkSize, http.DefaultMaxHeaderValueCount)

	for _, placement := range []struct{ name, key string }{
		{name: xhttp.PlacementHeader, key: "X-Data"},
		{name: xhttp.PlacementCookie, key: "x_data"},
	} {
		address := startTestListener(t, LC.VlessServer{XHTTPConfig: LC.XHTTPConfig{
			Path:                "/xhttp",
			Mode:                "packet-up",
			UplinkDataPlacement: placement.name,
			UplinkDataKey:       placement.key,
			UplinkChunkSize:     "64",
		}}).AddrList()[0].String()

		for protocol, alpn := range map[string][]string{
			"http1": {"http/1.1"},
			"h2c":   {"h2"},
		} {
			t.Run(placement.name+" over "+protocol, func(t *testing.T) {
				conn := dialTestXHTTP(t, address, &xhttp.Config{
					Host:                "example.com",
					Path:                "/xhttp",
					Mode:                "packet-up",
					UplinkDataPlacement: placement.name,
					UplinkDataKey:       placement.key,
					UplinkChunkSize:     "64",
				}, alpn)
				stream := openStream(t, conn, "", handshakeTestDestination())
				require.NoError(t, stream.SetDeadline(time.Now().Add(handshakeTestWaitLimit)))
				_, err := stream.Write(payload)
				require.NoError(t, err)
				reply := make([]byte, len(payload))
				_, err = io.ReadFull(stream, reply)
				require.NoError(t, err)
				require.True(t, bytes.Equal(payload, reply), "the server received something else")
			})
		}
	}
}
