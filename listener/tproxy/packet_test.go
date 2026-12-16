package tproxy

import (
	"errors"
	"net"
	"net/netip"
	"testing"

	"github.com/Miku0139oao/aster-core/adapter/inbound"
	PK "github.com/Miku0139oao/aster-core/common/net/packet"
	"github.com/Miku0139oao/aster-core/common/pool"
	C "github.com/Miku0139oao/aster-core/constant"

	"github.com/stretchr/testify/require"
)

type packetTestNatTable struct {
	err error
}

func (t *packetTestNatTable) GetOrCreate(C.UDPNatKey, func() C.PacketSender) (C.PacketSender, bool, bool) {
	return nil, false, false
}
func (t *packetTestNatTable) Delete(C.UDPNatKey) {}
func (t *packetTestNatTable) GetOrCreateLocalConn(C.UDPNatKey, netip.AddrPort, C.LocalConnMaker) (*net.UDPConn, error) {
	return nil, t.err
}

func (t *packetTestNatTable) RangeForLocalConn(C.UDPNatKey, func(netip.AddrPort, *net.UDPConn) bool) {
}

type packetTestTunnel struct {
	nat C.NatTable
}

func (packetTestTunnel) HandleTCPConn(net.Conn, *C.Metadata)      {}
func (packetTestTunnel) HandleUDPPacket(C.UDPPacket, *C.Metadata) {}
func (t packetTestTunnel) NatTable() C.NatTable                   { return t.nat }

func TestCreateOrGetLocalConnPropagatesPromiseError(t *testing.T) {
	expected := errors.New("NAT entry closed")
	tunnel := packetTestTunnel{nat: &packetTestNatTable{err: expected}}
	flow := C.UDPNatKey{AddrPort: netip.MustParseAddrPort("192.0.2.1:12345")}
	lAddr := netip.MustParseAddrPort("192.0.2.1:12345")
	p := &packet{natKey: flow, lAddr: lAddr, tunnel: tunnel}

	_, err := createOrGetLocalConn(p, netip.MustParseAddrPort("1.1.1.1:53"))
	require.ErrorIs(t, err, expected)
}

// TestPacketLocalAddrIsStable pins the contract LocalAddr relies on: the
// cached address must equal what net.UDPAddrFromAddrPort would have produced,
// and repeated calls must not allocate or change value. The inbound path asks
// for it four times per datagram (adapter/inbound/packet.go, NewUDPNatKeyForPacket).
func TestPacketLocalAddrIsStable(t *testing.T) {
	for _, addrPort := range []netip.AddrPort{
		netip.MustParseAddrPort("192.0.2.1:12345"),
		netip.MustParseAddrPort("[2001:db8::1]:443"),
	} {
		p := &packet{lAddr: addrPort, lAddrStd: *net.UDPAddrFromAddrPort(addrPort)}

		want := net.UDPAddrFromAddrPort(addrPort)
		first := p.LocalAddr()
		require.Equal(t, want, first)
		require.Same(t, first, p.LocalAddr(), "LocalAddr must not rebuild the address")
		require.Equal(t, addrPort, first.(*net.UDPAddr).AddrPort())
	}
}

// BenchmarkPacketLocalAddrPerDatagram measures the four lookups a single
// datagram performs today. Zero allocs/op is the goal; before the cache this
// path allocated one *net.UDPAddr (plus its IP slice) per call.
func BenchmarkPacketLocalAddrPerDatagram(b *testing.B) {
	p := &packet{lAddr: netip.MustParseAddrPort("192.0.2.1:12345")}
	p.lAddrStd = *net.UDPAddrFromAddrPort(p.lAddr)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_, _ = p.LocalAddr(), p.LocalAddr()
		_, _ = p.LocalAddr(), p.LocalAddr()
	}
}

func tproxyClassCap(n int) int {
	c := 64
	for c < n {
		c <<= 1
	}
	return c
}

// TestPacketDropRecyclesRightSizedAndFullBuffers pins the tproxy read loops'
// buffer contract: small datagrams right-sized before handlePacketConn and
// returned by packet.Drop land back in their power-of-two class, while
// unshrunk full slabs still round-trip through pool get/put.
func TestPacketDropRecyclesRightSizedAndFullBuffers(t *testing.T) {
	for _, n := range []int{0, 1, 200, 2048, 2049, pool.UDPBufferSize} {
		buf := pool.Get(pool.UDPBufferSize)
		for i := range buf {
			buf[i] = byte(i)
		}
		resized := PK.RightSizeBuf(buf, n)
		wantClass := pool.UDPBufferSize
		if n > 0 && n <= 2048 {
			wantClass = tproxyClassCap(n)
			require.Equal(t, n, len(resized))
		}
		require.Equal(t, wantClass, cap(resized))
		require.GreaterOrEqual(t, cap(resized), n)

		p := &packet{buf: resized[:n]}
		p.Drop()
		require.Nil(t, p.Data())

		reused := pool.Get(wantClass)
		require.Equal(t, wantClass, cap(reused))
		require.NoError(t, pool.Put(reused))
	}
}

