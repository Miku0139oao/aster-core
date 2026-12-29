package sudoku

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	stdhttp "net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Miku0139oao/aster-core/adapter/inbound"
	N "github.com/Miku0139oao/aster-core/common/net"
	"github.com/Miku0139oao/aster-core/common/pool"
	C "github.com/Miku0139oao/aster-core/constant"
	LC "github.com/Miku0139oao/aster-core/listener/config"
	"github.com/Miku0139oao/aster-core/transport/sudoku"
	"github.com/Miku0139oao/aster-core/transport/sudoku/multiplex"

	"github.com/stretchr/testify/require"
)

// sudokuTestKey is the key newFallbackTestListener configures.
const sudokuTestKey = "sudoku-fallback-test-key"

// sudokuTestTunnel dials the metadata target and relays bytes, standing in for
// the full inbound tunnel stack (including the INNER fallback dial).
type sudokuTestTunnel struct{}

func (t *sudokuTestTunnel) HandleTCPConn(conn net.Conn, metadata *C.Metadata) {
	upstream, err := net.Dial("tcp", metadata.RemoteAddress())
	if err != nil {
		_ = conn.Close()
		return
	}
	N.Relay(conn, upstream)
}

func (t *sudokuTestTunnel) HandleUDPPacket(C.UDPPacket, *C.Metadata) {}
func (t *sudokuTestTunnel) NatTable() C.NatTable                     { return nil }

func newFallbackTestListener(t *testing.T, mode, fallback string) *Listener {
	t.Helper()
	l, err := New(LC.SudokuServer{
		Enable:       true,
		Listen:       "127.0.0.1:0",
		Key:          "sudoku-fallback-test-key",
		TableType:    "prefer_ascii",
		HTTPMaskMode: mode,
		Fallback:     fallback,
	}, inbound.NewListenConfig(), &sudokuTestTunnel{})
	require.NoError(t, err)
	t.Cleanup(func() { _ = l.Close() })
	return l
}

type putSpyAllocator struct {
	pool.Allocator
	mu   sync.Mutex
	puts [][]byte
}

func (a *putSpyAllocator) Put(buf []byte) error {
	a.mu.Lock()
	a.puts = append(a.puts, buf)
	a.mu.Unlock()
	return a.Allocator.Put(buf)
}

// TestUoTPacketDropReturnsPayloadToPool guards that the payload obtained from
// common/pool by UoTReader.ReadDatagram is released back to the pool on Drop.
func TestUoTPacketDropReturnsPayloadToPool(t *testing.T) {
	spy := &putSpyAllocator{Allocator: pool.DefaultAllocator}
	saved := pool.DefaultAllocator
	pool.DefaultAllocator = spy
	t.Cleanup(func() { pool.DefaultAllocator = saved })

	payload := pool.Get(128)
	require.NotNil(t, payload)

	p := &uotPacket{payload: payload}
	p.Drop()
	require.Nil(t, p.payload)

	spy.mu.Lock()
	require.Len(t, spy.puts, 1)
	require.Equal(t, &payload[0], &spy.puts[0][0], "Drop must return the ReadDatagram buffer to the pool")
	spy.mu.Unlock()

	// A zero-length datagram has no pooled payload and must not panic.
	(&uotPacket{}).Drop()
	spy.mu.Lock()
	defer spy.mu.Unlock()
	require.Len(t, spy.puts, 1)
}

type recordingListenConfig struct {
	called atomic.Bool
}

func (c *recordingListenConfig) Listen(_ context.Context, network, address string) (net.Listener, error) {
	c.called.Store(true)
	return net.Listen(network, address)
}

func (c *recordingListenConfig) ListenPacket(_ context.Context, network, address string) (net.PacketConn, error) {
	c.called.Store(true)
	return net.ListenPacket(network, address)
}

func TestNewRejectsInvalidConfigWithoutBinding(t *testing.T) {
	intPtr := func(v int) *int { return &v }
	cases := []struct {
		name   string
		mutate func(*LC.SudokuServer)
	}{
		{"aead-method", func(c *LC.SudokuServer) { c.AEADMethod = "not-a-cipher" }},
		{"padding", func(c *LC.SudokuServer) { c.PaddingMin = intPtr(80); c.PaddingMax = intPtr(20) }},
		{"handshake-timeout", func(c *LC.SudokuServer) { c.HandshakeTimeoutSecond = intPtr(-1) }},
		{"http-mask-mode", func(c *LC.SudokuServer) { c.HTTPMaskMode = "not-a-mode" }},
		{"path-root", func(c *LC.SudokuServer) { c.PathRoot = "a/b" }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			config := LC.SudokuServer{
				Enable: true,
				Listen: "127.0.0.1:0",
				Key:    "sudoku-validate-test-key",
			}
			tc.mutate(&config)
			lc := &recordingListenConfig{}
			l, err := New(config, lc, &sudokuTestTunnel{})
			require.Error(t, err)
			require.Nil(t, l)
			require.False(t, lc.called.Load(), "socket must not be bound before protocol validation")
		})
	}
}

