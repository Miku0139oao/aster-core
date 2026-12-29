package openvpn

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"sync"
	"time"

	"github.com/Miku0139oao/aster-core/common/pool"
)

// controlRecvWindow bounds how far ahead of the expected reliable MessageID
// out-of-order control packets may be buffered.
const controlRecvWindow = uint32(64)

const (
	// controlReplayWindow is the sliding window for the long-form control
	// channel packet ID (tls-auth / tls-crypt), matching OpenVPN's default
	// --replay-window sequence backtrack of 64.
	controlReplayWindow = 64
	// controlReplayTimeTolerance bounds how far the timestamp of the first
	// authenticated control packet may deviate from the local clock. OpenVPN
	// keeps the timestamp constant for the lifetime of a TLS session, so it is
	// only useful as a freshness check at session start (rejecting captured
	// packets replayed from an older session).
	controlReplayTimeTolerance = 5 * time.Minute
	// maxPendingControlMessages bounds the unacknowledged control packets
	// retained for retransmission in one key epoch.
	maxPendingControlMessages = 256
)

var errControlPendingLimit = errors.New("too many unacknowledged openvpn control packets")

// controlReplayState is the long-form packet ID replay state for inbound
// control packets protected by tls-auth or tls-crypt. Like OpenVPN's
// tls_wrap packet_id state it lasts for the whole TLS session (it is not reset
// by soft resets, which reuse the same tls_session).
type controlReplayState struct {
	initialized bool
	unixTime    uint32
	highest     uint32
	window      uint64
}

type PacketIO interface {
	ReadPacket(ctx context.Context) ([]byte, error)
	WritePacket(ctx context.Context, packet []byte) error
	Close() error
	LocalAddr() net.Addr
	RemoteAddr() net.Addr
}

type ControlChannel struct {
	io     PacketIO
	crypt  ControlCryptor
	clock  func() time.Time
	keyID  uint8
	local  SessionID
	remote SessionID

	mu            sync.Mutex
	sendPacketID  uint32
	sendTime      uint32
	sendMessage   uint32
	recvMessage   uint32
	ackPending    []uint32
	pending       map[uint32]*ControlPacket
	recvPending   map[uint32]*ControlPacket
	readDeadline  time.Time
	writeDeadline time.Time

	// replay holds the tls-auth/tls-crypt packet ID replay state of the
	// inbound direction.
	replay controlReplayState

	// softResetRecv records a server-initiated soft reset consumed by the
	// watch path. Its reliable MessageID is the first message of the new key
	// epoch and must be acknowledged when the reply soft reset is sent.
	softResetRecv  bool
	softResetKeyID uint8
	softResetMsgID uint32
}

func NewControlChannel(io PacketIO, crypt ControlCryptor, local SessionID) *ControlChannel {
	return &ControlChannel{
		io:          io,
		crypt:       crypt,
		clock:       time.Now,
		local:       local,
		pending:     make(map[uint32]*ControlPacket),
		recvPending: make(map[uint32]*ControlPacket),
	}
}

func (c *ControlChannel) LocalSessionID() SessionID {
	return c.local
}

func (c *ControlChannel) RemoteSessionID() SessionID {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.remote
}

func (c *ControlChannel) SetRemoteSessionID(id SessionID) {
	c.mu.Lock()
	c.remote = id
	c.mu.Unlock()
}

func (c *ControlChannel) SendReset(ctx context.Context) error {
	opcode := PControlHardResetClientV2
	if _, isTLSCryptV2 := c.crypt.(*TLSCryptV2); isTLSCryptV2 {
		opcode = PControlHardResetClientV3
	}
	_, err := c.Send(ctx, opcode, nil)
	return err
}

// KeyID returns the current control-channel key epoch. Data packets must be
// labeled with the epoch their keys were derived under, so the data channel
// must be rebuilt with whatever this returns after a soft reset.
func (c *ControlChannel) KeyID() uint8 {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.keyID
}

