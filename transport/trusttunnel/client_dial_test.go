package trusttunnel

import (
	"context"
	"errors"
	"io"
	"net"
	"sync"
	"testing"
	"time"

	N "github.com/Miku0139oao/aster-core/common/net"

	"github.com/metacubex/http"
	"github.com/metacubex/http/httptrace"
	M "github.com/metacubex/sing/common/metadata"
	"github.com/stretchr/testify/require"
)

// noGotConnRoundTripper blocks until the request context is done and never
// reports an established connection.
type noGotConnRoundTripper struct{}

func (noGotConnRoundTripper) RoundTrip(request *http.Request) (*http.Response, error) {
	<-request.Context().Done()
	return nil, request.Context().Err()
}

// blockingRoundTripper reports an established connection but never answers the
// CONNECT, simulating a server that accepted the TCP connection but is slow to
// respond.
type blockingRoundTripper struct{}

func (blockingRoundTripper) RoundTrip(request *http.Request) (*http.Response, error) {
	reportGotConn(request)
	<-request.Context().Done()
	return nil, request.Context().Err()
}

func reportGotConn(request *http.Request) {
	trace := httptrace.ContextClientTrace(request.Context())
	if trace != nil && trace.GotConn != nil {
		trace.GotConn(httptrace.GotConnInfo{Conn: &stubConn{}})
	}
}

type stubConn struct{ net.Conn }

func (s *stubConn) LocalAddr() net.Addr              { return &net.TCPAddr{} }
func (s *stubConn) RemoteAddr() net.Addr             { return &net.TCPAddr{} }
func (s *stubConn) Close() error                     { return nil }
func (s *stubConn) Read([]byte) (int, error)         { return 0, net.ErrClosed }
func (s *stubConn) Write(p []byte) (int, error)      { return len(p), nil }
func (s *stubConn) SetDeadline(time.Time) error      { return nil }
func (s *stubConn) SetReadDeadline(time.Time) error  { return nil }
func (s *stubConn) SetWriteDeadline(time.Time) error { return nil }

func newTestClient(rt http.RoundTripper) *Client {
	ctx, cancel := context.WithCancel(context.Background())
	client := &Client{
		ctx:          ctx,
		cancel:       cancel,
		server:       "127.0.0.1:443",
		auth:         buildAuth("user", "pass"),
		roundTripper: rt,
	}
	return client
}

// TestDialReturnsAfterConnectResponse replaces the earlier "return as soon as
// GotConn fires" expectation. Returning before the CONNECT response is known
// would hand back a conn that a 407/502 server later fails on first read,
// bypassing the dialer's fallback. Dial must therefore wait for the response,
// and must still be bounded when the server never answers.
func TestDialReturnsAfterConnectResponse(t *testing.T) {
	client := newTestClient(blockingRoundTripper{})
	defer client.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()

	start := time.Now()
	conn, err := client.Dial(ctx, "example.com:443")
	elapsed := time.Since(start)
	if conn != nil {
		_ = conn.Close()
	}
	if err == nil {
		t.Fatal("Dial succeeded although the server never answered CONNECT")
	}
	if elapsed > 2*time.Second {
		t.Fatalf("Dial blocked for %s on a server that never answers CONNECT", elapsed)
	}
	t.Logf("Dial returned %v after %s", err, elapsed)
}

// TestDialAbortsWhenCallerContextCanceled ensures the caller ctx is propagated
// to the connect wait: cancelling it while the CONNECT is still in flight makes
// Dial return the context error instead of blocking until the transport fails.
func TestDialAbortsWhenCallerContextCanceled(t *testing.T) {
	client := newTestClient(noGotConnRoundTripper{})
	defer client.Close()

	ctx, cancel := context.WithCancel(context.Background())
	requestStarted := make(chan struct{})
	client.roundTripper = roundTripperFunc(func(request *http.Request) (*http.Response, error) {
		close(requestStarted)
		<-request.Context().Done()
		return nil, request.Context().Err()
	})

	resultCh := make(chan error, 1)
	go func() {
		conn, err := client.Dial(ctx, "example.com:443")
		if conn != nil {
			_ = conn.Close()
		}
		resultCh <- err
	}()

	<-requestStarted
	cancel()

	select {
	case err := <-resultCh:
		if err == nil {
			t.Fatal("Dial succeeded after the caller context was canceled")
		}
	case <-time.After(time.Second):
		t.Fatal("Dial did not return after the caller context was canceled")
	}
}

// TestDialHonorsCanceledCallerContext ensures a canceled caller ctx aborts the
// CONNECT attempt and closes the conn instead of returning it.
func TestDialHonorsCanceledCallerContext(t *testing.T) {
	client := newTestClient(blockingRoundTripper{})
	defer client.Close()

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	conn, err := client.Dial(ctx, "example.com:443")
	if err == nil {
		_ = conn.Close()
		t.Fatal("Dial succeeded with a canceled context")
	}
	if conn != nil {
		t.Fatal("Dial returned a non-nil conn along with the error")
	}
}