func TestFallbackReceivesLargeHTTPRequestWithoutTunnelHeader(t *testing.T) {
	cookie := strings.Repeat("a", 700)
	cookies := make(chan string, 1)
	fallback := httptest.NewServer(stdhttp.HandlerFunc(func(w stdhttp.ResponseWriter, r *stdhttp.Request) {
		cookies <- r.Header.Get("Cookie")
		w.WriteHeader(stdhttp.StatusOK)
		_, _ = w.Write([]byte("fallback-ok"))
	}))
	defer fallback.Close()
	fallbackAddr := strings.TrimPrefix(fallback.URL, "http://")

	l := newFallbackTestListener(t, "auto", fallbackAddr)

	conn, err := net.Dial("tcp", l.Address())
	require.NoError(t, err)
	defer conn.Close()
	require.NoError(t, conn.SetDeadline(time.Now().Add(5*time.Second)))

	request := "GET / HTTP/1.1\r\nHost: example.com\r\nCookie: " + cookie + "\r\nConnection: close\r\n\r\n"
	_, err = conn.Write([]byte(request))
	require.NoError(t, err)

	resp, err := stdhttp.ReadResponse(bufio.NewReader(conn), nil)
	require.NoError(t, err)
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	require.Equal(t, stdhttp.StatusOK, resp.StatusCode)
	require.Equal(t, "fallback-ok", string(body))

	select {
	case got := <-cookies:
		require.Equal(t, cookie, got)
	case <-time.After(2 * time.Second):
		t.Fatal("fallback did not receive the complete request header")
	}
}

func TestFallbackReceivesFullBufferedMalformedRequest(t *testing.T) {
	fallbackLn, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer fallbackLn.Close()

	type fallbackResult struct {
		data []byte
		err  error
	}
	received := make(chan fallbackResult, 1)
	go func() {
		conn, err := fallbackLn.Accept()
		if err != nil {
			received <- fallbackResult{err: err}
			return
		}
		defer conn.Close()
		data, readErr := io.ReadAll(conn)
		received <- fallbackResult{data: data, err: readErr}
		_, _ = conn.Write([]byte("OK"))
	}()

	l := newFallbackTestListener(t, "auto", fallbackLn.Addr().String())

	conn, err := net.Dial("tcp", l.Address())
	require.NoError(t, err)
	defer conn.Close()
	require.NoError(t, conn.SetDeadline(time.Now().Add(5*time.Second)))

	// Valid request line plus one large header, then EOF before the blank line.
	// readHTTPRequest rejects this, and the Sudoku handshake fails suspiciously;
	// the fallback must still receive every byte buffered by the tunnel wrapper.
	request := "GET / HTTP/1.1\r\nHost: example.com\r\nX-Padding: " + strings.Repeat("b", 700) + "\r\n"
	_, err = conn.Write([]byte(request))
	require.NoError(t, err)
	tcpConn, ok := conn.(*net.TCPConn)
	require.True(t, ok, "expected a *net.TCPConn")
	require.NoError(t, tcpConn.CloseWrite())

	select {
	case result := <-received:
		require.NoError(t, result.err)
		require.True(t, bytes.Equal([]byte(request), result.data), "fallback received %d bytes, want %d", len(result.data), len(request))
	case <-time.After(2 * time.Second):
		t.Fatal("fallback did not receive the malformed request")
	}
	// The response direction is covered by
	// TestFallbackReceivesLargeHTTPRequestWithoutTunnelHeader. Here the client
	// half-closes with CloseWrite, and the inner fallback pipe has no CloseWrite,
	// so the relay tears the pipe down once the request direction ends; the
	// property under test is that no buffered request bytes are lost.
}

// peekTestTunnel waits briefly for the client to speak, like the sniffing peek
// of the real tunnel, and only then connects to the target.
type peekTestTunnel struct {
	sudokuTestTunnel
	peeked chan error
}

