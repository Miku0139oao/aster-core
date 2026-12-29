package socks

import (
	"io"
	"net"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Miku0139oao/aster-core/adapter/inbound"
	"github.com/Miku0139oao/aster-core/component/auth"
	C "github.com/Miku0139oao/aster-core/constant"
	authStore "github.com/Miku0139oao/aster-core/listener/auth"
	"github.com/Miku0139oao/aster-core/transport/socks4"
	"github.com/Miku0139oao/aster-core/transport/socks5"

	"github.com/stretchr/testify/require"
)

const handshakeTestTarget = "192.0.2.1:80"

// handshakeTestConn gives an in-memory connection the TCP addresses that a
// SOCKS5 reply has to contain.
type handshakeTestConn struct{ net.Conn }

func (handshakeTestConn) LocalAddr() net.Addr {
	return &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 1080}
}

func (handshakeTestConn) RemoteAddr() net.Addr {
	return &net.TCPAddr{IP: net.IPv4(192, 0, 2, 10), Port: 12345}
}

// echoTunnel sends everything a relayed connection receives back to it.
type echoTunnel struct{ stubTunnel }

func (echoTunnel) HandleTCPConn(conn net.Conn, _ *C.Metadata) {
	defer conn.Close()
	buffer := make([]byte, 64)
	for {
		n, err := conn.Read(buffer)
		if err != nil {
			return
		}
		if _, err = conn.Write(buffer[:n]); err != nil {
			return
		}
	}
}

type socksHandler func(net.Conn, C.Tunnel, auth.AuthStore, ...inbound.Addition)

// serveSocks runs handle on one end of an in-memory connection. It returns the
// other end and a channel that is closed when handle returns.
func serveSocks(t *testing.T, handle socksHandler, store auth.AuthStore) (net.Conn, <-chan struct{}) {
	t.Helper()
	client, server := net.Pipe()
	done := make(chan struct{})
	go func() {
		defer close(done)
		handle(handshakeTestConn{server}, echoTunnel{}, store)
	}()
	t.Cleanup(func() {
		_ = client.Close()
		<-done
	})
	return client, done
}

func newPasswordStore() auth.AuthStore {
	return authStore.NewAuthStore(auth.NewAuthenticator([]auth.AuthUser{{User: "user", Pass: "pass"}}))
}

// requireClosedAtTimeout waits for the server to give up on a connection that
// was opened at start.
func requireClosedAtTimeout(t *testing.T, client net.Conn, done <-chan struct{}, start time.Time) {
	t.Helper()
	select {
	case <-done:
	case <-time.After(2 * handshakeTimeout):
		t.Fatal("connection is still open after the handshake timeout")
	}
	require.Equal(t, handshakeTimeout, time.Since(start))
	_, err := client.Read(make([]byte, 1))
	require.ErrorIs(t, err, io.EOF)
}

func requireStillOpen(t *testing.T, done <-chan struct{}) {
	t.Helper()
	select {
	case <-done:
		t.Fatal("connection was closed")
	default:
	}
}

func requireEcho(t *testing.T, client net.Conn, message string) {
	t.Helper()
	require.NoError(t, client.SetDeadline(time.Now().Add(time.Second)))
	_, err := client.Write([]byte(message))
	require.NoError(t, err)
	reply := make([]byte, len(message))
	_, err = io.ReadFull(client, reply)
	require.NoError(t, err)
	require.Equal(t, message, string(reply))
	require.NoError(t, client.SetDeadline(time.Time{}))
}

func TestHandshakeTimeoutClosesIdleConn(t *testing.T) {
	for _, tc := range []struct {
		name   string
		handle socksHandler
	}{
		{"listener", handleSocks},
		{"socks4", HandleSocks4},
		{"socks5", HandleSocks5},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				start := time.Now()
				client, done := serveSocks(t, tc.handle, authStore.Nil)
				requireClosedAtTimeout(t, client, done, start)
			})
		})
	}
}

