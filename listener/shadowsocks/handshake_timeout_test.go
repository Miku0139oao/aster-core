package shadowsocks

import (
	"io"
	"net"
	"testing"
	"testing/synctest"
	"time"

	C "github.com/Miku0139oao/aster-core/constant"
	"github.com/Miku0139oao/aster-core/listener/sing"
	"github.com/Miku0139oao/aster-core/transport/shadowsocks/core"
	"github.com/Miku0139oao/aster-core/transport/socks5"

	"github.com/stretchr/testify/require"
)

// One AEAD and one stream cipher; they read the request in different steps.
var handshakeTestCiphers = []string{"aes-128-gcm", "aes-128-cfb"}

// echoTunnel sends everything a relayed connection receives back to it.
type echoTunnel struct{}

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

func (echoTunnel) HandleUDPPacket(packet C.UDPPacket, _ *C.Metadata) { packet.Drop() }
func (echoTunnel) NatTable() C.NatTable                              { return nil }

// recordConn keeps what a cipher writes instead of sending it.
type recordConn struct {
	net.Conn
	written []byte
}

func (c *recordConn) Write(p []byte) (int, error) {
	c.written = append(c.written, p...)
	return len(p), nil
}

func newHandshakeTestCipher(t *testing.T, name string) core.Cipher {
	t.Helper()
	cipher, err := core.PickCipher(name, nil, "password")
	require.NoError(t, err)
	return cipher
}

// serveShadowsocks handles one end of an in-memory connection. It returns the
// other end and a channel that is closed when the handler returns.
func serveShadowsocks(t *testing.T, cipher core.Cipher) (net.Conn, <-chan struct{}) {
	t.Helper()
	handler, err := sing.NewListenerHandler(sing.ListenerConfig{Tunnel: echoTunnel{}, Type: C.SHADOWSOCKS})
	require.NoError(t, err)
	listener := &Listener{pickCipher: cipher, handler: handler}

	client, server := net.Pipe()
	done := make(chan struct{})
	go func() {
		defer close(done)
		listener.HandleConn(server, echoTunnel{})
	}()
	t.Cleanup(func() {
		_ = client.Close()
		<-done
	})
	return client, done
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

func TestHandshakeTimeoutClosesIdleConn(t *testing.T) {
	for _, name := range handshakeTestCiphers {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				start := time.Now()
				client, done := serveShadowsocks(t, newHandshakeTestCipher(t, name))
				requireClosedAtTimeout(t, client, done, start)
			})
		})
	}
}

func TestHandshakeTimeoutClosesPartialHandshake(t *testing.T) {
	for _, name := range handshakeTestCiphers {
		cipher := newHandshakeTestCipher(t, name)
		record := &recordConn{}
		_, err := cipher.StreamConn(record).Write(socks5.ParseAddr("192.0.2.1:80"))
		require.NoError(t, err)
		request := record.written

		for _, tc := range []struct {
			name string
			sent []byte
		}{
			{"salt", request[:3]},
			{"target", request[:len(request)-1]},
		} {
			t.Run(name+"/"+tc.name, func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					start := time.Now()
					client, done := serveShadowsocks(t, cipher)
					_, err := client.Write(tc.sent[:2])
					require.NoError(t, err)
					// Progress must not extend the deadline.
					time.Sleep(handshakeTimeout / 2)
					_, err = client.Write(tc.sent[2:])
					require.NoError(t, err)
					requireClosedAtTimeout(t, client, done, start)
				})
			})
		}
	}
}

func TestAuthenticatedConnOutlivesHandshakeTimeout(t *testing.T) {
	for _, name := range handshakeTestCiphers {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				cipher := newHandshakeTestCipher(t, name)
				client, done := serveShadowsocks(t, cipher)
				stream := cipher.StreamConn(client)
				_, err := stream.Write(socks5.ParseAddr("192.0.2.1:80"))
				require.NoError(t, err)

				for _, message := range []string{"first", "second"} {
					time.Sleep(10 * handshakeTimeout)
					select {
					case <-done:
						t.Fatal("connection was closed")
					default:
					}
					require.NoError(t, client.SetDeadline(time.Now().Add(time.Second)))
					_, err = stream.Write([]byte(message))
					require.NoError(t, err)
					reply := make([]byte, len(message))
					_, err = io.ReadFull(stream, reply)
					require.NoError(t, err)
					require.Equal(t, message, string(reply))
					require.NoError(t, client.SetDeadline(time.Time{}))
				}
			})
		})
	}
}
