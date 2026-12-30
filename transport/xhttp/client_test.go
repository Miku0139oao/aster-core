package xhttp

import (
	"context"
	"errors"
	"io"
	"net"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/metacubex/http"
	"github.com/metacubex/http/http2"
	"github.com/metacubex/http/httptrace"
	"github.com/metacubex/quic-go/http3"
	"github.com/stretchr/testify/require"
)

const (
	clientUploadHost = "example.com"
	clientUploadPath = "/xhttp"
	clientUploadByte = byte(0x5a)

	// clientUploadTimeout bounds all events of one test together.
	clientUploadTimeout = 10 * time.Second

	// clientUploadHoldWindow is how long a Write must stay blocked while the
	// connection below it does not accept data.
	clientUploadHoldWindow = 200 * time.Millisecond
)

var errClientUploadDial = errors.New("dial refused by test")

type clientUploadMode struct {
	mode     string
	requests int // started by Dial
}

// clientUploadModes lists the modes with a streaming upload and the number of
// requests each of them needs.
var clientUploadModes = []clientUploadMode{
	{mode: "stream-one", requests: 1},
	{mode: "stream-up", requests: 2},
}

// clientStalledModes adds packet-up, which starts its uploads after a Write.
var clientStalledModes = append(slices.Clone(clientUploadModes), clientUploadMode{mode: "packet-up", requests: 1})

func clientUploadContext(t *testing.T) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), clientUploadTimeout)
	t.Cleanup(cancel)
	return ctx
}

func clientUploadWait[T any](ctx context.Context, t *testing.T, events <-chan T, what string) T {
	t.Helper()
	var event T
	select {
	case event = <-events:
	case <-ctx.Done():
		t.Fatalf("timed out waiting for %s", what)
	}
	return event
}

// clientUploadServer is an h2c server which reports when requests start and end.
type clientUploadServer struct {
	addr    string
	started chan struct{}
	ended   chan struct{}
}

func clientUploadNewServer(t *testing.T, handler http.Handler) *clientUploadServer {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)

	s := &clientUploadServer{
		addr:    listener.Addr().String(),
		started: make(chan struct{}, 16),
		ended:   make(chan struct{}, 16),
	}
	protocols := new(http.Protocols)
	protocols.SetUnencryptedHTTP2(true)
	server := &http.Server{
		Protocols: protocols,
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			s.started <- struct{}{}
			defer func() { s.ended <- struct{}{} }()
			handler.ServeHTTP(w, r)
		}),
	}
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(func() { _ = server.Close() })
	return s
}

// clientUploadNewHandler returns the real server side. It reports the first
// uploaded byte and discards the rest.
func clientUploadNewHandler(t *testing.T, mode string, received chan<- byte) http.Handler {
	t.Helper()
	handler, err := NewServerHandler(ServerOption{
		Config: Config{
			Host:                 clientUploadHost,
			Path:                 clientUploadPath,
			Mode:                 mode,
			ScStreamUpServerSecs: "0", // no background padding
		},
		ConnHandler: func(conn net.Conn) {
			defer func() { _ = conn.Close() }()
			var b [1]byte
			if _, err := io.ReadFull(conn, b[:]); err != nil {
				return
			}
			received <- b[0]
			_, _ = io.Copy(io.Discard, conn)
		},
	})
	require.NoError(t, err)
	return handler
}

// clientUploadPendingHandler keeps every request open without answering it.
func clientUploadPendingHandler(_ http.ResponseWriter, r *http.Request) {
	<-r.Context().Done()
}

// clientUploadGateConn can hold writes back to simulate a stalled network.
type clientUploadGateConn struct {
	net.Conn
	blocked chan struct{} // signaled when a write is held back

	mu   sync.Mutex
	gate chan struct{} // nil while writes pass
}

// hold makes all following writes wait until release is called.
func (c *clientUploadGateConn) hold() (release func()) {
	gate := make(chan struct{})
	c.mu.Lock()
	c.gate = gate
	c.mu.Unlock()
	return sync.OnceFunc(func() {
		c.mu.Lock()
		c.gate = nil
		c.mu.Unlock()
		close(gate)
	})
}