// TestDialReturnsRoundTripError ensures RoundTrip failures are reported to the
// caller instead of being swallowed as they were before the fix.
func TestDialReturnsRoundTripError(t *testing.T) {
	client := newTestClient(roundTripperFunc(func(*http.Request) (*http.Response, error) {
		return nil, net.ErrClosed
	}))
	defer client.Close()

	conn, err := client.Dial(context.Background(), "example.com:443")
	if err == nil {
		_ = conn.Close()
		t.Fatal("Dial succeeded although RoundTrip failed")
	}
}

type roundTripperFunc func(*http.Request) (*http.Response, error)

func (f roundTripperFunc) RoundTrip(request *http.Request) (*http.Response, error) {
	return f(request)
}

// multiGotConnRoundTripper reports GotConn more than once (as net/http does on
// connection replacement / redirect) and then fails the request. The dial path
// must not panic on the second signal and must still surface the error.
type multiGotConnRoundTripper struct{ gotConnCalls int }

func (m *multiGotConnRoundTripper) RoundTrip(request *http.Request) (*http.Response, error) {
	reportGotConn(request)
	reportGotConn(request)
	reportGotConn(request)
	m.gotConnCalls++
	return nil, context.Canceled
}

// TestDialSurvivesRepeatedGotConn guards the done-once signalling: closing the
// notification channel directly would panic when GotConn fires twice.
func TestDialSurvivesRepeatedGotConn(t *testing.T) {
	client := newTestClient(&multiGotConnRoundTripper{})

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	conn, err := client.Dial(ctx, "example.com:443")
	if conn != nil {
		_ = conn.Close()
	}
	// The first GotConn makes Dial succeed before RoundTrip fails; either
	// outcome is acceptable, but it must never panic.
	_ = err
}

// okRoundTripper reports the connection and then answers CONNECT with 200, the
// path every real dial takes. No existing test covered it: the other
// roundtrippers all fail or block, so a regression that rejected every
// successful CONNECT went unnoticed.
type okRoundTripper struct{}

func (okRoundTripper) RoundTrip(request *http.Request) (*http.Response, error) {
	reportGotConn(request)
	// The request body is the tunnelled uplink. Drain it so the client's pipe
	// writer never blocks, and hand back a body that stays open until closed.
	pr, pw := io.Pipe()
	go func() {
		_, _ = io.Copy(io.Discard, request.Body)
		_ = pw.Close()
	}()
	return &http.Response{
		Status:     "200 Connection Established",
		StatusCode: http.StatusOK,
		Proto:      "HTTP/2.0",
		ProtoMajor: 2,
		Body:       io.NopCloser(pr),
		Request:    request,
	}, nil
}

// TestDialSucceedsOnConnect200 is the counterpart to
// TestDialReturnsAfterConnectResponse: a healthy server must produce a usable
// conn. Without this, a regression that rejected every successful CONNECT
// (see the boundCtx bug fixed in 4aa30a8a) passed the whole suite.
func TestDialSucceedsOnConnect200(t *testing.T) {
	client := newTestClient(okRoundTripper{})
	defer client.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	conn, err := client.Dial(ctx, "example.com:443")
	if err != nil {
		t.Fatalf("Dial against a healthy CONNECT server failed: %v", err)
	}
	if conn == nil {
		t.Fatal("Dial returned a nil conn with no error")
	}
	_ = conn.Close()
}

// newPlainTestClient returns a client that speaks HTTP/2 without TLS over the
// connections returned by dial. The TLS hook is the one to replace because
// requests use the https scheme.
func newPlainTestClient(t *testing.T, dial func(ctx context.Context) (net.Conn, error)) *Client {
	t.Helper()
	protocols := new(http.Protocols)
	protocols.SetUnencryptedHTTP2(true)
	client := newTestClient(&http.Transport{
		DialTLSContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return dial(ctx)
		},
		Protocols: protocols,
	})
	t.Cleanup(func() { _ = client.Close() })
	return client
}

// gatedConn can hold back writes the way a congested network would.
type gatedConn struct {
	net.Conn
	held chan struct{} // receives a value when a write is held back

	mu   sync.Mutex
	gate chan struct{} // nil while writes may pass
}

func newGatedConn(conn net.Conn) *gatedConn {
	return &gatedConn{Conn: conn, held: make(chan struct{}, 1)}
}

