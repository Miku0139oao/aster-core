package xhttp

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"io"
	"net"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/metacubex/http"
	"github.com/metacubex/http/httptest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type deadlineResponseWriter struct {
	header        http.Header
	writeStarted  chan struct{}
	writeReturned chan struct{}
	writeUnblock  chan struct{}
	deadlineSet   chan struct{}
	writeOnce     sync.Once
	deadlineOnce  sync.Once
}

func newDeadlineResponseWriter() *deadlineResponseWriter {
	return &deadlineResponseWriter{
		header:        make(http.Header),
		writeStarted:  make(chan struct{}),
		writeReturned: make(chan struct{}),
		writeUnblock:  make(chan struct{}),
		deadlineSet:   make(chan struct{}),
	}
}

func (w *deadlineResponseWriter) Header() http.Header { return w.header }

func (w *deadlineResponseWriter) WriteHeader(int) {}

func (w *deadlineResponseWriter) Write([]byte) (int, error) {
	w.writeOnce.Do(func() { close(w.writeStarted) })
	<-w.writeUnblock
	close(w.writeReturned)
	return 0, os.ErrDeadlineExceeded
}

func (w *deadlineResponseWriter) SetWriteDeadline(time.Time) error {
	w.deadlineOnce.Do(func() {
		close(w.deadlineSet)
		close(w.writeUnblock)
	})
	return nil
}

func TestHTTPServerConnCloseInterruptsBlockedWrite(t *testing.T) {
	writer := newDeadlineResponseWriter()
	conn := newHTTPServerConn(writer, io.NopCloser(http.NoBody))

	writeResult := make(chan error, 1)
	go func() {
		_, err := conn.Write([]byte("blocked"))
		writeResult <- err
	}()

	select {
	case <-writer.writeStarted:
	case <-time.After(time.Second):
		t.Fatal("ResponseWriter.Write did not start")
	}

	closeResult := make(chan error, 1)
	go func() {
		closeResult <- conn.Close()
	}()

	select {
	case err := <-closeResult:
		require.NoError(t, err)
	case <-time.After(time.Second):
		t.Fatal("httpServerConn.Close blocked behind ResponseWriter.Write")
	}

	select {
	case <-writer.deadlineSet:
	default:
		t.Fatal("Close did not set the response write deadline")
	}
	select {
	case <-writer.writeReturned:
	default:
		t.Fatal("Close returned while the ResponseWriter was still in use")
	}
	require.ErrorIs(t, <-writeResult, os.ErrDeadlineExceeded)
	_, err := conn.Write([]byte("after close"))
	require.ErrorIs(t, err, io.ErrClosedPipe)
}

func TestHTTPServerConnCloseExpiresReadOnlyWithBody(t *testing.T) {
	client, server := net.Pipe()
	defer func() { _ = client.Close() }()
	response := &serverLimitResponse{ResponseRecorder: httptest.NewRecorder(), conn: server}

	require.NoError(t, newHTTPServerConn(response, http.NoBody).Close())
	require.True(t, response.deadline.IsZero(), "the read that watches for a disconnect was interrupted")

	require.NoError(t, newHTTPServerConn(response, server).Close())
	require.False(t, response.deadline.IsZero(), "nothing interrupts a read of the body")
}

// stalledTimeout bounds every wait in the tests with a stalled client.
const stalledTimeout = 10 * time.Second

// stalledBodies lists how an HTTP/1 client can announce a body that it then
// never sends. The server reads either of them to the end when it closes one.
var stalledBodies = []struct {
	name    string
	headers string
}{
	{name: "Chunked", headers: "Transfer-Encoding: chunked\r\n"},
	{name: "ContentLength", headers: "Content-Length: 1024\r\n"},
}

// stalledServer serves XHTTP on a socket. Its upper layer gives up on a silent
// connection like a handshake timeout does. After it has closed the connection,
// it reports how its read ended.
func stalledServer(t *testing.T) (*requestHandler, string, <-chan error) {
	t.Helper()
	closed := make(chan error, 1)
	handler, err := NewServerHandler(ServerOption{
		Config: Config{Path: "/xhttp"},
		ConnHandler: func(conn net.Conn) {
			_ = conn.SetReadDeadline(time.Now().Add(200 * time.Millisecond))
			_, readErr := conn.Read(make([]byte, 1))
			_ = conn.Close()
			closed <- readErr
		},
	})
	require.NoError(t, err)
	return handler.(*requestHandler), serverLimitListen(t, handler), closed
}

