package route

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/metacubex/http"
	"github.com/metacubex/http/httptest"
	"github.com/stretchr/testify/require"
)

const (
	// testControllerTimeout replaces the time limits of the controller.
	testControllerTimeout = 200 * time.Millisecond
	// testControllerLimit bounds how long a test waits for an event.
	testControllerLimit = 10 * time.Second
)

type nonFlushingResponseWriter struct {
	header http.Header
	body   bytes.Buffer
	status int
}

func (w *nonFlushingResponseWriter) Header() http.Header {
	if w.header == nil {
		w.header = make(http.Header)
	}
	return w.header
}

func (w *nonFlushingResponseWriter) Write(data []byte) (int, error) {
	if w.status == 0 {
		w.status = http.StatusOK
	}
	return w.body.Write(data)
}

func (w *nonFlushingResponseWriter) WriteHeader(status int) {
	w.status = status
}

func TestWriteStreamingResponseDoesNotRequireFlusher(t *testing.T) {
	writer := &nonFlushingResponseWriter{}
	require.NoError(t, writeStreamingResponse(writer, []byte("payload")))
	require.Equal(t, "payload", writer.body.String())
}

func TestAuthenticationAcceptsCaseInsensitiveWebSocketAndBearerHeaders(t *testing.T) {
	called := false
	next := http.HandlerFunc(func(http.ResponseWriter, *http.Request) { called = true })
	handler := authentication("secret")(next)

	request := httptest.NewRequest(http.MethodGet, "http://controller.example/?token=secret", nil)
	request.Header.Set("Upgrade", "WebSocket")
	handler.ServeHTTP(&nonFlushingResponseWriter{}, request)
	require.True(t, called)

	called = false
	request = httptest.NewRequest(http.MethodGet, "http://controller.example/", nil)
	request.Header.Set("Authorization", "bearer secret")
	handler.ServeHTTP(&nonFlushingResponseWriter{}, request)
	require.True(t, called)
}

// useShortControllerTimeouts shortens the time limits of the servers and routers
// the test creates.
func useShortControllerTimeouts(t *testing.T) {
	t.Helper()
	header, body := controllerReadHeaderTimeout, controllerBodyTimeout
	controllerReadHeaderTimeout, controllerBodyTimeout = testControllerTimeout, testControllerTimeout
	t.Cleanup(func() { controllerReadHeaderTimeout, controllerBodyTimeout = header, body })
}

// dialTestController serves handler like a controller listener does and returns a
// connection to it, on which everything has to happen within testControllerLimit.
func dialTestController(t *testing.T, handler http.Handler) net.Conn {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	server := newControllerServer(handler)
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		_ = server.Serve(listener)
	}()
	t.Cleanup(func() {
		_ = server.Close()
		<-stopped
	})

	conn, err := net.Dial("tcp", listener.Addr().String())
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })
	require.NoError(t, conn.SetDeadline(time.Now().Add(testControllerLimit)))
	return conn
}

func receiveError(t *testing.T, result <-chan error) error {
	t.Helper()
	select {
	case err := <-result:
		return err
	case <-time.After(testControllerLimit):
		t.Fatal("timed out waiting for the handler")
		return nil
	}
}

func TestControllerServerLimits(t *testing.T) {
	server := newControllerServer(nil)
	require.Equal(t, 10*time.Second, server.ReadHeaderTimeout)
	require.Equal(t, 120*time.Second, server.IdleTimeout)
	require.Equal(t, 64<<10, server.MaxHeaderBytes)
	require.Equal(t, 30*time.Second, controllerBodyTimeout)

	// Streams stay open for longer than any fixed limit.
	require.Zero(t, server.ReadTimeout)
	require.Zero(t, server.WriteTimeout)
}

func TestControllerClosesPartialHeader(t *testing.T) {
	useShortControllerTimeouts(t)
	conn := dialTestController(t, router(false, "", "", Cors{}, asterRoutePolicy{}))

	_, err := io.WriteString(conn, "GET /version HTTP/1.1\r\nHost: 127.0.0.1\r\n")
	require.NoError(t, err)
	reply, err := io.ReadAll(conn)
	require.NoError(t, err, "the server must close the connection")
	require.Empty(t, reply)
}

func TestControllerClosesStalledBody(t *testing.T) {
	useShortControllerTimeouts(t)
	for name, header := range map[string]string{
		"known length":   "Content-Length: 100",
		"unknown length": "Transfer-Encoding: chunked",
	} {
		// The request is refused before anything reads its body.
		t.Run(name, func(t *testing.T) {
			conn := dialTestController(t, router(false, "controller-secret", "", Cors{}, asterRoutePolicy{}))
			_, err := io.WriteString(conn, "PUT /configs HTTP/1.1\r\nHost: 127.0.0.1\r\n"+header+"\r\n\r\n")
			require.NoError(t, err)
			reply, err := io.ReadAll(conn)
			require.NoError(t, err, "the server must close the connection")
			require.True(t, strings.HasPrefix(string(reply), "HTTP/1.1 401 "), "%q", reply)
		})
	}

	t.Run("while a handler reads it", func(t *testing.T) {
		result := make(chan error, 1)
		handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, err := io.ReadAll(r.Body)
			result <- err
		})
		conn := dialTestController(t, requestBodyDeadline(testControllerTimeout)(handler))
		_, err := io.WriteString(conn, "POST / HTTP/1.1\r\nHost: 127.0.0.1\r\nContent-Length: 100\r\n\r\npart")
		require.NoError(t, err)

		var timeout net.Error
		require.ErrorAs(t, receiveError(t, result), &timeout)
		require.True(t, timeout.Timeout())
	})
}

