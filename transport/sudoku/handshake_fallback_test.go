package sudoku

import (
	"bytes"
	"net"
	"strings"
	"testing"
	"time"
)

// scriptConn is a net.Conn backed by an in-memory byte slice.
type scriptConn struct {
	reader *bytes.Reader
}

func (c *scriptConn) Read(p []byte) (int, error) {
	return c.reader.Read(p)
}

func (c *scriptConn) Write(p []byte) (int, error)      { return len(p), nil }
func (c *scriptConn) Close() error                     { return nil }
func (c *scriptConn) LocalAddr() net.Addr              { return &net.TCPAddr{} }
func (c *scriptConn) RemoteAddr() net.Addr             { return &net.TCPAddr{} }
func (c *scriptConn) SetDeadline(time.Time) error      { return nil }
func (c *scriptConn) SetReadDeadline(time.Time) error  { return nil }
func (c *scriptConn) SetWriteDeadline(time.Time) error { return nil }

// TestServerHandshakeLargeRequestKeepsBufferedBytes verifies that a rejected
// >512-byte HTTP request passed through the pre-buffered wrapper is fully
// recoverable from SuspiciousError.Conn.GetBufferedAndRecorded plus the
// remaining bytes of the wrapper.
func TestServerHandshakeLargeRequestKeepsBufferedBytes(t *testing.T) {
	cfg := newTunnelTestTable(t, "fallback-unit-key")
	cfg.HTTPMaskMode = "auto"

	request := []byte("GET / HTTP/1.1\r\nHost: example.com\r\nCookie: " + strings.Repeat("a", 700) + "\r\n\r\n")
	outer := &preBufferedConn{Conn: &scriptConn{reader: bytes.NewReader(nil)}, buf: append([]byte(nil), request...)}

	_, _, err := ServerHandshake(outer, cfg)
	if err == nil {
		t.Fatal("expected handshake failure for plain HTTP request")
	}
	susp, ok := err.(*SuspiciousError)
	if !ok || susp == nil || susp.Conn == nil {
		t.Fatalf("expected SuspiciousError with conn, got %T: %v", err, err)
	}
	recorder, ok := susp.Conn.(interface{ GetBufferedAndRecorded() []byte })
	if !ok {
		t.Fatalf("SuspiciousError.Conn does not expose buffered bytes: %T", susp.Conn)
	}
	got := append([]byte(nil), recorder.GetBufferedAndRecorded()...)
	got = append(got, outer.buf...)
	if !bytes.Equal(got, request) {
		t.Fatalf("recovered %d bytes, want %d", len(got), len(request))
	}
}

// TestLegacyRejectedPostIncludesUnreadPreBufferedTail verifies that bytes
// already drained from the bufio.Reader into the internal preBufferedConn but
// not yet consumed by the Sudoku deobfuscator are exposed by
// GetBufferedAndRecorded.
func TestLegacyRejectedPostIncludesUnreadPreBufferedTail(t *testing.T) {
	cfg := newTunnelTestTable(t, "fallback-legacy-key")
	cfg.HTTPMaskMode = "legacy"

	body := strings.Repeat("z", 3000)
	request := []byte("POST /api/v1/upload HTTP/1.1\r\nHost: example.com\r\nContent-Length: 3000\r\n\r\n" + body)
	raw := &scriptConn{reader: bytes.NewReader(request)}

	_, _, err := ServerHandshake(raw, cfg)
	if err == nil {
		t.Fatal("expected handshake failure for plain HTTP POST")
	}
	susp, ok := err.(*SuspiciousError)
	if !ok || susp == nil || susp.Conn == nil {
		t.Fatalf("expected SuspiciousError with conn, got %T: %v", err, err)
	}
	recorder, ok := susp.Conn.(interface{ GetBufferedAndRecorded() []byte })
	if !ok {
		t.Fatalf("SuspiciousError.Conn does not expose buffered bytes: %T", susp.Conn)
	}
	got := recorder.GetBufferedAndRecorded()
	if !bytes.Equal(got, request) {
		t.Fatalf("recovered %d bytes, want %d", len(got), len(request))
	}
}