// stalledRequest sends the headers of an HTTP/1 request and nothing after them.
// It returns the connection once the server has accepted the request.
func stalledRequest(t *testing.T, address, method, sessionID, bodyHeaders string) net.Conn {
	t.Helper()
	config := Config{Path: "/xhttp"}
	request, err := http.NewRequest(method, "http://"+address+config.NormalizedPath(), nil)
	require.NoError(t, err)
	require.NoError(t, config.FillStreamRequest(request, sessionID))
	conn, status := stalledSend(t, address, request, bodyHeaders)
	require.Equal(t, "HTTP/1.1 200 OK\r\n", status)
	return conn
}

// stalledSend sends the headers of request over HTTP/1 and nothing after them.
// It returns the connection and the status line of the response.
func stalledSend(t *testing.T, address string, request *http.Request, bodyHeaders string) (net.Conn, string) {
	t.Helper()
	var head bytes.Buffer
	_, _ = fmt.Fprintf(&head, "%s %s HTTP/1.1\r\nHost: %s\r\n%s", request.Method, request.URL.RequestURI(), request.Host, bodyHeaders)
	require.NoError(t, request.Header.Write(&head))
	head.WriteString("\r\n")

	conn, err := net.Dial("tcp", address)
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })
	require.NoError(t, conn.SetDeadline(time.Now().Add(stalledTimeout)))
	_, err = conn.Write(head.Bytes())
	require.NoError(t, err)

	status, err := bufio.NewReader(conn).ReadString('\n')
	require.NoError(t, err, "the server did not answer")
	return conn, status
}

func requireStalledClose(t *testing.T, closed <-chan error) {
	t.Helper()
	select {
	case err := <-closed:
		require.ErrorIs(t, err, os.ErrDeadlineExceeded)
	case <-time.After(stalledTimeout):
		t.Fatal("Close is still waiting for the client")
	}
}

// requireClosedByServer reads conn to the end. The server only closes it after
// the HTTP handler has returned.
func requireClosedByServer(t *testing.T, conn net.Conn) {
	t.Helper()
	_, err := io.Copy(io.Discard, conn)
	require.NoError(t, err, "the server did not close the connection")
}

func TestStreamOneCloseDoesNotWaitForBody(t *testing.T) {
	for _, body := range stalledBodies {
		t.Run(body.name, func(t *testing.T) {
			_, address, closed := stalledServer(t)
			client := stalledRequest(t, address, http.MethodPost, "", body.headers)
			requireStalledClose(t, closed)
			requireClosedByServer(t, client)
		})
	}
}

func TestStreamUpCloseDoesNotWaitForBody(t *testing.T) {
	for _, body := range stalledBodies {
		t.Run(body.name, func(t *testing.T) {
			handler, address, closed := stalledServer(t)
			upload := stalledRequest(t, address, http.MethodPost, "session", body.headers)
			require.NotNil(t, handler.getSession("session"))
			download := stalledRequest(t, address, http.MethodGet, "session", "")
			requireStalledClose(t, closed)
			require.Nil(t, handler.getSession("session"))
			requireClosedByServer(t, download)
			requireClosedByServer(t, upload)
		})
	}
}