func TestHandshakeTimeoutClosesPartialHandshake(t *testing.T) {
	type exchange struct{ send, reply []byte }
	for _, tc := range []struct {
		name      string
		handle    socksHandler
		store     auth.AuthStore
		exchanges []exchange
	}{
		{"version byte", handleSocks, authStore.Nil, []exchange{
			{send: []byte{5}},
		}},
		{"method list", handleSocks, authStore.Nil, []exchange{
			{send: []byte{5}},
			{send: []byte{2, 0}},
		}},
		{"password", HandleSocks5, newPasswordStore(), []exchange{
			{send: []byte{5, 1, 2}, reply: []byte{5, 2}},
			{send: []byte{1, 4, 'u', 's'}},
		}},
		{"socks5 target", handleSocks, authStore.Nil, []exchange{
			{send: []byte{5, 1, 0}, reply: []byte{5, 0}},
			{send: []byte{5, 1, 0, 1, 192, 0}},
		}},
		{"socks4 user id", HandleSocks4, authStore.Nil, []exchange{
			{send: []byte{4, 1, 0, 80, 192, 0, 2, 1, 'u'}},
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				start := time.Now()
				client, done := serveSocks(t, tc.handle, tc.store)
				for i, step := range tc.exchanges {
					if i > 0 {
						// Progress must not extend the deadline.
						time.Sleep(handshakeTimeout / 4)
					}
					_, err := client.Write(step.send)
					require.NoError(t, err)
					reply := make([]byte, len(step.reply))
					_, err = io.ReadFull(client, reply)
					require.NoError(t, err)
					require.Equal(t, string(step.reply), string(reply))
				}
				requireClosedAtTimeout(t, client, done, start)
			})
		})
	}
}

func TestAuthenticatedConnOutlivesHandshakeTimeout(t *testing.T) {
	socks4Handshake := func(client net.Conn) error {
		return socks4.ClientHandshake(client, handshakeTestTarget, socks4.CmdConnect, "user")
	}
	socks5Handshake := func(user *socks5.User) func(net.Conn) error {
		return func(client net.Conn) error {
			_, err := socks5.ClientHandshake(client, socks5.ParseAddr(handshakeTestTarget), socks5.CmdConnect, user)
			return err
		}
	}
	for _, tc := range []struct {
		name      string
		handle    socksHandler
		store     auth.AuthStore
		handshake func(net.Conn) error
	}{
		{"listener socks4", handleSocks, authStore.Nil, socks4Handshake},
		{"listener socks5", handleSocks, authStore.Nil, socks5Handshake(nil)},
		{"listener socks5 password", handleSocks, newPasswordStore(), socks5Handshake(&socks5.User{Username: "user", Password: "pass"})},
		{"socks4", HandleSocks4, authStore.Nil, socks4Handshake},
		{"socks5", HandleSocks5, authStore.Nil, socks5Handshake(nil)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				client, done := serveSocks(t, tc.handle, tc.store)
				require.NoError(t, tc.handshake(client))
				for _, message := range []string{"first", "second"} {
					time.Sleep(10 * handshakeTimeout)
					requireStillOpen(t, done)
					requireEcho(t, client, message)
				}
			})
		})
	}
}

func TestUDPAssociateOutlivesHandshakeTimeout(t *testing.T) {
	for _, tc := range []struct {
		name   string
		handle socksHandler
	}{
		{"listener", handleSocks},
		{"socks5", HandleSocks5},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				client, done := serveSocks(t, tc.handle, authStore.Nil)
				_, err := socks5.ClientHandshake(client, socks5.ParseAddr("0.0.0.0:0"), socks5.CmdUDPAssociate, nil)
				require.NoError(t, err)

				time.Sleep(10 * handshakeTimeout)
				requireStillOpen(t, done)

				// The association ends together with the control connection.
				require.NoError(t, client.Close())
				select {
				case <-done:
				case <-time.After(time.Second):
					t.Fatal("association outlived its control connection")
				}
			})
		})
	}
}
