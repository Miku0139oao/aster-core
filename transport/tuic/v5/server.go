package v5

import (
	"bufio"
	"bytes"
	"fmt"
	"net"
	"sync"

	"github.com/Miku0139oao/aster-core/adapter/inbound"
	"github.com/Miku0139oao/aster-core/common/atomic"
	N "github.com/Miku0139oao/aster-core/common/net"
	"github.com/Miku0139oao/aster-core/common/xsync"
	C "github.com/Miku0139oao/aster-core/constant"
	"github.com/Miku0139oao/aster-core/transport/socks5"
	"github.com/Miku0139oao/aster-core/transport/tuic/types"

	"github.com/gofrs/uuid/v5"
	"github.com/metacubex/quic-go"
)

type ServerOption struct {
	HandleTcpFn func(conn net.Conn, addr socks5.Addr, additions ...inbound.Addition) error
	HandleUdpFn func(addr socks5.Addr, packet C.UDPPacket, additions ...inbound.Addition) error

	Users                 map[[16]byte]string
	MaxUdpRelayPacketSize int
}

func NewServerHandler(option *ServerOption, quicConn *quic.Conn, uuid uuid.UUID) types.ServerHandler {
	return &serverHandler{
		ServerOption: option,
		quicConn:     quicConn,
		uuid:         uuid,
		authCh:       make(chan struct{}),
	}
}

// maxUdpAssociations bounds the number of live UDP associations tracked per
// connection. ASSOC_IDs are chosen by the client and only removed on
// Dissociate, so the map needs a hard cap.
const maxUdpAssociations = 1024

type serverHandler struct {
	*ServerOption
	quicConn *quic.Conn
	uuid     uuid.UUID

	authCh   chan struct{}
	authOk   atomic.Bool
	authUUID atomic.TypedValue[string]
	authOnce sync.Once

	udpInputMap xsync.Map[uint16, *serverUDPInput]
	udpInputMu  sync.Mutex
	// deFragger is shared by all associations of this connection so fragment
	// reassembly memory is bounded per connection, not per client-chosen
	// ASSOC_ID.
	deFragger
}

func (s *serverHandler) AuthOk() bool {
	return s.authOk.Load()
}

func (s *serverHandler) HandleTimeout() {
	s.authOnce.Do(func() {
		_ = s.quicConn.CloseWithError(AuthenticationTimeout, "AuthenticationTimeout")
		s.authOk.Store(false)
		close(s.authCh)
	})
}

func (s *serverHandler) HandleMessage(message []byte) (err error) {
	reader := bytes.NewBuffer(message)
	commandHead, err := ReadCommandHead(reader)
	if err != nil {
		return
	}
	switch commandHead.TYPE {
	case PacketType:
		// Authenticate before decoding the body: its SIZE field is
		// attacker-controlled and must not drive allocations pre-auth.
		<-s.authCh
		if !s.authOk.Load() {
			return
		}
		var packet Packet
		packet, err = ReadPacketWithHead(commandHead, reader)
		if err != nil {
			return
		}
		return s.parsePacket(&packet, types.NATIVE)
	case HeartbeatType:
		_, err = ReadHeartbeatWithHead(commandHead, reader)
		if err != nil {
			return
		}
	}
	return
}

// udpInput returns the association state for assocId, creating it if the
// per-connection association cap allows. It returns nil when the cap is reached.
func (s *serverHandler) udpInput(assocId uint16) *serverUDPInput {
	if input, ok := s.udpInputMap.Load(assocId); ok {
		return input
	}
	s.udpInputMu.Lock()
	defer s.udpInputMu.Unlock()
	if input, ok := s.udpInputMap.Load(assocId); ok {
		return input
	}
	if s.udpInputMap.Size() >= maxUdpAssociations {
		return nil
	}
	input := &serverUDPInput{}
	s.udpInputMap.Store(assocId, input)
	return input
}

func (s *serverHandler) dissociate(assocId uint16) {
	s.udpInputMu.Lock()
	defer s.udpInputMu.Unlock()
	if input, loaded := s.udpInputMap.LoadAndDelete(assocId); loaded {
		input.writeClosed.Store(true)
	}
}

