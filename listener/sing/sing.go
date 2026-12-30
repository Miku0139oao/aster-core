package sing

import (
	"context"
	"errors"
	"net"
	"net/netip"
	"sync"
	"time"

	"github.com/Miku0139oao/aster-core/adapter/inbound"
	N "github.com/Miku0139oao/aster-core/common/net"
	"github.com/Miku0139oao/aster-core/common/utils"
	C "github.com/Miku0139oao/aster-core/constant"
	"github.com/Miku0139oao/aster-core/log"

	"github.com/gofrs/uuid/v5"
	mux "github.com/metacubex/sing-mux"
	vmess "github.com/metacubex/sing-vmess"
	"github.com/metacubex/sing-vmess/packetaddr"
	"github.com/metacubex/sing/common"
	"github.com/metacubex/sing/common/buf"
	"github.com/metacubex/sing/common/bufio"
	"github.com/metacubex/sing/common/bufio/deadline"
	E "github.com/metacubex/sing/common/exceptions"
	M "github.com/metacubex/sing/common/metadata"
	"github.com/metacubex/sing/common/network"
	"github.com/metacubex/sing/common/uot"
)

const (
	UDPTimeout  = 5 * time.Minute
	ICMPTimeout = 10 * time.Second
)

type ListenerConfig struct {
	Tunnel     C.Tunnel
	Type       C.Type
	Additions  []inbound.Addition
	UDPTimeout time.Duration
	MuxOption  MuxOption
}

type MuxOption struct {
	Padding bool          `yaml:"padding" json:"padding,omitempty"`
	Brutal  BrutalOptions `yaml:"brutal" json:"brutal,omitempty"`
}

type BrutalOptions struct {
	Enabled bool   `yaml:"enabled" json:"enabled"`
	Up      string `yaml:"up" json:"up,omitempty"`
	Down    string `yaml:"down" json:"down,omitempty"`
}

type ListenerHandler struct {
	ListenerConfig
	handlerId uuid.UUID
	// handlerIdStr is handlerId pre-formatted. The per-datagram SNAT key used
	// fmt.Sprintf("%s:%s", h.handlerId, key); with a uuid.UUID (a [16]byte array,
	// not a string) the %s verb goes through reflection and allocates a string
	// for the UUID on every datagram.
	handlerIdStr string
	muxService   *mux.Service
}

func UpstreamMetadata(metadata M.Metadata) M.Metadata {
	return M.Metadata{
		Source:      metadata.Source,
		Destination: metadata.Destination,
	}
}

func ConvertMetadata(metadata *C.Metadata) M.Metadata {
	return M.Metadata{
		Protocol:    metadata.Type.String(),
		Source:      M.SocksaddrFrom(metadata.SrcIP, metadata.SrcPort),
		Destination: M.ParseSocksaddrHostPort(metadata.String(), metadata.DstPort),
	}
}

func NewListenerHandler(lc ListenerConfig) (h *ListenerHandler, err error) {
	h = &ListenerHandler{ListenerConfig: lc}
	h.handlerId = utils.NewUUIDV4()
	h.handlerIdStr = h.handlerId.String()
	h.muxService, err = mux.NewService(mux.ServiceOptions{
		NewStreamContext: func(ctx context.Context, conn net.Conn) context.Context {
			return ctx
		},
		Logger:  log.SingInfoToDebugLogger, // convert sing-mux info log to debug
		Handler: h,
		Padding: lc.MuxOption.Padding,
		Brutal: mux.BrutalOptions{
			Enabled:    lc.MuxOption.Brutal.Enabled,
			SendBPS:    utils.StringToBps(lc.MuxOption.Brutal.Up),
			ReceiveBPS: utils.StringToBps(lc.MuxOption.Brutal.Down),
		},
	})
	return
}

func (h *ListenerHandler) IsSpecialFqdn(fqdn string) bool {
	switch fqdn {
	case mux.Destination.Fqdn,
		vmess.MuxDestination.Fqdn,
		uot.MagicAddress,
		uot.LegacyMagicAddress:
		return true
	default:
		return false
	}
}

