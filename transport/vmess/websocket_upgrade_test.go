package vmess

import (
	"bufio"
	"context"
	"errors"
	"io"
	"net"
	"testing"
	"time"

	"github.com/metacubex/http"
)

const upgradeTestTimeout = 5 * time.Second

// upgradeRecorder is a response writer that cannot be hijacked, like the one of
// an HTTP/2 stream.
type upgradeRecorder struct {
	header  http.Header
	status  int
	written int
}

func newUpgradeRecorder() *upgradeRecorder {
	return &upgradeRecorder{header: http.Header{}}
}

func (r *upgradeRecorder) Header() http.Header { return r.header }

func (r *upgradeRecorder) Write(b []byte) (int, error) {
	r.written += len(b)
	return len(b), nil
}

func (r *upgradeRecorder) WriteHeader(status int) { r.status = status }

func (r *upgradeRecorder) expectUntouched(t *testing.T) {
	t.Helper()
	if len(r.header) != 0 || r.status != 0 || r.written != 0 {
		t.Errorf("response was touched: header %v, status %d, %d body bytes", r.header, r.status, r.written)
	}
}

type hijackRecorder struct {
	*upgradeRecorder
	conn     net.Conn
	hijacked bool
}

func (r *hijackRecorder) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	r.hijacked = true
	return r.conn, bufio.NewReadWriter(bufio.NewReader(r.conn), bufio.NewWriter(r.conn)), nil
}

func newUpgradeTestRequest(t *testing.T, headers map[string]string) *http.Request {
	t.Helper()
	request, err := http.NewRequest(http.MethodGet, "http://example.com/ws", nil)
	if err != nil {
		t.Fatal(err)
	}
	for name, value := range headers {
		request.Header.Set(name, value)
	}
	return request
}

// startUpgradeServer upgrades every request and echoes the first four bytes.
func startUpgradeServer(t *testing.T) string {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	server := &http.Server{
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			conn, err := StreamUpgradedWebsocketConn(w, r)
			if err != nil {
				status := http.StatusInternalServerError
				if errors.Is(err, ErrNotWebSocketUpgrade) {
					status = http.StatusBadRequest
				}
				http.Error(w, http.StatusText(status), status)
				return
			}
			defer func() { _ = conn.Close() }()
			_ = conn.SetDeadline(time.Now().Add(upgradeTestTimeout))
			payload := make([]byte, 4)
			if _, err = io.ReadFull(conn, payload); err == nil {
				_, _ = conn.Write(payload)
			}
		}),
	}
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(func() { _ = server.Close() })
	return listener.Addr().String()
}

func dialUpgradeServer(t *testing.T, address string) net.Conn {
	t.Helper()
	conn, err := net.Dial("tcp", address)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	if err = conn.SetDeadline(time.Now().Add(upgradeTestTimeout)); err != nil {
		t.Fatal(err)
	}
	return conn
}

// sendUpgradeRequest sends a GET with the given header lines and returns the
// response together with the reader that holds whatever follows it.
func sendUpgradeRequest(t *testing.T, conn net.Conn, headerLines string) (*http.Response, *bufio.Reader) {
	t.Helper()
	if _, err := io.WriteString(conn, "GET / HTTP/1.1\r\nHost: example.com\r\n"+headerLines+"\r\n"); err != nil {
		t.Fatal(err)
	}
	reader := bufio.NewReader(conn)
	response, err := http.ReadResponse(reader, nil)
	if err != nil {
		t.Fatal(err)
	}
	return response, reader
}

func expectEcho(t *testing.T, writer io.Writer, reader io.Reader) {
	t.Helper()
	if _, err := io.WriteString(writer, "ping"); err != nil {
		t.Fatal(err)
	}
	payload := make([]byte, 4)
	if _, err := io.ReadFull(reader, payload); err != nil {
		t.Fatal(err)
	}
	if string(payload) != "ping" {
		t.Fatalf("echoed %q, want %q", payload, "ping")
	}
}

