package outbound

import (
	"context"
	"math"

	N "github.com/Miku0139oao/aster-core/common/net"
	"github.com/Miku0139oao/aster-core/common/utils"
	"github.com/Miku0139oao/aster-core/component/proxydialer"
	C "github.com/Miku0139oao/aster-core/constant"
	"github.com/Miku0139oao/aster-core/log"

	mux "github.com/metacubex/sing-mux"
	E "github.com/metacubex/sing/common/exceptions"
	M "github.com/metacubex/sing/common/metadata"
)

const (
	// defaultSingMuxMinStreams mirrors sing-mux's default reuse threshold when
	// neither max-connections nor max-streams is configured.
	defaultSingMuxMinStreams = 8

	// singMuxUnlimitedConnections is a max-connections value large enough that
	// the session-count cap never triggers; see normalizeSingMuxOption.
	singMuxUnlimitedConnections = math.MaxInt
)

// normalizeSingMuxOption mirrors sing-mux's upstream fix
// "Fix min_streams ignored without max_connections" on top of
// metacubex/sing-mux v0.3.12, which predates that fix (latest release
// 2026-09-26). There, Client.offer only consults minStreams when
// maxConnections > 0, and the constructor overrides minStreams with 8 whenever
// both maxConnections and maxStreams are unset. As a result `min-streams`
// alone does nothing and every concurrent stream opens a new connection.
//
// When max-connections is set, or max-streams is set without max-connections,
// v0.3.12 already behaves like the fixed upstream. Only the remaining case
// needs a workaround: an effectively unlimited max-connections makes the client
// take the branch that honours min-streams, defaulting min-streams to
// upstream's fallback of 8.
func normalizeSingMuxOption(option SingMuxOption) SingMuxOption {
	if option.MaxConnections > 0 || option.MaxStreams > 0 {
		return option
	}
	if option.MinStreams == 0 {
		option.MinStreams = defaultSingMuxMinStreams
	}
	option.MaxConnections = singMuxUnlimitedConnections
	return option
}

type SingMux struct {
	ProxyAdapter
	client  *mux.Client
	onlyTcp bool
}

type SingMuxOption struct {
	Enabled        bool         `proxy:"enabled,omitempty"`
	Protocol       string       `proxy:"protocol,omitempty"`
	MaxConnections int          `proxy:"max-connections,omitempty"`
	MinStreams     int          `proxy:"min-streams,omitempty"`
	MaxStreams     int          `proxy:"max-streams,omitempty"`
	Padding        bool         `proxy:"padding,omitempty"`
	Statistic      bool         `proxy:"statistic,omitempty"`
	OnlyTcp        bool         `proxy:"only-tcp,omitempty"`
	BrutalOpts     BrutalOption `proxy:"brutal-opts,omitempty"`
}

type BrutalOption struct {
	Enabled bool   `proxy:"enabled,omitempty"`
	Up      string `proxy:"up,omitempty"`
	Down    string `proxy:"down,omitempty"`
}

func (s *SingMux) DialContext(ctx context.Context, metadata *C.Metadata) (_ C.Conn, err error) {
	c, err := s.client.DialContext(ctx, "tcp", M.ParseSocksaddrHostPort(metadata.String(), metadata.DstPort))
	if err != nil {
		return nil, err
	}
	return NewConn(c, s), err
}

func (s *SingMux) ListenPacketContext(ctx context.Context, metadata *C.Metadata) (_ C.PacketConn, err error) {
	if s.onlyTcp {
		return s.ProxyAdapter.ListenPacketContext(ctx, metadata)
	}
	if err = s.ProxyAdapter.ResolveUDP(ctx, metadata); err != nil {
		return nil, err
	}
	pc, err := s.client.ListenPacket(ctx, M.SocksaddrFromNet(metadata.UDPAddr()))
	if err != nil {
		return nil, err
	}
	if pc == nil {
		return nil, E.New("packetConn is nil")
	}
	return NewPacketConn(N.NewThreadSafePacketConn(pc), s), nil
}

func (s *SingMux) SupportUDP() bool {
	if s.onlyTcp {
		return s.ProxyAdapter.SupportUDP()
	}
	return true
}

func (s *SingMux) SupportUOT() bool {
	if s.onlyTcp {
		return s.ProxyAdapter.SupportUOT()
	}
	return true
}

func (s *SingMux) ProxyInfo() C.ProxyInfo {
	info := s.ProxyAdapter.ProxyInfo()
	info.SMUX = true
	return info
}

// Close implements C.ProxyAdapter
func (s *SingMux) Close() error {
	if s.client != nil {
		_ = s.client.Close()
	}
	return s.ProxyAdapter.Close()
}

// NewSingMux takes ownership of proxy and closes it when it returns an error.
func NewSingMux(option SingMuxOption, proxy ProxyAdapter) (ProxyAdapter, error) {
	// TODO
	// "TCP Brutal is only supported on Linux-based systems"

	option = normalizeSingMuxOption(option)

	singDialer := proxydialer.NewSingDialer(proxydialer.New(proxy, option.Statistic))
	client, err := mux.NewClient(mux.Options{
		Dialer:         singDialer,
		Logger:         log.SingLogger,
		Protocol:       option.Protocol,
		MaxConnections: option.MaxConnections,
		MinStreams:     option.MinStreams,
		MaxStreams:     option.MaxStreams,
		Padding:        option.Padding,
		TCPTimeout:     C.DefaultTCPTimeout,
		Brutal: mux.BrutalOptions{
			Enabled:    option.BrutalOpts.Enabled,
			SendBPS:    utils.StringToBps(option.BrutalOpts.Up),
			ReceiveBPS: utils.StringToBps(option.BrutalOpts.Down),
		},
	})
	if err != nil {
		_ = proxy.Close()
		return nil, err
	}
	outbound := &SingMux{
		ProxyAdapter: proxy,
		client:       client,
		onlyTcp:      option.OnlyTcp,
	}
	return outbound, nil
}