func (h *ListenerHandler) ParseSpecialFqdn(ctx context.Context, conn net.Conn, metadata M.Metadata) error {
	switch metadata.Destination.Fqdn {
	case mux.Destination.Fqdn:
		return h.muxService.NewConnection(ctx, conn, UpstreamMetadata(metadata))
	case vmess.MuxDestination.Fqdn:
		return vmess.HandleMuxConnection(ctx, conn, metadata, h)
	case uot.MagicAddress:
		request, err := uot.ReadRequest(conn)
		if err != nil {
			return E.Cause(err, "read UoT request")
		}
		metadata.Destination = request.Destination
		return h.NewPacketConnection(ctx, uot.NewConn(conn, *request), metadata)
	case uot.LegacyMagicAddress:
		metadata.Destination = M.Socksaddr{Addr: netip.IPv4Unspecified()}
		return h.NewPacketConnection(ctx, uot.NewConn(conn, uot.Request{}), metadata)
	}
	return errors.New("not special fqdn")
}

func (h *ListenerHandler) NewConnection(ctx context.Context, conn net.Conn, metadata M.Metadata) error {
	finishHandshake(ctx)

	if h.IsSpecialFqdn(metadata.Destination.Fqdn) {
		return h.ParseSpecialFqdn(ctx, conn, metadata)
	}

	if deadline.NeedAdditionalReadDeadline(conn) {
		conn = N.NewDeadlineConn(conn) // conn from sing should check NeedAdditionalReadDeadline
	}

	cMetadata := &C.Metadata{
		NetWork: C.TCP,
		Type:    h.Type,
	}
	if metadata.Source.IsIP() && metadata.Source.Fqdn == "" {
		cMetadata.RawSrcAddr = metadata.Source.Unwrap().TCPAddr()
	}
	if metadata.Destination.IsIP() && metadata.Destination.Fqdn == "" {
		cMetadata.RawDstAddr = metadata.Destination.Unwrap().TCPAddr()
	}
	inbound.ApplyAdditions(cMetadata, inbound.WithDstAddr(metadata.Destination), inbound.WithSrcAddr(metadata.Source), inbound.WithInAddr(conn.LocalAddr()))
	inbound.ApplyAdditions(cMetadata, h.Additions...)
	inbound.ApplyAdditions(cMetadata, getAdditions(ctx)...)

	h.Tunnel.HandleTCPConn(conn, cMetadata) // this goroutine must exit after conn unused
	return nil
}

func (h *ListenerHandler) NewPacketConnection(ctx context.Context, conn network.PacketConn, metadata M.Metadata) error {
	finishHandshake(ctx)

	if metadata.Destination.Fqdn == packetaddr.SeqPacketMagicAddress {
		conn = packetaddr.NewConn(bufio.NewNetPacketConn(conn), M.Socksaddr{})
	}

	connID := utils.NewUUIDV4().String() // make a new SNAT key

	defer func() { _ = conn.Close() }()
	mutex := sync.Mutex{}
	writer := bufio.NewNetPacketWriter(conn) // a new interface to set nil in defer
	defer func() {
		mutex.Lock() // this goroutine must exit after all conn.WritePacket() is not running
		defer mutex.Unlock()
		writer = nil
	}()
	rwOptions := network.ReadWaitOptions{}
	readWaiter, isReadWaiter := bufio.CreatePacketReadWaiter(conn)
	if isReadWaiter {
		readWaiter.InitializeReadWaiter(rwOptions)
	}
	for {
		var (
			buff *buf.Buffer
			dest M.Socksaddr
			err  error
		)
		if isReadWaiter {
			buff, dest, err = readWaiter.WaitReadPacket()
		} else {
			buff = rwOptions.NewPacketBuffer()
			dest, err = conn.ReadPacket(buff)
			if buff != nil {
				rwOptions.PostReturn(buff)
			}
		}
		if err != nil {
			buff.Release()
			if ShouldIgnorePacketError(err) {
				break
			}
			return err
		}
		cPacket := &packet{
			writer: &writer,
			mutex:  &mutex,
			lAddr:  conn.LocalAddr(),
			buff:   buff,
		}
		assignUDPAddr(&cPacket.rawSrc, &cPacket.srcIP, metadata.Source)
		cPacket.rAddr = N.NewCustomAddr(h.Type.String(), connID, &cPacket.rawSrc) // for tunnel's handleUDPConn
		if lAddr := getInAddr(ctx); lAddr != nil {
			cPacket.lAddr = lAddr
		}
		h.handlePacket(ctx, cPacket, metadata.Source, dest)
	}
	return nil
}