// BenchmarkCreateOrGetLocalConnHit measures the NAT-hit path taken by every
// tproxy UDP reply datagram. The remote is a comparable netip.AddrPort and the
// packet itself is the LocalConnMaker, so the hit path performs no allocations;
// lAddr is formatted only when listenLocalConn fails.
func BenchmarkCreateOrGetLocalConnHit(b *testing.B) {
	rAddr := netip.MustParseAddrPort("1.1.1.1:53")
	lAddr := netip.MustParseAddrPort("192.0.2.1:12345")
	flow := C.UDPNatKey{AddrPort: lAddr}
	var tunnel C.Tunnel = packetTestTunnel{nat: &packetTestNatTable{}}
	p := &packet{natKey: flow, lAddr: lAddr, tunnel: tunnel}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		conn, err := createOrGetLocalConn(p, rAddr)
		if err != nil || conn != nil {
			b.Fatalf("conn=%v err=%v", conn, err)
		}
	}
}

func TestPacketSetLocalAddrMatchesStdlib(t *testing.T) {
	addrs := []netip.AddrPort{
		netip.MustParseAddrPort("192.0.2.1:12345"),
		netip.MustParseAddrPort("[2001:db8::1]:443"),
		netip.MustParseAddrPort("[2001:db8::1%eth0]:443"),
		netip.MustParseAddrPort("[::ffff:192.0.2.1]:53"),
		{},
	}
	for _, addrPort := range addrs {
		p := &packet{}
		p.setLocalAddr(addrPort)
		want := net.UDPAddrFromAddrPort(addrPort)
		require.Equal(t, want, &p.lAddrStd)
		require.Equal(t, addrPort, p.LocalAddr().(*net.UDPAddr).AddrPort())
		require.Same(t, &p.lAddrStd, p.LocalAddr())
	}
	p := &packet{}
	for _, addrPort := range addrs {
		allocs := testing.AllocsPerRun(100, func() { p.setLocalAddr(addrPort) })
		require.Zero(t, allocs, "setLocalAddr(%s) allocated", addrPort)
	}
}

type captureUDPPacketTunnel struct {
	packet   C.UDPPacket
	metadata *C.Metadata
}

func (captureUDPPacketTunnel) HandleTCPConn(net.Conn, *C.Metadata) {}
func (t *captureUDPPacketTunnel) HandleUDPPacket(p C.UDPPacket, m *C.Metadata) {
	t.packet = p
	t.metadata = m
}
func (captureUDPPacketTunnel) NatTable() C.NatTable { return nil }

type staticLocalAddrPacketConn struct {
	net.PacketConn
	local net.Addr
}

func (c staticLocalAddrPacketConn) LocalAddr() net.Addr { return c.local }

func TestHandlePacketConnSetsDSCPAndPacketOwnedLocalAddr(t *testing.T) {
	pc := staticLocalAddrPacketConn{local: net.UDPAddrFromAddrPort(netip.MustParseAddrPort("192.0.2.10:5000"))}
	var tunnel captureUDPPacketTunnel
	lAddr := netip.MustParseAddrPort("192.0.2.1:12345")
	rAddr := netip.MustParseAddrPort("198.51.100.1:53")
	payload := []byte("payload")
	handlePacketConn(pc, &tunnel, payload, lAddr, rAddr, 0x2e, inbound.WithInName("in-test"))

	require.NotNil(t, tunnel.packet)
	require.NotNil(t, tunnel.metadata)
	require.Equal(t, uint8(0x2e), tunnel.metadata.DSCP)
	require.Equal(t, "in-test", tunnel.metadata.InName)
	require.Equal(t, rAddr.Addr(), tunnel.metadata.DstIP)
	require.Equal(t, rAddr.Port(), tunnel.metadata.DstPort)
	require.Nil(t, tunnel.metadata.RawDstAddr, "inbound metadata must not allocate RawDstAddr")
	require.Equal(t, payload, tunnel.packet.Data())
	require.Equal(t, net.UDPAddrFromAddrPort(lAddr), tunnel.packet.LocalAddr())
	require.Same(t, tunnel.packet.LocalAddr(), tunnel.packet.LocalAddr())
}

func TestWriteBackDropsReplyWhenLocalConnLimitReached(t *testing.T) {
	flow := C.UDPNatKey{AddrPort: netip.MustParseAddrPort("192.0.2.1:12345")}
	lAddr := netip.MustParseAddrPort("192.0.2.1:12345")
	addr := net.UDPAddrFromAddrPort(netip.MustParseAddrPort("1.1.1.1:53"))

	limited := packetTestTunnel{nat: &packetTestNatTable{err: C.ErrLocalConnLimit}}
	p := &packet{natKey: flow, lAddr: lAddr, tunnel: limited}
	n, err := p.WriteBack([]byte("reply"), addr)
	require.NoError(t, err, "local conn cap rejection must drop the reply, not tear down the flow")
	require.Zero(t, n)

	failed := packetTestTunnel{nat: &packetTestNatTable{err: errors.New("dial failed")}}
	p = &packet{natKey: flow, lAddr: lAddr, tunnel: failed}
	_, err = p.WriteBack([]byte("reply"), addr)
	require.Error(t, err, "other local conn errors must still propagate")
}