func (t *peekTestTunnel) HandleTCPConn(conn net.Conn, metadata *C.Metadata) {
	_ = conn.SetReadDeadline(time.Now().Add(200 * time.Millisecond))
	_, err := conn.Read(make([]byte, 1))
	t.peeked <- err
	if !errors.Is(err, os.ErrDeadlineExceeded) {
		_ = conn.Close()
		return
	}
	_ = conn.SetReadDeadline(time.Time{})
	t.sudokuTestTunnel.HandleTCPConn(conn, metadata)
}

// abortCountingConn stands in for the connection of an HTTPMask session.
type abortCountingConn struct {
	net.Conn
	rejected   bool
	aborts     atomic.Int32
	closed     atomic.Bool
	lateAborts atomic.Int32
}

func (c *abortCountingConn) IsHTTPMaskRejected() bool { return c.rejected }

func (c *abortCountingConn) AbortHandshake() {
	c.aborts.Add(1)
	if c.closed.Load() {
		c.lateAborts.Add(1)
	}
}

func (c *abortCountingConn) Close() error {
	c.closed.Store(true)
	return c.Conn.Close()
}

// startTestServer runs handle for every connection accepted until the test ends.
func startTestServer(t *testing.T, handle func(conn net.Conn)) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer conn.Close()
				handle(conn)
			}()
		}
	}()
	return ln.Addr().String()
}

func newTCPPair(t *testing.T) (*net.TCPConn, net.Conn) {
	t.Helper()
	ln, err := net.ListenTCP("tcp", &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)})
	require.NoError(t, err)
	defer ln.Close()
	require.NoError(t, ln.SetDeadline(time.Now().Add(5*time.Second)))

	client, err := net.DialTCP("tcp", nil, ln.Addr().(*net.TCPAddr))
	require.NoError(t, err)
	t.Cleanup(func() { _ = client.Close() })
	require.NoError(t, client.SetDeadline(time.Now().Add(5*time.Second)))

	server, err := ln.Accept()
	require.NoError(t, err)
	t.Cleanup(func() { _ = server.Close() })
	return client, server
}

func newTestClientConfig(t *testing.T, server string) *sudoku.ProtocolConfig {
	t.Helper()
	tables, err := sudoku.NewClientTablesWithCustomPatterns(sudoku.ClientAEADSeed(sudokuTestKey), "prefer_ascii", "", nil)
	require.NoError(t, err)
	require.Len(t, tables, 1)

	cfg := sudoku.DefaultConfig()
	cfg.ServerAddress = server
	cfg.Key = sudokuTestKey
	cfg.Table = tables[0]
	return cfg
}

func startHandleConn(l *Listener, conn net.Conn) <-chan struct{} {
	done := make(chan struct{})
	go func() {
		defer close(done)
		l.handleConn(conn, &sudokuTestTunnel{})
	}()
	return done
}

func waitHandleConn(t *testing.T, done <-chan struct{}) {
	t.Helper()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("handleConn did not return")
	}
}

func TestMuxServerSpeaksFirst(t *testing.T) {
	const banner = "220 ready\r\n"
	target := startTestServer(t, func(conn net.Conn) {
		if _, err := conn.Write([]byte(banner)); err != nil {
			return
		}
		_, _ = io.Copy(conn, conn)
	})

	tunnel := &peekTestTunnel{peeked: make(chan error, 1)}
	l, err := New(LC.SudokuServer{
		Enable:       true,
		Listen:       "127.0.0.1:0",
		Key:          sudokuTestKey,
		TableType:    "prefer_ascii",
		HTTPMaskMode: "legacy",
	}, inbound.NewListenConfig(), tunnel)
	require.NoError(t, err)
	t.Cleanup(func() { _ = l.Close() })
	clientCfg := newTestClientConfig(t, l.Address())

	raw, err := net.Dial("tcp", l.Address())
	require.NoError(t, err)
	defer raw.Close()
	// Mux streams have no deadlines of their own. An expired deadline on the
	// carrier closes the session, which ends every read below.
	require.NoError(t, raw.SetDeadline(time.Now().Add(5*time.Second)))

	session, err := sudoku.ClientHandshake(raw, clientCfg)
	require.NoError(t, err)
	mux, err := sudoku.StartMultiplexClient(context.Background(), session)
	require.NoError(t, err)
	defer mux.Close()
	stream, err := mux.Dial(context.Background(), target)
	require.NoError(t, err)
	defer stream.Close()

	greeting := make([]byte, len(banner))
	_, err = io.ReadFull(stream, greeting)
	require.NoError(t, err, "the banner did not arrive while the client was silent")
	require.Equal(t, banner, string(greeting))
	require.ErrorIs(t, <-tunnel.peeked, os.ErrDeadlineExceeded)

	// The read left behind by the expired peek receives the first byte, so a
	// complete echo shows that nothing is lost or reordered.
	require.NoError(t, raw.SetDeadline(time.Now().Add(10*time.Second)))
	large := make([]byte, 256*1024)
	for i := range large {
		large[i] = byte(i ^ i>>8 ^ i>>16)
	}
	for _, message := range [][]byte{[]byte("EHLO example.com\r\n"), large} {
		_, err = stream.Write(message)
		require.NoError(t, err)
		reply := make([]byte, len(message))
		_, err = io.ReadFull(stream, reply)
		require.NoError(t, err)
		require.True(t, bytes.Equal(message, reply), "echo of %d bytes differs", len(message))
	}

	// Half-close still has to pass through the deadline wrapper.
	halfCloser, ok := stream.(interface{ CloseWrite() error })
	require.True(t, ok, "expected the mux stream to support CloseWrite")
	require.NoError(t, halfCloser.CloseWrite())
	rest, err := io.ReadAll(stream)
	require.NoError(t, err)
	require.Empty(t, rest)
}