func (c *clientUploadGateConn) Write(b []byte) (int, error) {
	c.mu.Lock()
	gate := c.gate
	c.mu.Unlock()
	if gate != nil {
		select {
		case c.blocked <- struct{}{}:
		default:
		}
		<-gate
	}
	return c.Conn.Write(b)
}

// clientUploadTransport reports when a round trip is over: either it failed or
// the owner of the response closed the body. The embedded transport promotes the
// methods httputils.CloseTransport looks for.
type clientUploadTransport struct {
	*http.Transport
	finished chan<- struct{}
}

func (t *clientUploadTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	resp, err := t.Transport.RoundTrip(req)
	if err != nil {
		t.finished <- struct{}{}
		return nil, err
	}
	resp.Body = &clientUploadBody{ReadCloser: resp.Body, finished: t.finished}
	return resp, nil
}

type clientUploadBody struct {
	io.ReadCloser
	once     sync.Once
	finished chan<- struct{}
}

func (b *clientUploadBody) Close() error {
	err := b.ReadCloser.Close()
	b.once.Do(func() { b.finished <- struct{}{} })
	return err
}

// clientUploadDialer makes h2c transports for one test.
type clientUploadDialer struct {
	addr     string
	conns    chan *clientUploadGateConn
	finished chan struct{}
}

func clientUploadNewDialer(addr string) *clientUploadDialer {
	return &clientUploadDialer{
		addr:     addr,
		conns:    make(chan *clientUploadGateConn, 16),
		finished: make(chan struct{}, 16),
	}
}

func (d *clientUploadDialer) dial(ctx context.Context) (net.Conn, error) {
	var dialer net.Dialer
	raw, err := dialer.DialContext(ctx, "tcp", d.addr)
	if err != nil {
		return nil, err
	}
	conn := &clientUploadGateConn{Conn: raw, blocked: make(chan struct{}, 1)}
	d.conns <- conn
	return conn, nil
}

func (d *clientUploadDialer) newTransport(dialRaw DialRawFunc) http.RoundTripper {
	transport := NewTransport(dialRaw, clientUploadWithoutTLS, nil, []string{"h2"}, -1, 0)
	return &clientUploadTransport{Transport: transport.(*http.Transport), finished: d.finished}
}

func (d *clientUploadDialer) makeTransport() http.RoundTripper {
	return d.newTransport(d.dial)
}

func (d *clientUploadDialer) makeFailingTransport() http.RoundTripper {
	return d.newTransport(func(context.Context) (net.Conn, error) {
		return nil, errClientUploadDial
	})
}

func clientUploadWithoutTLS(_ context.Context, conn net.Conn, _ bool) (net.Conn, error) {
	return conn, nil
}

func clientUploadNewClient(t *testing.T, mode string, upload, download TransportMaker) *Client {
	t.Helper()
	client, err := NewClient(&Config{
		Host: clientUploadHost,
		Path: clientUploadPath,
		Mode: mode,
	}, upload, download, false)
	require.NoError(t, err)
	t.Cleanup(func() { _ = client.Close() })
	return client
}

func clientUploadDial(ctx context.Context, t *testing.T, mode string, upload, download TransportMaker) net.Conn {
	t.Helper()
	conn, err := clientUploadNewClient(t, mode, upload, download).Dial(ctx)
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })
	return conn
}

// clientUploadStart writes one byte in the background and returns its result.
func clientUploadStart(conn net.Conn) <-chan error {
	written := make(chan error, 1)
	go func() {
		n, err := conn.Write([]byte{clientUploadByte})
		if err == nil && n != 1 {
			err = io.ErrShortWrite
		}
		written <- err
	}()
	return written
}

// clientUploadRead reads one byte in the background and returns the result.
func clientUploadRead(conn net.Conn) <-chan error {
	read := make(chan error, 1)
	go func() {
		_, err := io.ReadFull(conn, make([]byte, 1))
		read <- err
	}()
	return read
}

// clientUploadClose closes conn in the background and returns the result.
func clientUploadClose(conn net.Conn) <-chan error {
	closed := make(chan error, 1)
	go func() { closed <- conn.Close() }()
	return closed
}

