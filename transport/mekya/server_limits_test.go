package mekya

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Miku0139oao/aster-core/common/httputils"
	N "github.com/Miku0139oao/aster-core/common/net"
	"github.com/Miku0139oao/aster-core/transport/mkcp"

	"github.com/metacubex/http"
	"github.com/stretchr/testify/require"
)

const (
	// testWaitLimit bounds every wait. It is shorter than N.ReadHeaderTimeout, so
	// a connection closed within it was closed by the handshake timeout.
	testWaitLimit        = 5 * time.Second
	testHandshakeTimeout = 200 * time.Millisecond
)

func TestUnverifiedSessionIsEvictedFirst(t *testing.T) {
	server := newLimitsTestServer(t, 3)
	verified := openTestSession(t, server, 1)
	evicted := openTestSession(t, server, 2)
	newer := openTestSession(t, server, 3)
	base := time.Now().Add(-time.Second)
	verified.createdAt = base
	evicted.createdAt = base.Add(time.Millisecond)
	newer.createdAt = base.Add(2 * time.Millisecond)
	verified.markValidated()

	added := openTestSession(t, server, 4)

	require.Nil(t, findTestSession(server, 2))
	require.Error(t, evicted.ctx.Err())
	for id, session := range map[byte]*serverSession{1: verified, 3: newer, 4: added} {
		require.Same(t, session, findTestSession(server, id))
		require.NoError(t, session.ctx.Err())
	}
	require.Equal(t, int64(3), server.sessionCount.Load())
	require.Equal(t, 3, countPacketConnSessions(server))
}

func TestVerifiedSessionIsKept(t *testing.T) {
	server := newLimitsTestServer(t, 2)
	first := openTestSession(t, server, 1)
	second := openTestSession(t, server, 2)
	first.markValidated()
	second.markValidated()

	require.Equal(t, http.StatusServiceUnavailable, postTestBundle(server, 3, testBundle(t, "packet")))
	require.Same(t, first, findTestSession(server, 1))
	require.Same(t, second, findTestSession(server, 2))
	require.NoError(t, first.ctx.Err())
	require.NoError(t, second.ctx.Err())
	require.Equal(t, int64(2), server.sessionCount.Load())

	now := time.Now()
	first.lastActivity.Store(now.Add(-mekyaSessionIdle + time.Minute).UnixNano())
	second.lastActivity.Store(now.Add(-mekyaSessionIdle - time.Minute).UnixNano())
	server.reapInactive(now, mekyaSessionIdle)
	require.Same(t, first, findTestSession(server, 1))
	require.Nil(t, findTestSession(server, 2))

	openTestSession(t, server, 3)
	require.Equal(t, int64(2), server.sessionCount.Load())
}

func TestUnverifiedSessionExpiresSooner(t *testing.T) {
	server := newLimitsTestServer(t, 3)
	verified := openTestSession(t, server, 1)
	verified.markValidated()
	recent := openTestSession(t, server, 2)
	idle := openTestSession(t, server, 3)

	now := time.Now()
	verified.lastActivity.Store(now.Add(-mekyaUnvalidatedSessionIdle - time.Second).UnixNano())
	recent.lastActivity.Store(now.Add(-mekyaUnvalidatedSessionIdle + 5*time.Second).UnixNano())
	idle.lastActivity.Store(now.Add(-mekyaUnvalidatedSessionIdle - time.Second).UnixNano())
	server.reapInactive(now, mekyaSessionIdle)
	require.Same(t, verified, findTestSession(server, 1))
	require.Same(t, recent, findTestSession(server, 2))
	require.Nil(t, findTestSession(server, 3))

	// A shorter idle time applies to unvalidated sessions as well.
	server.reapInactive(now, time.Second)
	require.Zero(t, server.sessionCount.Load())
}