func TestSlowHandlerOutlivesBodyDeadline(t *testing.T) {
	for name, request := range map[string]string{
		"known length":   "Content-Length: 7\r\n\r\npayload",
		"unknown length": "Transfer-Encoding: chunked\r\n\r\n7\r\npayload\r\n0\r\n\r\n",
	} {
		t.Run(name, func(t *testing.T) {
			result := make(chan error, 1)
			handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				body, err := io.ReadAll(r.Body)
				if err == nil && string(body) != "payload" {
					err = fmt.Errorf("unexpected body %q", body)
				}
				if err == nil {
					select {
					case <-r.Context().Done():
						err = r.Context().Err()
					case <-time.After(3 * testControllerTimeout):
					}
				}
				result <- err
				w.WriteHeader(http.StatusNoContent)
			})
			conn := dialTestController(t, requestBodyDeadline(testControllerTimeout)(handler))
			_, err := io.WriteString(conn, "POST / HTTP/1.1\r\nHost: 127.0.0.1\r\n"+request)
			require.NoError(t, err)

			require.NoError(t, receiveError(t, result), "the request must not be cancelled")
			response, err := http.ReadResponse(bufio.NewReader(conn), nil)
			require.NoError(t, err)
			require.NoError(t, response.Body.Close())
			require.Equal(t, http.StatusNoContent, response.StatusCode)
		})
	}
}

// deadlineRecorder records the read deadlines a handler sets.
type deadlineRecorder struct {
	nonFlushingResponseWriter
	deadlines []time.Time
}

func (w *deadlineRecorder) SetReadDeadline(deadline time.Time) error {
	w.deadlines = append(w.deadlines, deadline)
	return nil
}

func TestRequestBodyDeadlineEndsWithBody(t *testing.T) {
	readAll := func(r *http.Request) { _, _ = io.ReadAll(r.Body) }
	closeBody := func(r *http.Request) { _ = r.Body.Close() }

	for _, test := range []struct {
		name    string
		body    io.Reader
		handler func(r *http.Request)
		set     bool
		cleared bool
	}{
		{name: "no body", handler: readAll},
		{name: "empty body", body: strings.NewReader(""), handler: readAll},
		{name: "read", body: strings.NewReader("payload"), handler: readAll, set: true, cleared: true},
		{name: "read without known length", body: io.MultiReader(strings.NewReader("payload")), handler: readAll, set: true, cleared: true},
		{name: "closed", body: strings.NewReader("payload"), handler: closeBody, set: true, cleared: true},
		{name: "read and closed", body: strings.NewReader("payload"), handler: func(r *http.Request) {
			readAll(r)
			closeBody(r)
		}, set: true, cleared: true},
		// The server reads the rest of the body, which must stay limited.
		{name: "ignored", body: strings.NewReader("payload"), handler: func(*http.Request) {}, set: true},
		{name: "partly read", body: strings.NewReader("payload"), handler: func(r *http.Request) {
			_, _ = r.Body.Read(make([]byte, 1))
		}, set: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			writer := &deadlineRecorder{}
			handler := requestBodyDeadline(time.Minute)(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
				test.handler(r)
			}))
			start := time.Now()
			handler.ServeHTTP(writer, httptest.NewRequest(http.MethodPost, "/", test.body))

			if !test.set {
				require.Empty(t, writer.deadlines)
				return
			}
			require.NotEmpty(t, writer.deadlines)
			require.WithinRange(t, writer.deadlines[0], start.Add(time.Minute), time.Now().Add(time.Minute))
			if test.cleared {
				require.Len(t, writer.deadlines, 2)
				require.True(t, writer.deadlines[1].IsZero())
			} else {
				require.Len(t, writer.deadlines, 1)
			}
		})
	}
}

func TestStreamOutlivesHeaderTimeout(t *testing.T) {
	useShortControllerTimeouts(t)
	conn := dialTestController(t, router(false, "", "", Cors{}, asterRoutePolicy{}))
	_, err := io.WriteString(conn, "GET /traffic HTTP/1.1\r\nHost: 127.0.0.1\r\n\r\n")
	require.NoError(t, err)

	// Closing the body would wait for the end of the stream, so the test only
	// closes the connection.
	response, err := http.ReadResponse(bufio.NewReader(conn), nil)
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, response.StatusCode)
	lines := bufio.NewReader(response.Body)
	for range 2 {
		// A line is sent every second, later than all shortened time limits.
		line, err := lines.ReadBytes('\n')
		require.NoError(t, err)
		require.NoError(t, json.Unmarshal(line, &Traffic{}))
	}
}
