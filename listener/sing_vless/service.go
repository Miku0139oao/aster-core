package sing_vless

// copy and modify from https://github.com/SagerNet/sing-vmess/tree/3c1cf255413250b09a57e4ecdf1def1fa505e3cc/vless

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"sync"
	"sync/atomic"

	"github.com/Miku0139oao/aster-core/common/utils"
	"github.com/Miku0139oao/aster-core/transport/vless"
	"github.com/Miku0139oao/aster-core/transport/vless/vision"

	"github.com/gofrs/uuid/v5"
	"github.com/metacubex/sing-vmess"
	"github.com/metacubex/sing/common/auth"
	"github.com/metacubex/sing/common/buf"
	"github.com/metacubex/sing/common/bufio"
	E "github.com/metacubex/sing/common/exceptions"
	M "github.com/metacubex/sing/common/metadata"
	N "github.com/metacubex/sing/common/network"
	"google.golang.org/protobuf/proto"
)

type Service[T comparable] struct {
	users       atomic.Pointer[userSnapshot[T]]
	usersMu     sync.Mutex
	closed      atomic.Bool
	pending     sync.Map
	connections sync.Map
	handler     Handler
}

type userSnapshot[T comparable] struct {
	byUUID map[[16]byte]userCredential[T]
}

type userCredential[T comparable] struct {
	user T
	flow string
}

type Handler interface {
	N.TCPConnectionHandler
	N.UDPConnectionHandler
	E.Handler
}

func NewService[T comparable](handler Handler) *Service[T] {
	service := &Service[T]{
		handler: handler,
	}
	service.users.Store(&userSnapshot[T]{byUUID: map[[16]byte]userCredential[T]{}})
	return service
}

func (s *Service[T]) UpdateUsers(userList []T, userUUIDList []string, userFlowList []string) error {
	if len(userList) != len(userUUIDList) || len(userList) != len(userFlowList) {
		return errors.New("vless user, UUID, and flow lists must have equal lengths")
	}
	userMap := make(map[[16]byte]userCredential[T], len(userList))
	for i, userName := range userList {
		userID := utils.UUIDMap(userUUIDList[i])
		if _, exists := userMap[userID]; exists {
			return fmt.Errorf("duplicate VLESS UUID: %s", userUUIDList[i])
		}
		userMap[userID] = userCredential[T]{user: userName, flow: userFlowList[i]}
	}
	s.usersMu.Lock()
	if s.closed.Load() {
		s.usersMu.Unlock()
		return net.ErrClosed
	}
	snapshot := &userSnapshot[T]{byUUID: userMap}
	s.users.Store(snapshot)
	pendingConnections := s.removePendingConnectionsLocked()
	invalidConnections := s.removeInvalidConnectionsLocked(snapshot)
	s.usersMu.Unlock()
	closeNetConnections(pendingConnections)
	closeNetConnections(invalidConnections)
	return nil
}

func (s *Service[T]) Close() {
	s.usersMu.Lock()
	s.closed.Store(true)
	snapshot := &userSnapshot[T]{byUUID: map[[16]byte]userCredential[T]{}}
	s.users.Store(snapshot)
	pendingConnections := s.removePendingConnectionsLocked()
	activeConnections := s.removeInvalidConnectionsLocked(snapshot)
	s.usersMu.Unlock()
	closeNetConnections(pendingConnections)
	closeNetConnections(activeConnections)
}

type pendingConnection struct {
	conn net.Conn
}

type activeConnection[T comparable] struct {
	conn       net.Conn
	uuid       [16]byte
	credential userCredential[T]
}

func (s *Service[T]) CloseConnections() {
	s.usersMu.Lock()
	connections := s.removeInvalidConnectionsLocked(&userSnapshot[T]{byUUID: map[[16]byte]userCredential[T]{}})
	s.usersMu.Unlock()
	closeNetConnections(connections)
}

func (s *Service[T]) removePendingConnectionsLocked() (connections []net.Conn) {
	s.pending.Range(func(key, _ any) bool {
		s.pending.Delete(key)
		connections = append(connections, key.(*pendingConnection).conn)
		return true
	})
	return connections
}

func (s *Service[T]) removeInvalidConnectionsLocked(snapshot *userSnapshot[T]) (connections []net.Conn) {
	s.connections.Range(func(key, _ any) bool {
		active := key.(*activeConnection[T])
		credential, valid := snapshot.byUUID[active.uuid]
		if valid && credential == active.credential {
			return true
		}
		s.connections.Delete(key)
		connections = append(connections, active.conn)
		return true
	})
	return connections
}

func closeNetConnections(connections []net.Conn) {
	for _, conn := range connections {
		_ = conn.Close()
	}
}

func (s *Service[T]) trackPendingConnection(conn net.Conn) (*pendingConnection, error) {
	s.usersMu.Lock()
	defer s.usersMu.Unlock()
	if s.closed.Load() {
		return nil, net.ErrClosed
	}
	pending := &pendingConnection{conn: conn}
	s.pending.Store(pending, struct{}{})
	return pending, nil
}

