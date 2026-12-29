package openvpn

import (
	"context"
	"errors"
	"time"
)

var (
	// errSoftResetSameEpoch is returned when a soft reset would not move the
	// control channel to a new key epoch.
	errSoftResetSameEpoch = errors.New("soft reset key epoch equals current epoch")

	// errParkedTLS is returned by waitForSoftReset after it parked a TLS payload,
	// so that the caller can read it before waiting again.
	errParkedTLS = errors.New("openvpn control payload is parked")
)

// NextKeyID returns the key epoch that follows current. OpenVPN reserves 0 for
// the first epoch of a session: 0 -> 1 -> ... -> 7 -> 1.
func NextKeyID(current uint8) uint8 {
	next := (current + 1) & KeyIDMask
	if next == 0 {
		return 1
	}
	return next
}

// KeyID returns the current control-channel key epoch. Data packets must be
// labeled with the epoch their keys were derived under, so the data channel
// must be rebuilt with whatever this returns after a soft reset.
func (c *ControlChannel) KeyID() uint8 {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.keyID
}

// AdoptKeyID switches to keyID and starts its reliable layer from scratch:
// message counters, pending acks, unacknowledged messages, out-of-order
// messages and parked payloads all belong to the previous epoch. The packet ID
// of the tls-auth/tls-crypt wrapper keeps counting.
func (c *ControlChannel) AdoptKeyID(keyID uint8) {
	c.mu.Lock()
	c.adoptKeyIDLocked(keyID)
	c.mu.Unlock()
}

// adoptKeyIDLocked implements AdoptKeyID. c.mu must be held by the caller.
func (c *ControlChannel) adoptKeyIDLocked(keyID uint8) {
	c.keyID = keyID & KeyIDMask
	c.sendMessage = 0
	c.recvMessage = 0
	c.ackPending = nil
	c.pending = make(map[uint32]*ControlPacket)
	c.recvPending = make(map[uint32]*ControlPacket)
	c.parkedTLS = nil
	// A repeated reset for the epoch that starts now must not take the place of
	// the reset for the one after it.
	if c.pendingSoftReset != nil && !c.isNextEpochResetLocked(c.pendingSoftReset) {
		c.pendingSoftReset = nil
	}
}

// MarkReceived advances the receive sequence past messageID. It is used for a
// server soft reset, which the watcher consumes before the new epoch starts.
func (c *ControlChannel) MarkReceived(messageID uint32) {
	c.mu.Lock()
	defer c.mu.Unlock()
	next := messageID + 1
	if int32(next-c.recvMessage) <= 0 {
		return
	}
	c.recvMessage = next
	for id := range c.recvPending {
		if int32(id-next) < 0 {
			delete(c.recvPending, id)
		}
	}
}

// QueueAck acknowledges messageID with the next packet that is sent.
func (c *ControlChannel) QueueAck(messageID uint32) {
	c.mu.Lock()
	c.ackPending = appendAck(c.ackPending, messageID)
	c.mu.Unlock()
}

// ReadAll returns the control packets that were already received, without
// waiting: parked payloads first, then in-order packets from the receive
// window. pendingSoftReset stays in place because it triggers the next rekey.
func (c *ControlChannel) ReadAll() []*ControlPacket {
	c.mu.Lock()
	defer c.mu.Unlock()
	var packets []*ControlPacket
	for _, payload := range c.parkedTLS {
		packets = append(packets, &ControlPacket{
			Opcode:       PControlV1,
			KeyID:        c.keyID,
			LocalSession: c.remote,
			Payload:      payload,
		})
	}
	c.parkedTLS = nil
	for {
		packet, ok := c.recvPending[c.recvMessage]
		if !ok {
			return packets
		}
		delete(c.recvPending, c.recvMessage)
		c.recvMessage++
		packets = append(packets, packet)
	}
}

// SendSoftReset sends a P_CONTROL_SOFT_RESET_V1 for a client-initiated rekey,
// advancing the key ID to the next epoch (see NextKeyID). The old
// pending/recvPending maps are cleared because they belong to the previous key
// epoch; the message counters are reset for the new epoch.
func (c *ControlChannel) SendSoftReset(ctx context.Context) error {
	return c.SendSoftResetTo(ctx, NextKeyID(c.KeyID()))
}

