package openvpn

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"sync"
	"time"
)

// controlRecvWindow bounds how far ahead of the expected reliable MessageID
// out-of-order control packets may be buffered.
const controlRecvWindow = uint32(64)

// maxTLSControlPayload keeps a control datagram below OpenVPN's default
// control MTU (1250) even with tls-auth/tls-crypt and piggybacked ACKs.
const maxTLSControlPayload = 1100

const (
	// maxControlPacketAcks and maxAckPacketAcks are how many acknowledgements
	// one packet carries: with a message, and in a P_ACK_V1. OpenVPN uses the
	// same limits.
	maxControlPacketAcks = 4
	maxAckPacketAcks     = 8

	// controlReplaySize is how far behind the newest packet ID a protected
	// control packet may arrive, and controlReplayMaxDelay for how long. They
	// match OpenVPN's default --replay-window.
	controlReplaySize     = 64
	controlReplayMaxDelay = 15 * time.Second

	// controlReplayTimeTolerance is how much earlier than our own session the
	// session of the server may have started. See isStaleLocked.
	controlReplayTimeTolerance = 5 * time.Minute

	// maxPendingControlMessages bounds the unacknowledged messages that are kept
	// for retransmission in one key epoch.
	maxPendingControlMessages = 256
)

var errControlPendingLimit = errors.New("too many unacknowledged openvpn control packets")

type ControlChannel struct {
	io     ControlIO
	crypt  ControlCryptor
	clock  func() time.Time
	keyID  uint8
	local  SessionID
	remote SessionID

	mu           sync.Mutex
	sendPacketID uint32
	// sendPacketTime is the time of the first packet. All packets carry it,
	// because a receiver drops a packet with an earlier time than the last one,
	// which would happen to reordered packets.
	sendPacketTime uint32
	sendMessage    uint32
	recvMessage    uint32
	ackPending     []uint32
	pending        map[uint32]*ControlPacket
	recvPending    map[uint32]*ControlPacket
	// answered is the session that acknowledged a message of ours before remote
	// was known.
	answered SessionID
	// replay covers the whole session. A new key epoch does not reset the packet
	// IDs of tls-auth and tls-crypt.
	replay controlReplayWindow
	// pendingSoftReset is a server soft reset for the next key epoch that
	// arrived while the current epoch was still negotiating. waitForSoftReset
	// consumes it.
	pendingSoftReset *ControlPacket
	// parkedTLS holds same-epoch P_CONTROL_V1 payloads that were read while
	// waiting for a soft reset. ReadAll drains them in arrival order.
	parkedTLS     [][]byte
	readDeadline  time.Time
	writeDeadline time.Time
	// deadlineMoved ends when readDeadline changes, which makes a waiting read
	// start over with the new deadline.
	deadlineMoved context.Context
	moveDeadline  context.CancelFunc
}

func NewControlChannel(io ControlIO, crypt ControlCryptor, local SessionID) *ControlChannel {
	deadlineMoved, moveDeadline := context.WithCancel(context.Background())
	return &ControlChannel{
		io:            io,
		crypt:         crypt,
		clock:         time.Now,
		local:         local,
		pending:       make(map[uint32]*ControlPacket),
		recvPending:   make(map[uint32]*ControlPacket),
		deadlineMoved: deadlineMoved,
		moveDeadline:  moveDeadline,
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
		AckIDs:           c.takeAcksLocked(maxControlPacketAcks),
		AckRemoteSession: c.remote,
		MessageID:        messageID,
		Payload:          cloneBytes(payload),
	}
	c.pending[messageID] = packet
	c.mu.Unlock()

	if err := c.writeControlPacket(ctx, packet); err != nil {
		return 0, err
	}
	return messageID, nil
}

// SendStream sends TLS bytes as consecutive P_CONTROL_V1 messages of at most
// maxTLSControlPayload bytes and returns how many bytes were sent.
func (c *ControlChannel) SendStream(ctx context.Context, b []byte) (int, error) {
	sent := 0
	for sent < len(b) {
		end := min(sent+maxTLSControlPayload, len(b))
		if _, err := c.Send(ctx, PControlV1, b[sent:end]); err != nil {
			return sent, err
		}
		sent = end
	}
	return sent, nil
}