func TestRejectedRequestDoesNotWaitForBody(t *testing.T) {
	fillSessions := func(t *testing.T, handler *requestHandler) {
		for i := range maxXHTTPSessions {
			session, err := handler.upsertSession(fmt.Sprintf("session-%d", i))
			require.NoError(t, err)
			session.markConnected() // an unconnected session would make room
		}
	}
	testCases := []struct {
		name       string
		config     Config
		method     string
		sessionID  string
		prepare    func(*testing.T, *requestHandler)
		edit       func(*http.Request)
		wantStatus int
	}{
		{
			name:       "Path",
			method:     http.MethodPost,
			edit:       func(request *http.Request) { request.URL.Path = "/other" },
			wantStatus: http.StatusNotFound,
		},
		{
			name:       "Host",
			config:     Config{Host: "example.com"},
			method:     http.MethodPost,
			wantStatus: http.StatusNotFound,
		},
		{
			name:       "Mode",
			config:     Config{Mode: "packet-up"},
			method:     http.MethodPost,
			wantStatus: http.StatusNotFound,
		},
		{
			name:       "Options",
			method:     http.MethodOptions,
			wantStatus: http.StatusOK,
		},
		{
			name:   "Cookies",
			method: http.MethodPost,
			edit: func(request *http.Request) {
				request.Header.Set("Cookie", "a=b"+strings.Repeat("; a=b", maxXHTTPCookies))
			},
			wantStatus: http.StatusRequestHeaderFieldsTooLarge,
		},
		{
			name:       "Padding",
			method:     http.MethodPost,
			edit:       func(request *http.Request) { request.Header.Del("Referer") },
			wantStatus: http.StatusBadRequest,
		},
		{
			name:       "SessionID",
			method:     http.MethodPost,
			sessionID:  strings.Repeat("a", maxXHTTPSessionIDBytes+1),
			wantStatus: http.StatusBadRequest,
		},
		{
			name:      "StreamUpConflict",
			method:    http.MethodPost,
			sessionID: "session",
			prepare: func(t *testing.T, handler *requestHandler) {
				session, err := handler.upsertSession("session")
				require.NoError(t, err)
				require.NoError(t, session.uploadQueue.Push(Packet{Reader: http.NoBody}))
			},
			wantStatus: http.StatusConflict,
		},
		{
			name:       "StreamUpSessionLimit",
			method:     http.MethodPost,
			sessionID:  "session",
			prepare:    fillSessions,
			wantStatus: http.StatusServiceUnavailable,
		},
		{
			name:       "DownloadSessionLimit",
			method:     http.MethodGet,
			sessionID:  "session",
			prepare:    fillSessions,
			wantStatus: http.StatusServiceUnavailable,
		},
	}

	for _, testCase := range testCases {
		for _, body := range stalledBodies {
			t.Run(testCase.name+"/"+body.name, func(t *testing.T) {
				config := testCase.config
				config.Path = "/xhttp"
				handlerValue, err := NewServerHandler(ServerOption{Config: config, ConnHandler: func(net.Conn) {}})
				require.NoError(t, err)
				handler := handlerValue.(*requestHandler)
				handler.uploadIdleTimeout = 50 * time.Millisecond
				if testCase.prepare != nil {
					testCase.prepare(t, handler)
				}
				address := serverLimitListen(t, handler)

				request, err := http.NewRequest(testCase.method, "http://"+address+config.NormalizedPath(), nil)
				require.NoError(t, err)
				require.NoError(t, config.FillStreamRequest(request, testCase.sessionID))
				if testCase.edit != nil {
					testCase.edit(request)
				}
				client, status := stalledSend(t, address, request, body.headers)
				require.Equal(t, fmt.Sprintf("HTTP/1.1 %d %s\r\n", testCase.wantStatus, http.StatusText(testCase.wantStatus)), status)
				requireClosedByServer(t, client)
			})
		}
	}
}

func TestRejectedRequestKeepsConnection(t *testing.T) {
	handler, err := NewServerHandler(ServerOption{Config: Config{Path: "/xhttp"}})
	require.NoError(t, err)
	client, err := net.Dial("tcp", serverLimitListen(t, handler))
	require.NoError(t, err)
	defer func() { _ = client.Close() }()
	require.NoError(t, client.SetDeadline(time.Now().Add(stalledTimeout)))

	reader := bufio.NewReader(client)
	for range 2 {
		_, err = io.WriteString(client, "POST /other HTTP/1.1\r\nHost: example.com\r\nContent-Length: 4\r\n\r\nbody")
		require.NoError(t, err)
		response, err := http.ReadResponse(reader, nil)
		require.NoError(t, err)
		_, err = io.Copy(io.Discard, response.Body)
		require.NoError(t, err)
		require.NoError(t, response.Body.Close())
		require.Equal(t, http.StatusNotFound, response.StatusCode)
		require.False(t, response.Close, "a complete request must not cost the connection")
	}
}

type countingWriteCloser struct {
	closed atomic.Int32
}

func (*countingWriteCloser) Write(p []byte) (int, error) { return len(p), nil }
func (c *countingWriteCloser) Close() error {
	c.closed.Add(1)
	return nil
}

type countingReadCloser struct {
	closed atomic.Int32
}

func (*countingReadCloser) Read([]byte) (int, error) { return 0, io.EOF }
func (c *countingReadCloser) Close() error {
	c.closed.Add(1)
	return nil
}