// errSoftResetSameEpoch is returned when a soft reset would not move the
// control channel to a new key epoch.
var errSoftResetSameEpoch = errors.New("soft reset key epoch equals current epoch")

// nextSoftResetKeyID returns the key epoch that follows keyID for a rekey soft
// reset. OpenVPN's key_state_init increments session->key_id modulo 8 but skips
// 0, so rekey epochs cycle 1..7 and then restart at 1; key id 0 is only used for
// the initial key epoch.
func nextSoftResetKeyID(keyID uint8) uint8 {
	next := (keyID + 1) & KeyIDMask
	if next == 0 {
		next = 1
	}
	return next
}

// SendSoftReset sends a P_CONTROL_SOFT_RESET_V1 for a client-initiated rekey,
// advancing the key ID to the next epoch. Called during TLS renegotiation
// (rekey) to transition to a new key epoch. The old pending/recvPending maps
// are cleared because they belong to the previous key epoch; the message
// counters are reset for the new epoch.
func (c *ControlChannel) SendSoftReset(ctx context.Context) error {
	c.mu.Lock()
	nextKeyID := nextSoftResetKeyID(c.keyID)
	c.mu.Unlock()
	return c.SendSoftResetTo(ctx, nextKeyID)
}

// SendSoftResetTo sends a P_CONTROL_SOFT_RESET_V1 at targetKeyID and adopts
// that key epoch. A server-initiated rekey must be answered at the epoch the
// server advertised in its soft reset. The old pending/recvPending maps are
// cleared because they belong to the previous key epoch; the message counters
// are reset for the new epoch. If the watch path consumed the server's soft
// reset for this epoch, its reliable MessageID is acknowledged in the reply
// and the receive counter continues after it.
func (c *ControlChannel) SendSoftResetTo(ctx context.Context, targetKeyID uint8) error {
	targetKeyID &= KeyIDMask
	c.mu.Lock()
	if targetKeyID == c.keyID {
		c.mu.Unlock()
		return errSoftResetSameEpoch
	}
	c.keyID = targetKeyID
	c.sendMessage = 0
	c.recvMessage = 0
	c.ackPending = nil
	if c.softResetRecv && c.softResetKeyID == targetKeyID {
		// The server's soft reset is message 0 of the new epoch; its next
		// control packet (e.g. TLS ServerHello) uses message ID 1.
		c.recvMessage = c.softResetMsgID + 1
		c.ackPending = appendAck(c.ackPending, c.softResetMsgID)
	}
	c.softResetRecv = false
	c.pending = make(map[uint32]*ControlPacket)
	c.recvPending = make(map[uint32]*ControlPacket)
	c.mu.Unlock()
	_, err := c.Send(ctx, PControlSoftResetV1, nil)
	return err
}

func (c *ControlChannel) Send(ctx context.Context, opcode Opcode, payload []byte) (uint32, error) {
	if !opcode.HasMessageID() {
		return 0, fmt.Errorf("opcode %s cannot carry a reliable message", opcode)
	}

	c.mu.Lock()
	if len(c.pending) >= maxPendingControlMessages {
		c.mu.Unlock()
		return 0, errControlPendingLimit
	}
	messageID := c.sendMessage
	c.sendMessage++
	packet := &ControlPacket{
		Opcode:           opcode,
		KeyID:            c.keyID,
		LocalSession:     c.local,
		AckIDs:           append([]uint32(nil), c.ackPending...),
		AckRemoteSession: c.remote,
		MessageID:        messageID,
		Payload:          cloneBytes(payload),
	}
	c.ackPending = nil
	c.pending[messageID] = packet
	c.mu.Unlock()

	if err := c.writeControlPacket(ctx, packet); err != nil {
		return 0, err
	}
	return messageID, nil
}

