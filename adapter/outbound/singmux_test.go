package outbound

import (
	"context"
	"io"
	"math"
	"net"
	"sync/atomic"
	"testing"

	C "github.com/Miku0139oao/aster-core/constant"

	mux "github.com/metacubex/sing-mux"
	"github.com/metacubex/sing/common/logger"
	M "github.com/metacubex/sing/common/metadata"
	"github.com/metacubex/sing/common/network"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// singMuxTestLogger silences server-side errors that occur when the test
// closes client sessions during cleanup.
type singMuxTestLogger struct{}

var _ logger.ContextLogger = singMuxTestLogger{}

func (singMuxTestLogger) Trace(...any)                         {}
func (singMuxTestLogger) Debug(...any)                         {}
func (singMuxTestLogger) Info(...any)                          {}
func (singMuxTestLogger) Warn(...any)                          {}
func (singMuxTestLogger) Error(...any)                         {}
func (singMuxTestLogger) Fatal(...any)                         {}
func (singMuxTestLogger) Panic(...any)                         {}
func (singMuxTestLogger) TraceContext(context.Context, ...any) {}
func (singMuxTestLogger) DebugContext(context.Context, ...any) {}
func (singMuxTestLogger) InfoContext(context.Context, ...any)  {}
func (singMuxTestLogger) WarnContext(context.Context, ...any)  {}
func (singMuxTestLogger) ErrorContext(context.Context, ...any) {}
func (singMuxTestLogger) FatalContext(context.Context, ...any) {}
func (singMuxTestLogger) PanicContext(context.Context, ...any) {}

func TestNormalizeSingMuxOption(t *testing.T) {
	tests := []struct {
		name   string
		in     SingMuxOption
		expect SingMuxOption
	}{
		{
			name:   "defaults get fallback min-streams and no connection cap",
			in:     SingMuxOption{},
			expect: SingMuxOption{MinStreams: defaultSingMuxMinStreams, MaxConnections: math.MaxInt},
		},
		{
			name:   "min-streams alone is kept",
			in:     SingMuxOption{MinStreams: 4},
			expect: SingMuxOption{MinStreams: 4, MaxConnections: math.MaxInt},
		},
		{
			name:   "max-streams alone is left to sing-mux",
			in:     SingMuxOption{MaxStreams: 4},
			expect: SingMuxOption{MaxStreams: 4},
		},
		{
			name:   "min-streams with max-streams is left to sing-mux",
			in:     SingMuxOption{MinStreams: 2, MaxStreams: 4},
			expect: SingMuxOption{MinStreams: 2, MaxStreams: 4},
		},
		{
			name:   "max-connections is left untouched",
			in:     SingMuxOption{MaxConnections: 2, MinStreams: 3},
			expect: SingMuxOption{MaxConnections: 2, MinStreams: 3},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.expect, normalizeSingMuxOption(tt.in))
		})
	}
}

// singMuxCountingProxy is a ProxyAdapter that always dials the in-process
// sing-mux test server and counts how many underlying connections the mux
// client opens.
type singMuxCountingProxy struct {
	*Base
	dials atomic.Int32
	addr  string
}

func (p *singMuxCountingProxy) DialContext(ctx context.Context, _ *C.Metadata) (C.Conn, error) {
	p.dials.Add(1)
	conn, err := (&net.Dialer{}).DialContext(ctx, "tcp", p.addr)
	if err != nil {
		return nil, err
	}
	return NewConn(conn, p), nil
}

// singMuxHoldHandler keeps every accepted stream open until the client closes
// it, so NumStreams on the client stays stable for the assertions.
type singMuxHoldHandler struct{}

func (singMuxHoldHandler) NewConnection(_ context.Context, conn net.Conn, _ M.Metadata) error {
	_, err := io.Copy(io.Discard, conn)
	return err
}

func (singMuxHoldHandler) NewPacketConnection(_ context.Context, conn network.PacketConn, _ M.Metadata) error {
	return conn.Close()
}

func startSingMuxTestServer(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = ln.Close() })

	service, err := mux.NewService(mux.ServiceOptions{
		NewStreamContext: func(ctx context.Context, _ net.Conn) context.Context { return ctx },
		Handler:          singMuxHoldHandler{},
		Logger:           singMuxTestLogger{},
	})
	require.NoError(t, err)

	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer conn.Close()
				_ = service.NewConnection(context.Background(), conn, M.Metadata{
					Source:      M.SocksaddrFromNet(conn.RemoteAddr()),
					Destination: M.ParseSocksaddrHostPort("example.com", 443),
				})
			}()
		}
	}()
	return ln.Addr().String()
}

type singMuxTestDialer struct {
	t     *testing.T
	out   ProxyAdapter
	proxy *singMuxCountingProxy
	conns []C.Conn
}