func TestEmptyBundleCreatesNoSession(t *testing.T) {
	server := newLimitsTestServer(t, 2)
	require.Equal(t, http.StatusNotFound, postTestBundle(server, 1, testBundle(t, "")))
	require.Equal(t, http.StatusNotFound, postTestBundle(server, 1, testBundle(t, "", "")))
	require.Equal(t, http.StatusBadRequest, postTestBundle(server, 1, []byte{0, 0, 0}))
	require.Zero(t, server.sessionCount.Load())

	// Empty packets next to real ones are skipped.
	require.Equal(t, http.StatusOK, postTestBundle(server, 1, testBundle(t, "", "first", "", "second", "")))
	require.Equal(t, int64(1), server.sessionCount.Load())
	session := findTestSession(server, 1)
	for _, want := range []string{"first", "second"} {
		got, from := receiveTestPacket(t, server)
		require.Equal(t, want, got)
		require.Same(t, session, from)
	}
}

func TestPollingDoesNotKeepUnverifiedSession(t *testing.T) {
	server := newLimitsTestServer(t, 2)
	session := openTestSession(t, server, 1)
	earlier := time.Now().Add(-mekyaUnvalidatedSessionIdle / 2).UnixNano()

	poll := func() {
		require.Equal(t, http.StatusOK, postTestBundle(server, 1, nil))
	}
	pollWithEmptyPacket := func() {
		require.Equal(t, http.StatusOK, postTestBundle(server, 1, testBundle(t, "")))
	}
	// mKCP sends its acknowledgements and pings this way.
	writePacket := func() {
		_, err := server.packetConn.WriteTo([]byte("packet"), session)
		require.NoError(t, err)
	}

	session.lastActivity.Store(earlier)
	poll()
	pollWithEmptyPacket()
	writePacket()
	require.Equal(t, earlier, session.lastActivity.Load())
	require.False(t, session.validated.Load())

	require.Equal(t, http.StatusOK, postTestBundle(server, 1, testBundle(t, "packet")))
	receiveTestPacket(t, server)
	require.Greater(t, session.lastActivity.Load(), earlier)

	session.markValidated()
	for _, activity := range []func(){poll, pollWithEmptyPacket, writePacket} {
		session.lastActivity.Store(earlier)
		activity()
		require.Greater(t, session.lastActivity.Load(), earlier)
	}
}

func TestReopenedSessionIsValidated(t *testing.T) {
	server := newLimitsTestServer(t, 1)
	evicted := openTestSession(t, server, 1)
	openTestSession(t, server, 2)
	require.Error(t, evicted.ctx.Err())
	reopened := openTestSession(t, server, 1)
	require.NotSame(t, evicted, reopened)
	require.False(t, reopened.validated.Load())

	// The mKCP connection still refers to the session it was accepted from.
	evicted.markValidated()
	require.True(t, reopened.validated.Load())
}

func TestFinishedSessionExpiresSooner(t *testing.T) {
	server := newLimitsTestServer(t, 3)
	inUse := openTestSession(t, server, 1)
	closing := openTestSession(t, server, 2)
	finished := openTestSession(t, server, 3)

	now := time.Now()
	silent := now.Add(-mekyaFinishedSessionIdle - time.Second).UnixNano()
	for _, session := range []*serverSession{inUse, closing, finished} {
		session.markValidated()
		session.lastPacket.Store(silent)
	}
	closing.markConnClosed()
	finished.markConnClosed()

	// Packets in either direction show that mKCP is still busy, polling does not.
	_, err := server.packetConn.WriteTo([]byte("packet"), closing)
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, postTestBundle(server, 3, nil))
	server.reapInactive(now, mekyaSessionIdle)
	require.Same(t, inUse, findTestSession(server, 1))
	require.Same(t, closing, findTestSession(server, 2))
	require.Nil(t, findTestSession(server, 3))
	require.Error(t, finished.ctx.Err())

	closing.lastPacket.Store(silent)
	require.Equal(t, http.StatusOK, postTestBundle(server, 2, testBundle(t, "packet")))
	server.reapInactive(now, mekyaSessionIdle)
	require.Same(t, closing, findTestSession(server, 2))

	closing.lastPacket.Store(silent)
	server.reapInactive(now, mekyaSessionIdle)
	require.Nil(t, findTestSession(server, 2))
	require.Equal(t, int64(1), server.sessionCount.Load())
}

func TestReopenedSessionFollowsClosedConn(t *testing.T) {
	server := newLimitsTestServer(t, 1)
	evicted := openTestSession(t, server, 1)
	openTestSession(t, server, 2)
	reopened := openTestSession(t, server, 1)
	require.NotSame(t, evicted, reopened)
	require.False(t, reopened.connClosed.Load())

	evicted.markConnClosed()
	require.True(t, reopened.connClosed.Load())
}