func (c *ControlChannel) SendAck(ctx context.Context) error {
	c.mu.Lock()
	if len(c.ackPending) == 0 {
		c.mu.Unlock()
		return nil
	}
	packet := &ControlPacket{
		Opcode:           PAckV1,
		KeyID:            c.keyID,
		LocalSession:     c.local,
		AckIDs:           append([]uint32(nil), c.ackPending...),
		AckRemoteSession: c.remote,
	}
	c.ackPending = nil
	c.mu.Unlock()
	return c.writeControlPacket(ctx, packet)
}

func (c *ControlChannel) Read(ctx context.Context) (*ControlPacket, error) {
	return c.read(ctx, false)
}

// waitForSoftReset waits for a server-initiated rekey soft reset and returns
// the key epoch advertised by the server.
func (c *ControlChannel) waitForSoftReset(ctx context.Context) (uint8, error) {
	for {
		packet, err := c.read(ctx, true)
		if err != nil {
			return 0, err
		}
		if packet.Opcode == PControlSoftResetV1 {
			return packet.KeyID & KeyIDMask, nil
		}
		if err := c.SendAck(ctx); err != nil {
			return 0, err
		}
	}
}

func (c *ControlChannel) read(ctx context.Context, watchSoftReset bool) (*ControlPacket, error) {
	for {
		c.mu.Lock()
		if packet, ok := c.recvPending[c.recvMessage]; ok {
			if watchSoftReset {
				softReset, valid := c.classifyWatchPacketLocked(packet)
				if !valid {
					delete(c.recvPending, c.recvMessage)
					c.mu.Unlock()
					continue
				}
				if softReset {
					delete(c.recvPending, c.recvMessage)
					c.noteSoftResetLocked(packet)
					c.mu.Unlock()
					return packet, nil
				}
			}
			delete(c.recvPending, c.recvMessage)
			c.recvMessage++
			c.mu.Unlock()
			return packet, nil
		}
		c.mu.Unlock()

		raw, pooled, err := c.readRawControlPacket(ctx)
		if err != nil {
			return nil, err
		}
		packet, packetID, unixTime, err := DecodeControlPacket(c.crypt, raw)
		releasePooledPacket(raw, pooled)
		if err != nil {
			if watchSoftReset {
				continue
			}
			return nil, err
		}

		// Replay protection for the long-form packet ID authenticated by
		// tls-auth / tls-crypt. Mirrors OpenVPN's crypto_check_replay: one
		// sliding sequence window and timestamp for the whole TLS session.
		if c.crypt != nil {
			c.mu.Lock()
			foreignSession := c.remote != (SessionID{}) && packet.LocalSession != c.remote
			accepted := !foreignSession && c.acceptControlPacketIDLocked(packetID, unixTime)
			c.mu.Unlock()
			if foreignSession || !accepted {
				continue
			}
		}

		if watchSoftReset {
			c.mu.Lock()
			softReset, valid := c.classifyWatchPacketLocked(packet)
			if valid && softReset {
				c.noteSoftResetLocked(packet)
			}
			c.mu.Unlock()
			if !valid {
				continue
			}
			if softReset {
				return packet, nil
			}
		}

		var deliver *ControlPacket
		sendAck := false

		c.mu.Lock()
		if c.remote == (SessionID{}) && packet.LocalSession != c.local {
			c.remote = packet.LocalSession
		}
		if c.remote != (SessionID{}) && packet.LocalSession != c.remote {
			// Packet from another session (stale peer, spoofed/replayed
			// packet): ignore without touching reliable state.
			c.mu.Unlock()
			continue
		}
		if packet.KeyID != c.keyID {
			// Packet from another key epoch. A legitimate server-initiated
			// rekey soft reset is consumed by the watch path above, never here.
			c.mu.Unlock()
			continue
		}
		if len(packet.AckIDs) > 0 && packet.AckRemoteSession == c.local {
			for _, ackID := range packet.AckIDs {
				delete(c.pending, ackID)
			}
		}
		if packet.Opcode.HasMessageID() {
			c.ackPending = appendAck(c.ackPending, packet.MessageID)
		}

		switch {
		case packet.Opcode == PAckV1:
		case !packet.Opcode.HasMessageID():
			deliver = packet
		case packet.MessageID < c.recvMessage:
			sendAck = true
		case packet.MessageID == c.recvMessage:
			deliver = packet
			c.recvMessage++
		default:
			// Bounded reliable receive window: never retain out-of-order
			// packets far beyond the expected MessageID.
			if packet.MessageID-c.recvMessage < controlRecvWindow {
				if _, exists := c.recvPending[packet.MessageID]; !exists {
					c.recvPending[packet.MessageID] = packet
				}
				sendAck = true
			}
		}

		c.mu.Unlock()

		if deliver != nil {
			return deliver, nil
		}
		if sendAck {
			if err := c.SendAck(ctx); err != nil {
				return nil, err
			}
		}
	}
}