func TestConnCloseIsIdempotentAndDoesNotDeleteReplacementSession(t *testing.T) {
	handler := &requestHandler{sessions: make(map[string]*httpSession)}
	const sessionID = "session"
	original := newHTTPSession(1, 1024)
	handler.sessions[sessionID] = original
	writer := new(countingWriteCloser)
	reader := new(countingReadCloser)
	var closeCallbacks atomic.Int32
	conn := &Conn{
		writer: writer,
		reader: reader,
		onClose: func() {
			closeCallbacks.Add(1)
			handler.deleteSession(sessionID, original)
		},
	}
	require.NoError(t, conn.SetDeadline(time.Now().Add(time.Hour)))
	require.NoError(t, conn.Close())

	replacement := newHTTPSession(1, 1024)
	handler.sessions[sessionID] = replacement
	require.NoError(t, conn.Close())

	require.EqualValues(t, 1, writer.closed.Load())
	require.EqualValues(t, 1, reader.closed.Load())
	require.EqualValues(t, 1, closeCallbacks.Load())
	require.Same(t, replacement, handler.getSession(sessionID))
	require.ErrorIs(t, conn.SetDeadline(time.Now()), net.ErrClosed)
}

func TestRequestHandlerBoundsSessionsWithoutPerSessionReapers(t *testing.T) {
	handler := &requestHandler{
		scMaxBufferedPosts: Range{Min: 1, Max: 1},
		sessions:           make(map[string]*httpSession),
		lastReap:           time.Now(),
	}
	require.True(t, handler.reserveQueueBytes(maxXHTTPGlobalQueuedBytes))
	require.False(t, handler.reserveQueueBytes(1))
	handler.releaseQueueBytes(maxXHTTPGlobalQueuedBytes)
	require.Zero(t, handler.globalQueuedBytes.Load())

	for i := 0; i < maxXHTTPSessions; i++ {
		_, err := handler.upsertSession(fmt.Sprintf("session-%d", i))
		require.NoError(t, err)
	}

	// At the cap, a new session evicts the least recently active unconnected
	// session instead of failing all new clients.
	oldest := handler.sessions["session-0"]
	oldest.lastActivity.Store(time.Now().Add(-3 * time.Minute).UnixNano())
	_, err := handler.upsertSession("overflow")
	require.NoError(t, err)
	require.Nil(t, handler.getSession("session-0"))
	require.NotNil(t, handler.getSession("overflow"))
	require.Len(t, handler.sessions, maxXHTTPSessions)

	// With no unconnected session left to evict, the hard cap still applies.
	for _, session := range handler.sessions {
		session.markConnected()
	}
	_, err = handler.upsertSession("overflow-connected")
	require.ErrorIs(t, err, errXHTTPSessionLimit)

	// Orphan reaping still frees unconnected idle sessions.
	orphan := handler.sessions["session-1"]
	orphan.connected.Store(false)
	orphan.lastActivity.Store(time.Now().Add(-3 * time.Minute).UnixNano())
	handler.lastReap = time.Now().Add(-time.Minute)
	_, err = handler.upsertSession("replacement")
	require.NoError(t, err)
	require.Nil(t, handler.getSession("session-1"))
	for id, session := range handler.sessions {
		handler.deleteSession(id, session)
	}
}

func TestInvalidRouteDoesNotCreateXHTTPSession(t *testing.T) {
	config := Config{Path: "/xhttp", Mode: "stream-one"}
	handlerValue, err := NewServerHandler(ServerOption{Config: config, ConnHandler: func(net.Conn) {}})
	require.NoError(t, err)
	handler := handlerValue.(*requestHandler)
	request := httptest.NewRequest(http.MethodGet, "https://example.com/xhttp/probe", http.NoBody)
	require.NoError(t, config.FillStreamRequest(request, ""))
	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, request)
	require.Equal(t, http.StatusNotFound, recorder.Result().StatusCode)
	require.Empty(t, handler.sessions)
}