func TestSessionClosesAfterConnEnds(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		dialed, accepted, session := connectOnFakeClock(t)

		// A connection that is only idle keeps its session.
		time.Sleep(time.Minute)
		require.NoError(t, session.ctx.Err())

		// Everything written before the close still arrives.
		payload := bytes.Repeat([]byte("m"), 64*1024)
		_, err := accepted.Write(payload)
		require.NoError(t, err)
		require.NoError(t, accepted.Close())
		got, err := io.ReadAll(dialed)
		require.NoError(t, err)
		require.True(t, bytes.Equal(payload, got), "received %d of %d bytes", len(got), len(payload))

		// Far less than mekyaSessionIdle.
		time.Sleep(30 * time.Second)
		require.Error(t, session.ctx.Err())
		require.Zero(t, session.server.sessionCount.Load())
		require.Zero(t, countPacketConnSessions(session.server))
	})
}

func TestSessionStaysOpenUntilConnEnds(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		dialed, accepted, session := connectOnFakeClock(t)

		// The client is gone, so mKCP keeps retransmitting the last bytes for a
		// while after the close.
		require.NoError(t, dialed.Close())
		_, err := accepted.Write([]byte("bye"))
		require.NoError(t, err)
		require.NoError(t, accepted.Close())

		time.Sleep(mekyaFinishedSessionIdle + mekyaSessionReapPeriod + time.Second)
		require.NoError(t, session.ctx.Err())

		time.Sleep(time.Minute)
		require.Error(t, session.ctx.Err())
		require.Zero(t, session.server.sessionCount.Load())
	})
}

func TestConcurrentClientsMakeRoom(t *testing.T) {
	const maxSessions = 2
	server := newLimitsTestServer(t, maxSessions)
	body := testBundle(t, "packet")
	codes := make([]int, 16)
	var wg sync.WaitGroup
	for i := range codes {
		wg.Add(1)
		go func() {
			defer wg.Done()
			codes[i] = postTestBundle(server, byte(i+1), body)
		}()
	}
	wg.Wait()

	for i, code := range codes {
		require.NotEqual(t, http.StatusServiceUnavailable, code, "client %d", i)
	}
	require.Equal(t, int64(maxSessions), server.sessionCount.Load())
	require.Equal(t, maxSessions, countPacketConnSessions(server))
}

func TestOversizedPacketIsTruncated(t *testing.T) {
	server := newLimitsTestServer(t, 1)
	require.Equal(t, http.StatusOK, postTestBundle(server, 1, testBundle(t, "0123456789", "next")))
	session := findTestSession(server, 1)
	require.NoError(t, server.packetConn.SetReadDeadline(time.Now().Add(testWaitLimit)))

	buf := make([]byte, 4)
	for _, want := range []string{"0123", "next"} {
		n, addr, err := server.packetConn.ReadFrom(buf)
		require.NoError(t, err)
		require.Equal(t, want, string(buf[:n]))
		require.Same(t, session, addr)
	}
}

func TestListenerTimeouts(t *testing.T) {
	require.Equal(t, N.HandshakeTimeout, mekyaHandshakeTimeout)
	server := startLimitsTestListener(t, testConfig()).server
	require.Equal(t, N.ReadHeaderTimeout, server.ReadHeaderTimeout)
	require.Equal(t, 240*time.Second, server.ReadTimeout)
	require.Equal(t, 240*time.Second, server.WriteTimeout)
	require.Equal(t, 240*time.Second, server.IdleTimeout)
}

func TestHandshakeTimeoutClosesIdleConn(t *testing.T) {
	shortenHandshakeTimeout(t)
	conn := dialLimitsTestListener(t, startLimitsTestListener(t, testConfig()))
	requireClosedByServer(t, conn)
}

