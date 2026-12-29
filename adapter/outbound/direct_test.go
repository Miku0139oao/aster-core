package outbound

import (
	"context"
	"errors"
	"net"
	"net/netip"
	"testing"

	"github.com/Miku0139oao/aster-core/component/resolver"
	C "github.com/Miku0139oao/aster-core/constant"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// directTestPacketConn records whether the socket has been closed.
type directTestPacketConn struct {
	net.PacketConn
	closed bool
}

func (c *directTestPacketConn) Close() error {
	c.closed = true
	return c.PacketConn.Close()
}

// directTestNamedConn reports a local address that carries no port.
type directTestNamedConn struct {
	*directTestPacketConn
}

func (c directTestNamedConn) LocalAddr() net.Addr {
	return &net.UnixAddr{Name: "direct-test", Net: "unixgram"}
}

func listenDirectTestUDP(t *testing.T) *directTestPacketConn {
	t.Helper()
	pc, err := net.ListenPacket("udp4", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = pc.Close() })
	return &directTestPacketConn{PacketConn: pc}
}

func directTestPort(t *testing.T, addr net.Addr) uint16 {
	t.Helper()
	udpAddr, ok := addr.(*net.UDPAddr)
	require.True(t, ok, "unexpected address type %T", addr)
	return udpAddr.AddrPort().Port()
}

func TestListenAvoidingPort(t *testing.T) {
	t.Run("listens again while the conflicting socket is open", func(t *testing.T) {
		conflict := listenDirectTestUDP(t)
		port := directTestPort(t, conflict.LocalAddr())
		calls := 0
		pc, err := listenAvoidingPort(port, func() (net.PacketConn, error) {
			calls++
			if calls == 1 {
				return conflict, nil
			}
			assert.False(t, conflict.closed, "the conflicting socket was closed too early")
			return listenDirectTestUDP(t), nil
		})
		require.NoError(t, err)
		assert.Equal(t, 2, calls)
		assert.True(t, conflict.closed)
		assert.NotEqual(t, port, directTestPort(t, pc.LocalAddr()))
		assert.False(t, pc.(*directTestPacketConn).closed)
	})

	t.Run("listens only one more time", func(t *testing.T) {
		conflict := listenDirectTestUDP(t)
		calls := 0
		_, err := listenAvoidingPort(directTestPort(t, conflict.LocalAddr()), func() (net.PacketConn, error) {
			calls++
			return conflict, nil
		})
		require.NoError(t, err)
		assert.Equal(t, 2, calls)
	})

	t.Run("closes the conflicting socket when listening again fails", func(t *testing.T) {
		conflict := listenDirectTestUDP(t)
		listenErr := errors.New("listen failed")
		calls := 0
		pc, err := listenAvoidingPort(directTestPort(t, conflict.LocalAddr()), func() (net.PacketConn, error) {
			calls++
			if calls == 1 {
				return conflict, nil
			}
			return nil, listenErr
		})
		require.ErrorIs(t, err, listenErr)
		assert.Nil(t, pc)
		assert.Equal(t, 2, calls)
		assert.True(t, conflict.closed)
	})

	t.Run("returns the first listen error", func(t *testing.T) {
		listenErr := errors.New("listen failed")
		calls := 0
		pc, err := listenAvoidingPort(1, func() (net.PacketConn, error) {
			calls++
			return nil, listenErr
		})
		require.ErrorIs(t, err, listenErr)
		assert.Nil(t, pc)
		assert.Equal(t, 1, calls)
	})
}

func TestListenAvoidingPortKeepsSocket(t *testing.T) {
	first := listenDirectTestUDP(t)
	other := listenDirectTestUDP(t)
	tests := []struct {
		name string
		port uint16
		conn net.PacketConn
	}{
		{name: "different port", port: directTestPort(t, other.LocalAddr()), conn: first},
		{name: "source port is unknown", port: 0, conn: first},
		{name: "local address has no port", port: directTestPort(t, first.LocalAddr()), conn: directTestNamedConn{first}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			calls := 0
			pc, err := listenAvoidingPort(tt.port, func() (net.PacketConn, error) {
				calls++
				return tt.conn, nil
			})
			require.NoError(t, err)
			assert.Equal(t, 1, calls)
			assert.Equal(t, tt.conn, pc)
			assert.False(t, first.closed)
		})
	}
}

// TestDirectIPv6LiteralHonorsIPv6Disabled covers the pre-resolved DstIP fast
// path: dialer.DialContextTo skips parseAddr, so Direct must keep applying the
// ipv6-disabled guard to IPv6 literals itself.
func TestDirectIPv6LiteralHonorsIPv6Disabled(t *testing.T) {
	previous := resolver.DisableIPv6()
	resolver.SetDisableIPv6(true)
	defer resolver.SetDisableIPv6(previous)

	// A canceled context keeps the check offline: the buggy fast path fails
	// with context.Canceled instead of the IPv6 version error.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	d := NewDirect()
	_, err := d.DialContext(ctx, &C.Metadata{
		NetWork: C.TCP,
		DstIP:   netip.MustParseAddr("2001:db8::1"),
		DstPort: 443,
	})
	if err == nil {
		t.Fatal("IPv6 literal dial succeeded with IPv6 disabled")
	}
	if !errors.Is(err, resolver.ErrIPVersion) {
		t.Fatalf("error = %v, want resolver.ErrIPVersion", err)
	}
}
