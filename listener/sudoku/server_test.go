package sudoku

import (
	"bufio"
	"bytes"
	"io"
	"net"
	stdhttp "net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Miku0139oao/aster-core/adapter/inbound"
	N "github.com/Miku0139oao/aster-core/common/net"
	C "github.com/Miku0139oao/aster-core/constant"
	LC "github.com/Miku0139oao/aster-core/listener/config"

	"github.com/stretchr/testify/require"
)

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