// classifyWatchPacketLocked keeps packets from another session or key epoch
// out of the established control channel. c.mu must be held by the caller.
func (c *ControlChannel) classifyWatchPacketLocked(packet *ControlPacket) (softReset bool, valid bool) {
	if c.remote == (SessionID{}) || packet.LocalSession != c.remote {
		return false, false
	}
	if packet.Opcode == PControlSoftResetV1 {
		// A server-initiated rekey advertises the next key epoch in the soft
		// reset header. Accept only the next epoch so duplicate, retransmitted
		// or replayed soft resets are ignored; the advertised epoch is adopted
		// by SendSoftResetTo once the rekey completes.
		nextEpoch := nextSoftResetKeyID(c.keyID)
		accept := packet.KeyID&KeyIDMask == nextEpoch
		return accept, accept
	}
	return false, packet.KeyID == c.keyID
}

// noteSoftResetLocked records the reliable MessageID of a server soft reset
// consumed by the watch path. c.mu must be held by the caller.
func (c *ControlChannel) noteSoftResetLocked(packet *ControlPacket) {
	c.softResetRecv = true
	c.softResetKeyID = packet.KeyID & KeyIDMask
	c.softResetMsgID = packet.MessageID
}

// acceptControlPacketIDLocked validates and records the long-form packet ID
// and timestamp of an authenticated control packet. Mirrors OpenVPN's
// packet_id_test: duplicate IDs and timestamps going backwards are rejected
// (replays), while a newer timestamp starts a new sequence window. c.mu must
// be held by the caller and c.crypt must be non-nil.
func (c *ControlChannel) acceptControlPacketIDLocked(packetID, unixTime uint32) bool {
	if packetID == 0 {
		return false
	}
	state := &c.replay
	if !state.initialized {
		// OpenVPN keeps the timestamp constant for the whole TLS session, so
		// freshness can only be judged when the session starts. The peer
		// timestamp is anchored at our own session start (the hard reset we
		// sent): a captured packet replayed from an older session predates it,
		// while a legitimate peer whose session starts later than ours (e.g.
		// the hard reset was delayed by an outage) or whose clock runs ahead
		// must be accepted. Rejecting future timestamps would loop forever
		// because both sides keep their session timestamp on retransmissions.
		anchor := c.clock().Unix()
		if c.sendTime != 0 {
			anchor = int64(c.sendTime)
		}
		tolerance := int64(controlReplayTimeTolerance / time.Second)
		if anchor-int64(unixTime) > tolerance {
			return false
		}
		state.initialized = true
		state.unixTime = unixTime
		state.highest = packetID
		state.window = 1
		return true
	}
	switch {
	case unixTime < state.unixTime:
		// Timestamp went backwards: replay from an older sequence.
		return false
	case unixTime > state.unixTime:
		// A newer timestamp starts a new sequence window (OpenVPN allows the
		// peer's packet ID series to restart after a timestamp change).
		state.unixTime = unixTime
		state.highest = packetID
		state.window = 1
		return true
	}

	if packetID > state.highest {
		shift := packetID - state.highest
		if shift >= controlReplayWindow {
			state.window = 1
		} else {
			state.window = state.window<<shift | 1
		}
		state.highest = packetID
		return true
	}
	diff := state.highest - packetID
	if diff >= controlReplayWindow {
		return false
	}
	mask := uint64(1) << diff
	if state.window&mask != 0 {
		return false
	}
	state.window |= mask
	return true
}