func TestMuxInvalidTargetKeepsSession(t *testing.T) {
	echoAddr := startTestServer(t, func(conn net.Conn) { _, _ = io.Copy(conn, conn) })
	target, err := sudoku.EncodeAddress(echoAddr)
	require.NoError(t, err)

	base := newFallbackTestListener(t, "legacy", "")
	clientCfg := newTestClientConfig(t, base.Address())
	// An expired deadline on client closes the session, which ends every read below.
	client, server := newTCPPair(t)
	done := startHandleConn(&Listener{protoConf: base.protoConf, handler: base.handler}, server)

	conn, err := sudoku.ClientHandshake(client, clientCfg)
	require.NoError(t, err)
	// MultiplexClient refuses to send an invalid target, so the session is started by hand.
	require.NoError(t, sudoku.WriteKIPMessage(conn, sudoku.KIPTypeStartMux, nil))
	session, err := multiplex.NewClientSession(conn)
	require.NoError(t, err)
	defer session.Close()

	requireEcho := func(stream net.Conn, message string) {
		t.Helper()
		_, err := stream.Write([]byte(message))
		require.NoError(t, err)
		reply := make([]byte, len(message))
		_, err = io.ReadFull(stream, reply)
		require.NoError(t, err)
		require.Equal(t, message, string(reply))
	}

	established, err := session.OpenStream(target)
	require.NoError(t, err)
	defer established.Close()
	requireEcho(established, "before")

	for _, payload := range [][]byte{
		nil,                    // no address
		{0xff, 1, 2, 3},        // unknown address type
		target[:len(target)-1], // truncated address
	} {
		rejected, err := session.OpenStream(payload)
		require.NoError(t, err)
		// The server resets the stream, so the read may end with an error.
		rest, _ := io.ReadAll(rejected)
		require.Empty(t, rest)
		require.NoError(t, rejected.Close())

		requireEcho(established, "still open")
		accepted, err := session.OpenStream(target)
		require.NoError(t, err)
		requireEcho(accepted, "new stream")
		require.NoError(t, accepted.Close())
	}

	// A closed session still has to end the accept loop.
	require.NoError(t, session.Close())
	waitHandleConn(t, done)
}