func (s *Service[T]) untrackPendingConnection(pending *pendingConnection) {
	s.pending.Delete(pending)
}

var _ N.TCPConnectionHandler = (*Service[int])(nil)

func (s *Service[T]) NewConnection(ctx context.Context, conn net.Conn, metadata M.Metadata) error {
	pending, err := s.trackPendingConnection(conn)
	if err != nil {
		return err
	}
	defer s.untrackPendingConnection(pending)
	return s.newConnection(ctx, conn, metadata, pending)
}

func (s *Service[T]) newConnection(ctx context.Context, conn net.Conn, metadata M.Metadata, pending *pendingConnection) error {
	var version uint8
	err := binary.Read(conn, binary.BigEndian, &version)
	if err != nil {
		return err
	}
	if version != vless.Version {
		return E.New("unknown version: ", version)
	}

	var requestUUID [16]byte
	_, err = io.ReadFull(conn, requestUUID[:])
	if err != nil {
		return err
	}

	var addonsLen uint8
	err = binary.Read(conn, binary.BigEndian, &addonsLen)
	if err != nil {
		return err
	}

	var addons vless.Addons
	if addonsLen > 0 {
		addonsBytes := make([]byte, addonsLen)
		_, err = io.ReadFull(conn, addonsBytes)
		if err != nil {
			return err
		}

		err = proto.Unmarshal(addonsBytes, &addons)
		if err != nil {
			return err
		}
	}

	var command byte
	err = binary.Read(conn, binary.BigEndian, &command)
	if err != nil {
		return err
	}

	var destination M.Socksaddr
	if command != vless.CommandMux {
		destination, err = vmess.AddressSerializer.ReadAddrPort(conn)
		if err != nil {
			return err
		}
	}

	snapshot := s.users.Load()
	credential, loaded := snapshot.byUUID[requestUUID]
	if !loaded {
		return E.New("unknown UUID: ", uuid.FromBytesOrNil(requestUUID[:]))
	}
	ctx = auth.ContextWithUser(ctx, credential.user)
	metadata.Destination = destination

	userFlow := credential.flow
	requestFlow := addons.Flow
	if requestFlow != userFlow && requestFlow != "" {
		return E.New("flow mismatch: expected ", flowName(userFlow), ", but got ", flowName(requestFlow))
	}

	responseConn := &serverConn{ExtendedConn: bufio.NewExtendedConn(conn)}
	switch requestFlow {
	case vless.XRV:
		conn, err = vision.NewConn(responseConn, conn, requestUUID)
		if err != nil {
			return E.Cause(err, "initialize vision")
		}
	case "":
		conn = responseConn
	default:
		return E.New("unknown flow: ", requestFlow)
	}
	s.usersMu.Lock()
	currentCredential, valid := s.users.Load().byUUID[requestUUID]
	_, pendingActive := s.pending.Load(pending)
	if s.closed.Load() || !pendingActive || !valid || currentCredential != credential {
		s.usersMu.Unlock()
		_ = pending.conn.Close()
		return errors.New("vless credentials changed during authentication")
	}
	s.pending.Delete(pending)
	active := &activeConnection[T]{conn: pending.conn, uuid: requestUUID, credential: credential}
	s.connections.Store(active, struct{}{})
	s.usersMu.Unlock()
	defer s.connections.Delete(active)
	switch command {
	case vless.CommandTCP:
		return s.handler.NewConnection(ctx, conn, metadata)
	case vless.CommandUDP:
		if requestFlow == vless.XRV {
			return E.New(vless.XRV, " flow does not support UDP")
		}
		return s.handler.NewPacketConnection(ctx, newServerPacketConn(bufio.NewExtendedConn(conn), destination), metadata)
	case vless.CommandMux:
		// Pass the connection on under the address reserved for mux instead of
		// serving it here. The handler then learns that authentication is over
		// before the client opens its first stream.
		metadata.Destination = vmess.MuxDestination
		return s.handler.NewConnection(ctx, conn, metadata)
	default:
		return E.New("unknown command: ", command)
	}
}

func flowName(value string) string {
	if value == "" {
		return "none"
	}
	return value
}

type serverConn struct {
	N.ExtendedConn
	responseWritten bool
}

func (c *serverConn) Write(b []byte) (n int, err error) {
	if !c.responseWritten {
		buffer := buf.NewSize(2 + len(b))
		buffer.WriteByte(vless.Version)
		buffer.WriteByte(0)
		buffer.Write(b)
		_, err = c.ExtendedConn.Write(buffer.Bytes())
		buffer.Release()
		if err == nil {
			n = len(b)
		}
		c.responseWritten = true
		return
	}
	return c.ExtendedConn.Write(b)
}

func (c *serverConn) WriteBuffer(buffer *buf.Buffer) error {
	if !c.responseWritten {
		header := buffer.ExtendHeader(2)
		header[0] = vless.Version
		header[1] = 0
		c.responseWritten = true
	}
	return c.ExtendedConn.WriteBuffer(buffer)
}

