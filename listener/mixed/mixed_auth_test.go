package mixed

import (
	"bufio"
	"encoding/base64"
	"io"
	"net"
	stdhttp "net/http"
	"testing"
	"time"

	"github.com/Miku0139oao/aster-core/adapter/inbound"
	"github.com/Miku0139oao/aster-core/component/auth"
	C "github.com/Miku0139oao/aster-core/constant"
	authStore "github.com/Miku0139oao/aster-core/listener/auth"
	LC "github.com/Miku0139oao/aster-core/listener/config"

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

type mixedAuthTunnel struct {
	conns chan *C.Metadata
}

func newMixedAuthTunnel() *mixedAuthTunnel {
	return &mixedAuthTunnel{conns: make(chan *C.Metadata, 16)}
}

func (t *mixedAuthTunnel) HandleTCPConn(conn net.Conn, metadata *C.Metadata) {
	t.conns <- metadata
	if metadata.Type != C.HTTP {
		return
	}
	defer conn.Close()
	if _, err := stdhttp.ReadRequest(bufio.NewReader(conn)); err != nil {
		return
	}
	_, _ = conn.Write([]byte("HTTP/1.1 200 OK\r\nContent-Length: 2\r\n\r\nok"))
}

func (t *mixedAuthTunnel) HandleUDPPacket(C.UDPPacket, *C.Metadata) {}
func (t *mixedAuthTunnel) NatTable() C.NatTable                     { return nil }

func (m *mixedAuthTunnel) nextMetadata(t *testing.T) *C.Metadata {
	t.Helper()
	select {
	case metadata := <-m.conns:
		return metadata
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for tunnel metadata")
		return nil
	}
}

func newMixedAuthListener(t *testing.T, tunnel *mixedAuthTunnel) *Listener {
	t.Helper()
	l, err := NewWithConfig(LC.AuthServer{
		Enable:    true,
		Listen:    "127.0.0.1:0",
		AuthStore: newAuthTestStore(),
	}, inbound.NewListenConfig(), tunnel, inbound.WithInName("mixed-in"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = l.Close() })
	return l
}

func dialMixedProxy(t *testing.T, l *Listener) (net.Conn, *bufio.Reader) {
	t.Helper()
	conn, err := net.Dial("tcp", l.Address())
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })
	require.NoError(t, conn.SetDeadline(time.Now().Add(5*time.Second)))
	return conn, bufio.NewReader(conn)
}

func writePlainRequest(t *testing.T, conn net.Conn, br *bufio.Reader, request string) *stdhttp.Response {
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

func TestMixedKeepAlivePlainDoesNotPropagateUnverifiedUser(t *testing.T) {
	tunnel := newMixedAuthTunnel()
	l := newMixedAuthListener(t, tunnel)
	conn, br := dialMixedProxy(t, l)

	resp := writePlainRequest(t, conn, br,
		"GET http://a.example/1 HTTP/1.1\r\nHost: a.example\r\nProxy-Connection: keep-alive\r\nProxy-Authorization: "+basicProxyAuthHeader("alice", "good")+"\r\n\r\n")
	require.Equal(t, stdhttp.StatusOK, resp.StatusCode)
	first := tunnel.nextMetadata(t)
	require.Equal(t, "mixed-in", first.InName)
	require.Equal(t, "alice", first.InUser)

	resp = writePlainRequest(t, conn, br,
		"GET http://b.example/2 HTTP/1.1\r\nHost: b.example\r\nProxy-Connection: keep-alive\r\nProxy-Authorization: "+basicProxyAuthHeader("victim", "wrong")+"\r\n\r\n")
	require.Equal(t, stdhttp.StatusOK, resp.StatusCode)
	second := tunnel.nextMetadata(t)
	require.Equal(t, "mixed-in", second.InName)
	require.Equal(t, "alice", second.InUser, "failed Verify must not propagate the supplied username")

	resp = writePlainRequest(t, conn, br,
		"GET http://c.example/3 HTTP/1.1\r\nHost: c.example\r\nProxy-Connection: keep-alive\r\n\r\n")
	require.Equal(t, stdhttp.StatusOK, resp.StatusCode)
	third := tunnel.nextMetadata(t)
	require.Equal(t, "mixed-in", third.InName)
	require.Equal(t, "alice", third.InUser, "anonymous follow-up must not blank the verified user")
}

func TestMixedKeepAliveConnectDoesNotImpersonate(t *testing.T) {
	tunnel := newMixedAuthTunnel()
	l := newMixedAuthListener(t, tunnel)
	conn, br := dialMixedProxy(t, l)

	resp := writePlainRequest(t, conn, br,
		"GET http://a.example/1 HTTP/1.1\r\nHost: a.example\r\nProxy-Connection: keep-alive\r\nProxy-Authorization: "+basicProxyAuthHeader("alice", "good")+"\r\n\r\n")
	require.Equal(t, stdhttp.StatusOK, resp.StatusCode)
	first := tunnel.nextMetadata(t)
	require.Equal(t, "alice", first.InUser)

	_, err := conn.Write([]byte("CONNECT example.com:443 HTTP/1.1\r\nHost: example.com:443\r\nProxy-Authorization: " + basicProxyAuthHeader("victim", "wrong") + "\r\n\r\n"))
	require.NoError(t, err)
	connectResp, err := stdhttp.ReadResponse(br, &stdhttp.Request{Method: stdhttp.MethodConnect})
	require.NoError(t, err)
	require.Equal(t, stdhttp.StatusOK, connectResp.StatusCode)

	hijacked := tunnel.nextMetadata(t)
	require.Equal(t, C.HTTPS, hijacked.Type)
	require.Equal(t, "alice", hijacked.InUser, "CONNECT with wrong credentials must keep the verified identity")
	require.Equal(t, "example.com", hijacked.Host)
	require.Equal(t, uint16(443), hijacked.DstPort)
}