func TestClientUploadWaitsForConnection(t *testing.T) {
	for _, testCase := range clientUploadModes {
		t.Run(testCase.mode, func(t *testing.T) {
			ctx := clientUploadContext(t)
			received := make(chan byte, 1)
			server := clientUploadNewServer(t, clientUploadNewHandler(t, testCase.mode, received))
			dialer := clientUploadNewDialer(server.addr)
			conn := clientUploadDial(ctx, t, testCase.mode, dialer.makeTransport, nil)
			raw := clientUploadWait(ctx, t, dialer.conns, "the raw connection")

			// All request headers are sent, the next upload is a data frame.
			for range testCase.requests {
				clientUploadWait(ctx, t, server.started, "the request to start")
			}

			release := raw.hold()
			t.Cleanup(release)
			written := clientUploadStart(conn)
			clientUploadWait(ctx, t, raw.blocked, "the stalled connection")
			select {
			case err := <-written:
				t.Fatalf("Write returned before the data was sent, err: %v", err)
			case <-time.After(clientUploadHoldWindow):
			}
			require.Empty(t, received)

			release()
			require.NoError(t, clientUploadWait(ctx, t, written, "Write to return"))
			require.Equal(t, clientUploadByte, clientUploadWait(ctx, t, received, "the uploaded byte"))
		})
	}
}

func TestClientUploadDialFailure(t *testing.T) {
	t.Run("stream-one", func(t *testing.T) {
		ctx := clientUploadContext(t)
		dialer := clientUploadNewDialer("")
		client := clientUploadNewClient(t, "stream-one", dialer.makeFailingTransport, nil)

		// There is only one connection, so there is nothing to write to.
		conn, err := client.Dial(ctx)
		require.ErrorIs(t, err, errClientUploadDial)
		require.Nil(t, conn)
		clientUploadWait(ctx, t, dialer.finished, "the round trip to finish")
	})

	t.Run("stream-up", func(t *testing.T) {
		ctx := clientUploadContext(t)
		server := clientUploadNewServer(t, clientUploadNewHandler(t, "stream-up", make(chan byte, 1)))
		dialer := clientUploadNewDialer(server.addr)
		conn := clientUploadDial(ctx, t, "stream-up", dialer.makeFailingTransport, dialer.makeTransport)

		require.Error(t, clientUploadWait(ctx, t, clientUploadStart(conn), "Write to return"))

		clientUploadWait(ctx, t, server.started, "the download to start")
		require.NoError(t, conn.Close())
		clientUploadWait(ctx, t, server.ended, "the download to end")
		for range 2 {
			clientUploadWait(ctx, t, dialer.finished, "the round trip to finish")
		}
	})
}

func TestClientUploadBadStatus(t *testing.T) {
	for _, testCase := range clientUploadModes {
		t.Run(testCase.mode, func(t *testing.T) {
			ctx := clientUploadContext(t)
			server := clientUploadNewServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodGet { // the download of stream-up stays usable
					w.WriteHeader(http.StatusOK)
					_ = http.NewResponseController(w).Flush()
					<-r.Context().Done()
					return
				}
				http.Error(w, "unavailable", http.StatusInternalServerError)
			}))
			dialer := clientUploadNewDialer(server.addr)
			conn := clientUploadDial(ctx, t, testCase.mode, dialer.makeTransport, nil)

			failed := make(chan error, 1)
			go func() {
				for { // data sent before the status arrives is still accepted
					if _, err := conn.Write([]byte{clientUploadByte}); err != nil {
						failed <- err
						return
					}
				}
			}()
			require.Error(t, clientUploadWait(ctx, t, failed, "Write to fail"))

			require.NoError(t, conn.Close())
			for range testCase.requests {
				clientUploadWait(ctx, t, server.ended, "the request to end")
				clientUploadWait(ctx, t, dialer.finished, "the round trip to finish")
			}
		})
	}
}

// clientUploadGotConn reports conn to the caller of a fake round trip.
func clientUploadGotConn(req *http.Request, conn net.Conn) {
	trace := httptrace.ContextClientTrace(req.Context())
	if trace != nil && trace.GotConn != nil {
		trace.GotConn(httptrace.GotConnInfo{Conn: conn})
	}
}

func clientUploadNewPipe(t *testing.T) net.Conn {
	t.Helper()
	conn, peer := net.Pipe()
	t.Cleanup(func() {
		_ = conn.Close()
		_ = peer.Close()
	})
	return conn
}

