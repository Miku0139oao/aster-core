//go:build !no_tsubasa

package outbound

import (
	"context"
	"errors"
	"net"
	"net/netip"
	"strconv"
	"strings"
	"sync"
	"time"

	C "github.com/Miku0139oao/aster-core/constant"
	"github.com/Miku0139oao/aster-core/transport/tsubasa"
)

const (
	tsubasaHandshakeTimeout = 20 * time.Second
	maxTsubasaAlso          = 15
)

type Tsubasa struct {
	*Base
	ctx         context.Context
	cancel      context.CancelFunc
	config      *tsubasa.Config
	dialerProxy string
	port        int
	also        []string

	mu      sync.Mutex
	session *tsubasaSession
}

type tsubasaSession struct {
	done   chan struct{}
	client *tsubasa.Client
	err    error
}

func NewTsubasa(option TsubasaOption) (*Tsubasa, error) {
	server := strings.TrimSpace(option.Server)
	if server == "" || option.Port < 1 || option.Port > 65535 {
		return nil, errors.New("tsubasa: invalid server or port")
	}
	if option.Password == "" {
		return nil, errors.New("tsubasa: missing password")
	}
	transport := strings.ToLower(strings.TrimSpace(option.Transport))
	switch transport {
	case "", "udp":
		transport = "udp"
	case "faketcp", "auto", "faketcp-auto":
	default:
		return nil, errors.New("tsubasa: transport must be udp, faketcp, auto, or faketcp-auto")
	}
	look := strings.ToLower(strings.TrimSpace(option.Look))
	lookName := strings.TrimSpace(option.LookName)
	if lookName == "" {
		lookName = strings.TrimSpace(option.Sni)
	}
	switch look {
	case "":
		lookName = "" // upstream links carry an unused sni after look is cleared
	case "quic":
		if option.Obfs {
			return nil, errors.New("tsubasa: look and obfs are mutually exclusive")
		}
		if lookName == "" {
			return nil, errors.New("tsubasa: look quic requires look-name or sni")
		}
		if transport == "faketcp" {
			return nil, errors.New("tsubasa: look quic is for UDP")
		}
	case "tls":
		if option.Obfs {
			return nil, errors.New("tsubasa: look and obfs are mutually exclusive")
		}
		if lookName == "" {
			return nil, errors.New("tsubasa: look tls requires look-name or sni")
		}
		if transport != "faketcp" {
			return nil, errors.New("tsubasa: look tls requires faketcp transport")
		}
	default:
		return nil, errors.New("tsubasa: look must be quic or tls")
	}
	if option.ObfsPrefix != "" && option.ObfsPrefix != "none" && (option.ObfsPrefix != "tls" || !option.Obfs) {
		return nil, errors.New("tsubasa: obfs-prefix must be none or tls (requires obfs)")
	}
	if option.Paths < 1 || option.Paths > 16 {
		return nil, errors.New("tsubasa: paths must be between 1 and 16")
	}
	if option.MTU < 1200 || option.MTU > 65507 {
		return nil, errors.New("tsubasa: mtu must be between 1200 and 65507")
	}
	via := option.Via
	if via == "" {
		via = option.ViaPassword
	}
	// Fake-TCP uses raw sockets and cannot carry these dialer options.
	if (transport == "faketcp" || transport == "auto" || transport == "faketcp-auto" || look == "tls") &&
		(option.DialerProxy != "" || option.Interface != "" || option.RoutingMark != 0) {
		return nil, errors.New("tsubasa: fake-TCP transport does not support dialer-proxy, interface-name, or routing-mark")
	}
	var also []string
	if raw := strings.TrimSpace(option.Also); raw != "" {
		if via != "" {
			return nil, errors.New("tsubasa: also cannot be combined with via")
		}
		if transport == "faketcp" || look == "tls" {
			return nil, errors.New("tsubasa: also is for UDP ways only")
		}
		for _, part := range strings.Split(raw, ",") {
			part = strings.TrimSpace(part)
			if part == "" {
				return nil, errors.New("tsubasa: empty also address")
			}
			if _, err := netip.ParseAddr(part); err != nil {
				if ap, err := netip.ParseAddrPort(part); err != nil || ap.Port() == 0 {
					return nil, errors.New("tsubasa: also entries must be IP or IP:port")
				}
			}
			also = append(also, part)
		}
		if len(also) > maxTsubasaAlso {
			return nil, errors.New("tsubasa: also supports at most 15 addresses")
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	t := &Tsubasa{
		Base: NewBase(BaseOption{
			Name:         option.Name,
			Addr:         net.JoinHostPort(server, strconv.Itoa(option.Port)),
			Type:         C.Tsubasa,
			ProviderName: option.ProviderName,
			UDP:          option.UDP,
			Interface:    option.Interface,
			RoutingMark:  option.RoutingMark,
			Prefer:       option.IPVersion,
		}),
		ctx:         ctx,
		cancel:      cancel,
		dialerProxy: option.DialerProxy,
		port:        option.Port,
		also:        also,
		config: &tsubasa.Config{
			Password:   option.Password,
			MTU:        option.MTU,
			Paths:      option.Paths,
			FEC:        option.FEC,
			Obfs:       option.Obfs,
			ObfsPrefix: option.ObfsPrefix,
			Look:       look,
			LookName:   lookName,
			Transport:  transport,
			Via:        via,
		},
	}
	t.dialer = option.NewDialer(t.DialOptions())
	return t, nil
}

func (t *Tsubasa) ProxyInfo() C.ProxyInfo {
	info := t.Base.ProxyInfo()
	info.DialerProxy = t.dialerProxy
	return info
}

// 并发请求共享一次握手，单个请求超时只停止等待。已断开的会话由下一次请求重建。
func (t *Tsubasa) connect(ctx context.Context) (*tsubasa.Client, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	t.mu.Lock()
	if t.ctx.Err() != nil {
		t.mu.Unlock()
		return nil, net.ErrClosed
	}
	s := t.session
	if s == nil || (s.client != nil && s.client.Closed()) {
		s = &tsubasaSession{done: make(chan struct{})}
		t.session = s
		go t.start(s)
	}
	t.mu.Unlock()
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-t.ctx.Done():
		return nil, net.ErrClosed
	case <-s.done:
		if t.ctx.Err() != nil {
			return nil, net.ErrClosed
		}
		return s.client, s.err
	}
}

func (t *Tsubasa) start(s *tsubasaSession) {
	ctx, cancel := context.WithTimeout(t.ctx, tsubasaHandshakeTimeout)
	defer cancel()
	// 同一会话只解析一次，避免多个 UDP 路径连到不同的服务端。
	server, err := resolveUDPAddr(ctx, "udp", t.addr, t.prefer)
	var client *tsubasa.Client
	if err == nil {
		targets := []string{server.String()}
		for _, a := range t.also {
			if ap, err1 := netip.ParseAddrPort(a); err1 == nil {
				targets = append(targets, ap.String())
			} else if ip, err1 := netip.ParseAddr(a); err1 == nil {
				targets = append(targets, netip.AddrPortFrom(ip.Unmap(), uint16(t.port)).String())
			}
		}
		client, err = t.config.DialTargets(ctx, targets, func(ctx context.Context, addr string) (net.Conn, error) {
			return t.dialer.DialContext(ctx, "udp", addr)
		})
	}

	t.mu.Lock()
	defer t.mu.Unlock()
	if err != nil {
		t.session = nil
	}
	s.client, s.err = client, err
	close(s.done)
}

func (t *Tsubasa) DialContext(ctx context.Context, metadata *C.Metadata) (C.Conn, error) {
	client, err := t.connect(ctx)
	if err != nil {
		return nil, err
	}
	conn, err := client.OpenStream(ctx, metadata.RemoteAddress())
	if err != nil {
		return nil, err
	}
	return NewConn(conn, t), nil
}

func (t *Tsubasa) ListenPacketContext(ctx context.Context, metadata *C.Metadata) (C.PacketConn, error) {
	if !t.SupportUDP() {
		return nil, C.ErrNotSupport
	}
	if err := t.ResolveUDP(ctx, metadata); err != nil {
		return nil, err
	}
	client, err := t.connect(ctx)
	if err != nil {
		return nil, err
	}
	pc, err := client.ListenPacket()
	if err != nil {
		return nil, err
	}
	return NewPacketConn(pc, t), nil
}

func (t *Tsubasa) Close() error {
	t.mu.Lock()
	t.cancel()
	s := t.session
	t.mu.Unlock()
	if s != nil {
		<-s.done
		if s.client != nil {
			s.client.Close()
		}
	}
	return nil
}
