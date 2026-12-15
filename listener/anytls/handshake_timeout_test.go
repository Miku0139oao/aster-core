package anytls

import (
	"crypto/sha256"
	"errors"
	"net"
	"os"
	"testing"
	"time"

	"github.com/Miku0139oao/aster-core/adapter/inbound"
	C "github.com/Miku0139oao/aster-core/constant"
	LC "github.com/Miku0139oao/aster-core/listener/config"

	"github.com/stretchr/testify/require"
)

type stubTunnel struct{}

func (stubTunnel) HandleTCPConn(net.Conn, *C.Metadata)      {}
func (stubTunnel) HandleUDPPacket(C.UDPPacket, *C.Metadata) {}
func (stubTunnel) NatTable() C.NatTable                     { return nil }

func TestHandleConnClosesIdlePendingConnectionOnHandshakeTimeout(t *testing.T) {
	previous := anyTLSHandshakeTimeout
	anyTLSHandshakeTimeout = 100 * time.Millisecond
	t.Cleanup(func() { anyTLSHandshakeTimeout = previous })

	listener := &Listener{}
	listener.users.Store(&userSnapshot{byPasswordHash: map[[32]byte]string{}})
	serverConn, clientConn := net.Pipe()
	defer clientConn.Close()

	done := make(chan struct{})
	go func() {
		listener.HandleConn(serverConn, nil)
		close(done)
	}()

	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("HandleConn stayed blocked on an idle unauthenticated connection")
	}

	result := make(chan error, 1)
	go func() {
		_, err := clientConn.Read(make([]byte, 1))
		result <- err
	}()
	select {
	case err := <-result:
		require.Error(t, err)
	case <-time.After(time.Second):
		t.Fatal("server did not close the timed-out connection")
	}

	listener.pending.Range(func(key, _ any) bool {
		t.Fatalf("pending connection was not cleaned up: %v", key)
		return false
	})
}

func TestListenerClosesIdleClientAfterHandshakeTimeout(t *testing.T) {
	previous := anyTLSHandshakeTimeout
	anyTLSHandshakeTimeout = 150 * time.Millisecond
	t.Cleanup(func() { anyTLSHandshakeTimeout = previous })

	listener, err := New(LC.AnyTLSServer{
		Listen:        "127.0.0.1:0",
		Users:         map[string]string{"alice": "secret"},
		AllowInsecure: true,
	}, inbound.NewListenConfig(), stubTunnel{})
	require.NoError(t, err)
	t.Cleanup(func() { _ = listener.Close() })

	addr := listener.AddrList()[0].String()

	idle, err := net.Dial("tcp", addr)
	require.NoError(t, err)
	defer idle.Close()
	require.NoError(t, idle.SetReadDeadline(time.Now().Add(3*time.Second)))
	_, err = idle.Read(make([]byte, 1))
	require.Error(t, err)
	require.False(t, errors.Is(err, os.ErrDeadlineExceeded), "idle connection was not closed by the handshake timeout: %v", err)

	// An authenticated client completes the preamble; the deadline is cleared
	// so the session stays open past the handshake timeout.
	active, err := net.Dial("tcp", addr)
	require.NoError(t, err)
	defer active.Close()
	hash := sha256.Sum256([]byte("secret"))
	_, err = active.Write(append(hash[:], 0, 0))
	require.NoError(t, err)
	require.NoError(t, active.SetReadDeadline(time.Now().Add(4*anyTLSHandshakeTimeout)))
	_, err = active.Read(make([]byte, 1))
	require.True(t, errors.Is(err, os.ErrDeadlineExceeded), "authenticated session did not stay open: %v", err)
}