func (c *ControlChannel) PendingMessages() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.pending)
}

func (c *ControlChannel) RetransmitPending(ctx context.Context) error {
	c.mu.Lock()
	packets := make([]*ControlPacket, 0, len(c.pending))
	for _, packet := range c.pending {
		cp := *packet
		cp.AckIDs = append([]uint32(nil), c.ackPending...)
		cp.AckRemoteSession = c.remote
		packets = append(packets, &cp)
	}
	if len(packets) > 0 {
		// The pending acknowledgements are carried by the retransmissions.
		c.ackPending = nil
	}
	c.mu.Unlock()

	for _, packet := range packets {
		if err := c.writeControlPacket(ctx, packet); err != nil {
			return err
		}
	}
	return nil
}

func (c *ControlChannel) writeControlPacket(ctx context.Context, packet *ControlPacket) error {
	c.mu.Lock()
	c.sendPacketID++
	packetID := c.sendPacketID
	// OpenVPN keeps the long-form packet ID timestamp constant for the whole
	// TLS session (packet_id_send_update only sets it when unset or on 32-bit
	// wrap); advancing it per packet would reset the peer's replay window.
	if c.sendTime == 0 {
		c.sendTime = uint32(c.clock().Unix())
	}
	unixTime := c.sendTime
	deadline := c.writeDeadline
	c.mu.Unlock()

	if !deadline.IsZero() {
		var cancel context.CancelFunc
		ctx, cancel = context.WithDeadline(ctx, deadline)
		defer cancel()
	}

	encoded, err := packet.Encode(c.crypt, packetID, unixTime)
	if err != nil {
		return err
	}
	if tlsCryptV2, ok := c.crypt.(*TLSCryptV2); ok &&
		packet.Opcode == PControlHardResetClientV3 && packet.MessageID == 0 {
		encoded = append(encoded, tlsCryptV2.WrappedClientKey()...)
	}
	return c.io.WritePacket(ctx, encoded)
}

func (c *ControlChannel) readRawControlPacket(ctx context.Context) ([]byte, bool, error) {
	c.mu.Lock()
	deadline := c.readDeadline
	c.mu.Unlock()

	if !deadline.IsZero() {
		var cancel context.CancelFunc
		ctx, cancel = context.WithDeadline(ctx, deadline)
		defer cancel()
	}

	return readPacketOwnedFromIO(ctx, c.io)
}

func (c *ControlChannel) SetDeadline(t time.Time) error {
	c.mu.Lock()
	c.readDeadline = t
	c.writeDeadline = t
	c.mu.Unlock()
	return nil
}

func (c *ControlChannel) SetReadDeadline(t time.Time) error {
	c.mu.Lock()
	c.readDeadline = t
	c.mu.Unlock()
	return nil
}

func (c *ControlChannel) SetWriteDeadline(t time.Time) error {
	c.mu.Lock()
	c.writeDeadline = t
	c.mu.Unlock()
	return nil
}

func appendAck(acks []uint32, ack uint32) []uint32 {
	for _, existing := range acks {
		if existing == ack {
			return acks
		}
	}
	return append(acks, ack)
}

type ControlConn struct {
	channel *ControlChannel
	readBuf []byte
	closed  bool
	mu      sync.Mutex
}

func NewControlConn(channel *ControlChannel) *ControlConn {
	return &ControlConn{channel: channel}
}

