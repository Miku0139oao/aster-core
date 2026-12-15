package tproxy

import (
	"net"
	"net/netip"
	"sync/atomic"

	"github.com/Miku0139oao/aster-core/adapter/inbound"
	PK "github.com/Miku0139oao/aster-core/common/net/packet"
	"github.com/Miku0139oao/aster-core/common/pool"
	C "github.com/Miku0139oao/aster-core/constant"
	"github.com/Miku0139oao/aster-core/transport/socks5"

	"golang.org/x/exp/slices"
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
	if len(additions) == 0 {
		additions = []inbound.Addition{
			inbound.WithInName("DEFAULT-TPROXY"),
			inbound.WithSpecialRules(""),
		}
	}
	l, err := net.ListenPacket("udp", addr)
	if err != nil {
		return nil, err
	}

	rl := &UDPListener{
		packetConn: l,
		addr:       addr,
	}
	// Local reply sockets feed packets back through handlePacketConn. Preserve
	// the original listener namespace across that path instead of deriving it
	// from the temporary spoofed socket.
	additions = append([]inbound.Addition{inbound.WithInAddr(l.LocalAddr())}, additions...)

	c := l.(*net.UDPConn)

	rc, err := c.SyscallConn()
	if err != nil {
		_ = l.Close()
		return nil, err
	}

	err = setsockopt(rc, addr)
	if err != nil {
		_ = l.Close()
		return nil, err
	}

	go func() {
		oob := make([]byte, 1024)
		for {
			buf := pool.Get(pool.UDPBufferSize)
			n, oobn, _, lAddr, err := c.ReadMsgUDPAddrPort(buf, oob)
			if err != nil {
				pool.Put(buf)
				if rl.closed.Load() {
					break
				}
				continue
			}

			rAddr, err := getOrigDst(oob[:oobn])
			if err != nil {
				pool.Put(buf)
				continue
			}

			dscp, _ := getDSCP(oob[:oobn])
			additions := append(slices.Clip(additions), inbound.WithDSCP(dscp)) // don't change outside additions

			if rAddr.Addr().Is4() {
				// try to unmap 4in6 address
				lAddr = netip.AddrPortFrom(lAddr.Addr().Unmap(), lAddr.Port())
			}
			// The packet and its buffer outlive this loop while queued in the
			// tunnel; release the full read slab for small datagrams first.
			buf = PK.RightSizeBuf(buf, n)
			handlePacketConn(l, tunnel, buf[:n], lAddr, rAddr, additions...)
		}
	}()

	return rl, nil
}

func handlePacketConn(pc net.PacketConn, tunnel C.Tunnel, buf []byte, lAddr, rAddr netip.AddrPort, additions ...inbound.Addition) {
	target := socks5.AddrFromStdAddrPort(rAddr)
	pkt := &packet{
		pc:        pc,
		lAddr:     lAddr,
		lAddrStd:  *net.UDPAddrFromAddrPort(lAddr),
		buf:       buf,
		tunnel:    tunnel,
		additions: additions,
	}
	packet, metadata := inbound.NewPacket(target, pkt, C.TPROXY, additions...)
	pkt.natKey = C.NewUDPNatKeyForPacket(pkt, metadata)
	tunnel.HandleUDPPacket(packet, metadata)
}
