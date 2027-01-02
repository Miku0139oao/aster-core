package http

import (
	"bufio"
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

const plainKeepAliveRequest = "GET http://a.example/ HTTP/1.1\r\nHost: a.example\r\nProxy-Connection: keep-alive\r\n\r\n"

// measuringTunnel consumes what it receives and reports the number of bytes:
// as the response body for plain requests, and as text after the client has
// finished sending for CONNECT.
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

// oversizedRequest returns a complete request with 2 MiB of headers, either in
// a single line or spread over many lines.
func oversizedRequest(multiline bool) string {
	const size = 2 * maxRequestHeaderBytes
	const start = "GET http://a.example/ HTTP/1.1\r\nHost: a.example\r\n"
	if !multiline {
		return start + "X-Fill: " + strings.Repeat("a", size) + "\r\n\r\n"
	}
	line := "X-Fill: " + strings.Repeat("a", 100) + "\r\n"
	return start + strings.Repeat(line, size/len(line)+1) + "\r\n"
}

// connectRequestOfSize returns a CONNECT request that is exactly size bytes long.
func connectRequestOfSize(size int) string {
	const start = "CONNECT example.com:443 HTTP/1.1\r\nHost: example.com:443\r\nX-Fill: "
	const end = "\r\n\r\n"
	return start + strings.Repeat("a", size-len(start)-len(end)) + end
}

// requireConnEnded reads until the proxy ends the connection and returns what
// it sent. EOF and a reset both count as the end; a client timeout does not.
func requireConnEnded(t *testing.T, br *bufio.Reader, done <-chan struct{}) string {
	t.Helper()
	reply, err := io.ReadAll(br)
	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
		proxyExited := false
		select {
		case <-done:
			proxyExited = true
		default:
		}
		t.Fatalf("the proxy left the connection open (proxyExited=%v, replyLen=%d, reply=%q)", proxyExited, len(reply), string(reply))
	}
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("proxy connection handler did not exit")
	}
	return string(reply)
}

func TestRequestHeaderLimit(t *testing.T) {
	for _, tc := range []struct {
		name      string
		multiline bool
		store     auth.AuthStore
	}{
		{name: "single line", store: authStore.Nil},
		{name: "many lines", multiline: true, store: authStore.Nil},
		{name: "single line without credentials", store: newAuthTestStore()},
		{name: "many lines without credentials", multiline: true, store: newAuthTestStore()},
	} {
		t.Run(tc.name, func(t *testing.T) {
			input := strings.NewReader(oversizedRequest(tc.multiline))
			total := input.Len()
			conn, output := newTestProxyConn("")
			conn.Reader = input
			tunnel := &authRecordingTunnel{}
			HandleConn(conn, tunnel, tc.store, inbound.WithInName("http-in"))

			// When the limit cuts a header name the request is malformed, and the
			// connection ends without a reply.
			if reply := output.String(); reply != "" || !tc.multiline {
				require.True(t, strings.HasPrefix(reply, "HTTP/1.1 431 Request Header Fields Too Large\r\n"), "reply: %q", reply)
			}
			require.Empty(t, tunnel.snapshot(), "the request must not reach the tunnel")
			require.LessOrEqual(t, total-input.Len(), maxRequestHeaderBytes, "the proxy kept reading after the limit")
		})
	}

	t.Run("exactly the limit is accepted", func(t *testing.T) {
		conn, output := newTestProxyConn(connectRequestOfSize(maxRequestHeaderBytes))
		tunnel := &authRecordingTunnel{}
		HandleConn(conn, tunnel, authStore.Nil, inbound.WithInName("http-in"))
		require.Equal(t, string(connectEstablishedHTTP11), output.String())
		require.Len(t, tunnel.snapshot(), 1)
	})

	t.Run("one byte over the limit is rejected", func(t *testing.T) {
		conn, _ := newTestProxyConn(connectRequestOfSize(maxRequestHeaderBytes + 1))
		tunnel := &authRecordingTunnel{}
		HandleConn(conn, tunnel, authStore.Nil, inbound.WithInName("http-in"))
		require.Empty(t, tunnel.snapshot())
	})

	t.Run("closes a kept-alive connection", func(t *testing.T) {
		conn, br, _, state := startHTTPProxyConnState(t, measuringTunnel{}, authStore.Nil)
		resp := writeHTTPProxyRequest(t, conn, br, plainKeepAliveRequest)
		require.Equal(t, stdhttp.StatusOK, resp.StatusCode)

		// Write in the background so a small socket buffer (e.g. macOS loopback)
		// cannot stall the client until the deadline before it reads the reply.
		writeDone := make(chan struct{})
		go func() {
			defer close(writeDone)
			// The proxy closes before everything is sent, so this write may fail.
			_, _ = io.WriteString(conn, oversizedRequest(false))
		}()
		t.Cleanup(func() {
			_ = conn.Close()
			<-writeDone
		})
		select {
		case err := <-state:
			require.ErrorIs(t, err, net.ErrClosed, "the proxy left the connection open")
		case <-time.After(5 * time.Second):
			t.Fatal("proxy connection handler did not exit")
		}

		// The proxy closes with unread data. That may reset the connection and
		// discard the reply, and macOS may deliver the reply but not the end of
		// the connection in time, so a timeout is fine once the reply is here.
		require.NoError(t, conn.SetReadDeadline(time.Now().Add(time.Second)))
		reply, err := io.ReadAll(br)
		var netErr net.Error
		if len(reply) != 0 || errors.As(err, &netErr) && netErr.Timeout() {
			require.Equal(t, string(requestHeaderTooLarge), string(reply))
		}
	})

	t.Run("applies to each request separately", func(t *testing.T) {
		const requests = 1000
		conn, br, done := startHTTPProxyConn(t, measuringTunnel{}, authStore.Nil)
		require.NoError(t, conn.SetDeadline(time.Now().Add(time.Minute)))

		// All requests together are well over the limit for a single one.
		request := strings.TrimSuffix(plainKeepAliveRequest, "\r\n") + "X-Fill: " + strings.Repeat("a", 2*maxRequestHeaderBytes/requests) + "\r\n\r\n"
		for i := 0; i < requests; i++ {
			resp := writeHTTPProxyRequest(t, conn, br, request)
			require.Equal(t, stdhttp.StatusOK, resp.StatusCode, "request %d", i)
		}
		waitHTTPProxyDone(t, conn, done)
	})
}