func (c *ControlConn) Read(b []byte) (int, error) {
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return 0, net.ErrClosed
	}
	if len(c.readBuf) > 0 {
		n := copy(b, c.readBuf)
		c.readBuf = c.readBuf[n:]
		c.mu.Unlock()
		return n, nil
	}
	c.mu.Unlock()

	for {
		packet, err := c.channel.Read(context.Background())
		if err != nil {
			return 0, err
		}
		if packet.Opcode != PControlV1 {
			if err := c.channel.SendAck(context.Background()); err != nil {
				return 0, err
			}
			continue
		}
		if err := c.channel.SendAck(context.Background()); err != nil {
			return 0, err
		}
		if len(packet.Payload) == 0 {
			continue
		}
		n := copy(b, packet.Payload)
		if n < len(packet.Payload) {
			c.mu.Lock()
			c.readBuf = append(c.readBuf, packet.Payload[n:]...)
			c.mu.Unlock()
		}
		return n, nil
	}
}

func (c *ControlConn) Write(b []byte) (int, error) {
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return 0, net.ErrClosed
	}
	c.mu.Unlock()

	if _, err := c.channel.Send(context.Background(), PControlV1, b); err != nil {
		return 0, err
	}
	return len(b), nil
}

func (c *ControlConn) Close() error {
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return nil
	}
	c.closed = true
	c.mu.Unlock()
	return c.channel.io.Close()
}

func (c *ControlConn) LocalAddr() net.Addr {
	return c.channel.io.LocalAddr()
}

func (c *ControlConn) RemoteAddr() net.Addr {
	return c.channel.io.RemoteAddr()
}

func (c *ControlConn) SetDeadline(t time.Time) error {
	return c.channel.SetDeadline(t)
}

func (c *ControlConn) SetReadDeadline(t time.Time) error {
	return c.channel.SetReadDeadline(t)
}

func (c *ControlConn) SetWriteDeadline(t time.Time) error {
	return c.channel.SetWriteDeadline(t)
}

type streamPacketIO struct {
	conn          net.Conn
	deadlineMu    sync.Mutex
	readDeadline  time.Time
	writeDeadline time.Time
}

type datagramPacketIO struct {
	conn          net.Conn
	deadlineMu    sync.Mutex
	readDeadline  time.Time
	writeDeadline time.Time

	// readMu guards readBuf. datagramPacketIO is normally read only by
	// PacketMux.Run, but direct ReadPacket callers can race with it.
	readMu  sync.Mutex
	readBuf []byte
}

func NewDatagramPacketIO(conn net.Conn) PacketIO {
	return &datagramPacketIO{conn: conn}
}

// readPacketOwned reads one datagram. The returned packet is a right-sized
// copy from the shared allocator with its own lifetime; when pooled is true
// the caller returns it with releasePooledPacket once finished. The 64 KiB
// read scratch is reused across datagrams because UDP conn.Read requires a
// buffer large enough for any datagram.
func (d *datagramPacketIO) readPacketOwned(ctx context.Context) ([]byte, bool, error) {
	if err := setReadDeadlineFromContext(d.conn, ctx, &d.deadlineMu, &d.readDeadline); err != nil {
		return nil, false, err
	}
	d.readMu.Lock()
	defer d.readMu.Unlock()
	if d.readBuf == nil {
		d.readBuf = make([]byte, 64*1024)
	}
	n, err := d.conn.Read(d.readBuf)
	if err != nil {
		return nil, false, contextIOError(ctx, err)
	}
	if n == 0 {
		return nil, false, nil
	}
	packet := pool.Get(n)
	copy(packet, d.readBuf[:n])
	return packet, true, nil
}

func (d *datagramPacketIO) ReadPacket(ctx context.Context) ([]byte, error) {
	packet, _, err := d.readPacketOwned(ctx)
	return packet, err
}

