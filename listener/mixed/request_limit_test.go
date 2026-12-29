package mixed

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
	"net"
	stdhttp "net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Miku0139oao/aster-core/adapter/inbound"
	"github.com/Miku0139oao/aster-core/component/auth"
	C "github.com/Miku0139oao/aster-core/constant"
	authStore "github.com/Miku0139oao/aster-core/listener/auth"

	"github.com/stretchr/testify/require"
)

// requestHeaderLimit is the documented limit of the HTTP side.
const requestHeaderLimit = 1 << 20

// measuringTunnel consumes what it receives and reports the number of bytes:
// as the response body for plain requests, and as text after the client has
// finished sending for everything else.
type measuringTunnel struct{}

func (measuringTunnel) HandleTCPConn(conn net.Conn, metadata *C.Metadata) {
	defer conn.Close()
	if metadata.Type != C.HTTP {
		n, err := io.Copy(io.Discard, conn)
		if err != nil {
			return
		}
		_, _ = io.WriteString(conn, strconv.FormatInt(n, 10))
		return
	}

	br := bufio.NewReader(conn)
	for {
		request, err := stdhttp.ReadRequest(br)
		if err != nil {
			return
		}
		n, err := io.Copy(io.Discard, request.Body)
		if err != nil {
			return
		}
		body := strconv.FormatInt(n, 10)
		if _, err = fmt.Fprintf(conn, "HTTP/1.1 200 OK\r\nContent-Length: %d\r\n\r\n%s", len(body), body); err != nil {
			return
		}
	}
}

func (measuringTunnel) HandleUDPPacket(C.UDPPacket, *C.Metadata) {}
func (measuringTunnel) NatTable() C.NatTable                     { return nil }

// startMixedConn runs handleConn over a real loopback connection.
func startMixedConn(t *testing.T, tunnel C.Tunnel, store auth.AuthStore) (net.Conn, *bufio.Reader, <-chan struct{}) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = ln.Close() })
	done := make(chan struct{})
	go func() {
		defer close(done)
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		handleConn(conn, tunnel, store, inbound.WithInName("mixed-in"))
	}()
	conn, err := net.Dial("tcp", ln.Addr().String())
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })
	require.NoError(t, conn.SetDeadline(time.Now().Add(30*time.Second)))
	return conn, bufio.NewReader(conn), done
}

func waitMixedDone(t *testing.T, done <-chan struct{}) {
	t.Helper()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("connection handler did not exit")
	}
}

// requireMixedConnEnded reads until the proxy ends the connection and returns
// what it sent. EOF and a reset both count as the end; a client timeout does not.
func requireMixedConnEnded(t *testing.T, br *bufio.Reader, done <-chan struct{}) string {
	t.Helper()
	reply, err := io.ReadAll(br)
	var netErr net.Error
	require.False(t, errors.As(err, &netErr) && netErr.Timeout(), "the proxy left the connection open")
	waitMixedDone(t, done)
	return string(reply)
}

func TestMixedRequestHeaderLimit(t *testing.T) {
	const start = "GET http://a.example/ HTTP/1.1\r\nHost: a.example\r\nProxy-Connection: keep-alive\r\n"
	line := "X-Fill: " + strings.Repeat("a", 100) + "\r\n"
	singleLine := start + "X-Fill: " + strings.Repeat("a", 2*requestHeaderLimit) + "\r\n\r\n"
	manyLines := start + strings.Repeat(line, 2*requestHeaderLimit/len(line)+1) + "\r\n"

	for _, tc := range []struct {
		name  string
		input string
		store auth.AuthStore
	}{
		{name: "single line", input: singleLine, store: authStore.Nil},
		{name: "many lines", input: manyLines, store: authStore.Nil},
		{name: "single line without credentials", input: singleLine, store: newAuthTestStore()},
		{name: "many lines without credentials", input: manyLines, store: newAuthTestStore()},
	} {
		t.Run(tc.name, func(t *testing.T) {
			input := strings.NewReader(tc.input)
			var output bytes.Buffer
			conn := &benchConn{
				Reader: input,
				Writer: &output,
				local:  &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 7890},
				remote: &net.TCPAddr{IP: net.IPv4(192, 0, 2, 1), Port: 12345},
			}
			tunnel := newMixedAuthTunnel()
			handleConn(conn, tunnel, tc.store, inbound.WithInName("mixed-in"))

			require.Empty(t, tunnel.conns, "the request must not reach the tunnel")
			require.LessOrEqual(t, len(tc.input)-input.Len(), requestHeaderLimit+1, "the proxy kept reading after the limit")
			if reply := output.String(); reply != "" {
				require.True(t, strings.HasPrefix(reply, "HTTP/1.1 431 "), "reply: %q", reply)
			}
		})
	}

	t.Run("closes the connection", func(t *testing.T) {
		conn, br, done := startMixedConn(t, measuringTunnel{}, authStore.Nil)
		// The proxy closes before everything is sent, so this write may fail.
		_, _ = io.WriteString(conn, singleLine)
		if reply := requireMixedConnEnded(t, br, done); reply != "" {
			require.Contains(t, reply, " 431 ")
		}
	})

	t.Run("applies to each request separately", func(t *testing.T) {
		const requests = 200
		conn, br, done := startMixedConn(t, measuringTunnel{}, authStore.Nil)
		// All requests together are well over the limit for a single one.
		request := start + "X-Fill: " + strings.Repeat("a", 2*requestHeaderLimit/requests) + "\r\n\r\n"
		for i := 0; i < requests; i++ {
			resp := writePlainRequest(t, conn, br, request)
			require.Equal(t, stdhttp.StatusOK, resp.StatusCode, "request %d", i)
		}
		require.NoError(t, conn.Close())
		waitMixedDone(t, done)
	})

	t.Run("does not count tunneled data", func(t *testing.T) {
		const size = 10 * requestHeaderLimit
		conn, br, done := startMixedConn(t, measuringTunnel{}, authStore.Nil)
		_, err := io.WriteString(conn, "CONNECT example.com:443 HTTP/1.1\r\nHost: example.com:443\r\n\r\n")
		require.NoError(t, err)
		resp, err := stdhttp.ReadResponse(br, &stdhttp.Request{Method: stdhttp.MethodConnect})
		require.NoError(t, err)
		require.Equal(t, stdhttp.StatusOK, resp.StatusCode)

		_, err = conn.Write(make([]byte, size))
		require.NoError(t, err)
		require.NoError(t, conn.(*net.TCPConn).CloseWrite())
		require.Equal(t, strconv.Itoa(size), requireMixedConnEnded(t, br, done))
	})
}
