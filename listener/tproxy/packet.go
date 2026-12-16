package tproxy

import (
	"errors"
	"net"
	"net/netip"

	"github.com/Miku0139oao/aster-core/adapter/inbound"
	"github.com/Miku0139oao/aster-core/common/pool"
	C "github.com/Miku0139oao/aster-core/constant"
	"github.com/Miku0139oao/aster-core/log"
)

type packet struct {
	pc        net.PacketConn
	lAddr     netip.AddrPort
	lAddrStd  net.UDPAddr // cached view of lAddr; LocalAddr returns &lAddrStd
	lAddrIP   [net.IPv6len]byte
	buf       []byte
	tunnel    C.Tunnel
	additions []inbound.Addition
	dscp      uint8
	natKey    C.UDPNatKey
}

// setLocalAddr fills the value-embedded lAddrStd without allocating a
// *net.UDPAddr plus IP slice per datagram. Its fields match
// *net.UDPAddrFromAddrPort(lAddr).
func (c *packet) setLocalAddr(addr netip.AddrPort) {
	c.lAddr = addr
	ip := addr.Addr()
	c.lAddrStd.Port = int(addr.Port())
	c.lAddrStd.Zone = ip.Zone()
	switch {
	case ip.Is4():
		ip4 := ip.As4()
		copy(c.lAddrIP[:4], ip4[:])
		c.lAddrStd.IP = c.lAddrIP[:4:4]
	case ip.Is6():
		ip16 := ip.As16()
		copy(c.lAddrIP[:], ip16[:])
		c.lAddrStd.IP = c.lAddrIP[:net.IPv6len:net.IPv6len]
	default:
		c.lAddrStd.IP = nil
	}
}

func (c *packet) Data() []byte {
	return c.buf
}

// WriteBack opens a new socket binding `addr` to write UDP packet back
func (c *packet) WriteBack(b []byte, addr net.Addr) (n int, err error) {
	rAddr := addr.(*net.UDPAddr).AddrPort() // tunnel's handleUDPToLocal will ensure addr is *net.UDPAddr
	tc, err := createOrGetLocalConn(c, rAddr)
	if err != nil {
		if errors.Is(err, C.ErrLocalConnLimit) {
			// The table-wide local socket cap has no free reservation. Drop
			// this reply but keep the flow alive; a later packet retries once
			// an idle or deleted socket releases capacity.
			return 0, nil
		}
		return
	}
	n, err = tc.Write(b)
	return
}

// LocalAddr returns the source IP/Port of UDP Packet.
//
// The address is built once per packet and cached. It used to call
// net.UDPAddrFromAddrPort on every call, and the caller chain asks four times
// per datagram (adapter/inbound/packet.go:13,15 and
// constant/adapters.go NewUDPNatKeyForPacket), so every datagram allocated
// four equivalent *net.UDPAddr values.
//
// The returned pointer is stable for the lifetime of this packet. All consumers
// only read the address (metadata.RawSrcAddr is json:"-", the rest go through
// SetRemoteAddr), and the packet itself is retained by the tunnel until Drop,
// which is exactly as long as the address is observed. A new packet object is
// created per datagram in handlePacketConn, so the cache cannot leak across
// packets.
func (c *packet) LocalAddr() net.Addr {
	return &c.lAddrStd
}

func (c *packet) Drop() {
	_ = pool.Put(c.buf)
	c.buf = nil
}

func (c *packet) InAddr() net.Addr {
	return c.pc.LocalAddr()
}

// this function listen at rAddr and write to lAddr
// for here, rAddr is the ip/port client want to access
// lAddr is the ip/port client opened
func createOrGetLocalConn(c *packet, rAddr netip.AddrPort) (*net.UDPConn, error) {
	return c.tunnel.NatTable().GetOrCreateLocalConn(c.natKey, rAddr, c)
}

// MakeLocalConn implements C.LocalConnMaker. The packet itself is the maker so
// the reply path does not allocate a closure per datagram.
func (c *packet) MakeLocalConn(rAddr netip.AddrPort, touch func()) (*net.UDPConn, error) {
	conn, err := listenLocalConnWithTouch(rAddr, c.lAddr, c.tunnel, touch, c.dscp, c.additions...)
	if err != nil {
		// rAddr and lAddr format identically to rAddr.String()/lAddr.String().
		log.Errorln("listenLocalConn failed with error: %s, packet loss (rAddr[%T]=%s lAddr[%T]=%s)", err.Error(), rAddr, rAddr, c.lAddr, c.lAddr)
	}
	return conn, err
}

// this function listen at rAddr
// and send what received to program itself, then send to real remote
func listenLocalConn(rAddr, lAddr netip.AddrPort, tunnel C.Tunnel, additions ...inbound.Addition) (*net.UDPConn, error) {
	return listenLocalConnWithTouch(rAddr, lAddr, tunnel, nil, 0, additions...)
}

func acquireLocalReadBuf() []byte {
	return pool.Get(pool.UDPBufferSize)
}

func releaseLocalReadBuf(buf []byte) {
	_ = pool.Put(buf)
}

func listenLocalConnWithTouch(rAddr, lAddr netip.AddrPort, tunnel C.Tunnel, onRead func(), dscp uint8, additions ...inbound.Addition) (*net.UDPConn, error) {
	lc, err := dialUDP("udp", rAddr, lAddr)
	if err != nil {
		return nil, err
	}
	rc, err := lc.SyscallConn()
	if err != nil {
		_ = lc.Close()
		return nil, err
	}
	go func() {
		log.Debugln("TProxy listenLocalConn rAddr=%s lAddr=%s", rAddr, lAddr)
		for {
			buf, err := readLocalUDP(rc, acquireLocalReadBuf, releaseLocalReadBuf)
			if err != nil {
				if errors.Is(err, net.ErrClosed) {
					log.Debugln("TProxy local conn listener exit.. rAddr=%s lAddr=%s", rAddr, lAddr)
					return
				}
				continue
			}
			if onRead != nil {
				onRead()
			}
			// since following localPackets are pass through this socket which listen rAddr
			// I choose current listener as packet's packet conn
			handlePacketConn(lc, tunnel, buf, lAddr, rAddr, dscp, additions...)
		}
	}()
	return lc, nil
}
