package http

import (
	"bufio"
	"bytes"
	"encoding/base64"
	"io"
	"net"
	stdhttp "net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Miku0139oao/aster-core/adapter/inbound"
	"github.com/Miku0139oao/aster-core/component/auth"
	C "github.com/Miku0139oao/aster-core/constant"
	authStore "github.com/Miku0139oao/aster-core/listener/auth"

	mhttp "github.com/metacubex/http"
	"github.com/stretchr/testify/require"
)

func newAuthTestStore() auth.AuthStore {
	return authStore.NewAuthStore(auth.NewAuthenticator([]auth.AuthUser{
		{User: "alice", Pass: "good"},
		{User: "victim", Pass: "right"},
	}))
}

func basicProxyAuthHeader(user, pass string) string {
	return "Basic " + base64.StdEncoding.EncodeToString([]byte(user+":"+pass))
}

// authRecordingTunnel records the metadata of every upstream connection. It
// answers plain HTTP requests with a small keep-alive response and returns
// immediately for hijacked CONNECT connections.
type authRecordingTunnel struct {
	mu       sync.Mutex
	metadata []*C.Metadata
}

func (t *authRecordingTunnel) record(metadata *C.Metadata) {
	t.mu.Lock()
	t.metadata = append(t.metadata, metadata)
	t.mu.Unlock()
}

func (t *authRecordingTunnel) snapshot() []*C.Metadata {
	t.mu.Lock()
	defer t.mu.Unlock()
	return append([]*C.Metadata(nil), t.metadata...)
}

func (t *authRecordingTunnel) HandleTCPConn(conn net.Conn, metadata *C.Metadata) {
	t.record(metadata)
	defer conn.Close()
	if metadata.Type != C.HTTP {
		return
	}
	if _, err := stdhttp.ReadRequest(bufio.NewReader(conn)); err != nil {
		return
	}
	_, _ = conn.Write([]byte("HTTP/1.1 200 OK\r\nContent-Length: 2\r\n\r\nok"))
}

func (t *authRecordingTunnel) HandleUDPPacket(C.UDPPacket, *C.Metadata) {}
func (t *authRecordingTunnel) NatTable() C.NatTable                     { return nil }

func newTestProxyConn(input string) (*benchConn, *bytes.Buffer) {
	var output bytes.Buffer
	conn := &benchConn{
		Reader: strings.NewReader(input),
		Writer: &output,
		local:  &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 8080},
		remote: &net.TCPAddr{IP: net.IPv4(192, 0, 2, 1), Port: 12345},
	}
	return conn, &output
}

// startHTTPProxyConn runs HandleConn over a real loopback TCP connection so
// keep-alive requests can be exchanged one at a time without the background
// read seeing an immediate EOF.
func startHTTPProxyConn(t *testing.T, tunnel C.Tunnel, store auth.AuthStore) (net.Conn, *bufio.Reader, <-chan struct{}) {
	t.Helper()
	conn, br, done, _ := startHTTPProxyConnState(t, tunnel, store)
	return conn, br, done
}

// startHTTPProxyConnState also reports, once the handler has returned, the
// error of using the proxy's side of the connection: net.ErrClosed if the
// handler closed it. Unlike waiting for EOF on the client, this does not depend
// on when the kernel tells the peer.
func startHTTPProxyConnState(t *testing.T, tunnel C.Tunnel, store auth.AuthStore) (net.Conn, *bufio.Reader, <-chan struct{}, <-chan error) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = ln.Close() })
	done := make(chan struct{})
	state := make(chan error, 1)
	go func() {
		defer close(done)
		conn, err := ln.Accept()
		if err != nil {
			state <- err
			return
		}
		HandleConn(conn, tunnel, store, inbound.WithInName("http-in"))
		state <- conn.SetDeadline(time.Time{})
	}()
	conn, err := net.Dial("tcp", ln.Addr().String())
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })
	require.NoError(t, conn.SetDeadline(time.Now().Add(5*time.Second)))
	return conn, bufio.NewReader(conn), done, state
}

func writeHTTPProxyRequest(t *testing.T, conn net.Conn, br *bufio.Reader, request string) *stdhttp.Response {
	t.Helper()
	_, err := conn.Write([]byte(request))
	require.NoError(t, err)
	resp, err := stdhttp.ReadResponse(br, nil)
	require.NoError(t, err)
	_, err = io.Copy(io.Discard, resp.Body)
	require.NoError(t, err)
	require.NoError(t, resp.Body.Close())
	return resp
}

func waitHTTPProxyDone(t *testing.T, conn net.Conn, done <-chan struct{}) {
	t.Helper()
	require.NoError(t, conn.Close())
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("proxy connection handler did not exit")
	}
}

func metadataByType(t *testing.T, metadata []*C.Metadata, typ C.Type) *C.Metadata {
	t.Helper()
	for _, m := range metadata {
		if m.Type == typ {
			return m
		}
	}
	t.Fatalf("no metadata with type %v found", typ)
	return nil
}