func TestServerHandlerModeRestrictions(t *testing.T) {
	testCases := []struct {
		name       string
		mode       string
		method     string
		target     string
		wantStatus int
	}{
		{
			name:       "StreamOneAcceptsStreamOne",
			mode:       "stream-one",
			method:     http.MethodPost,
			target:     "https://example.com/xhttp/",
			wantStatus: http.StatusOK,
		},
		{
			name:       "StreamOneRejectsSessionDownload",
			mode:       "stream-one",
			method:     http.MethodGet,
			target:     "https://example.com/xhttp/session",
			wantStatus: http.StatusNotFound,
		},
		{
			name:       "StreamUpAcceptsStreamOne",
			mode:       "stream-up",
			method:     http.MethodPost,
			target:     "https://example.com/xhttp/",
			wantStatus: http.StatusOK,
		},
		{
			name:       "StreamUpAllowsDownloadEndpoint",
			mode:       "stream-up",
			method:     http.MethodGet,
			target:     "https://example.com/xhttp/session",
			wantStatus: http.StatusOK,
		},
		{
			name:       "StreamUpRejectsPacketUpload",
			mode:       "stream-up",
			method:     http.MethodPost,
			target:     "https://example.com/xhttp/session/0",
			wantStatus: http.StatusNotFound,
		},
		{
			name:       "PacketUpAllowsDownloadEndpoint",
			mode:       "packet-up",
			method:     http.MethodGet,
			target:     "https://example.com/xhttp/session",
			wantStatus: http.StatusOK,
		},
		{
			name:       "PacketUpRejectsStreamOne",
			mode:       "packet-up",
			method:     http.MethodPost,
			target:     "https://example.com/xhttp/",
			wantStatus: http.StatusNotFound,
		},
		{
			name:       "PacketUpRejectsStreamUpUpload",
			mode:       "packet-up",
			method:     http.MethodPost,
			target:     "https://example.com/xhttp/session",
			wantStatus: http.StatusNotFound,
		},
	}

	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			config := Config{
				Path: "/xhttp",
				Mode: testCase.mode,
			}
			handler, err := NewServerHandler(ServerOption{
				Config: config,
				ConnHandler: func(conn net.Conn) {
					_ = conn.Close()
				},
			})
			assert.NoError(t, err)

			req := httptest.NewRequest(testCase.method, testCase.target, io.NopCloser(http.NoBody))
			recorder := httptest.NewRecorder()

			err = config.FillStreamRequest(req, "")
			assert.NoError(t, err)

			handler.ServeHTTP(recorder, req)

			assert.Equal(t, testCase.wantStatus, recorder.Result().StatusCode)
		})
	}
}

type blockingReadCloser struct {
	closeStarted chan struct{}
	unblock      chan struct{}
}

func (r *blockingReadCloser) Read([]byte) (int, error) { return 0, io.EOF }
func (r *blockingReadCloser) Close() error {
	close(r.closeStarted)
	<-r.unblock
	return nil
}

func TestUpsertSessionClosesOrphansOutsideSessionLock(t *testing.T) {
	handler := &requestHandler{
		scMaxBufferedPosts: Range{Min: 1, Max: 1},
		sessions:           make(map[string]*httpSession),
		lastReap:           time.Now(),
	}
	orphan := newHTTPSession(1, 1024)
	blocker := &blockingReadCloser{closeStarted: make(chan struct{}), unblock: make(chan struct{})}
	require.NoError(t, orphan.uploadQueue.Push(Packet{Reader: blocker}))
	orphan.lastActivity.Store(time.Now().Add(-3 * time.Minute).UnixNano())
	handler.sessions["orphan"] = orphan
	handler.lastReap = time.Now().Add(-time.Minute)

	reapDone := make(chan error, 1)
	go func() {
		_, err := handler.upsertSession("trigger")
		reapDone <- err
	}()
	select {
	case <-blocker.closeStarted:
	case <-time.After(time.Second):
		t.Fatal("reaper did not close the orphan queue")
	}

	otherDone := make(chan error, 1)
	go func() {
		_, err := handler.upsertSession("other")
		otherDone <- err
	}()
	select {
	case err := <-otherDone:
		require.NoError(t, err)
	case <-time.After(time.Second):
		t.Fatal("session upsert blocked behind orphan queue close")
	}
	require.Nil(t, handler.getSession("orphan"))

	close(blocker.unblock)
	select {
	case err := <-reapDone:
		require.NoError(t, err)
	case <-time.After(time.Second):
		t.Fatal("reaper did not finish closing the orphan queue")
	}
	require.NotNil(t, handler.getSession("trigger"))
	for id, session := range handler.sessions {
		handler.deleteSession(id, session)
	}
}