func (c *gatedConn) hold() (release func()) {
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

func (c *gatedConn) Write(p []byte) (int, error) {
	c.mu.Lock()
	gate := c.gate
	c.mu.Unlock()
	if gate != nil {
		select {
		case c.held <- struct{}{}:
		default:
		}
		<-gate
	}
	return c.Conn.Write(p)
}

func waitForWrite(t *testing.T, written <-chan error) error {
	t.Helper()
	select {
	case err := <-written:
		return err
	case <-time.After(testWaitLimit):
		t.Fatal("Write is still blocked")
		return nil
	}
}

func TestUploadWriteWaitsForTransport(t *testing.T) {
	_, address := startTestService(t, N.HandshakeTimeout, echoHandler{})
	gated := newGatedConn(dialTestService(t, address))
	client := newPlainTestClient(t, func(context.Context) (net.Conn, error) {
		return gated, nil
	})
	ctx, cancel := context.WithTimeout(context.Background(), testWaitLimit)
	defer cancel()
	conn, err := client.Dial(ctx, "example.com:443")
	require.NoError(t, err)
	defer func() { _ = conn.Close() }()

	release := gated.hold()
	defer release()
	written := make(chan error, 1)
	go func() {
		_, err := conn.Write([]byte("x"))
		written <- err
	}()
	select {
	case <-gated.held:
	case <-time.After(testWaitLimit):
		t.Fatal("the transport did not send the data")
	}
	// The transport has taken the data and is stuck sending it. A Write that
	// does not wait for the transport returns right away at this point.
	select {
	case err := <-written:
		t.Fatalf("Write returned before the data was sent, error: %v", err)
	case <-time.After(100 * time.Millisecond):
	}

	release()
	require.NoError(t, waitForWrite(t, written))
	reply := make([]byte, 1)
	require.NoError(t, conn.SetDeadline(time.Now().Add(testWaitLimit)))
	_, err = io.ReadFull(conn, reply)
	require.NoError(t, err)
	require.Equal(t, "x", string(reply))
}

func TestUploadWriteReturnsWhenDialFails(t *testing.T) {
	errDial := errors.New("dial failed")
	conn := &tcpConn{}
	written := make(chan error, 1)
	client := newPlainTestClient(t, func(context.Context) (net.Conn, error) {
		go func() {
			_, err := conn.Write([]byte("x"))
			written <- err
		}()
		return nil, errDial
	})
	ctx, cancel := context.WithTimeout(context.Background(), testWaitLimit)
	defer cancel()
	request := client.newConnectRequest("example.com:443", TCPUserAgent)
	require.ErrorIs(t, client.roundTrip(ctx, request, &conn.httpConn), errDial)
	defer func() { _ = conn.Close() }()

	require.Error(t, waitForWrite(t, written), "nothing can have read the data")
	go func() {
		_, err := conn.Write([]byte("y"))
		written <- err
	}()
	require.Error(t, waitForWrite(t, written))
}

func TestUploadWriteReturnsOnUnexpectedStatus(t *testing.T) {
	_, address := startTestService(t, N.HandshakeTimeout, echoHandler{})
	conn := &tcpConn{}
	written := make(chan error, 1)
	client := newPlainTestClient(t, func(ctx context.Context) (net.Conn, error) {
		go func() {
			_, err := conn.Write([]byte("x"))
			written <- err
		}()
		return new(net.Dialer).DialContext(ctx, "tcp", address)
	})
	client.auth = buildAuth("user", "wrong")
	ctx, cancel := context.WithTimeout(context.Background(), testWaitLimit)
	defer cancel()
	request := client.newConnectRequest("example.com:443", TCPUserAgent)
	require.ErrorContains(t, client.roundTrip(ctx, request, &conn.httpConn), "407")
	defer func() { _ = conn.Close() }()

	// The transport may have sent the data before the response arrived, so only
	// the return matters here.
	_ = waitForWrite(t, written)
	go func() {
		_, err := conn.Write([]byte("y"))
		written <- err
	}()
	require.Error(t, waitForWrite(t, written))
}

// collectHandler reports everything received until the client closes.
type collectHandler struct {
	echoHandler
	received chan string
}

func (h collectHandler) NewConnection(_ context.Context, conn net.Conn, _ M.Metadata) error {
	data, err := io.ReadAll(conn)
	h.received <- string(data)
	return err
}

func TestUploadDeliversDataWrittenBeforeClose(t *testing.T) {
	received := make(chan string, 1)
	_, address := startTestService(t, N.HandshakeTimeout, collectHandler{received: received})
	client := newPlainTestClient(t, func(ctx context.Context) (net.Conn, error) {
		return new(net.Dialer).DialContext(ctx, "tcp", address)
	})
	ctx, cancel := context.WithTimeout(context.Background(), testWaitLimit)
	defer cancel()
	conn, err := client.Dial(ctx, "example.com:443")
	require.NoError(t, err)
	_, err = conn.Write([]byte("x"))
	require.NoError(t, err)
	_ = conn.Close()

	select {
	case data := <-received:
		require.Equal(t, "x", data)
	case <-time.After(testWaitLimit):
		t.Fatal("the server did not see the end of the stream")
	}
}