func TestAuthenticateFailedVerifyReturnsNoUser(t *testing.T) {
	authenticator := auth.NewAuthenticator([]auth.AuthUser{
		{User: "alice", Pass: "good"},
		{User: "victim", Pass: "right"},
	})
	makeRequest := func(authorization string) *mhttp.Request {
		req := &mhttp.Request{
			Header:     mhttp.Header{},
			RemoteAddr: "192.0.2.1:12345",
			Proto:      "HTTP/1.1",
			ProtoMajor: 1,
			ProtoMinor: 1,
		}
		if authorization != "" {
			req.Header.Set("Proxy-Authorization", authorization)
		}
		return req
	}

	resp, user := authenticate(makeRequest(basicProxyAuthHeader("alice", "good")), authenticator)
	require.Nil(t, resp)
	require.Equal(t, "alice", user)

	resp, user = authenticate(makeRequest(basicProxyAuthHeader("victim", "wrong")), authenticator)
	require.NotNil(t, resp)
	require.Equal(t, stdhttp.StatusForbidden, resp.StatusCode)
	require.Empty(t, user, "failed Verify must not return the supplied username")

	resp, user = authenticate(makeRequest(""), authenticator)
	require.NotNil(t, resp)
	require.Equal(t, stdhttp.StatusProxyAuthRequired, resp.StatusCode)
	require.Empty(t, user)

	resp, user = authenticate(makeRequest(""), nil)
	require.Nil(t, resp)
	require.Empty(t, user)
}

func TestHTTPKeepAlivePlainDoesNotPropagateUnverifiedUser(t *testing.T) {
	tunnel := &authRecordingTunnel{}
	conn, br, done := startHTTPProxyConn(t, tunnel, newAuthTestStore())

	resp := writeHTTPProxyRequest(t, conn, br,
		"GET http://a.example/1 HTTP/1.1\r\nHost: a.example\r\nProxy-Connection: keep-alive\r\nProxy-Authorization: "+basicProxyAuthHeader("alice", "good")+"\r\n\r\n")
	require.Equal(t, stdhttp.StatusOK, resp.StatusCode)
	m1 := tunnel.snapshot()
	require.Len(t, m1, 1)
	require.Equal(t, "http-in", m1[0].InName)
	require.Equal(t, "a.example", m1[0].Host)
	require.Equal(t, "alice", m1[0].InUser)

	resp = writeHTTPProxyRequest(t, conn, br,
		"GET http://b.example/2 HTTP/1.1\r\nHost: b.example\r\nProxy-Connection: keep-alive\r\nProxy-Authorization: "+basicProxyAuthHeader("victim", "wrong")+"\r\n\r\n")
	require.Equal(t, stdhttp.StatusOK, resp.StatusCode)
	m2 := tunnel.snapshot()
	require.Len(t, m2, 2)
	require.Equal(t, "b.example", m2[1].Host)
	require.Equal(t, "alice", m2[1].InUser, "failed Verify must not propagate the supplied username")

	resp = writeHTTPProxyRequest(t, conn, br,
		"GET http://c.example/3 HTTP/1.1\r\nHost: c.example\r\nProxy-Connection: keep-alive\r\n\r\n")
	require.Equal(t, stdhttp.StatusOK, resp.StatusCode)
	m3 := tunnel.snapshot()
	require.Len(t, m3, 3)
	require.Equal(t, "c.example", m3[2].Host)
	require.Equal(t, "alice", m3[2].InUser, "anonymous follow-up must not blank the verified user")

	waitHTTPProxyDone(t, conn, done)
}

func TestHTTPKeepAliveConnectDoesNotImpersonate(t *testing.T) {
	tunnel := &authRecordingTunnel{}
	conn, br, done := startHTTPProxyConn(t, tunnel, newAuthTestStore())

	resp := writeHTTPProxyRequest(t, conn, br,
		"GET http://a.example/1 HTTP/1.1\r\nHost: a.example\r\nProxy-Connection: keep-alive\r\nProxy-Authorization: "+basicProxyAuthHeader("alice", "good")+"\r\n\r\n")
	require.Equal(t, stdhttp.StatusOK, resp.StatusCode)
	require.Len(t, tunnel.snapshot(), 1)

	_, err := conn.Write([]byte("CONNECT example.com:443 HTTP/1.1\r\nHost: example.com:443\r\nProxy-Authorization: " + basicProxyAuthHeader("victim", "wrong") + "\r\n\r\n"))
	require.NoError(t, err)
	connectResp, err := stdhttp.ReadResponse(br, &stdhttp.Request{Method: stdhttp.MethodConnect})
	require.NoError(t, err)
	require.Equal(t, stdhttp.StatusOK, connectResp.StatusCode)

	waitHTTPProxyDone(t, conn, done)
	metadata := tunnel.snapshot()
	require.Len(t, metadata, 2)
	plain := metadataByType(t, metadata, C.HTTP)
	require.Equal(t, "alice", plain.InUser)
	hijacked := metadataByType(t, metadata, C.HTTPS)
	require.Equal(t, "alice", hijacked.InUser, "CONNECT with wrong credentials must keep the verified identity")
	require.Equal(t, "example.com", hijacked.Host)
	require.Equal(t, uint16(443), hijacked.DstPort)
}

func TestHTTPFreshConnectionRejectsWrongCredentials(t *testing.T) {
	input := "GET http://a.example/1 HTTP/1.1\r\nHost: a.example\r\nProxy-Authorization: " + basicProxyAuthHeader("victim", "wrong") + "\r\n\r\n"
	conn, output := newTestProxyConn(input)
	tunnel := &authRecordingTunnel{}
	HandleConn(conn, tunnel, newAuthTestStore(), inbound.WithInName("http-in"))

	require.Empty(t, tunnel.snapshot(), "unverified request must not reach the tunnel")
	require.Contains(t, output.String(), "HTTP/1.1 403 Forbidden")
}

func TestHTTPFreshConnectionChallengesAnonymousRequest(t *testing.T) {
	input := "GET http://a.example/1 HTTP/1.1\r\nHost: a.example\r\n\r\n"
	conn, output := newTestProxyConn(input)
	tunnel := &authRecordingTunnel{}
	HandleConn(conn, tunnel, newAuthTestStore(), inbound.WithInName("http-in"))

	require.Empty(t, tunnel.snapshot())
	require.Contains(t, output.String(), "HTTP/1.1 407 Proxy Authentication Required")
}