func TestDeleteSessionClosesOutsideSessionLock(t *testing.T) {
	handler := &requestHandler{sessions: make(map[string]*httpSession)}
	session := newHTTPSession(1, 1024)
	blocker := &blockingReadCloser{closeStarted: make(chan struct{}), unblock: make(chan struct{})}
	require.NoError(t, session.uploadQueue.Push(Packet{Reader: blocker}))
	handler.sessions["session"] = session

	closeDone := make(chan struct{})
	go func() {
		handler.deleteSession("session", session)
		close(closeDone)
	}()
	select {
	case <-blocker.closeStarted:
	case <-time.After(time.Second):
		t.Fatal("deleteSession did not close the session queue")
	}

	lookupDone := make(chan struct{})
	go func() {
		_ = handler.getSession("session")
		close(lookupDone)
	}()
	select {
	case <-lookupDone:
	case <-time.After(time.Second):
		t.Fatal("session lookup blocked behind queue close")
	}
	require.Nil(t, handler.getSession("session"))

	close(blocker.unblock)
	select {
	case <-closeDone:
	case <-time.After(time.Second):
		t.Fatal("deleteSession did not finish")
	}
}

type readDeadlineResponseWriter struct {
	header http.Header
	set    atomic.Bool
}

func (w *readDeadlineResponseWriter) Header() http.Header         { return w.header }
func (w *readDeadlineResponseWriter) WriteHeader(int)             {}
func (w *readDeadlineResponseWriter) Write(b []byte) (int, error) { return len(b), nil }
func (w *readDeadlineResponseWriter) SetReadDeadline(t time.Time) error {
	if !t.IsZero() && !t.After(time.Now()) {
		w.set.Store(true)
	}
	return nil
}

type deadlineCheckingReadCloser struct {
	reader *readDeadlineResponseWriter
}

func (r *deadlineCheckingReadCloser) Read([]byte) (int, error) { return 0, io.EOF }
func (r *deadlineCheckingReadCloser) Close() error {
	if !r.reader.set.Load() {
		return fmt.Errorf("request body closed before read deadline expired")
	}
	return nil
}

func TestHTTPServerConnCloseExpiresReadDeadlineBeforeClosingBody(t *testing.T) {
	writer := &readDeadlineResponseWriter{header: make(http.Header)}
	body := &deadlineCheckingReadCloser{reader: writer}
	conn := newHTTPServerConn(writer, body)
	require.NoError(t, conn.Close())
	require.True(t, writer.set.Load())
}

func TestPacketUpUploadWaitsForSlotInsteadOfFailing(t *testing.T) {
	config := Config{Path: "/xhttp", Mode: "packet-up"}
	handlerValue, err := NewServerHandler(ServerOption{Config: config, ConnHandler: func(net.Conn) {}})
	require.NoError(t, err)
	handler := handlerValue.(*requestHandler)
	for i := 0; i < maxXHTTPConcurrentUploads; i++ {
		handler.uploadSlots <- struct{}{}
	}

	req := httptest.NewRequest(http.MethodPost, "https://example.com/xhttp", http.NoBody)
	require.NoError(t, config.FillPacketRequest(req, "session", "0", []byte("payload")))
	recorder := httptest.NewRecorder()
	done := make(chan struct{})
	go func() {
		handler.ServeHTTP(recorder, req)
		close(done)
	}()
	select {
	case <-done:
		t.Fatalf("upload handler did not wait for an upload slot: status %d", recorder.Code)
	case <-time.After(100 * time.Millisecond):
	}

	<-handler.uploadSlots
	select {
	case <-done:
		require.Equal(t, http.StatusOK, recorder.Code)
	case <-time.After(time.Second):
		t.Fatal("upload handler did not resume after an upload slot was released")
	}
	for id, session := range handler.sessions {
		handler.deleteSession(id, session)
	}
}

func TestPushPacketReclaimsUnconnectedSessionBudget(t *testing.T) {
	handler := &requestHandler{
		scMaxBufferedPosts: Range{Min: 4, Max: 4},
		sessions:           make(map[string]*httpSession),
		lastReap:           time.Now(),
	}
	handler.globalQueuedBytes.Store(maxXHTTPGlobalQueuedBytes - 2)

	victim, err := handler.upsertSession("victim")
	require.NoError(t, err)
	victim.lastActivity.Store(time.Now().Add(-time.Minute).UnixNano())
	require.NoError(t, victim.uploadQueue.Push(Packet{Seq: 0, Payload: []byte("ab")}))
	require.EqualValues(t, maxXHTTPGlobalQueuedBytes, handler.globalQueuedBytes.Load())

	active, err := handler.upsertSession("active")
	require.NoError(t, err)
	active.markConnected()
	require.NoError(t, handler.pushPacket(context.Background(), active, Packet{Seq: 0, Payload: []byte("c")}))
	require.Nil(t, handler.getSession("victim"))
	require.EqualValues(t, maxXHTTPGlobalQueuedBytes-1, handler.globalQueuedBytes.Load())

	for id, session := range handler.sessions {
		handler.deleteSession(id, session)
	}
}