type localAddr interface {
	LocalAddr() net.Addr
}

// packetWriteHandle owns the per-datagram WriteBack mutex and writer for NewPacket.
// Interior pointers are stored on packet so the struct layout stays unchanged.
// NewPacketConnection keeps a shared close-barrier mutex/writer instead.
type packetWriteHandle struct {
	mu     sync.Mutex
	writer network.NetPacketWriter
}

func (h *ListenerHandler) NewPacket(ctx context.Context, key netip.AddrPort, buffer *buf.Buffer, metadata M.Metadata, init func(natConn network.PacketConn) network.PacketWriter) {
	handle := &packetWriteHandle{writer: bufio.NewNetPacketWriter(init(nil))}
	cPacket := &packet{
		writer: &handle.writer,
		mutex:  &handle.mu,
		buff:   buffer,
	}
	assignUDPAddr(&cPacket.rawSrc, &cPacket.srcIP, metadata.Source)
	cPacket.rAddr = &cPacket.rawSrc
	if h.Type != C.TUN { // make the handler-related SNAT key for not TUN listener
		connID := h.handlerIdStr + ":" + key.String()
		cPacket.rAddr = N.NewCustomAddr(h.Type.String(), connID, cPacket.rAddr) // for tunnel's handleUDPConn
	}
	if conn, ok := common.Cast[localAddr](handle.writer); ok { // tun does not have real inAddr
		cPacket.lAddr = conn.LocalAddr()
	}
	h.handlePacket(ctx, cPacket, metadata.Source, metadata.Destination)
}

func (h *ListenerHandler) handlePacket(ctx context.Context, cPacket *packet, source M.Socksaddr, destination M.Socksaddr) {
	cMetadata := acquirePacketMetadata(h.Type)
	cPacket.metadata = cMetadata
	if source.IsIP() && source.Fqdn == "" {
		assignUDPAddr(&cPacket.rawSrc, &cPacket.srcIP, source)
		cMetadata.RawSrcAddr = &cPacket.rawSrc
	}
	if destination.IsIP() && destination.Fqdn == "" {
		assignUDPAddr(&cPacket.rawDst, &cPacket.dstIP, destination)
		cMetadata.RawDstAddr = &cPacket.rawDst
	}
	applyPacketMetadataAddrs(cMetadata, destination, source, cPacket.InAddr())
	inbound.ApplyAdditions(cMetadata, h.Additions...)
	applyContextAdditions(ctx, cMetadata)

	h.Tunnel.HandleUDPPacket(cPacket, cMetadata)
}

func (h *ListenerHandler) NewError(ctx context.Context, err error) {
	log.Warnln("%s listener get error: %+v", h.Type.String(), err)
}

func (h *ListenerHandler) TypeMutation(typ C.Type) *ListenerHandler {
	handler := *h
	handler.Type = typ
	return &handler
}

func ShouldIgnorePacketError(err error) bool {
	// ignore simple error
	if E.IsTimeout(err) || E.IsClosed(err) || E.IsCanceled(err) {
		return true
	}
	return false
}

type packet struct {
	writer   *network.NetPacketWriter
	mutex    *sync.Mutex
	rAddr    net.Addr
	lAddr    net.Addr
	buff     *buf.Buffer
	metadata *C.Metadata
	rawSrc   net.UDPAddr
	rawDst   net.UDPAddr
	srcIP    [16]byte
	dstIP    [16]byte
}

var packetMetadataPool = sync.Pool{New: func() any { return new(C.Metadata) }}

