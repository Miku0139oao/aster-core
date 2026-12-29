package shadowquic

import (
	"context"
	"net"
	"net/netip"
	"time"

	"github.com/Miku0139oao/aster-core/component/dialer"

	"github.com/metacubex/jls-quic-go"
	"github.com/metacubex/jls-tls"
)

type PacketDialer interface {
	ListenPacket(ctx context.Context, network, address string, rAddrPort netip.AddrPort) (net.PacketConn, error)
}

func DialQuic(ctx context.Context, address string, opts []dialer.Option, pDialer PacketDialer, tlsConf *tls.Config, conf *quic.Config, early bool) (net.PacketConn, *quic.Conn, error) {
	monitorAuthEarly := jlsMonitorAuthEarly(address, early)
	d := dialer.NewDialer(
		dialer.WithOptions(opts...),
		dialer.WithNetDialer(dialer.NetDialerFunc(func(ctx context.Context, network, address string) (net.Conn, error) {
			addrPort, err := netip.ParseAddrPort(address)
			if err != nil {
				return nil, err
			}
			udpAddr := net.UDPAddrFromAddrPort(addrPort)
			packetConn, err := pDialer.ListenPacket(ctx, "udp", "", udpAddr.AddrPort())
			if err != nil {
				return nil, err
			}
			transport := quic.Transport{Conn: packetConn}
			transport.SetCreatedConn(true)
			transport.SetSingleUse(true)

			var quicConn *quic.Conn
			if early {
				quicConn, err = transport.DialEarly(ctx, udpAddr, tlsConf, conf)
			} else {
				quicConn, err = transport.Dial(ctx, udpAddr, tlsConf, conf)
			}
			if err != nil {
				_ = packetConn.Close()
				return nil, err
			}
			if err := monitorJLSAuth(ctx, quicConn, packetConn, tlsConf, monitorAuthEarly); err != nil {
				return nil, err
			}
			return quicNetConn{Conn: quicConn, pc: packetConn}, nil
		})),
	)
	c, err := d.DialContext(ctx, "udp", address)
	if err != nil {
		return nil, nil, err
	}
	nc := c.(quicNetConn)
	return nc.pc, nc.Conn, nil
}

// jlsMonitorAuthEarly reports whether JLS auth may complete after Dial returns.
// Hostname targets can resolve to multiple candidates, so those must authenticate
// before the dialer selects one and a failed candidate can still fall back.
func jlsMonitorAuthEarly(address string, early bool) bool {
	if _, err := netip.ParseAddrPort(address); err != nil {
		return false
	}
	return early
}

func monitorJLSAuth(ctx context.Context, quicConn *quic.Conn, packetConn net.PacketConn, tlsConf *tls.Config, early bool) error {
	if tlsConf == nil || tlsConf.JLSConfig == nil || !tlsConf.JLSConfig.Enable {
		return nil
	}
	closeConn := func() {
		_ = quicConn.CloseWithError(0, "")
		_ = packetConn.Close()
	}
	checkAuth := func() bool {
		return quicConn.ConnectionState().TLS.JLS.Status == tls.JLSAuthenticated
	}
	if !early {
		if checkAuth() {
			return nil
		}
		// DialEarly can return as soon as a cached session ticket is resumed,
		// before the server's ServerHello has been processed and JLS auth is
		// known. Wait for the handshake to complete so a hostname target with
		// 0-RTT resumption is not rejected before it can authenticate.
		// The QUIC connection is created without the dial context, so it must
		// be torn down explicitly when the dial context is done.
		select {
		case <-quicConn.HandshakeComplete():
			if checkAuth() {
				return nil
			}
			closeConn()
			return tls.ErrJLSAuthFailed
		case <-ctx.Done():
			closeConn()
			return context.Cause(ctx)
		case <-quicConn.Context().Done():
			closeConn()
			return context.Cause(quicConn.Context())
		}
	}
	go func() {
		select {
		case <-quicConn.HandshakeComplete():
			if !checkAuth() {
				closeConn()
			}
		case <-quicConn.Context().Done():
		}
	}()
	return nil
}

type quicNetConn struct {
	*quic.Conn
	pc net.PacketConn
}

func (q quicNetConn) Close() error {
	err := q.Conn.CloseWithError(0, "")
	_ = q.pc.Close()
	return err
}

func (q quicNetConn) Read([]byte) (int, error) {
	panic("should not call Read on quicNetConn")
}

func (q quicNetConn) Write([]byte) (int, error) {
	panic("should not call Write on quicNetConn")
}

func (q quicNetConn) SetDeadline(time.Time) error {
	panic("should not call SetDeadline on quicNetConn")
}

func (q quicNetConn) SetReadDeadline(time.Time) error {
	panic("should not call SetReadDeadline on quicNetConn")
}

func (q quicNetConn) SetWriteDeadline(time.Time) error {
	panic("should not call SetWriteDeadline on quicNetConn")
}

var _ net.Conn = quicNetConn{}