func TestHandshakeTimeoutClosesPartialHandshake(t *testing.T) {
	shortenHandshakeTimeout(t)
	listener := startLimitsTestListener(t, testConfig())
	for name, sent := range map[string]string{
		"request header":      "POST /mekya HTTP/1.1\r\nHost: example.invalid\r\n",
		"http2 preface":       "PRI * HTTP/2.0\r\n\r\nSM",
		"rejected method":     "GET /mekya HTTP/1.1\r\nHost: example.invalid\r\n\r\n",
		"rejected session id": "POST /mekya HTTP/1.1\r\nHost: example.invalid\r\nX-Session-ID: invalid\r\nContent-Length: 0\r\n\r\n",
	} {
		t.Run(name, func(t *testing.T) {
			conn := dialLimitsTestListener(t, listener)
			_, err := io.WriteString(conn, sent)
			require.NoError(t, err)
			requireClosedByServer(t, conn)
		})
	}
}

func TestIdleH2CConnIsClosed(t *testing.T) {
	shortenHandshakeTimeout(t)
	conn := dialLimitsTestListener(t, startLimitsTestListener(t, testConfig()))
	// A complete preface with an empty SETTINGS frame, but no request.
	_, err := io.WriteString(conn, "PRI * HTTP/2.0\r\n\r\nSM\r\n\r\n"+"\x00\x00\x00\x04\x00\x00\x00\x00\x00")
	require.NoError(t, err)
	requireClosedByServer(t, conn)
}

func TestAuthenticatedConnOutlivesHandshakeTimeout(t *testing.T) {
	shortenHandshakeTimeout(t)
	config := testConfig()
	// Every response stays open for longer than the handshake timeout.
	config.MaxWriteDurationMs = int(3 * testHandshakeTimeout / time.Millisecond)
	listener := startLimitsTestListener(t, config)
	body := testBundle(t, "packet")

	requireResponse := func(t *testing.T, response *http.Response, err error) {
		t.Helper()
		require.NoError(t, err)
		defer response.Body.Close()
		require.Equal(t, http.StatusOK, response.StatusCode)
		_, err = io.Copy(io.Discard, response.Body)
		require.NoError(t, err)
	}

	t.Run("http1", func(t *testing.T) {
		conn := dialLimitsTestListener(t, listener)
		require.NoError(t, conn.SetDeadline(time.Now().Add(testWaitLimit)))
		reader := bufio.NewReader(conn)
		for range 2 {
			_, err := fmt.Fprintf(conn, "POST /mekya HTTP/1.1\r\nHost: example.invalid\r\nX-Session-ID: %s\r\nContent-Length: %d\r\n\r\n%s",
				encodedTestSessionID(1), len(body), body)
			require.NoError(t, err)
			response, err := http.ReadResponse(reader, nil)
			requireResponse(t, response, err)
		}
	})

	t.Run("h2c", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), testWaitLimit)
		defer cancel()
		var dials atomic.Int32
		transport := newH2RoundTripper(0, func(ctx context.Context, _, _ string) (net.Conn, error) {
			dials.Add(1)
			var dialer net.Dialer
			return dialer.DialContext(ctx, "tcp", listener.Addr().String())
		})
		defer httputils.CloseTransport(transport)
		for range 2 {
			request, err := http.NewRequestWithContext(ctx, http.MethodPost, "https://example.invalid/mekya", bytes.NewReader(body))
			require.NoError(t, err)
			request.Header.Set("X-Session-ID", encodedTestSessionID(2))
			response, err := transport.RoundTrip(request)
			requireResponse(t, response, err)
		}
		require.Equal(t, int32(1), dials.Load())
	})
}

func TestAcceptedConnWriteValidatesSession(t *testing.T) {
	conn, session := acceptTestConn(t)
	require.False(t, session.validated.Load())

	_, err := conn.Write([]byte("pong"))
	require.NoError(t, err)
	require.True(t, session.validated.Load())
}

func TestClearedReadDeadlineValidatesSession(t *testing.T) {
	for name, setDeadline := range map[string]func(net.Conn, time.Time) error{
		"SetReadDeadline": net.Conn.SetReadDeadline,
		"SetDeadline":     net.Conn.SetDeadline,
	} {
		t.Run(name, func(t *testing.T) {
			conn, session := acceptTestConn(t)
			require.NoError(t, setDeadline(conn, time.Time{}))
			require.NoError(t, conn.SetWriteDeadline(time.Now().Add(time.Minute)))
			require.NoError(t, conn.SetWriteDeadline(time.Time{}))
			require.False(t, session.validated.Load())

			// The deadline still reaches the mKCP connection.
			require.NoError(t, setDeadline(conn, time.Now().Add(-time.Second)))
			_, err := conn.Read(make([]byte, 1))
			require.ErrorIs(t, err, os.ErrDeadlineExceeded)
			require.False(t, session.validated.Load())

			require.NoError(t, setDeadline(conn, time.Time{}))
			require.True(t, session.validated.Load())
		})
	}
}