func assignUDPAddr(dst *net.UDPAddr, ipStorage *[16]byte, addr M.Socksaddr) {
	addr = addr.Unwrap()
	dst.Port = int(addr.Port)
	dst.Zone = addr.Addr.Zone()
	switch {
	case addr.Addr.Is4():
		ip4 := addr.Addr.As4()
		copy(ipStorage[:4], ip4[:])
		dst.IP = ipStorage[:4]
	case addr.Addr.Is6():
		ip16 := addr.Addr.As16()
		copy(ipStorage[:], ip16[:])
		dst.IP = ipStorage[:]
	default:
		dst.IP = nil
		dst.Zone = ""
	}
}

func applyPacketMetadataAddrs(metadata *C.Metadata, destination, source M.Socksaddr, inAddr net.Addr) {
	applySocksDestination(metadata, destination)
	if source.IsIP() {
		src := source.Unwrap()
		metadata.SrcIP = src.Addr.Unmap()
		metadata.SrcPort = src.Port
	} else if source.Port != 0 {
		metadata.SrcPort = source.Port
	}
	applyInboundAddr(metadata, inAddr)
}

func applySocksDestination(metadata *C.Metadata, destination M.Socksaddr) {
	// Match Metadata.SetRemoteAddr: a valid IP wins; otherwise copy Fqdn as Host.
	// Do not use Socksaddr.IsFqdn() (net.isDomainName) — SetRemoteAddr accepts any Fqdn.
	if destination.IsIP() {
		dst := destination.Unwrap()
		metadata.DstIP = dst.Addr.Unmap()
		metadata.DstPort = dst.Port
		return
	}
	if destination.Fqdn != "" {
		metadata.Host = destination.Fqdn
		metadata.DstPort = destination.Port
		metadata.DstIP = netip.Addr{}
	}
}

func applyInboundAddr(metadata *C.Metadata, inAddr net.Addr) {
	if inAddr == nil {
		return
	}
	switch addr := inAddr.(type) {
	case *net.UDPAddr:
		if addr != nil {
			ap := addr.AddrPort()
			metadata.InIP = ap.Addr().Unmap()
			metadata.InPort = ap.Port()
		}
	case *net.TCPAddr:
		if addr != nil {
			ap := addr.AddrPort()
			metadata.InIP = ap.Addr().Unmap()
			metadata.InPort = ap.Port()
		}
	default:
		var tmp C.Metadata
		if err := tmp.SetRemoteAddr(inAddr); err == nil {
			metadata.InIP = tmp.DstIP
			metadata.InPort = tmp.DstPort
		}
	}
}

func acquirePacketMetadata(inboundType C.Type) *C.Metadata {
	metadata := packetMetadataPool.Get().(*C.Metadata)
	metadata.NetWork = C.UDP
	metadata.Type = inboundType
	return metadata
}

func releasePacketMetadata(metadata *C.Metadata) {
	*metadata = C.Metadata{}
	packetMetadataPool.Put(metadata)
}

func (c *packet) Data() []byte {
	return c.buff.Bytes()
}

// WriteBack wirtes UDP packet with source(ip, port) = `addr`
func (c *packet) WriteBack(b []byte, addr net.Addr) (n int, err error) {
	if addr == nil {
		err = errors.New("address is invalid")
		return
	}

	mutex := c.mutex
	writer := c.writer
	if mutex == nil || writer == nil {
		err = errors.New("writeBack to closed connection")
		return
	}

	mutex.Lock()
	defer mutex.Unlock()
	conn := *writer
	if conn == nil {
		err = errors.New("writeBack to closed connection")
		return
	}

	return conn.WriteTo(b, addr)
}

// LocalAddr returns the source IP/Port of UDP Packet
func (c *packet) LocalAddr() net.Addr {
	return c.rAddr
}

func (c *packet) Drop() {
	// Payload/metadata are one-shot. writer/mutex/rAddr are the WriteBack handle
	// captured by NAT (WriteBackTarget) and must outlive Drop.
	if c.buff != nil {
		c.buff.Release()
		c.buff = nil
	}
	if c.metadata != nil {
		releasePacketMetadata(c.metadata)
		c.metadata = nil
	}
}

func (c *packet) InAddr() net.Addr {
	return c.lAddr
}