func TestPushPacketWaitsForGlobalBudgetRelease(t *testing.T) {
	handler := &requestHandler{
		scMaxBufferedPosts: Range{Min: 4, Max: 4},
		sessions:           make(map[string]*httpSession),
		lastReap:           time.Now(),
	}
	handler.globalQueuedBytes.Store(maxXHTTPGlobalQueuedBytes - 1)
	active, err := handler.upsertSession("active")
	require.NoError(t, err)
	active.markConnected()
	require.NoError(t, active.uploadQueue.Push(Packet{Seq: 0, Payload: []byte("x")}))

	done := make(chan error, 1)
	go func() {
		done <- handler.pushPacket(context.Background(), active, Packet{Seq: 1, Payload: []byte("y")})
	}()
	select {
	case err := <-done:
		require.Failf(t, "push did not wait for global budget", "err=%v", err)
	case <-time.After(50 * time.Millisecond):
	}

	buf := make([]byte, 1)
	n, err := active.uploadQueue.Read(buf)
	require.NoError(t, err)
	require.Equal(t, "x", string(buf[:n]))
	select {
	case err := <-done:
		require.NoError(t, err)
	case <-time.After(time.Second):
		t.Fatal("push did not resume after queued bytes were released")
	}
	require.EqualValues(t, maxXHTTPGlobalQueuedBytes, handler.globalQueuedBytes.Load())

	for id, session := range handler.sessions {
		handler.deleteSession(id, session)
	}
}

type deadlineRecordingResponseWriter struct {
	header    http.Header
	status    int
	mu        sync.Mutex
	deadlines []time.Time
}

func (w *deadlineRecordingResponseWriter) Header() http.Header { return w.header }

func (w *deadlineRecordingResponseWriter) WriteHeader(status int) { w.status = status }

func (w *deadlineRecordingResponseWriter) Write(b []byte) (int, error) {
	if w.status == 0 {
		w.status = http.StatusOK
	}
	return len(b), nil
}

func (w *deadlineRecordingResponseWriter) SetReadDeadline(t time.Time) error {
	w.mu.Lock()
	w.deadlines = append(w.deadlines, t)
	w.mu.Unlock()
	return nil
}

func (w *deadlineRecordingResponseWriter) lastDeadline() (time.Time, bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if len(w.deadlines) == 0 {
		return time.Time{}, false
	}
	return w.deadlines[len(w.deadlines)-1], true
}

type failingReadCloser struct{ err error }

func (r failingReadCloser) Read([]byte) (int, error) { return 0, r.err }
func (r failingReadCloser) Close() error             { return nil }

func TestPacketUpUploadReadDeadlineOnBodyOutcomes(t *testing.T) {
	config := Config{Path: "/xhttp", Mode: "packet-up", ScMaxEachPostBytes: "4"}
	handlerValue, err := NewServerHandler(ServerOption{Config: config, ConnHandler: func(net.Conn) {}})
	require.NoError(t, err)
	handler := handlerValue.(*requestHandler)
	defer func() {
		for id, session := range handler.sessions {
			handler.deleteSession(id, session)
		}
	}()

	testCases := []struct {
		name             string
		body             io.ReadCloser
		contentLength    int64
		wantStatus       int
		wantDeadlineZero bool
	}{
		{
			name:             "BodyFullyRead",
			body:             io.NopCloser(strings.NewReader("abc")),
			contentLength:    3,
			wantStatus:       http.StatusOK,
			wantDeadlineZero: true,
		},
		{
			name:          "ReadError",
			body:          failingReadCloser{err: io.ErrUnexpectedEOF},
			contentLength: -1,
			wantStatus:    http.StatusBadRequest,
		},
		{
			name:          "OversizedChunkedBody",
			body:          io.NopCloser(strings.NewReader("oversized")),
			contentLength: -1,
			wantStatus:    http.StatusRequestEntityTooLarge,
		},
		{
			name:          "OversizedDeclaredLength",
			body:          io.NopCloser(strings.NewReader("oversized")),
			contentLength: 8,
			wantStatus:    http.StatusRequestEntityTooLarge,
		},
	}
	for i, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPost, "https://example.com/xhttp", http.NoBody)
			require.NoError(t, config.FillPacketRequest(req, fmt.Sprintf("session-%d", i), "0", nil))
			req.Body = testCase.body
			req.ContentLength = testCase.contentLength
			writer := &deadlineRecordingResponseWriter{header: make(http.Header)}
			handler.ServeHTTP(writer, req)
			require.Equal(t, testCase.wantStatus, writer.status)
			last, ok := writer.lastDeadline()
			require.True(t, ok, "handler did not set a read deadline")
			if testCase.wantDeadlineZero {
				require.True(t, last.IsZero(), "deadline should be cleared after a fully read body")
			} else {
				require.False(t, last.IsZero(), "read deadline must stay expired after a body error")
				require.False(t, last.After(time.Now()), "body drain must fail fast on the expired deadline")
			}
		})
	}
}