// clientUploadStatusTransport answers with an error status and leaves the
// request body alone.
type clientUploadStatusTransport struct {
	conn net.Conn
}

func (t *clientUploadStatusTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	clientUploadGotConn(req, t.conn)
	return &http.Response{
		StatusCode: http.StatusInternalServerError,
		Status:     "500 Internal Server Error",
		Body:       http.NoBody,
		Request:    req,
	}, nil
}

func TestClientUploadStreamOneReportsStatus(t *testing.T) {
	ctx := clientUploadContext(t)
	transport := &clientUploadStatusTransport{conn: clientUploadNewPipe(t)}
	conn := clientUploadDial(ctx, t, "stream-one", func() http.RoundTripper { return transport }, nil)

	err := clientUploadWait(ctx, t, clientUploadStart(conn), "Write to return")
	require.ErrorContains(t, err, "bad status: 500")

	read := make(chan error, 1)
	go func() {
		_, err := conn.Read(make([]byte, 1))
		read <- err
	}()
	require.ErrorContains(t, clientUploadWait(ctx, t, read, "Read to return"), "bad status: 500")
}

// clientUploadStalledTransport never reads a request body and never answers.
// It has no close method, only the request context can end a round trip.
type clientUploadStalledTransport struct {
	conn     net.Conn
	finished chan<- struct{}
}

func (t *clientUploadStalledTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	defer func() { t.finished <- struct{}{} }()
	clientUploadGotConn(req, t.conn)
	<-req.Context().Done()
	if req.Body != nil {
		_ = req.Body.Close()
	}
	return nil, req.Context().Err()
}

func TestClientUploadCloseReleasesWrite(t *testing.T) {
	for _, testCase := range clientUploadModes {
		t.Run(testCase.mode, func(t *testing.T) {
			ctx := clientUploadContext(t)
			finished := make(chan struct{}, 16)
			transport := &clientUploadStalledTransport{conn: clientUploadNewPipe(t), finished: finished}
			conn := clientUploadDial(ctx, t, testCase.mode, func() http.RoundTripper { return transport }, nil)

			written := clientUploadStart(conn)
			require.NoError(t, conn.Close())
			require.Error(t, clientUploadWait(ctx, t, written, "Write to return"))
			for range testCase.requests {
				clientUploadWait(ctx, t, finished, "the round trip to finish")
			}
		})
	}
}

func TestClientUploadCloseEndsRequests(t *testing.T) {
	for _, testCase := range clientUploadModes {
		for name, handler := range map[string]http.Handler{
			"answered": clientUploadNewHandler(t, testCase.mode, make(chan byte, 1)),
			"pending":  http.HandlerFunc(clientUploadPendingHandler),
		} {
			t.Run(testCase.mode+" "+name, func(t *testing.T) {
				ctx := clientUploadContext(t)
				server := clientUploadNewServer(t, handler)
				dialer := clientUploadNewDialer(server.addr)
				conn := clientUploadDial(ctx, t, testCase.mode, dialer.makeTransport, nil)
				for range testCase.requests {
					clientUploadWait(ctx, t, server.started, "the request to start")
				}

				require.NoError(t, clientUploadWait(ctx, t, clientUploadStart(conn), "Write to return"))
				require.NoError(t, conn.Close())
				for range testCase.requests {
					clientUploadWait(ctx, t, server.ended, "the request to end")
					clientUploadWait(ctx, t, dialer.finished, "the round trip to finish")
				}
				require.Error(t, clientUploadWait(ctx, t, clientUploadStart(conn), "Write after Close to return"))
			})
		}
	}
}

// clientStalledHandler answers every request with one byte and keeps it open.
func clientStalledHandler(w http.ResponseWriter, r *http.Request) {
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte{clientUploadByte})
	_ = http.NewResponseController(w).Flush()
	<-r.Context().Done()
}

