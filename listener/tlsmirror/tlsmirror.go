package tlsmirror

import (
	"context"
	"net"
	"runtime/debug"
	"strings"

	N "github.com/Miku0139oao/aster-core/common/net"
	C "github.com/Miku0139oao/aster-core/constant"
	"github.com/Miku0139oao/aster-core/listener/inner"
	"github.com/Miku0139oao/aster-core/log"
	"github.com/Miku0139oao/aster-core/transport/tlsmirror"
)

type Config struct {
	PrimaryKey                    string
	Dest                          string
	Proxy                         string
	ExplicitNonceCipherSuites     []uint16
	DeferInstanceDerivedWriteTime tlsmirror.TimeSpec
	TransportLayerPadding         tlsmirror.TransportLayerPadding
	ConnectionEnrolment           *tlsmirror.ConnectionEnrolment
	SequenceWatermarkingEnabled   bool
}

func (c Config) Build(tunnel C.Tunnel) *Builder {
	return &Builder{
		config: c,
		tunnel: tunnel,
	}
}

func (b Builder) WrapTunnel(tunnel C.Tunnel) C.Tunnel {
	if b.config.ConnectionEnrolment == nil {
		return tunnel
	}
	key, err := tlsmirror.DecodePrimaryKey(b.config.PrimaryKey)
	if err != nil {
		return tunnel
	}
	controlHost, err := tlsmirror.ServerIdentifierHost(key)
	if err != nil {
		return tunnel
	}
	return &enrollmentTunnel{
		Tunnel:      tunnel,
		primaryKey:  b.config.PrimaryKey,
		controlHost: controlHost,
	}
}

type Builder struct {
	config Config
	tunnel C.Tunnel
}

// clientHelloRule: the server forwards everything to the website while it reads, so
// a peer that does not speak TLS is being relayed from its first bytes on.
var clientHelloRule = N.ClientHelloRule{HeaderEndsWait: N.NotTLSHandshake}

func (b Builder) NewListener(l net.Listener) net.Listener {
	return N.NewHandleContextListener(context.Background(), l, func(ctx context.Context, conn net.Conn) (net.Conn, error) {
		forwardConn, err := inner.HandleTcp(b.tunnel, b.config.Dest, b.config.Proxy)
		if err != nil {
			return nil, err
		}
		hiddenConn, err := tlsmirror.ServeConnReady(ctx, conn, forwardConn, tlsmirror.ServerConfig{
			PrimaryKey:                  b.config.PrimaryKey,
			ExplicitNonceCipherSuites:   b.config.ExplicitNonceCipherSuites,
			DeferInstanceDerivedWrite:   b.config.DeferInstanceDerivedWriteTime,
			TransportLayerPadding:       b.config.TransportLayerPadding,
			ConnectionEnrolment:         b.config.ConnectionEnrolment,
			SequenceWatermarkingEnabled: b.config.SequenceWatermarkingEnabled,
		})
		if err != nil {
			_ = forwardConn.Close()
			return nil, err
		}
		return hiddenConn, nil
	}, func(a any) {
		stack := debug.Stack()
		log.Errorln("tlsmirror server panic: %s\n%s", a, stack)
	}, N.WithClientHelloRule(clientHelloRule))
}

type enrollmentTunnel struct {
	C.Tunnel
	primaryKey  string
	controlHost string
}

func (t *enrollmentTunnel) HandleTCPConn(conn net.Conn, metadata *C.Metadata) {
	if metadata.NetWork == C.TCP && metadata.DstPort == 80 && strings.EqualFold(metadata.Host, t.controlHost) {
		// ServeEnrollmentControlConnection watches ctx. End the context with the
		// control connection, so that nothing waiting on it outlives the call.
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		if err := tlsmirror.ServeEnrollmentControlConnection(ctx, conn, t.primaryKey); err != nil {
			log.Warnln("tlsmirror enrollment control connection failed: %s", err)
			_ = conn.Close()
		}
		return
	}
	t.Tunnel.HandleTCPConn(conn, metadata)
}