func TestRequestBodyIsNotLimited(t *testing.T) {
	const size = 10 * maxRequestHeaderBytes
	payload := make([]byte, size)

	t.Run("request body", func(t *testing.T) {
		conn, br, done := startHTTPProxyConn(t, measuringTunnel{}, authStore.Nil)
		require.NoError(t, conn.SetDeadline(time.Now().Add(time.Minute)))

		_, err := fmt.Fprintf(conn, "POST http://a.example/ HTTP/1.1\r\nHost: a.example\r\nProxy-Connection: keep-alive\r\nContent-Length: %d\r\n\r\n", size)
		require.NoError(t, err)
		_, err = conn.Write(payload)
		require.NoError(t, err)
		resp, err := stdhttp.ReadResponse(br, nil)
		require.NoError(t, err)
		require.Equal(t, stdhttp.StatusOK, resp.StatusCode)
		body, err := io.ReadAll(resp.Body)
		require.NoError(t, err)
		require.NoError(t, resp.Body.Close())
		require.Equal(t, strconv.Itoa(size), string(body))

		next := writeHTTPProxyRequest(t, conn, br, plainKeepAliveRequest)
		require.Equal(t, stdhttp.StatusOK, next.StatusCode, "the connection must stay usable after the body")
		waitHTTPProxyDone(t, conn, done)
	})

	t.Run("tunneled data", func(t *testing.T) {
		conn, br, done := startHTTPProxyConn(t, measuringTunnel{}, authStore.Nil)
		require.NoError(t, conn.SetDeadline(time.Now().Add(time.Minute)))

		_, err := io.WriteString(conn, "CONNECT example.com:443 HTTP/1.1\r\nHost: example.com:443\r\n\r\n")
		require.NoError(t, err)
		resp, err := stdhttp.ReadResponse(br, &stdhttp.Request{Method: stdhttp.MethodConnect})
		require.NoError(t, err)
		require.Equal(t, stdhttp.StatusOK, resp.StatusCode)

		_, err = conn.Write(payload)
		require.NoError(t, err)
		require.NoError(t, conn.(*net.TCPConn).CloseWrite())
		require.Equal(t, strconv.Itoa(size), requireConnEnded(t, br, done))
	})
}