// clientStalledDial returns a connection which got its response, has no unread
// data and is stuck in an upload. The network below it stays stalled until the
// test is over. The channel receives the result of the Write.
func clientStalledDial(ctx context.Context, t *testing.T, testCase clientUploadMode) (net.Conn, <-chan error) {
	t.Helper()
	server := clientUploadNewServer(t, http.HandlerFunc(clientStalledHandler))
	dialer := clientUploadNewDialer(server.addr)
	conn := clientUploadDial(ctx, t, testCase.mode, dialer.makeTransport, nil)
	raw := clientUploadWait(ctx, t, dialer.conns, "the raw connection")
	for range testCase.requests {
		clientUploadWait(ctx, t, server.started, "the request to start")
	}
	require.NoError(t, clientUploadWait(ctx, t, clientUploadRead(conn), "the first byte of the response"))

	// Cleanups run in reverse order, so a failed test can still close conn.
	t.Cleanup(raw.hold())
	written := clientUploadStart(conn)
	clientUploadWait(ctx, t, raw.blocked, "the stalled connection")
	return conn, written
}

func TestClientCloseWhileConnectionStalled(t *testing.T) {
	for _, testCase := range clientStalledModes {
		t.Run(testCase.mode, func(t *testing.T) {
			ctx := clientUploadContext(t)
			conn, written := clientStalledDial(ctx, t, testCase)

			require.NoError(t, clientUploadWait(ctx, t, clientUploadClose(conn), "Close to return"))
			clientUploadWait(ctx, t, written, "Write to return")
			require.Error(t, clientUploadWait(ctx, t, clientUploadRead(conn), "Read after Close to return"))
		})
	}
}

func TestClientDeadlineWhileConnectionStalled(t *testing.T) {
	for _, testCase := range clientStalledModes {
		t.Run(testCase.mode, func(t *testing.T) {
			ctx := clientUploadContext(t)
			conn, written := clientStalledDial(ctx, t, testCase)

			read := clientUploadRead(conn)
			require.NoError(t, conn.SetDeadline(time.Now()))
			require.Error(t, clientUploadWait(ctx, t, read, "Read to return"))
			require.NoError(t, clientUploadWait(ctx, t, clientUploadClose(conn), "Close to return"))
			clientUploadWait(ctx, t, written, "Write to return")
		})
	}
}

func TestClientCloseBeforeResponse(t *testing.T) {
	for _, testCase := range clientUploadModes {
		t.Run(testCase.mode, func(t *testing.T) {
			ctx := clientUploadContext(t)
			server := clientUploadNewServer(t, http.HandlerFunc(clientUploadPendingHandler))
			dialer := clientUploadNewDialer(server.addr)
			conn := clientUploadDial(ctx, t, testCase.mode, dialer.makeTransport, nil)
			for range testCase.requests {
				clientUploadWait(ctx, t, server.started, "the request to start")
			}

			read := clientUploadRead(conn)
			require.NoError(t, clientUploadWait(ctx, t, clientUploadClose(conn), "Close to return"))
			require.ErrorIs(t, clientUploadWait(ctx, t, read, "Read to return"), net.ErrClosed)
		})
	}
}

var clientAddrModes = []string{"stream-one", "stream-up", "packet-up"}

// clientAddrConn only has addresses. Reading them waits until ready is closed.
type clientAddrConn struct {
	net.Conn
	local  net.Addr
	remote net.Addr
	ready  chan struct{}
}

func clientAddrNewConn(localPort, remotePort int) *clientAddrConn {
	return &clientAddrConn{
		local:  &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: localPort},
		remote: &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: remotePort},
		ready:  make(chan struct{}),
	}
}

func (c *clientAddrConn) LocalAddr() net.Addr {
	<-c.ready
	return c.local
}

func (c *clientAddrConn) RemoteAddr() net.Addr {
	<-c.ready
	return c.remote
}

// clientAddrTransport moves a traced request to each of the given connections
// and never answers it.
type clientAddrTransport struct {
	conns chan net.Conn
}

func (t *clientAddrTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	conns := t.conns
	if httptrace.ContextClientTrace(req.Context()) == nil {
		conns = nil // the upload of stream-up does not report its connection
	}
	for {
		select {
		case conn := <-conns:
			clientUploadGotConn(req, conn)
		case <-req.Context().Done():
			if req.Body != nil {
				_ = req.Body.Close()
			}
			return nil, req.Context().Err()
		}
	}
}