// SendAck sends the queued acknowledgements in as many packets as they need.
func (c *ControlChannel) SendAck(ctx context.Context) error {
	for {
		c.mu.Lock()
		if len(c.ackPending) == 0 {
			c.mu.Unlock()
			return nil
		}
		packet := &ControlPacket{
			Opcode:           PAckV1,
			KeyID:            c.keyID,
			LocalSession:     c.local,
			AckIDs:           c.takeAcksLocked(maxAckPacketAcks),
			AckRemoteSession: c.remote,
		}
		c.mu.Unlock()
		if err := c.writeControlPacket(ctx, packet); err != nil {
			return err
		}
	}
}

// takeAcksLocked removes the oldest queued acknowledgements, at most limit of
// them, for the next packet. The others stay queued. c.mu must be held by the
// caller.
func (c *ControlChannel) takeAcksLocked(limit int) []uint32 {
	n := min(len(c.ackPending), limit)
	acks := slices.Clone(c.ackPending[:n])
	c.ackPending = slices.Delete(c.ackPending, 0, n)
	return acks
}

func (c *ControlChannel) Read(ctx context.Context) (*ControlPacket, error) {
	return c.read(ctx, false)
}

// read returns the next in-order control packet of the current key epoch.
// watchSoftReset is set only by waitForSoftReset: it additionally returns a
// server soft reset for the next epoch, without advancing the receive sequence.
// Without it such a reset goes to holdSoftResetLocked.
//
// Packets that are damaged, replayed or not for this session count as lost.
// They never end the read, because the peer sends its messages again.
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
			continue
		}

		c.mu.Lock()
		deliver, sendAck := c.receiveLocked(packet, packetID, unixTime, watchSoftReset)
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

// receiveLocked updates the reliable layer with a packet that was just decoded.
// deliver is the packet if read has to return it now. sendAck reports that an
// acknowledgement was queued without a packet to deliver. Only messages that are
// kept or were delivered before are acknowledged; the peer has to send all
// others again. c.mu must be held by the caller.
func (c *ControlChannel) receiveLocked(packet *ControlPacket, packetID, unixTime uint32, watchSoftReset bool) (deliver *ControlPacket, sendAck bool) {
	// Check the time first, because acceptSessionLocked may adopt the session.
	if c.isStaleLocked(unixTime) || !c.acceptSessionLocked(packet) {
		return nil, false
	}
	if c.crypt != nil && !c.replay.accept(packetID, unixTime, time.Now()) {
		return nil, false
	}
	if watchSoftReset {
		softReset, valid := c.classifyWatchPacketLocked(packet)
		if !valid {
			return nil, false
		}
		if softReset {
			return packet, false
		}
	} else if c.holdSoftResetLocked(packet) {
		return nil, false
	}
	if packet.KeyID != c.keyID {
		// Packet from another key epoch. A legitimate server-initiated rekey soft
		// reset was handled above.
		return nil, false
	}
	for _, ackID := range packet.AckIDs {
		delete(c.pending, ackID)
	}
	if packet.Opcode == PAckV1 {
		return nil, false
	}

	ahead := packet.MessageID - c.recvMessage
	switch {
	case ahead == 0:
		c.recvMessage++
		c.ackPending = appendAck(c.ackPending, packet.MessageID)
		return packet, false
	case int32(ahead) < 0:
		// Delivered before, so the acknowledgement was lost.
	case ahead < controlRecvWindow:
		if _, exists := c.recvPending[packet.MessageID]; !exists {
			c.recvPending[packet.MessageID] = packet
		}
	default:
		// Bounded reliable receive window: never retain out-of-order packets far
		// beyond the expected MessageID.
		return nil, false
	}
	c.ackPending = appendAck(c.ackPending, packet.MessageID)
	return nil, true
}

