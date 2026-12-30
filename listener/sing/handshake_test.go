package sing

import (
	"bytes"
	"context"
	"io"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	C "github.com/Miku0139oao/aster-core/constant"

	mux "github.com/metacubex/sing-mux"
	vmess "github.com/metacubex/sing-vmess"
	M "github.com/metacubex/sing/common/metadata"
	"github.com/metacubex/sing/common/network"
	"github.com/metacubex/sing/common/uot"
	"github.com/stretchr/testify/require"
)

const (
	eventFinish = "finish"
	eventRead   = "read"
	eventStream = "stream"
	eventPacket = "packet"
)

var (
	handshakeTestSource      = M.ParseSocksaddr("192.0.2.1:12345")
	handshakeTestDestination = M.ParseSocksaddr("198.51.100.1:443")
)

// handshakeEvents records in which order things happen to a connection.
type handshakeEvents struct {
	mu     sync.Mutex
	events []string
}

func (e *handshakeEvents) add(event string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.events = append(e.events, event)
}

func (e *handshakeEvents) list() []string {
	e.mu.Lock()
	defer e.mu.Unlock()
	return append([]string(nil), e.events...)
}

// eventTunnel records what reaches the tunnel.
type eventTunnel struct {
	events *handshakeEvents
}

func (t eventTunnel) HandleTCPConn(net.Conn, *C.Metadata) { t.events.add(eventStream) }

func (t eventTunnel) HandleUDPPacket(packet C.UDPPacket, _ *C.Metadata) {
	t.events.add(eventPacket)
	packet.Drop()
}

func (t eventTunnel) NatTable() C.NatTable { return nil }

// eventConn records every read of a connection that ends after data.
type eventConn struct {
	net.Conn
	events *handshakeEvents
	data   *bytes.Reader
}

func newEventConn(events *handshakeEvents, data ...byte) *eventConn {
	return &eventConn{events: events, data: bytes.NewReader(data)}
}

func (c *eventConn) Read(p []byte) (int, error) {
	c.events.add(eventRead)
	return c.data.Read(p)
}

func (c *eventConn) Write(p []byte) (int, error)      { return len(p), nil }
func (c *eventConn) Close() error                     { return nil }
func (c *eventConn) LocalAddr() net.Addr              { return handshakeTestDestination.TCPAddr() }
func (c *eventConn) RemoteAddr() net.Addr             { return handshakeTestSource.TCPAddr() }
func (c *eventConn) SetDeadline(time.Time) error      { return nil }
func (c *eventConn) SetReadDeadline(time.Time) error  { return nil }
func (c *eventConn) SetWriteDeadline(time.Time) error { return nil }

func newHandshakeTestHandler(t *testing.T, tunnel C.Tunnel) *ListenerHandler {
	t.Helper()
	handler, err := NewListenerHandler(ListenerConfig{Tunnel: tunnel, Type: C.VLESS})
	require.NoError(t, err)
	return handler
}

func handshakeTestMetadata(destination M.Socksaddr) M.Metadata {
	return M.Metadata{Source: handshakeTestSource, Destination: destination}
}

// newOnePacketConn returns a packet connection that delivers a single packet.
func newOnePacketConn(events *handshakeEvents) network.PacketConn {
	conn := newEventConn(events, 0, 1, 'x') // length prefix and payload
	return uot.NewConn(conn, uot.Request{IsConnect: true, Destination: handshakeTestDestination})
}

func TestHandshakeFinishRunsBeforeRelay(t *testing.T) {
	t.Run("stream", func(t *testing.T) {
		events := &handshakeEvents{}
		handler := newHandshakeTestHandler(t, eventTunnel{events: events})
		ctx := WithHandshakeFinish(context.Background(), func() { events.add(eventFinish) })
		require.NoError(t, handler.NewConnection(ctx, newEventConn(events), handshakeTestMetadata(handshakeTestDestination)))
		require.Equal(t, []string{eventFinish, eventStream}, events.list())
	})

	t.Run("packet", func(t *testing.T) {
		events := &handshakeEvents{}
		handler := newHandshakeTestHandler(t, eventTunnel{events: events})
		ctx := WithHandshakeFinish(context.Background(), func() { events.add(eventFinish) })
		require.NoError(t, handler.NewPacketConnection(ctx, newOnePacketConn(events), handshakeTestMetadata(handshakeTestDestination)))
		got := events.list()
		require.Equal(t, eventFinish, got[0])
		require.Contains(t, got, eventPacket)
	})
}