func (s *serverHandler) parsePacket(packet *Packet, udpRelayMode types.UdpRelayMode) (err error) {
	<-s.authCh
	if !s.authOk.Load() {
		return
	}
	var assocId uint16

	assocId = packet.ASSOC_ID

	input := s.udpInput(assocId)
	if input == nil || input.writeClosed.Load() {
		return nil
	}
	packetPtr := s.deFragger.FeedKey(uint32(assocId)<<16|uint32(packet.PKT_ID), packet)
	if packetPtr == nil {
		return
	}

	pc := &quicStreamPacketConn{
		connId:                assocId,
		quicConn:              s.quicConn,
		udpRelayMode:          udpRelayMode,
		maxUdpRelayPacketSize: s.MaxUdpRelayPacketSize,
		deferQuicConnFn:       nil,
		closeDeferFn:          nil,
		writeClosed:           &input.writeClosed,
	}

	return s.HandleUdpFn(packetPtr.ADDR.SocksAddr(), &serverUDPPacket{
		pc:     pc,
		packet: packetPtr,
		rAddr:  N.NewCustomAddr("tuic", fmt.Sprintf("tuic-%s-%d", s.uuid, assocId), s.quicConn.RemoteAddr()), // for tunnel's handleUDPConn
	}, inbound.WithInUser(s.authUUID.Load()))
}

func (s *serverHandler) HandleStream(conn *N.BufferedConn) (err error) {
	connect, err := ReadConnect(conn)
	if err != nil {
		_ = conn.Close()
		return err
	}
	<-s.authCh
	if !s.authOk.Load() {
		return conn.Close()
	}

	err = s.HandleTcpFn(conn, connect.ADDR.SocksAddr(), inbound.WithInUser(s.authUUID.Load()))
	if err != nil {
		_ = conn.Close()
		return err
	}
	return
}

func (s *serverHandler) HandleUniStream(reader *bufio.Reader) (err error) {
	commandHead, err := ReadCommandHead(reader)
	if err != nil {
		return
	}
	switch commandHead.TYPE {
	case AuthenticateType:
		var authenticate Authenticate
		authenticate, err = ReadAuthenticateWithHead(commandHead, reader)
		if err != nil {
			return
		}
		authOk := false
		var authUUID uuid.UUID
		var token [32]byte
		if password, ok := s.Users[authenticate.UUID]; ok {
			token, err = GenToken(s.quicConn.ConnectionState(), authenticate.UUID, password)
			if err != nil {
				return
			}
			if token == authenticate.TOKEN {
				authOk = true
				authUUID = authenticate.UUID
			}
		}
		s.authOnce.Do(func() {
			if !authOk {
				_ = s.quicConn.CloseWithError(AuthenticationFailed, "AuthenticationFailed")
			}
			s.authOk.Store(authOk)
			s.authUUID.Store(authUUID.String())
			close(s.authCh)
		})
	case PacketType:
		// Authenticate before decoding the body: its SIZE field is
		// attacker-controlled and must not drive allocations pre-auth.
		<-s.authCh
		if !s.authOk.Load() {
			return
		}
		var packet Packet
		packet, err = ReadPacketWithHead(commandHead, reader)
		if err != nil {
			return
		}
		return s.parsePacket(&packet, types.QUIC)
	case DissociateType:
		<-s.authCh
		if !s.authOk.Load() {
			return
		}
		var disassociate Dissociate
		disassociate, err = ReadDissociateWithHead(commandHead, reader)
		if err != nil {
			return
		}
		s.dissociate(disassociate.ASSOC_ID)
	}
	return
}

type serverUDPInput struct {
	writeClosed atomic.Bool
}

type serverUDPPacket struct {
	pc     *quicStreamPacketConn
	packet *Packet
	rAddr  net.Addr
}

func (s *serverUDPPacket) InAddr() net.Addr {
	return s.pc.LocalAddr()
}

func (s *serverUDPPacket) LocalAddr() net.Addr {
	return s.rAddr
}

func (s *serverUDPPacket) Data() []byte {
	return s.packet.DATA
}

func (s *serverUDPPacket) WriteBack(b []byte, addr net.Addr) (n int, err error) {
	return s.pc.WriteTo(b, addr)
}

func (s *serverUDPPacket) Drop() {
	s.packet.DATA = nil
}

var (
	_ C.UDPPacket       = (*serverUDPPacket)(nil)
	_ C.UDPPacketInAddr = (*serverUDPPacket)(nil)
)