// isStaleLocked reports whether the first protected packet of a session was
// recorded in an older one. OpenVPN keeps the time of a session constant, so it
// is compared with the start of our own session, and only until a packet was
// accepted. A later time is always valid: the server may start its session after
// an outage, or its clock may run ahead, and it repeats the same time when it
// sends its packets again. c.mu must be held by the caller.
func (c *ControlChannel) isStaleLocked(unixTime uint32) bool {
	if c.crypt == nil || c.replay.seen {
		return false
	}
	begin := int64(c.sendPacketTime)
	if begin == 0 {
		begin = c.clock().Unix()
	}
	return begin-int64(unixTime) > int64(controlReplayTimeTolerance/time.Second)
}

// acceptSessionLocked reports whether packet belongs to the session with the
// server. The first hard reset of a server that answers our session ID decides
// which session that is. The answer is the acknowledgement of our own reset. A
// server sends it with its reset, or in a packet of its own when the reset has to
// be sent again. c.mu must be held by the caller.
func (c *ControlChannel) acceptSessionLocked(packet *ControlPacket) bool {
	hasAcks := len(packet.AckIDs) > 0
	if hasAcks && packet.AckRemoteSession != c.local {
		return false
	}
	if c.remote != (SessionID{}) {
		return packet.LocalSession == c.remote
	}
	if packet.LocalSession == (SessionID{}) {
		return false
	}
	if hasAcks {
		c.answered = packet.LocalSession
	}
	isReset := packet.Opcode == PControlHardResetServerV2 || packet.Opcode == PControlHardResetServerV1
	if !isReset || packet.KeyID != c.keyID || packet.MessageID != 0 || packet.LocalSession != c.answered {
		return false
	}
	c.remote = packet.LocalSession
	return true
}

func (c *ControlChannel) PendingMessages() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.pending)
}

// RetransmitPending sends every message again that the peer has not acknowledged,
// in their original order.
func (c *ControlChannel) RetransmitPending(ctx context.Context) error {
	c.mu.Lock()
	pending := maps.Clone(c.pending)
	c.mu.Unlock()

	for _, messageID := range slices.Sorted(maps.Keys(pending)) {
		c.mu.Lock()
		packet := pending[messageID]
		if c.pending[messageID] != packet {
			// Acknowledged meanwhile, or from a key epoch that is over.
			c.mu.Unlock()
			continue
		}
		again := *packet
		again.AckIDs = c.takeAcksLocked(maxControlPacketAcks)
		again.AckRemoteSession = c.remote
		c.mu.Unlock()

		if err := c.writeControlPacket(ctx, &again); err != nil {
			return err
		}
	}
	return nil
}

// writeControlPacket sends one packet. A datagram that the transport dropped is
// not an error: messages are sent again until they are acknowledged, and a lost
// acknowledgement makes the peer repeat its message.
func (c *ControlChannel) writeControlPacket(ctx context.Context, packet *ControlPacket) error {
	c.mu.Lock()
	if c.sendPacketID == 0 {
		c.sendPacketTime = uint32(c.clock().Unix())
	}
	c.sendPacketID++
	packetID, unixTime := c.sendPacketID, c.sendPacketTime
	deadline := c.writeDeadline
	c.mu.Unlock()

	ctx, cancel := withOptionalDeadline(ctx, deadline)
	defer cancel()

	encoded, err := packet.Encode(c.crypt, packetID, unixTime)
	if err != nil {
		return err
	}
	if tlsCryptV2, ok := c.crypt.(*TLSCryptV2); ok &&
		packet.Opcode == PControlHardResetClientV3 && packet.MessageID == 0 {
		encoded = append(encoded, tlsCryptV2.WrappedClientKey()...)
	}
	if err := c.io.WritePacket(ctx, encoded); err != nil && !errors.Is(err, errPacketDropped) {
		return err
	}
	return nil
}