func newLimitsTestServer(t *testing.T, maxSessions int) *server {
	t.Helper()
	config, err := normalizeConfig(Config{MaxSessions: maxSessions, MaxWriteDurationMs: 1})
	require.NoError(t, err)
	ctx, cancel := context.WithCancel(context.Background())
	packetConn := newWrappedPacketConn(ctx, &net.TCPAddr{})
	t.Cleanup(func() {
		cancel()
		_ = packetConn.Close()
	})
	return newServer(ctx, config, packetConn)
}

func testSessionID(id byte) []byte {
	return bytes.Repeat([]byte{id}, mekyaSessionIDSize)
}

func encodedTestSessionID(id byte) string {
	return base64.RawURLEncoding.EncodeToString(testSessionID(id))
}

func testBundle(t *testing.T, packets ...string) []byte {
	t.Helper()
	var body bytes.Buffer
	for _, packet := range packets {
		require.NoError(t, writePacketBundle(&body, []byte(packet)))
	}
	return body.Bytes()
}

// postTestBundle sends one request to s and returns the status code.
func postTestBundle(s *server, id byte, body []byte) int {
	request := &http.Request{
		Method:     http.MethodPost,
		Header:     make(http.Header),
		Body:       io.NopCloser(bytes.NewReader(body)),
		RemoteAddr: "127.0.0.1:1234",
	}
	request.Header.Set("X-Session-ID", encodedTestSessionID(id))
	recorder := &mekyaResponseRecorder{header: make(http.Header)}
	s.ServeHTTP(recorder, request)
	return recorder.code
}

// receiveTestPacket returns the next packet s hands to mKCP. The session no
// longer updates its activity for that packet afterwards.
func receiveTestPacket(t *testing.T, s *server) (string, net.Addr) {
	t.Helper()
	require.NoError(t, s.packetConn.SetReadDeadline(time.Now().Add(testWaitLimit)))
	buf := make([]byte, 2000)
	n, addr, err := s.packetConn.ReadFrom(buf)
	require.NoError(t, err)
	return string(buf[:n]), addr
}

// openTestSession creates a session by sending its first packet.
func openTestSession(t *testing.T, s *server, id byte) *serverSession {
	t.Helper()
	require.Equal(t, http.StatusOK, postTestBundle(s, id, testBundle(t, "packet")))
	session := findTestSession(s, id)
	require.NotNil(t, session)
	_, from := receiveTestPacket(t, s)
	require.Same(t, session, from)
	return session
}

func findTestSession(s *server, id byte) *serverSession {
	session, ok := s.sessions.Load(string(testSessionID(id)))
	if !ok {
		return nil
	}
	return session.(*serverSession)
}

func countPacketConnSessions(s *server) int {
	s.packetConn.mu.Lock()
	defer s.packetConn.mu.Unlock()
	return len(s.packetConn.sessions)
}

// directRoundTripper hands requests to a server without a network, so that a
// client and a server can run together on a fake clock.
type directRoundTripper struct {
	server *server
}

func (rt directRoundTripper) RoundTrip(request *http.Request) (*http.Response, error) {
	received := request.Clone(request.Context())
	received.RemoteAddr = "127.0.0.1:1234"
	recorder := &mekyaResponseRecorder{header: make(http.Header)}
	rt.server.ServeHTTP(recorder, received)
	return &http.Response{
		StatusCode: recorder.code,
		Header:     recorder.header,
		Body:       io.NopCloser(&recorder.body),
	}, nil
}