func (c *serverConn) FrontHeadroom() int {
	if c.responseWritten {
		return 0
	}
	return 2
}

func (c *serverConn) ReaderReplaceable() bool {
	return true
}

func (c *serverConn) WriterReplaceable() bool {
	return c.responseWritten
}

func (c *serverConn) NeedAdditionalReadDeadline() bool {
	return true
}

func (c *serverConn) Upstream() any {
	return c.ExtendedConn
}

type serverPacketConn struct {
	N.ExtendedConn
	destination     M.Socksaddr
	cachedAddr      net.Addr
	readWaitOptions N.ReadWaitOptions
}

func newServerPacketConn(conn N.ExtendedConn, destination M.Socksaddr) *serverPacketConn {
	c := &serverPacketConn{ExtendedConn: conn, destination: destination}
	if destination.IsFqdn() {
		c.cachedAddr = destination
	} else {
		c.cachedAddr = destination.UDPAddr()
	}
	return c
}

func readPacketLength(r io.Reader) (uint16, error) {
	var header [2]byte
	_, err := io.ReadFull(r, header[:])
	if err != nil {
		return 0, err
	}
	return binary.BigEndian.Uint16(header[:]), nil
}

// readPayload reads a payload of packetLen bytes into buffer. Like a UDP socket,
// it truncates a packet that does not fit and drops the rest, so that the next
// read starts at a packet boundary.
func (c *serverPacketConn) readPayload(buffer *buf.Buffer, packetLen int) error {
	size := min(packetLen, buffer.FreeLen())
	if _, err := buffer.ReadFullFrom(c.ExtendedConn, size); err != nil {
		return err
	}
	return discardPayload(c.ExtendedConn, packetLen-size)
}

// discardPayload drops the n bytes of a packet that did not fit.
func discardPayload(r io.Reader, n int) error {
	if n <= 0 {
		return nil
	}
	_, err := io.CopyN(io.Discard, r, int64(n))
	return err
}

func (c *serverPacketConn) InitializeReadWaiter(options N.ReadWaitOptions) (needCopy bool) {
	c.readWaitOptions = options
	return false
}

func (c *serverPacketConn) WaitReadPacket() (buffer *buf.Buffer, destination M.Socksaddr, err error) {
	packetLen, err := readPacketLength(c.ExtendedConn)
	if err != nil {
		return
	}

	buffer = c.readWaitOptions.NewPacketBuffer()
	err = c.readPayload(buffer, int(packetLen))
	if err != nil {
		buffer.Release()
		return
	}
	c.readWaitOptions.PostReturn(buffer)

	destination = c.destination
	return
}

func (c *serverPacketConn) ReadFrom(p []byte) (n int, addr net.Addr, err error) {
	packetLen, err := readPacketLength(c.ExtendedConn)
	if err != nil {
		return
	}
	size := min(int(packetLen), len(p))
	n, err = io.ReadFull(c.ExtendedConn, p[:size])
	if err != nil {
		return
	}
	err = discardPayload(c.ExtendedConn, int(packetLen)-size)
	if err != nil {
		return
	}
	addr = c.cachedAddr
	return
}

// WriteTo sends a length-prefixed datagram in a single write.
//
// It used to write the 2-byte prefix and then the payload as two separate
// Write calls. Over TLS (and QUIC or any framing transport) that is two
// records, two AEAD seals and two syscalls per datagram. WritePacket above
// already builds one buffer; do the same here.
func (c *serverPacketConn) WriteTo(p []byte, addr net.Addr) (n int, err error) {
	// Reserve headroom for the length prefix and for the headers of everything
	// below: the first response carries the VLESS response header, and framing
	// transports such as WebSocket prepend theirs to every write.
	headroom := N.CalculateFrontHeadroom(c)
	buffer := buf.NewSize(headroom + len(p))
	defer buffer.Release()
	buffer.Resize(headroom, 0)
	if _, err = buffer.Write(p); err != nil {
		return
	}
	binary.BigEndian.PutUint16(buffer.ExtendHeader(2), uint16(len(p)))
	if err = c.ExtendedConn.WriteBuffer(buffer); err != nil {
		return
	}
	return len(p), nil
}

func (c *serverPacketConn) ReadPacket(buffer *buf.Buffer) (destination M.Socksaddr, err error) {
	packetLen, err := readPacketLength(c.ExtendedConn)
	if err != nil {
		return
	}

	err = c.readPayload(buffer, int(packetLen))
	if err != nil {
		return
	}

	destination = c.destination
	return
}

func (c *serverPacketConn) WritePacket(buffer *buf.Buffer, destination M.Socksaddr) error {
	packetLen := buffer.Len()
	binary.BigEndian.PutUint16(buffer.ExtendHeader(2), uint16(packetLen))
	return c.ExtendedConn.WriteBuffer(buffer)
}

func (c *serverPacketConn) FrontHeadroom() int {
	return 2
}

func (c *serverPacketConn) NeedAdditionalReadDeadline() bool {
	return true
}

func (c *serverPacketConn) Upstream() any {
	return c.ExtendedConn
}