func TestClientDialSetsAddressBeforeReturn(t *testing.T) {
	for _, mode := range clientAddrModes {
		t.Run(mode, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				first := clientAddrNewConn(1001, 1002)
				releaseFirst := sync.OnceFunc(func() { close(first.ready) })
				defer releaseFirst()
				second := clientAddrNewConn(2001, 2002)
				close(second.ready)

				transport := &clientAddrTransport{conns: make(chan net.Conn)}
				client := clientUploadNewClient(t, mode, func() http.RoundTripper { return transport }, nil)

				var conn net.Conn
				var err error
				dialed := make(chan struct{})
				go func() {
					defer close(dialed)
					conn, err = client.Dial(context.Background())
				}()

				transport.conns <- first
				synctest.Wait()
				select {
				case <-dialed:
					t.Fatal("Dial returned before the addresses were set")
				default:
				}

				releaseFirst()
				<-dialed
				require.NoError(t, err)
				defer func() { _ = conn.Close() }()
				require.Equal(t, first.local, conn.LocalAddr())
				require.Equal(t, first.remote, conn.RemoteAddr())

				// The request is retried while conn is already in use.
				transport.conns <- second
				synctest.Wait()
				require.Equal(t, first.local, conn.LocalAddr())
				require.Equal(t, first.remote, conn.RemoteAddr())
			})
		})
	}
}

func TestClientDialReportsConnectionAddress(t *testing.T) {
	for _, mode := range clientAddrModes {
		t.Run(mode, func(t *testing.T) {
			ctx := clientUploadContext(t)
			server := clientUploadNewServer(t, clientUploadNewHandler(t, mode, make(chan byte, 1)))
			dialer := clientUploadNewDialer(server.addr)
			conn := clientUploadDial(ctx, t, mode, dialer.makeTransport, nil)
			local, remote := conn.LocalAddr(), conn.RemoteAddr()
			raw := clientUploadWait(ctx, t, dialer.conns, "the raw connection")

			require.Equal(t, raw.LocalAddr(), local)
			require.Equal(t, raw.RemoteAddr(), remote)
			require.Equal(t, server.addr, remote.String())
		})
	}
}

func TestNewTransportReceiveWindow(t *testing.T) {
	const window = 8 << 20

	for _, configured := range []int{0, 64 << 10, window} {
		t.Run("h2 "+strconv.Itoa(configured), func(t *testing.T) {
			transport := NewTransport(nil, nil, nil, []string{"h2"}, 0, configured).(*http.Transport)
			require.Equal(t, configured, transport.HTTP2.MaxReceiveBufferPerStream)
			require.Equal(t, ChromeH2KeepAlivePeriod, transport.HTTP2.SendPingTimeout)
		})
	}

	t.Run("http1", func(t *testing.T) {
		transport := NewTransport(nil, nil, nil, []string{"http/1.1"}, 0, window).(*http.Transport)
		require.Nil(t, transport.HTTP2)
	})

	t.Run("h3", func(t *testing.T) {
		original := NewTransport(nil, nil, nil, []string{"h3"}, 0, 0).(*http3.Transport)
		transport := NewTransport(nil, nil, nil, []string{"h3"}, 0, window).(*http3.Transport)
		require.Equal(t, original.QUICConfig, transport.QUICConfig)
		require.Zero(t, transport.QUICConfig.InitialStreamReceiveWindow)
		require.Zero(t, transport.QUICConfig.MaxStreamReceiveWindow)
	})
}

// The HTTP/2 client replaces values it does not accept without an error, so the
// window announced to the server is checked as well.
func TestNewTransportAnnouncesReceiveWindow(t *testing.T) {
	for _, window := range []int{64 << 10, 8 << 20} {
		t.Run(strconv.Itoa(window), func(t *testing.T) {
			ctx := clientUploadContext(t)
			client, server := net.Pipe()
			defer func() {
				_ = client.Close()
				_ = server.Close()
			}()
			require.NoError(t, server.SetDeadline(time.Now().Add(clientUploadTimeout)))

			transport := NewTransport(func(context.Context) (net.Conn, error) {
				return client, nil
			}, clientUploadWithoutTLS, nil, []string{"h2"}, -1, window)
			reqCtx, reqCancel := context.WithCancel(ctx)
			defer reqCancel()
			req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, "https://"+clientUploadHost+"/", nil)
			require.NoError(t, err)
			done := make(chan struct{})
			go func() {
				defer close(done)
				if resp, err := transport.RoundTrip(req); err == nil {
					_ = resp.Body.Close()
				}
			}()

			preface := make([]byte, len(http2.ClientPreface))
			_, err = io.ReadFull(server, preface)
			require.NoError(t, err)
			require.Equal(t, http2.ClientPreface, string(preface))
			frame, err := http2.NewFramer(io.Discard, server).ReadFrame()
			require.NoError(t, err)
			settings, ok := frame.(*http2.SettingsFrame)
			require.True(t, ok, "the first frame is %T", frame)
			announced, ok := settings.Value(http2.SettingInitialWindowSize)
			require.True(t, ok)
			require.EqualValues(t, window, announced)

			reqCancel()
			_ = client.Close()
			clientUploadWait(ctx, t, done, "the request to stop")
		})
	}
}