// SendSoftResetTo sends a P_CONTROL_SOFT_RESET_V1 at targetKeyID and adopts
// that key epoch. The old pending/recvPending maps are cleared because they
// belong to the previous key epoch; the message counters are reset for the new
// epoch.
func (c *ControlChannel) SendSoftResetTo(ctx context.Context, targetKeyID uint8) error {
	targetKeyID &= KeyIDMask
	c.mu.Lock()
	if targetKeyID == c.keyID {
		c.mu.Unlock()
		return errSoftResetSameEpoch
	}
	c.adoptKeyIDLocked(targetKeyID)
	c.mu.Unlock()
	_, err := c.Send(ctx, PControlSoftResetV1, nil)
	return err
}

// waitForSoftReset waits for a server-initiated rekey and returns the server's
// soft reset with receivedAt set. The reset is neither acknowledged nor counted
// here, because it is the first message of an epoch that was not adopted yet.
//
// TLS payloads of the current epoch are acknowledged and parked. After each of
// them it returns errParkedTLS; the caller drains ReadAll and calls it again.
func (c *ControlChannel) waitForSoftReset(ctx context.Context) (*ControlPacket, error) {
	if held := c.takeHeldSoftReset(); held != nil {
		return held, nil
	}
	for {
		packet, err := c.read(ctx, true)
		if err != nil {
			return nil, err
		}
		if packet.Opcode == PControlSoftResetV1 {
			packet.receivedAt = time.Now()
			return packet, nil
		}
		parked := packet.Opcode == PControlV1 && len(packet.Payload) > 0
		if parked {
			c.mu.Lock()
			c.parkedTLS = append(c.parkedTLS, packet.Payload)
			c.mu.Unlock()
		}
		if err := c.SendAck(ctx); err != nil {
			return nil, err
		}
		if parked {
			return nil, errParkedTLS
		}
	}
}

// takeHeldSoftReset returns the reset kept by holdSoftResetLocked, if any.
func (c *ControlChannel) takeHeldSoftReset() *ControlPacket {
	c.mu.Lock()
	defer c.mu.Unlock()
	held := c.pendingSoftReset
	c.pendingSoftReset = nil
	if held == nil || !c.isNextEpochResetLocked(held) {
		return nil
	}
	return held
}

// isNextEpochResetLocked reports whether packet is the soft reset that starts
// the epoch after the current one. A reset is always the first message of its
// epoch. Delayed resets of older epochs do not match, so they cannot move the
// channel backwards. c.mu must be held by the caller.
func (c *ControlChannel) isNextEpochResetLocked(packet *ControlPacket) bool {
	return packet.Opcode == PControlSoftResetV1 &&
		packet.KeyID == NextKeyID(c.keyID) &&
		packet.MessageID == 0
}

// classifyWatchPacketLocked keeps packets from another session or key epoch
// out of the established control channel. c.mu must be held by the caller.
func (c *ControlChannel) classifyWatchPacketLocked(packet *ControlPacket) (softReset bool, valid bool) {
	if c.remote == (SessionID{}) || packet.LocalSession != c.remote {
		return false, false
	}
	if packet.Opcode != PControlSoftResetV1 {
		return false, packet.KeyID == c.keyID
	}
	if c.isNextEpochResetLocked(packet) {
		return true, true
	}
	// A repeated reset of the current epoch means that its acknowledgement was
	// lost. Let it through as a duplicate message, so it is acknowledged again.
	return false, packet.KeyID == c.keyID && packet.MessageID < c.recvMessage
}

// holdSoftResetLocked is called by read for every packet of the established
// session that arrives while an epoch is still negotiating. It reports whether
// the packet was a soft reset for another epoch and is therefore finished with;
// a reset for the next epoch is kept in pendingSoftReset. A reset for the
// current epoch is not held, so it is acknowledged like any other message.
// c.mu must be held by the caller.
func (c *ControlChannel) holdSoftResetLocked(packet *ControlPacket) bool {
	if packet.Opcode != PControlSoftResetV1 || packet.KeyID == c.keyID {
		return false
	}
	if c.pendingSoftReset == nil && c.isNextEpochResetLocked(packet) {
		packet.receivedAt = time.Now()
		c.pendingSoftReset = packet
	}
	return true
}
