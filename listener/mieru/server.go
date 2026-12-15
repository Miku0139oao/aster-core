package mieru

import (
	"errors"
	"io"
	"net"
	"net/netip"

	"github.com/Miku0139oao/aster-core/adapter/inbound"
	N "github.com/Miku0139oao/aster-core/common/net"
	C "github.com/Miku0139oao/aster-core/constant"
	"github.com/Miku0139oao/aster-core/transport/socks5"

	mierucommon "github.com/enfein/mieru/v3/apis/common"
	mieruconstant "github.com/enfein/mieru/v3/apis/constant"
	mierumodel "github.com/enfein/mieru/v3/apis/model"
)

func Handle(conn net.Conn, tunnel C.Tunnel, request *mierumodel.Request, additions ...inbound.Addition) {
	// Return a fake response to the client.
	resp := &mierumodel.Response{
		Reply: mieruconstant.Socks5ReplySuccess,
		BindAddr: mierumodel.AddrSpec{
			IP:   net.IPv4zero,
			Port: 0,
		},
	}
	if err := resp.WriteToSocks5(conn); err != nil {
		conn.Close()
		return
	}

	user := conn.(mierucommon.UserContext).UserName()
	// Handle the connection with tunnel.
	switch request.Command {
	case mieruconstant.Socks5ConnectCmd: // TCP
		metadata := &C.Metadata{
			NetWork: C.TCP,
			Type:    C.MIERU,
			DstPort: uint16(request.DstAddr.Port),
		}
		if request.DstAddr.FQDN != "" {
			metadata.Host = request.DstAddr.FQDN
		} else if request.DstAddr.IP != nil {
			metadata.DstIP, _ = netip.AddrFromSlice(request.DstAddr.IP)
			metadata.DstIP = metadata.DstIP.Unmap()
		}
		inbound.ApplyAdditions(
			metadata,
			inbound.WithInName(user),
			inbound.WithInUser(user),
			inbound.WithSrcAddr(conn.RemoteAddr()),
			inbound.WithInAddr(conn.LocalAddr()),
		)
		inbound.ApplyAdditions(metadata, additions...)
		tunnel.HandleTCPConn(conn, metadata)
	case mieruconstant.Socks5UDPAssociateCmd: // UDP
		additions = append(additions, inbound.WithInUser(user))
		pc := mierucommon.NewPacketOverStreamTunnel(conn)
		handleUDPAssociate(N.NewEnhancePacketConn(pc), tunnel, additions...)
	}
}

func handleUDPAssociate(ep N.EnhancePacketConn, tunnel C.Tunnel, additions ...inbound.Addition) {
	defer ep.Close()
	for {
		data, put, addr, err := ep.WaitReadFrom()
		if err != nil {
			if put != nil {
				// Unresolved UDP packet, return buffer to the pool.
				put()
			}
			// mieru returns EOF or ErrUnexpectedEOF when a session is closed.
			if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, io.ErrClosedPipe) {
				return
			}
			continue
		}
		target, payload, err := socks5.DecodeUDPPacket(data)
		if err != nil {
			// Unresolved UDP packet, return buffer to the pool and drop it.
			if put != nil {
				put()
			}
			continue
		}
		packet := &packet{
			pc:      ep,
			addr:    addr,
			payload: payload,
			put:     put,
		}
		tunnel.HandleUDPPacket(inbound.NewPacket(target, packet, C.MIERU, additions...))
	}
}

type packet struct {
	pc      net.PacketConn
	addr    net.Addr // source (i.e. remote) IP & Port of the packet
	payload []byte
	put     func()
}

var (
	_ C.UDPPacket       = (*packet)(nil)
	_ C.UDPPacketInAddr = (*packet)(nil)
)

func (c *packet) Data() []byte {
	return c.payload
}

func (c *packet) WriteBack(b []byte, addr net.Addr) (n int, err error) {
	packet, err := socks5.EncodeUDPPacket(socks5.ParseAddrToSocksAddr(addr), b)
	if err != nil {
		return
	}
	return c.pc.WriteTo(packet, c.addr)
}

func (c *packet) Drop() {
	if c.put != nil {
		c.put()
		c.put = nil
	}
	c.payload = nil
}

func (c *packet) LocalAddr() net.Addr {
	return c.addr
}

func (c *packet) InAddr() net.Addr {
	return c.pc.LocalAddr()
}
