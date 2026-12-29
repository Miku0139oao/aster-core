package socks

import (
	"context"
	"net"
	"sync/atomic"

	"github.com/Miku0139oao/aster-core/adapter/inbound"
	N "github.com/Miku0139oao/aster-core/common/net"
	"github.com/Miku0139oao/aster-core/common/sockopt"
	"github.com/Miku0139oao/aster-core/component/auth"
	C "github.com/Miku0139oao/aster-core/constant"
	LC "github.com/Miku0139oao/aster-core/listener/config"
	"github.com/Miku0139oao/aster-core/log"
	"github.com/Miku0139oao/aster-core/transport/socks5"
)

type UDPListener struct {
	packetConn net.PacketConn
	addr       string
	closed     atomic.Bool
}

// RawAddress implements C.Listener
func (l *UDPListener) RawAddress() string {
	return l.addr
}

// Address implements C.Listener
func (l *UDPListener) Address() string {
	return l.packetConn.LocalAddr().String()
}

// Close implements C.Listener
func (l *UDPListener) Close() error {
	l.closed.Store(true)
	return l.packetConn.Close()
}

func NewUDP(addr string, tunnel C.Tunnel, additions ...inbound.Addition) (*UDPListener, error) {
	return NewUDPWithConfig(defaultConfig(addr), inbound.NewListenConfig(), tunnel, additions...)
}

// socksUDPRequiresAuthentication reports whether the auth store configured for
// a SOCKS/mixed UDP relay carries an authenticator.
func socksUDPRequiresAuthentication(store auth.AuthStore) bool {
	return store != nil && store.Authenticator() != nil
}

// NewUDPWithConfig starts a SOCKS5 UDP relay listener.
//
// A stateless SOCKS5 UDP datagram cannot be authenticated in place: it has no
// handshake, and the existing TCP UDP-ASSOCIATE path does not track client
// associations. To fail closed, when the configured AuthStore has an
// authenticator every datagram is dropped (the socket is still bound so the
// TCP and UDP listener lifecycles stay aligned) and a warning is logged.
// Configure SOCKS/mixed UDP without `users`/global authentication, or use an
// authenticated UDP transport such as TUN or Sudoku.
func NewUDPWithConfig(config LC.AuthServer, lc C.InboundListenConfig, tunnel C.Tunnel, additions ...inbound.Addition) (*UDPListener, error) {
	if len(additions) == 0 {
		additions = []inbound.Addition{
			inbound.WithInName("DEFAULT-SOCKS"),
			inbound.WithSpecialRules(""),
		}
	}
	l, err := lc.ListenPacket(context.Background(), "udp", config.Listen)
	if err != nil {
		return nil, err
	}

	if err := sockopt.UDPReuseaddr(l); err != nil {
		log.Warnln("Failed to Reuse UDP Address: %s", err)
	}

	sl := &UDPListener{
		packetConn: l,
		addr:       config.Listen,
	}
	conn := N.NewEnhancePacketConn(l)
	warnedDrop := socksUDPRequiresAuthentication(config.AuthStore)
	if warnedDrop {
		log.Warnln("SOCKS5 UDP[%s] relay disabled: authentication is configured, so unauthenticated SOCKS5 UDP datagrams are dropped", config.Listen)
	}
	go func() {
		for {
			data, put, remoteAddr, err := conn.WaitReadFrom()
			if err != nil {
				if put != nil {
					put()
				}
				if sl.closed.Load() {
					break
				}
				continue
			}
			// The default AuthStore's authenticator is replaced on every config
			// reload, so re-evaluate per datagram instead of at construction.
			if socksUDPRequiresAuthentication(config.AuthStore) {
				if put != nil {
					put()
				}
				if !warnedDrop {
					warnedDrop = true
					log.Warnln("SOCKS5 UDP[%s] relay disabled: authentication is configured, so unauthenticated SOCKS5 UDP datagrams are dropped", config.Listen)
				}
				continue
			}
			if warnedDrop {
				warnedDrop = false
				log.Infoln("SOCKS5 UDP[%s] relay enabled: authentication is no longer configured", config.Listen)
			}
			handleSocksUDP(l, tunnel, data, put, remoteAddr, additions...)
		}
	}()

	return sl, nil
}

func handleSocksUDP(pc net.PacketConn, tunnel C.Tunnel, buf []byte, put func(), addr net.Addr, additions ...inbound.Addition) {
	target, payload, err := socks5.DecodeUDPPacket(buf)
	if err != nil {
		// Unresolved UDP packet, return buffer to the pool
		if put != nil {
			put()
		}
		return
	}
	packet := &packet{
		pc:      pc,
		rAddr:   addr,
		payload: payload,
		put:     put,
	}
	metadata := fillSocksUDPMetadata(packet, target, additions...)
	tunnel.HandleUDPPacket(packet, metadata)
}