// readRawControlPacket waits for the next packet until ctx or the read deadline
// ends. The deadline may change meanwhile. It is reported as the plain
// context.DeadlineExceeded, which ControlConn.Read relies on.
func (c *ControlChannel) readRawControlPacket(ctx context.Context) ([]byte, bool, error) {
	for {
		c.mu.Lock()
		deadline, moved := c.readDeadline, c.deadlineMoved
		c.mu.Unlock()

		packet, pooled, err := c.readRawUntil(ctx, deadline, moved)
		if err != nil && moved.Err() != nil && ctx.Err() == nil {
			continue
		}
		return packet, pooled, err
	}
}

// readRawUntil is one attempt of readRawControlPacket. It also ends with moved.
func (c *ControlChannel) readRawUntil(ctx context.Context, deadline time.Time, moved context.Context) ([]byte, bool, error) {
	ctx, cancel := withOptionalDeadline(ctx, deadline)
	defer cancel()
	stop := context.AfterFunc(moved, cancel)
	defer stop()
	// Check first, so that waiting packets cannot delay the end of ctx.
	if err := ctx.Err(); err != nil {
		return nil, false, err
	}
	return readControlPacketOwned(ctx, c.io)
}

// withOptionalDeadline is context.WithDeadline, except that the zero time means
// no deadline.
func withOptionalDeadline(ctx context.Context, deadline time.Time) (context.Context, context.CancelFunc) {
	if deadline.IsZero() {
		return context.WithCancel(ctx)
	}
	return context.WithDeadline(ctx, deadline)
}

func (c *ControlChannel) SetDeadline(t time.Time) error {
	c.mu.Lock()
	c.setReadDeadlineLocked(t)
	c.writeDeadline = t
	c.mu.Unlock()
	return nil
}

// SetReadDeadline also applies to a read that is already waiting.
func (c *ControlChannel) SetReadDeadline(t time.Time) error {
	c.mu.Lock()
	c.setReadDeadlineLocked(t)
	c.mu.Unlock()
	return nil
}

// setReadDeadlineLocked changes the read deadline and wakes waiting reads. c.mu
// must be held by the caller.
func (c *ControlChannel) setReadDeadlineLocked(t time.Time) {
	c.readDeadline = t
	c.moveDeadline()
	c.deadlineMoved, c.moveDeadline = context.WithCancel(context.Background())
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

// controlReplayWindow recognizes packets protected by tls-auth or tls-crypt that
// were received before. The zero value has not seen any packet.
type controlReplayWindow struct {
	seen bool
	// unixTime and highest are the time and the packet ID of the newest packet.
	unixTime uint32
	highest  uint32
	// accepted[i] is when packet ID highest-i was accepted. It is zero for a
	// packet that is missing.
	accepted [controlReplaySize]time.Time
}

// accept reports whether a packet is new, and records it. Packet IDs start again
// when the time of the sender moves forward, so an earlier time is never valid. A
// missing packet is accepted late, until a newer one is controlReplayMaxDelay
// old.
func (w *controlReplayWindow) accept(packetID, unixTime uint32, now time.Time) bool {
	if packetID == 0 {
		return false
	}
	if !w.seen || unixTime > w.unixTime {
		*w = controlReplayWindow{seen: true, unixTime: unixTime, highest: packetID}
		w.accepted[0] = now
		return true
	}
	if unixTime < w.unixTime {
		return false
	}
	if packetID > w.highest {
		if shift := packetID - w.highest; shift < controlReplaySize {
			copy(w.accepted[shift:], w.accepted[:controlReplaySize-shift])
			clear(w.accepted[:shift])
		} else {
			clear(w.accepted[:])
		}
		w.highest = packetID
		w.accepted[0] = now
		return true
	}
	behind := w.highest - packetID
	if behind >= controlReplaySize || !w.accepted[behind].IsZero() {
		return false
	}
	for _, at := range w.accepted[:behind] {
		if !at.IsZero() && now.Sub(at) > controlReplayMaxDelay {
			return false
		}
	}
	w.accepted[behind] = now
	return true
}
