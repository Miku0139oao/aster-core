package outbound

import (
	"context"
	"fmt"
	"net"
	"net/netip"
	"runtime"

	"github.com/Miku0139oao/aster-core/component/dialer"
	"github.com/Miku0139oao/aster-core/component/loopback"
	"github.com/Miku0139oao/aster-core/component/resolver"
	C "github.com/Miku0139oao/aster-core/constant"
)

type Direct struct {
	*Base
	loopBack *loopback.Detector
}

type DirectOption struct {
	BasicOption
	Name string `proxy:"name"`
}

// DialContext implements C.ProxyAdapter
func (d *Direct) DialContext(ctx context.Context, metadata *C.Metadata) (C.Conn, error) {
	if err := d.loopBack.CheckConn(metadata); err != nil {
		return nil, err
	}
	opts := d.DialOptions()
	opts = append(opts, dialer.WithResolver(resolver.DirectHostResolver))
	var c net.Conn
	var err error
	// DialContextTo skips parseAddr, so mirror its ipv6-disabled guard here.
	if metadata.Host == "" && metadata.DstIP.IsValid() && (!resolver.DisableIPv6() || metadata.DstIP.Unmap().Is4()) {
		c, err = dialer.DialContextTo(ctx, "tcp", metadata.DstIP, metadata.DstPort, opts...)
	} else {
		c, err = dialer.DialContext(ctx, "tcp", metadata.RemoteAddress(), opts...)
	}
	if err != nil {
		return nil, err
	}
	return d.loopBack.NewConn(NewConn(c, d)), nil
}

// ListenPacketContext implements C.ProxyAdapter
func (d *Direct) ListenPacketContext(ctx context.Context, metadata *C.Metadata) (C.PacketConn, error) {
	if err := d.loopBack.CheckPacketConn(metadata); err != nil {
		return nil, err
	}
	if err := d.ResolveUDP(ctx, metadata); err != nil {
		return nil, err
	}
	packetDialer := dialer.NewDialer(d.DialOptions()...)
	listen := func() (net.PacketConn, error) {
		return packetDialer.ListenPacket(ctx, "udp", "", metadata.AddrPort())
	}
	if runtime.GOOS == "darwin" || runtime.GOOS == "ios" {
		// These systems can assign an ephemeral port that the client of this
		// session already uses on another address.
		listenAny := listen
		listen = func() (net.PacketConn, error) {
			return listenAvoidingPort(metadata.SrcPort, listenAny)
		}
	}
	pc, err := listen()
	if err != nil {
		return nil, err
	}
	return d.loopBack.NewPacketConn(NewPacketConn(pc, d)), nil
}

// listenAvoidingPort returns a socket from listen whose local port differs from
// port. The socket listens on the wildcard address, so sharing the port of the
// session's client would make it receive the replies written back to that
// client. A conflicting socket stays open until listen has run again, which
// keeps the system from assigning the same port twice.
func listenAvoidingPort(port uint16, listen func() (net.PacketConn, error)) (net.PacketConn, error) {
	pc, err := listen()
	if err != nil {
		return nil, err
	}
	addr, ok := pc.LocalAddr().(interface{ AddrPort() netip.AddrPort })
	if !ok || addr.AddrPort().Port() != port {
		return pc, nil
	}
	defer pc.Close()
	return listen()
}

func (d *Direct) ResolveUDP(ctx context.Context, metadata *C.Metadata) error {
	if (!metadata.Resolved() || resolver.DirectHostResolver != resolver.DefaultResolver) && metadata.Host != "" {
		ip, err := resolveIPWithResolver(ctx, metadata.Host, d.prefer, resolver.DirectHostResolver)
		if err != nil {
			return fmt.Errorf("can't resolve ip: %w", err)
		}
		metadata.DstIP = ip
	}
	return nil
}

func (d *Direct) IsL3Protocol(metadata *C.Metadata) bool {
	return true // tell DNSDialer don't send domain to DialContext, avoid lookback to DefaultResolver
}

func NewDirectWithOption(option DirectOption) *Direct {
	return &Direct{
		Base: NewBase(BaseOption{
			Name:         option.Name,
			Type:         C.Direct,
			ProviderName: option.ProviderName,
			UDP:          true,
			TFO:          option.TFO,
			MPTCP:        option.MPTCP,
			Interface:    option.Interface,
			RoutingMark:  option.RoutingMark,
			Prefer:       option.IPVersion,
		}),
		loopBack: loopback.NewDetector(),
	}
}

func NewDirect() *Direct {
	return &Direct{
		Base: NewBase(BaseOption{
			Name:   "DIRECT",
			Type:   C.Direct,
			UDP:    true,
			Prefer: C.DualStack,
		}),
		loopBack: loopback.NewDetector(),
	}
}

func NewCompatible() *Direct {
	return &Direct{
		Base: NewBase(BaseOption{
			Name:   "COMPATIBLE",
			Type:   C.Compatible,
			UDP:    true,
			Prefer: C.DualStack,
		}),
		loopBack: loopback.NewDetector(),
	}
}
