package sing_shadowsocks

import (
	"encoding/base64"
	"io"
	"net"
	"testing"
	"testing/synctest"
	"time"

	C "github.com/Miku0139oao/aster-core/constant"
	"github.com/Miku0139oao/aster-core/listener/sing"

	shadowsocks "github.com/metacubex/sing-shadowsocks"
	"github.com/metacubex/sing-shadowsocks/shadowaead"
	"github.com/metacubex/sing-shadowsocks/shadowaead_2022"
	M "github.com/metacubex/sing/common/metadata"
	"github.com/stretchr/testify/require"
)

const (
	handshakeTestAEAD = "aes-128-gcm"
	handshakeTest2022 = "2022-blake3-aes-128-gcm"
)

var (
	handshakeTestMethods  = []string{shadowsocks.MethodNone, handshakeTestAEAD, handshakeTest2022}
	handshakeTestPassword = base64.StdEncoding.EncodeToString([]byte("0123456789abcdef"))
	handshakeTestTarget   = M.ParseSocksaddr("192.0.2.1:80")
)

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

// recordConn keeps what a client writes instead of sending it.
type recordConn struct {
	net.Conn
	written []byte
}

func (c *recordConn) Write(p []byte) (int, error) {
	c.written = append(c.written, p...)
	return len(p), nil
}

func newHandshakeTestService(t *testing.T, method string) service {
	t.Helper()
	handler, err := sing.NewListenerHandler(sing.ListenerConfig{Tunnel: echoTunnel{}, Type: C.SHADOWSOCKS})
	require.NoError(t, err)
	switch method {
	case shadowsocks.MethodNone:
		return shadowsocks.NewNoneService(60, handler)
	case handshakeTestAEAD:
		svc, err := shadowaead.NewService(method, nil, handshakeTestPassword, 60, handler)
		require.NoError(t, err)
		return svc
	default:
		svc, err := shadowaead_2022.NewServiceWithPassword(method, handshakeTestPassword, 60, handler, time.Now)
		require.NoError(t, err)
		return svc
	}
}

func newHandshakeTestClient(t *testing.T, method string) shadowsocks.Method {
	t.Helper()
	switch method {
	case shadowsocks.MethodNone:
		return shadowsocks.NewNone()
	case handshakeTestAEAD:
		client, err := shadowaead.New(method, nil, handshakeTestPassword)
		require.NoError(t, err)
		return client
	default:
		client, err := shadowaead_2022.NewWithPassword(method, handshakeTestPassword, time.Now)
		require.NoError(t, err)
		return client
	}
}

// serveShadowsocks handles one end of an in-memory connection. It returns the
// other end and a channel that is closed when the handler returns.
func serveShadowsocks(t *testing.T, method string) (net.Conn, <-chan struct{}) {
	t.Helper()
	listener := &Listener{service: newHandshakeTestService(t, method)}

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
	for _, method := range handshakeTestMethods {
		t.Run(method, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				start := time.Now()
				client, done := serveShadowsocks(t, method)
				requireClosedAtTimeout(t, client, done, start)
			})
		})
	}
}

func TestHandshakeTimeoutClosesPartialHandshake(t *testing.T) {
	for _, method := range handshakeTestMethods {
		t.Run(method, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				record := &recordConn{}
				_, err := newHandshakeTestClient(t, method).DialConn(record, handshakeTestTarget)
				require.NoError(t, err)

				start := time.Now()
				client, done := serveShadowsocks(t, method)
				// Everything but the last byte of the request.
				_, err = client.Write(record.written[:len(record.written)-1])
				require.NoError(t, err)
				requireClosedAtTimeout(t, client, done, start)
			})
		})
	}
}

func TestAuthenticatedConnOutlivesHandshakeTimeout(t *testing.T) {
	for _, method := range handshakeTestMethods {
		t.Run(method, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				client, done := serveShadowsocks(t, method)
				stream, err := newHandshakeTestClient(t, method).DialConn(client, handshakeTestTarget)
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