func TestWebsocketUpgradeValidation(t *testing.T) {
	t.Run("plain request leaves the response untouched", func(t *testing.T) {
		conn, peer := net.Pipe()
		defer func() { _ = conn.Close() }()
		defer func() { _ = peer.Close() }()
		recorder := &hijackRecorder{upgradeRecorder: newUpgradeRecorder(), conn: conn}

		upgraded, err := StreamUpgradedWebsocketConn(recorder, newUpgradeTestRequest(t, nil))
		if !errors.Is(err, ErrNotWebSocketUpgrade) {
			t.Fatalf("got error %v, want %v", err, ErrNotWebSocketUpgrade)
		}
		if upgraded != nil {
			t.Error("a plain request returned a connection")
		}
		if recorder.hijacked {
			t.Error("a plain request was hijacked")
		}
		recorder.expectUntouched(t)
	})

	t.Run("other upgrade protocol is refused", func(t *testing.T) {
		recorder := newUpgradeRecorder()
		_, err := StreamUpgradedWebsocketConn(recorder, newUpgradeTestRequest(t, map[string]string{
			"Connection": "Upgrade",
			"Upgrade":    "h2c",
		}))
		if !errors.Is(err, ErrNotWebSocketUpgrade) {
			t.Fatalf("got error %v, want %v", err, ErrNotWebSocketUpgrade)
		}
		recorder.expectUntouched(t)
	})

	t.Run("writer without hijack support", func(t *testing.T) {
		recorder := newUpgradeRecorder()
		_, err := StreamUpgradedWebsocketConn(recorder, newUpgradeTestRequest(t, map[string]string{
			"Connection":        "Upgrade",
			"Upgrade":           "websocket",
			"Sec-WebSocket-Key": "dGhlIHNhbXBsZSBub25jZQ==",
		}))
		if err == nil {
			t.Fatal("upgrade succeeded without hijack support")
		}
		if errors.Is(err, ErrNotWebSocketUpgrade) {
			t.Fatal("a valid upgrade request was reported as not being one")
		}
		recorder.expectUntouched(t)
	})

	t.Run("caller can answer a plain request", func(t *testing.T) {
		conn := dialUpgradeServer(t, startUpgradeServer(t))
		response, _ := sendUpgradeRequest(t, conn, "")
		defer func() { _ = response.Body.Close() }()
		if response.StatusCode != http.StatusBadRequest {
			t.Errorf("got status %d, want %d", response.StatusCode, http.StatusBadRequest)
		}
		if upgrade := response.Header.Get("Upgrade"); upgrade != "" {
			t.Errorf("response offers an upgrade to %q", upgrade)
		}
	})

	t.Run("upgrade header ignores case", func(t *testing.T) {
		conn := dialUpgradeServer(t, startUpgradeServer(t))
		response, _ := sendUpgradeRequest(t, conn, "Connection: Upgrade\r\n"+
			"Upgrade: WebSocket\r\n"+
			"Sec-WebSocket-Version: 13\r\n"+
			"Sec-WebSocket-Key: dGhlIHNhbXBsZSBub25jZQ==\r\n")
		if response.StatusCode != http.StatusSwitchingProtocols {
			t.Fatalf("got status %d, want %d", response.StatusCode, http.StatusSwitchingProtocols)
		}
		// The key and the answer are the example of RFC 6455 section 1.3.
		if accept := response.Header.Get("Sec-Websocket-Accept"); accept != "s3pPLMBiTxaQ9kYGzzhZRbK+xOo=" {
			t.Errorf("got accept key %q", accept)
		}
	})

	t.Run("v2ray upgrade ignores case", func(t *testing.T) {
		conn := dialUpgradeServer(t, startUpgradeServer(t))
		response, reader := sendUpgradeRequest(t, conn, "Connection: Upgrade\r\nUpgrade: WebSocket\r\n")
		if response.StatusCode != http.StatusSwitchingProtocols {
			t.Fatalf("got status %d, want %d", response.StatusCode, http.StatusSwitchingProtocols)
		}
		if accept := response.Header.Get("Sec-Websocket-Accept"); accept != "" {
			t.Errorf("got accept key %q for a raw upgrade", accept)
		}
		expectEcho(t, conn, reader)
	})

	for _, test := range []struct {
		name        string
		httpUpgrade bool
	}{
		{name: "websocket client", httpUpgrade: false},
		{name: "v2ray-http-upgrade client", httpUpgrade: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			address := startUpgradeServer(t)
			host, port, err := net.SplitHostPort(address)
			if err != nil {
				t.Fatal(err)
			}
			conn, err := StreamWebsocketConn(context.Background(), dialUpgradeServer(t, address), &WebsocketConfig{
				Host:             host,
				Port:             port,
				Path:             "/",
				Headers:          http.Header{},
				V2rayHttpUpgrade: test.httpUpgrade,
			})
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = conn.Close() }()
			expectEcho(t, conn, conn)
		})
	}
}