func (d *datagramPacketIO) WritePacket(ctx context.Context, packet []byte) error {
	if err := setWriteDeadlineFromContext(d.conn, ctx, &d.deadlineMu, &d.writeDeadline); err != nil {
		return err
	}
	_, err := d.conn.Write(packet)
	return contextIOError(ctx, err)
}

func (d *datagramPacketIO) Close() error {
	return d.conn.Close()
}

func (d *datagramPacketIO) LocalAddr() net.Addr {
	return d.conn.LocalAddr()
}

func (d *datagramPacketIO) RemoteAddr() net.Addr {
	return d.conn.RemoteAddr()
}

func NewTCPPacketIO(conn net.Conn) PacketIO {
	return &streamPacketIO{conn: conn}
}

func (s *streamPacketIO) readPacketOwned(ctx context.Context) ([]byte, bool, error) {
	if err := setReadDeadlineFromContext(s.conn, ctx, &s.deadlineMu, &s.readDeadline); err != nil {
		return nil, false, err
	}
	var lenBuf [2]byte
	if _, err := io.ReadFull(s.conn, lenBuf[:]); err != nil {
		return nil, false, contextIOError(ctx, err)
	}
	size := int(lenBuf[0])<<8 | int(lenBuf[1])
	if size == 0 {
		return nil, false, errors.New("empty openvpn tcp packet")
	}
	packet := pool.Get(size)
	if _, err := io.ReadFull(s.conn, packet); err != nil {
		_ = pool.Put(packet)
		return nil, false, contextIOError(ctx, err)
	}
	return packet, true, nil
}

func (s *streamPacketIO) ReadPacket(ctx context.Context) ([]byte, error) {
	packet, _, err := s.readPacketOwned(ctx)
	return packet, err
}

func (s *streamPacketIO) WritePacket(ctx context.Context, packet []byte) error {
	if len(packet) > 0xffff {
		return fmt.Errorf("openvpn tcp packet too large: %d", len(packet))
	}
	if err := setWriteDeadlineFromContext(s.conn, ctx, &s.deadlineMu, &s.writeDeadline); err != nil {
		return err
	}
	frame := pool.Get(2 + len(packet))
	defer pool.Put(frame)
	frame[0] = byte(len(packet) >> 8)
	frame[1] = byte(len(packet))
	copy(frame[2:], packet)
	_, err := s.conn.Write(frame)
	return contextIOError(ctx, err)
}

func (s *streamPacketIO) Close() error {
	return s.conn.Close()
}

func (s *streamPacketIO) LocalAddr() net.Addr {
	return s.conn.LocalAddr()
}

func (s *streamPacketIO) RemoteAddr() net.Addr {
	return s.conn.RemoteAddr()
}

func setReadDeadlineFromContext(conn net.Conn, ctx context.Context, mu *sync.Mutex, current *time.Time) error {
	deadline, hasDeadline := ctx.Deadline()
	mu.Lock()
	defer mu.Unlock()
	if current.Equal(deadline) {
		return nil
	}
	if hasDeadline {
		if err := conn.SetReadDeadline(deadline); err != nil {
			return err
		}
	} else if err := conn.SetReadDeadline(time.Time{}); err != nil {
		return err
	}
	*current = deadline
	return nil
}

func setWriteDeadlineFromContext(conn net.Conn, ctx context.Context, mu *sync.Mutex, current *time.Time) error {
	deadline, hasDeadline := ctx.Deadline()
	mu.Lock()
	defer mu.Unlock()
	if current.Equal(deadline) {
		return nil
	}
	if hasDeadline {
		if err := conn.SetWriteDeadline(deadline); err != nil {
			return err
		}
	} else if err := conn.SetWriteDeadline(time.Time{}); err != nil {
		return err
	}
	*current = deadline
	return nil
}

func contextIOError(ctx context.Context, err error) error {
	if err == nil {
		return nil
	}
	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() && ctx.Err() != nil {
		return ctx.Err()
	}
	return err
}
