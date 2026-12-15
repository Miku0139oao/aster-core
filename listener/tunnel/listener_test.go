package tunnel

import (
	"context"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Miku0139oao/aster-core/common/pool"
	C "github.com/Miku0139oao/aster-core/constant"

	"github.com/stretchr/testify/require"
)

type stubTunnel struct {
	udp chan C.UDPPacket
}

func (*stubTunnel) HandleTCPConn(net.Conn, *C.Metadata) {}
func (t *stubTunnel) HandleUDPPacket(p C.UDPPacket, _ *C.Metadata) {
	if t.udp != nil {
		t.udp <- p
	}
}
func (*stubTunnel) NatTable() C.NatTable { return nil }

type netListenConfig struct{}

func (netListenConfig) Listen(_ context.Context, network, address string) (net.Listener, error) {
	return net.Listen(network, address)
}

func (netListenConfig) ListenPacket(_ context.Context, network, address string) (net.PacketConn, error) {
	return net.ListenPacket(network, address)
}

type fixedListenConfig struct {
	listener   net.Listener
	packetConn net.PacketConn
}

func (c fixedListenConfig) Listen(context.Context, string, string) (net.Listener, error) {
	return c.listener, nil
}

func (c fixedListenConfig) ListenPacket(context.Context, string, string) (net.PacketConn, error) {
	return c.packetConn, nil
}

// stubListener blocks Accept until Close, then keeps returning net.ErrClosed.
// A read/accept loop that ignores the closed flag would spin on Accept and
// grow acceptCalls without bound.
type stubListener struct {
	closed      chan struct{}
	closeOnce   sync.Once
	acceptCalls atomic.Int32
}

func newStubListener() *stubListener { return &stubListener{closed: make(chan struct{})} }

func (l *stubListener) Accept() (net.Conn, error) {
	l.acceptCalls.Add(1)
	<-l.closed
	return nil, net.ErrClosed
}

func (l *stubListener) Close() error {
	l.closeOnce.Do(func() { close(l.closed) })
	return nil
}
func (*stubListener) Addr() net.Addr { return &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 1} }

type stubPacketConn struct {
	closed    chan struct{}
	closeOnce sync.Once
	readCalls atomic.Int32
}

func newStubPacketConn() *stubPacketConn { return &stubPacketConn{closed: make(chan struct{})} }

func (c *stubPacketConn) ReadFrom([]byte) (int, net.Addr, error) {
	c.readCalls.Add(1)
	<-c.closed
	return 0, nil, net.ErrClosed
}
func (c *stubPacketConn) WriteTo(p []byte, _ net.Addr) (int, error) { return len(p), nil }
func (c *stubPacketConn) Close() error {
	c.closeOnce.Do(func() { close(c.closed) })
	return nil
}

func (*stubPacketConn) LocalAddr() net.Addr              { return &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 1} }
func (*stubPacketConn) SetDeadline(time.Time) error      { return nil }
func (*stubPacketConn) SetReadDeadline(time.Time) error  { return nil }
func (*stubPacketConn) SetWriteDeadline(time.Time) error { return nil }

func TestListenerCloseStopsAcceptLoop(t *testing.T) {
	l, err := New("127.0.0.1:0", "example.com:80", "", netListenConfig{}, &stubTunnel{})
	if err != nil {
		t.Skip(err.Error())
	}
	addr := l.Address()
	require.NoError(t, l.Close())

	_, err = net.Dial("tcp", addr)
	require.Error(t, err)
}

func TestListenerCloseRacesWithAccept(t *testing.T) {
	for i := 0; i < 16; i++ {
		l, err := New("127.0.0.1:0", "example.com:80", "", netListenConfig{}, &stubTunnel{})
		if err != nil {
			t.Skip(err.Error())
		}
		done := make(chan struct{})
		go func() {
			defer close(done)
			conn, err := net.Dial("tcp", l.Address())
			if err == nil {
				_ = conn.Close()
			}
		}()
		require.NoError(t, l.Close())
		<-done
	}
}

func TestUDPListenerCloseStopsReadLoop(t *testing.T) {
	l, err := NewUDP("127.0.0.1:0", "example.com:80", "", netListenConfig{}, &stubTunnel{})
	require.NoError(t, err)
	require.NoError(t, l.Close())
}

// TestListenerLoopExitsOnClose asserts the accept loop stops after Close
// instead of retrying on the permanently failing listener.
func TestListenerLoopExitsOnClose(t *testing.T) {
	ln := newStubListener()
	l, err := New("127.0.0.1:0", "example.com:80", "", fixedListenConfig{listener: ln}, &stubTunnel{})
	require.NoError(t, err)

	require.Eventually(t, func() bool { return ln.acceptCalls.Load() == 1 }, time.Second, time.Millisecond)
	require.NoError(t, l.Close())
	require.Never(t, func() bool { return ln.acceptCalls.Load() > 1 }, 100*time.Millisecond, 5*time.Millisecond)
}

// TestPacketConnLoopExitsOnClose is the UDP counterpart of
// TestListenerLoopExitsOnClose; a spinning loop would also pool.Get/pool.Put
// a buffer on every iteration.
func TestPacketConnLoopExitsOnClose(t *testing.T) {
	pc := newStubPacketConn()
	l, err := NewUDP("127.0.0.1:0", "example.com:80", "", fixedListenConfig{packetConn: pc}, &stubTunnel{})
	require.NoError(t, err)

	require.Eventually(t, func() bool { return pc.readCalls.Load() == 1 }, time.Second, time.Millisecond)
	require.NoError(t, l.Close())
	require.Never(t, func() bool { return pc.readCalls.Load() > 1 }, 100*time.Millisecond, 5*time.Millisecond)
}

func tunnelClassCap(n int) int {
	c := 64
	for c < n {
		c <<= 1
	}
	return c
}

// TestUDPListenerRightSizesQueuedDatagrams drives the listener's read loop
// over loopback UDP and pins the buffer class handed to the tunnel: small
// datagrams must be right-sized, larger ones keep the full read slab.
func TestUDPListenerRightSizesQueuedDatagrams(t *testing.T) {
	packets := make(chan C.UDPPacket, 1)
	l, err := NewUDP("127.0.0.1:0", "example.com:80", "", netListenConfig{}, &stubTunnel{udp: packets})
	require.NoError(t, err)
	defer l.Close()

	client, err := net.Dial("udp", l.Address())
	require.NoError(t, err)
	defer client.Close()

	for _, size := range []int{1, 200, 2048, 2049} {
		payload := make([]byte, size)
		for i := range payload {
			payload[i] = byte(i*13 + size)
		}
		_, err := client.Write(payload)
		require.NoError(t, err)

		var pkt C.UDPPacket
		select {
		case pkt = <-packets:
		case <-time.After(2 * time.Second):
			t.Fatalf("size=%d: timed out waiting for UDP packet", size)
		}

		data := pkt.Data()
		require.Len(t, data, size)
		wantCap := pool.UDPBufferSize
		if size <= 2048 {
			wantCap = tunnelClassCap(size)
		}
		require.Equal(t, wantCap, cap(data))
		require.Equal(t, payload, data)

		pkt.Drop()
		reused := pool.Get(wantCap)
		require.Equal(t, wantCap, cap(reused))
		require.NoError(t, pool.Put(reused))
	}
}
