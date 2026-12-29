package route

import (
	"bufio"
	"bytes"
	"io"
	"net"
	"testing"
	"time"

	"github.com/Miku0139oao/aster-core/log"

	"github.com/metacubex/http"
	"github.com/metacubex/http/httptest"
	"github.com/stretchr/testify/require"
)

type wsHijackResponseWriter struct {
	conn net.Conn
	rw   *bufio.ReadWriter
}

func (w *wsHijackResponseWriter) Header() http.Header         { return make(http.Header) }
func (w *wsHijackResponseWriter) Write(p []byte) (int, error) { return len(p), nil }
func (w *wsHijackResponseWriter) WriteHeader(int)             {}
func (w *wsHijackResponseWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	return w.conn, w.rw, nil
}

// startWebSocketStream runs handler against a websocket request whose hijacked
// connection is one end of a net.Pipe. It returns once the 101 handshake has
// been written to the client end.
func startWebSocketStream(t *testing.T, path string, handler http.HandlerFunc) (disconnect func(), finished <-chan struct{}) {
	t.Helper()
	serverConn, clientConn := net.Pipe()
	handshake := make(chan error, 1)
	go func() {
		buf := make([]byte, 1024)
		var received []byte
		for !bytes.HasSuffix(received, []byte("\r\n\r\n")) {
			n, err := clientConn.Read(buf)
			if err != nil {
				handshake <- err
				return
			}
			received = append(received, buf[:n]...)
		}
		handshake <- nil
		// Keep the client end readable so server writes do not block; this
		// returns when the test closes clientConn.
		_, _ = io.Copy(io.Discard, clientConn)
	}()

	request := httptest.NewRequest(http.MethodGet, "http://controller.example"+path, nil)
	request.Header.Set("Upgrade", "websocket")
	request.Header.Set("Connection", "Upgrade")
	request.Header.Set("Sec-WebSocket-Key", "dGhlIHNhbXBsZSBub25jZQ==")
	request.Header.Set("Sec-WebSocket-Version", "13")

	writer := &wsHijackResponseWriter{
		conn: serverConn,
		rw:   bufio.NewReadWriter(bufio.NewReader(serverConn), bufio.NewWriter(serverConn)),
	}
	finishedChan := make(chan struct{})
	finished = finishedChan
	go func() {
		defer close(finishedChan)
		handler(writer, request)
	}()

	select {
	case err := <-handshake:
		require.NoError(t, err)
	case <-time.After(2 * time.Second):
		_ = clientConn.Close()
		t.Fatal("timed out waiting for the websocket handshake")
	}
	return func() { _ = clientConn.Close() }, finished
}

func TestWebSocketLogsReleaseSubscriberOnDisconnect(t *testing.T) {
	previousLevel := log.Level()
	log.SetLevel(log.INFO)
	t.Cleanup(func() { log.SetLevel(previousLevel) })
	require.False(t, log.Enabled(log.DEBUG), "test requires no other log subscribers")

	disconnect, finished := startWebSocketStream(t, "/logs?level=error", getLogs)
	disconnect()
	select {
	case <-finished:
	case <-time.After(2 * time.Second):
		t.Fatal("getLogs handler did not return after the websocket client disconnected")
	}
	require.False(t, log.Enabled(log.DEBUG), "disconnect must release the log subscriber")
}

func TestWebSocketStreamsCloseOnServerRecreate(t *testing.T) {
	disconnect, finished := startWebSocketStream(t, "/traffic", traffic)
	defer disconnect()
	select {
	case <-finished:
		t.Fatal("traffic handler exited before recreate")
	case <-time.After(50 * time.Millisecond):
	}
	ReCreateServer(&Config{})
	select {
	case <-finished:
	case <-time.After(2 * time.Second):
		t.Fatal("traffic handler did not return after ReCreateServer")
	}
	hijackedMu.Lock()
	remaining := len(hijackedConnections)
	hijackedMu.Unlock()
	require.Zero(t, remaining)
}

func TestWebSocketStreamClosesWhenServerGenerationRetired(t *testing.T) {
	serverMu.Lock()
	generation := serverGen
	serverMu.Unlock()
	staleRouter := routerForGeneration(false, "", "", Cors{}, asterRoutePolicy{}, generation)

	// Retire the generation the router was built for, as a reload does. The old
	// server may still accept and hijack requests before it is closed; that
	// connection must be closed at registration instead of being stored for
	// the next reload.
	ReCreateServer(&Config{})

	disconnect, finished := startWebSocketStream(t, "/traffic", http.HandlerFunc(staleRouter.ServeHTTP))
	defer disconnect()
	select {
	case <-finished:
	case <-time.After(2 * time.Second):
		t.Fatal("websocket handler of a retired server generation was not closed")
	}
	hijackedMu.Lock()
	remaining := len(hijackedConnections)
	hijackedMu.Unlock()
	require.Zero(t, remaining)
}

func TestWebSocketStreamHandlersExitOnDisconnect(t *testing.T) {
	tests := []struct {
		name    string
		handler http.HandlerFunc
	}{
		{name: "logs", handler: getLogs},
		{name: "traffic", handler: traffic},
		{name: "memory", handler: memory},
		{name: "connections", handler: getConnections},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			disconnect, finished := startWebSocketStream(t, "/"+test.name, test.handler)
			disconnect()
			select {
			case <-finished:
			case <-time.After(2 * time.Second):
				t.Fatalf("%s handler did not return after the websocket client disconnected", test.name)
			}
		})
	}
}