func TestNewClientCreatesDownloadManagerWithoutUploadReuse(t *testing.T) {
	var uploadCreated, downloadCreated atomic.Int64
	makeUpload := func() http.RoundTripper {
		uploadCreated.Add(1)
		return &testRoundTripper{id: uploadCreated.Load()}
	}
	makeDownload := func() http.RoundTripper {
		downloadCreated.Add(1)
		return &testRoundTripper{id: downloadCreated.Load()}
	}
	cfg := &Config{
		Host: "example.com",
		Path: "/xhttp",
		Mode: "stream-up",
		DownloadConfig: &Config{
			Host: "download.example.com",
			Path: "/xhttp",
			ReuseConfig: &ReuseConfig{
				MaxConcurrency:   "1",
				MaxConnections:   "1",
				HMaxRequestTimes: "10",
			},
		},
	}
	client, err := NewClient(cfg, makeUpload, makeDownload, false)
	require.NoError(t, err)
	defer client.Close()
	require.Nil(t, client.uploadManager)
	require.NotNil(t, client.downloadManager)

	_, down1, err := client.getTransport()
	require.NoError(t, err)
	rt1, ok := down1.(*ReuseTransport)
	require.True(t, ok)
	require.NoError(t, rt1.Close())

	_, down2, err := client.getTransport()
	require.NoError(t, err)
	rt2, ok := down2.(*ReuseTransport)
	require.True(t, ok)
	require.NoError(t, rt2.Close())

	require.Same(t, rt1.entry, rt2.entry)
	require.EqualValues(t, 2, uploadCreated.Load())
	require.EqualValues(t, 1, downloadCreated.Load())
}

func TestNewClientDoesNotBindNilDownloadManager(t *testing.T) {
	var uploadCreated, downloadCreated atomic.Int64
	makeUpload := func() http.RoundTripper {
		uploadCreated.Add(1)
		return &testRoundTripper{id: uploadCreated.Load()}
	}
	makeDownload := func() http.RoundTripper {
		downloadCreated.Add(1)
		return &testRoundTripper{id: downloadCreated.Load()}
	}
	cfg := &Config{
		Host: "example.com",
		Path: "/xhttp",
		Mode: "stream-up",
		ReuseConfig: &ReuseConfig{
			MaxConnections:   "1",
			HMaxRequestTimes: "10",
		},
		DownloadConfig: &Config{
			Host: "download.example.com",
			Path: "/xhttp",
		},
	}
	client, err := NewClient(cfg, makeUpload, makeDownload, false)
	require.NoError(t, err)
	defer client.Close()
	require.NotNil(t, client.uploadManager)
	require.Nil(t, client.downloadManager)

	_, downloadTransport, err := client.getTransport()
	require.NoError(t, err)
	require.IsType(t, &testRoundTripper{}, downloadTransport)
	require.EqualValues(t, 1, downloadCreated.Load())
}

func TestNewClientRequiresDownloadTransportMakerForDownloadReuse(t *testing.T) {
	cfg := &Config{
		Host: "example.com",
		Path: "/xhttp",
		Mode: "stream-up",
		DownloadConfig: &Config{
			Host: "download.example.com",
			Path: "/xhttp",
			ReuseConfig: &ReuseConfig{
				MaxConnections: "1",
			},
		},
	}
	_, err := NewClient(cfg, func() http.RoundTripper { return &testRoundTripper{} }, nil, false)
	require.Error(t, err)
}