func TestUoTPacketDropReleasesBuffer(t *testing.T) {
	client, server := net.Pipe()
	defer client.Close()
	defer server.Close()
	require.NoError(t, client.SetDeadline(time.Now().Add(5*time.Second)))
	require.NoError(t, server.SetDeadline(time.Now().Add(5*time.Second)))
	writer := sudoku.NewUoTPacketConn(server)

	readPacket := func(data []byte) *uotPacket {
		var wire bytes.Buffer
		require.NoError(t, sudoku.WriteDatagram(&wire, "127.0.0.1:53", data))
		_, payload, err := sudoku.NewUoTReader(&wire).ReadDatagram()
		require.NoError(t, err)
		return &uotPacket{payload: payload, writer: writer}
	}

	// The pool may drop a buffer or hand out another one, so a single miss
	// proves nothing. Holding on to payload keeps its address from being reused
	// by the allocator, so a match can only come from the pool.
	data := bytes.Repeat([]byte("d"), 512)
	reused := false
	for i := 0; i < 100 && !reused; i++ {
		packet := readPacket(data)
		payload := packet.Data()
		require.Equal(t, data, payload)

		packet.Drop()
		require.Nil(t, packet.payload)
		require.NotPanics(t, packet.Drop)
		require.Nil(t, packet.Data())

		reused = &pool.Get(len(data))[0] == &payload[0]
	}
	require.True(t, reused, "dropped payloads never came back from the pool")

	// An empty datagram has no buffer to return.
	empty := readPacket(nil)
	require.NotPanics(t, empty.Drop)

	// The NAT table keeps the packet for replies after it was dropped.
	packet := readPacket(data)
	packet.Drop()
	type datagram struct {
		addr    string
		payload []byte
		err     error
	}
	received := make(chan datagram, 1)
	go func() {
		addr, payload, err := sudoku.NewUoTReader(client).ReadDatagram()
		if err != nil {
			received <- datagram{err: err}
			return
		}
		received <- datagram{addr: addr.String(), payload: payload}
	}()
	reply := []byte("reply")
	n, err := packet.WriteBack(reply, &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 5353})
	require.NoError(t, err)
	require.Equal(t, len(reply), n)
	got := <-received
	require.NoError(t, got.err)
	require.Equal(t, "127.0.0.1:5353", got.addr)
	require.Equal(t, reply, got.payload)
}

func TestFailedHandshakeAbortsSession(t *testing.T) {
	received := make(chan []byte, 1)
	fallbackAddr := startTestServer(t, func(conn net.Conn) {
		data, _ := io.ReadAll(conn)
		received <- data
	})
	base := newFallbackTestListener(t, "legacy", "")
	// Without a tunnel server the accepted conn itself is what gets handshaked.
	newListener := func(fallback string) *Listener {
		return &Listener{protoConf: base.protoConf, handler: base.handler, fallback: fallback}
	}

	badData := bytes.Repeat([]byte("not a sudoku handshake\n"), 32)
	tests := []struct {
		name     string
		fallback string
		rejected bool
		relayed  bool
		aborts   int32
	}{
		{name: "no fallback", aborts: 1},
		{name: "unusable fallback", fallback: "missing-port", aborts: 1},
		{name: "relayed to fallback", fallback: fallbackAddr, relayed: true},
		{name: "rejected request relayed to fallback", fallback: fallbackAddr, rejected: true, relayed: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			client, server := newTCPPair(t)
			_, err := client.Write(badData)
			require.NoError(t, err)
			require.NoError(t, client.CloseWrite())

			conn := &abortCountingConn{Conn: server, rejected: tt.rejected}
			waitHandleConn(t, startHandleConn(newListener(tt.fallback), conn))

			require.Equal(t, tt.aborts, conn.aborts.Load())
			require.Zero(t, conn.lateAborts.Load(), "the session has to be aborted before the conn is closed")
			require.True(t, conn.closed.Load())
			if tt.relayed {
				select {
				case data := <-received:
					require.True(t, bytes.Equal(badData, data), "fallback received %d bytes, want %d", len(data), len(badData))
				case <-time.After(5 * time.Second):
					t.Fatal("fallback did not receive the relayed data")
				}
			}
		})
	}

	t.Run("regular close", func(t *testing.T) {
		echoAddr := startTestServer(t, func(conn net.Conn) { _, _ = io.Copy(conn, conn) })
		clientCfg := newTestClientConfig(t, base.Address())
		client, server := newTCPPair(t)
		conn := &abortCountingConn{Conn: server}
		done := startHandleConn(newListener(""), conn)

		session, err := sudoku.ClientHandshake(client, clientCfg)
		require.NoError(t, err)
		target, err := sudoku.EncodeAddress(echoAddr)
		require.NoError(t, err)
		require.NoError(t, sudoku.WriteKIPMessage(session, sudoku.KIPTypeOpenTCP, target))
		_, err = session.Write([]byte("ping"))
		require.NoError(t, err)
		reply := make([]byte, 4)
		_, err = io.ReadFull(session, reply)
		require.NoError(t, err)
		require.Equal(t, "ping", string(reply))
		_ = session.Close()

		waitHandleConn(t, done)
		require.Zero(t, conn.aborts.Load())
		require.True(t, conn.closed.Load())
	})
}