func newSingMuxTestDialer(t *testing.T, protocol string, option SingMuxOption) *singMuxTestDialer {
	t.Helper()
	addr := startSingMuxTestServer(t)
	proxy := &singMuxCountingProxy{
		Base: NewBase(BaseOption{Name: "counting", Addr: addr, Type: C.Direct}),
		addr: addr,
	}
	option.Enabled = true
	option.Protocol = protocol
	out, err := NewSingMux(option, proxy)
	require.NoError(t, err)
	d := &singMuxTestDialer{t: t, out: out, proxy: proxy}
	t.Cleanup(func() {
		for _, conn := range d.conns {
			_ = conn.Close()
		}
		_ = out.Close()
	})
	return d
}

func (d *singMuxTestDialer) dial() {
	d.t.Helper()
	conn, err := d.out.DialContext(context.Background(), &C.Metadata{NetWork: C.TCP, Host: "example.com", DstPort: 443})
	require.NoError(d.t, err)
	d.conns = append(d.conns, conn)
}

func (d *singMuxTestDialer) dials() int32 {
	return d.proxy.dials.Load()
}

func TestSingMuxMinStreamsWithoutMaxConnections(t *testing.T) {
	for _, protocol := range []string{"smux", "yamux"} {
		t.Run(protocol, func(t *testing.T) {
			d := newSingMuxTestDialer(t, protocol, SingMuxOption{MinStreams: 2})

			d.dial() // first session
			assert.Equal(t, int32(1), d.dials())
			d.dial() // 1 active stream < min-streams 2: reuse the session
			assert.Equal(t, int32(1), d.dials())
			d.dial() // 2 active streams: open a second session
			assert.Equal(t, int32(2), d.dials())
			d.dial() // second session has 1 active stream: reuse it
			assert.Equal(t, int32(2), d.dials())
		})
	}
}

func TestSingMuxDefaultMinStreamsThreshold(t *testing.T) {
	for _, protocol := range []string{"smux", "yamux"} {
		t.Run(protocol, func(t *testing.T) {
			d := newSingMuxTestDialer(t, protocol, SingMuxOption{})

			for i := 0; i < defaultSingMuxMinStreams; i++ {
				d.dial()
			}
			assert.Equal(t, int32(1), d.dials(), "default threshold should keep %d streams on one session", defaultSingMuxMinStreams)

			d.dial() // exceeds the threshold: open a second session
			assert.Equal(t, int32(2), d.dials())
			d.dial() // second session still has free slots: reuse it
			assert.Equal(t, int32(2), d.dials())
		})
	}
}

func TestSingMuxMaxStreamsAndMaxConnectionsUnchanged(t *testing.T) {
	t.Run("max-streams", func(t *testing.T) {
		d := newSingMuxTestDialer(t, "yamux", SingMuxOption{MaxStreams: 2})

		d.dial()
		assert.Equal(t, int32(1), d.dials())
		d.dial() // 1 < max-streams 2: reuse
		assert.Equal(t, int32(1), d.dials())
		d.dial() // reached max-streams: open a second session
		assert.Equal(t, int32(2), d.dials())
	})
	t.Run("max-connections", func(t *testing.T) {
		d := newSingMuxTestDialer(t, "yamux", SingMuxOption{MaxConnections: 2, MinStreams: 2})

		d.dial()
		assert.Equal(t, int32(1), d.dials())
		d.dial() // 1 < min-streams 2: reuse
		assert.Equal(t, int32(1), d.dials())
		d.dial() // min-streams reached, below max-connections: open a second session
		assert.Equal(t, int32(2), d.dials())
		d.dial() // second session has 1 active stream: reuse it
		assert.Equal(t, int32(2), d.dials())
		d.dial() // both sessions full, max-connections reached: reuse without dialing
		assert.Equal(t, int32(2), d.dials())
	})
}

// closeTrackingProxy records whether the inner adapter was closed.
type closeTrackingProxy struct {
	*Base
	closed atomic.Bool
}

func (p *closeTrackingProxy) Close() error {
	p.closed.Store(true)
	return nil
}

// TestNewSingMuxClosesProxyOnClientError covers the construction error path:
// mux.NewClient rejects unknown protocols after the wrapped adapter already
// exists, and nothing else would ever close it.
func TestNewSingMuxClosesProxyOnClientError(t *testing.T) {
	proxy := &closeTrackingProxy{Base: NewBase(BaseOption{Name: "tracking", Type: C.Direct})}

	out, err := NewSingMux(SingMuxOption{Enabled: true, Protocol: "no-such-protocol"}, proxy)
	if err == nil {
		_ = out.Close()
		t.Fatal("NewSingMux accepted an unknown protocol")
	}
	if !proxy.closed.Load() {
		t.Fatal("wrapped proxy was not closed when mux.NewClient failed")
	}
}