// TestHandshakeFinishRunsForSpecialDestinations covers protocols that keep
// reading from the connection themselves. The function has to run before the
// first of these reads, not when the client opens its first stream.
func TestHandshakeFinishRunsForSpecialDestinations(t *testing.T) {
	for name, destination := range map[string]M.Socksaddr{
		"sing-mux":   mux.Destination,
		"mux.cool":   vmess.MuxDestination,
		"uot":        {Fqdn: uot.MagicAddress},
		"legacy uot": {Fqdn: uot.LegacyMagicAddress},
	} {
		t.Run(name, func(t *testing.T) {
			events := &handshakeEvents{}
			handler := newHandshakeTestHandler(t, eventTunnel{events: events})
			require.True(t, handler.IsSpecialFqdn(destination.Fqdn))

			finished := 0
			ctx := WithHandshakeFinish(context.Background(), func() {
				finished++
				events.add(eventFinish)
			})
			// The connection ends without a request, so the result does not matter.
			_ = handler.NewConnection(ctx, newEventConn(events), handshakeTestMetadata(destination))

			got := events.list()
			require.Equal(t, eventFinish, got[0])
			require.Contains(t, got, eventRead)
			require.Equal(t, 1, finished)
		})
	}
}

func TestHandshakeFinishRunsOncePerContext(t *testing.T) {
	const connections = 8
	handler := newHandshakeTestHandler(t, dropUDPTunnel{})
	var finished atomic.Int32
	ctx := WithHandshakeFinish(context.Background(), func() { finished.Add(1) })

	// Multiplexed streams share the context and arrive at the same time.
	var wg sync.WaitGroup
	for range connections {
		wg.Add(2)
		go func() {
			defer wg.Done()
			events := &handshakeEvents{}
			_ = handler.NewConnection(ctx, newEventConn(events), handshakeTestMetadata(handshakeTestDestination))
		}()
		go func() {
			defer wg.Done()
			_ = handler.NewPacketConnection(ctx, newOnePacketConn(&handshakeEvents{}), handshakeTestMetadata(handshakeTestDestination))
		}()
	}
	wg.Wait()
	require.Equal(t, int32(1), finished.Load())

	// Another connection has its own context.
	other := WithHandshakeFinish(context.Background(), func() { finished.Add(1) })
	require.NoError(t, handler.NewConnection(other, newEventConn(&handshakeEvents{}), handshakeTestMetadata(handshakeTestDestination)))
	require.Equal(t, int32(2), finished.Load())
}

func TestConnectionsWithoutHandshakeFinish(t *testing.T) {
	events := &handshakeEvents{}
	handler := newHandshakeTestHandler(t, eventTunnel{events: events})
	ctx := context.Background()

	require.NoError(t, handler.NewConnection(ctx, newEventConn(events), handshakeTestMetadata(handshakeTestDestination)))
	require.Equal(t, []string{eventStream}, events.list())
	require.NoError(t, handler.NewPacketConnection(ctx, newOnePacketConn(events), handshakeTestMetadata(handshakeTestDestination)))
	require.Contains(t, events.list(), eventPacket)

	for _, destination := range []M.Socksaddr{mux.Destination, vmess.MuxDestination, {Fqdn: uot.MagicAddress}} {
		err := handler.NewConnection(ctx, newEventConn(events), handshakeTestMetadata(destination))
		require.ErrorIs(t, err, io.EOF)
	}
	require.NoError(t, handler.NewConnection(ctx, newEventConn(events), handshakeTestMetadata(M.Socksaddr{Fqdn: uot.LegacyMagicAddress})))
}