func TestPacketUpUploadReturnsRetryableStatusWhenQueueStaysFull(t *testing.T) {
	config := Config{Path: "/xhttp", Mode: "packet-up", ScMaxBufferedPosts: "2"}
	handlerValue, err := NewServerHandler(ServerOption{Config: config, ConnHandler: func(net.Conn) {}})
	require.NoError(t, err)
	handler := handlerValue.(*requestHandler)
	handler.uploadQueueWaitTimeout = 50 * time.Millisecond

	session, err := handler.upsertSession("session")
	require.NoError(t, err)
	// Fill the queue with out-of-order packets so it is full while nextSeq is
	// still 0 and nothing will drain it.
	require.NoError(t, session.uploadQueue.Push(Packet{Seq: 2}))
	require.NoError(t, session.uploadQueue.Push(Packet{Seq: 3}))

	req := httptest.NewRequest(http.MethodPost, "https://example.com/xhttp", http.NoBody)
	require.NoError(t, config.FillPacketRequest(req, "session", "1", []byte("payload")))
	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, req)
	require.Equal(t, http.StatusServiceUnavailable, recorder.Code)
	require.Empty(t, handler.uploadSlots)
	for id, s := range handler.sessions {
		handler.deleteSession(id, s)
	}
}

func TestPacketUpUploadReapsOrphansWhileUploadSlotsAreFull(t *testing.T) {
	config := Config{Path: "/xhttp", Mode: "packet-up"}
	handlerValue, err := NewServerHandler(ServerOption{Config: config, ConnHandler: func(net.Conn) {}})
	require.NoError(t, err)
	handler := handlerValue.(*requestHandler)

	orphan, err := handler.upsertSession("orphan")
	require.NoError(t, err)
	blocker := &blockingReadCloser{closeStarted: make(chan struct{}), unblock: make(chan struct{})}
	require.NoError(t, orphan.uploadQueue.Push(Packet{Reader: blocker}))
	orphan.lastActivity.Store(time.Now().Add(-3 * time.Minute).UnixNano())
	handler.lastReap = time.Now().Add(-time.Minute)
	for i := 0; i < maxXHTTPConcurrentUploads; i++ {
		handler.uploadSlots <- struct{}{}
	}

	req := httptest.NewRequest(http.MethodPost, "https://example.com/xhttp", http.NoBody)
	require.NoError(t, config.FillPacketRequest(req, "fresh", "0", []byte("payload")))
	recorder := httptest.NewRecorder()
	done := make(chan struct{})
	go func() {
		handler.ServeHTTP(recorder, req)
		close(done)
	}()

	select {
	case <-blocker.closeStarted:
	case <-time.After(time.Second):
		t.Fatal("orphan session was not reaped while upload slots were full")
	}
	close(blocker.unblock)
	require.Nil(t, handler.getSession("orphan"))
	select {
	case <-done:
		t.Fatal("upload handler should wait for an upload slot")
	case <-time.After(50 * time.Millisecond):
	}

	<-handler.uploadSlots
	select {
	case <-done:
		require.Equal(t, http.StatusOK, recorder.Code)
	case <-time.After(time.Second):
		t.Fatal("upload handler did not resume after an upload slot was released")
	}
	for id, s := range handler.sessions {
		handler.deleteSession(id, s)
	}
}