// connectOnFakeClock connects a client to a server and exchanges the first bytes
// in both directions. It must be called inside a synctest bubble.
func connectOnFakeClock(t *testing.T) (dialed, accepted net.Conn, session *serverSession) {
	t.Helper()
	config, err := normalizeConfig(testConfig())
	require.NoError(t, err)
	// The timeout ends every wait when a connection does not come up.
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	t.Cleanup(func() {
		cancel()
		// The clock stops with the test. mKCP connections need some time to end.
		time.Sleep(2 * time.Minute)
	})
	packetConn := newWrappedPacketConn(ctx, &net.TCPAddr{})
	server := newServer(ctx, config, packetConn)
	mkcpListener, err := mkcp.Listen(ctx, packetConn, config.KCP)
	require.NoError(t, err)
	client, err := NewClient(ctx, func(context.Context) (net.Conn, error) {
		return nil, errors.New("unexpected dial")
	}, config)
	require.NoError(t, err)
	client.rt = directRoundTripper{server: server}

	dialed, err = client.Dial(ctx)
	require.NoError(t, err)
	_, err = dialed.Write([]byte("ping"))
	require.NoError(t, err)
	accepted, err = (&Listener{mkcp: mkcpListener}).Accept()
	require.NoError(t, err)
	buf := make([]byte, len("ping"))
	_, err = io.ReadFull(accepted, buf)
	require.NoError(t, err)
	require.Equal(t, "ping", string(buf))
	_, err = accepted.Write([]byte("pong"))
	require.NoError(t, err)
	_, err = io.ReadFull(dialed, buf)
	require.NoError(t, err)
	require.Equal(t, "pong", string(buf))

	session, ok := accepted.RemoteAddr().(*serverSession)
	require.True(t, ok)
	require.True(t, session.validated.Load())
	return dialed, accepted, session
}

func shortenHandshakeTimeout(t *testing.T) {
	t.Helper()
	previous := mekyaHandshakeTimeout
	mekyaHandshakeTimeout = testHandshakeTimeout
	t.Cleanup(func() { mekyaHandshakeTimeout = previous })
}

func startLimitsTestListener(t *testing.T, config Config) *Listener {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	listener, err := Listen(context.Background(), ln, config)
	if err != nil {
		_ = ln.Close()
	}
	require.NoError(t, err)
	t.Cleanup(func() { _ = listener.Close() })
	return listener
}

func dialLimitsTestListener(t *testing.T, listener *Listener) net.Conn {
	t.Helper()
	conn, err := net.DialTimeout("tcp", listener.Addr().String(), testWaitLimit)
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })
	return conn
}

func requireClosedByServer(t *testing.T, conn net.Conn) {
	t.Helper()
	require.NoError(t, conn.SetReadDeadline(time.Now().Add(testWaitLimit)))
	_, err := io.Copy(io.Discard, conn)
	var netErr net.Error
	if errors.As(err, &netErr) {
		require.False(t, netErr.Timeout(), "the connection is still open")
	}
}

// acceptTestConn connects a client and returns the accepted connection after it
// has read the first bytes, together with its session.
func acceptTestConn(t *testing.T) (net.Conn, *serverSession) {
	t.Helper()
	listener := startLimitsTestListener(t, testConfig())
	client, err := NewClient(context.Background(), func(ctx context.Context) (net.Conn, error) {
		var dialer net.Dialer
		return dialer.DialContext(ctx, "tcp", listener.Addr().String())
	}, testConfig())
	require.NoError(t, err)
	t.Cleanup(func() { _ = client.Close() })

	type result struct {
		conn net.Conn
		err  error
	}
	accepted := make(chan result, 1)
	go func() {
		conn, err := listener.Accept()
		if err == nil {
			_, err = io.ReadFull(conn, make([]byte, len("ping")))
		}
		accepted <- result{conn: conn, err: err}
	}()

	dialed, err := client.Dial(context.Background())
	require.NoError(t, err)
	t.Cleanup(func() { _ = dialed.Close() })
	_, err = dialed.Write([]byte("ping"))
	require.NoError(t, err)

	select {
	case r := <-accepted:
		require.NoError(t, r.err)
		session, ok := r.conn.RemoteAddr().(*serverSession)
		require.True(t, ok)
		return r.conn, session
	case <-time.After(testWaitLimit):
		t.Fatal("timed out waiting for the accepted connection")
		return nil, nil
	}
}
