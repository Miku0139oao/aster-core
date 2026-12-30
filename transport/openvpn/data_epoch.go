package openvpn

import (
	"context"
	"errors"
	"time"
)

const (
	// defaultTransitionWindow is how long packets of the previous key epoch are
	// accepted after a rekey, matching OpenVPN's default --tran-window.
	defaultTransitionWindow = 3600 * time.Second

	// authDeferredExpire is how long outgoing packets stay on the previous key
	// when the peer never shows that it uses the new one. It mirrors OpenVPN's
	// min(hand-window, reneg-sec/2) with the default values.
	authDeferredExpire = 60 * time.Second
)

var (
	errDataChannelNotReady = errors.New("openvpn data channel is not ready")

	// errUnknownDataKey is returned for a data packet of a key epoch that was
	// never negotiated or whose transition window is over.
	errUnknownDataKey = errors.New("openvpn data packet uses an unknown key id")
)

// transitionWindow is how long after a rekey the previous key is accepted.
func (c *Client) transitionWindow() time.Duration {
	if c.config.TransitionWindowSet {
		return c.config.TransitionWindow
	}
	return defaultTransitionWindow
}

// installDataChannel makes newData the data channel of the current key epoch.
// resetAt is when that epoch started. The channel it replaces keeps decrypting
// packets until the transition window, counted from resetAt, is over.
func (c *Client) installDataChannel(newData *DataChannel, resetAt time.Time) {
	expiry := resetAt.Add(c.transitionWindow())
	sendUntil := resetAt.Add(authDeferredExpire)
	if sendUntil.After(expiry) {
		sendUntil = expiry
	}
	c.dataLock.Lock()
	defer c.dataLock.Unlock()
	c.retiring = nil
	if c.data != nil && time.Now().Before(expiry) {
		c.retiring = c.data
		c.retiringExpiry = expiry
		c.retiringSendUntil = sendUntil
	}
	c.data = newData
}

// sendDataChannel returns the data channel for outgoing packets, or nil before
// the first key exchange. After a rekey the previous one is used until the peer
// sends with the new key, because only then the peer is known to accept it. If
// that never happens, the previous one is used until retiringSendUntil.
func (c *Client) sendDataChannel() *DataChannel {
	c.dataLock.RLock()
	defer c.dataLock.RUnlock()
	if c.retiring != nil && !c.data.peerActive.Load() && time.Now().Before(c.retiringSendUntil) {
		return c.retiring
	}
	return c.data
}

func (c *Client) writeDataPacket(ctx context.Context, packet []byte) error {
	if err := c.writeSem.Acquire(ctx, 1); err != nil {
		return err
	}
	defer c.writeSem.Release(1)
	// Acquire the data channel after securing the write semaphore, since a
	// rekey may swap c.data while Acquire is blocked.
	data := c.sendDataChannel()
	if data == nil {
		return errDataChannelNotReady
	}
	if c.config.CompLZO == CompLzoYes {
		compressed, err := lzo1xCompressSafe(packet)
		if err != nil {
			return err
		}
		packet = compressed
	}
	encrypted, err := data.Encrypt(packet)
	if err != nil {
		return err
	}
	if err := c.mux.WriteDataPacket(ctx, encrypted); err != nil {
		if errors.Is(err, errPacketDropped) {
			return nil
		}
		return err
	}
	c.markSend()
	return nil
}

// decryptDataPacket authenticates and decrypts one data packet with the data
// channel its key ID names. When aliasesPacket is true, plain shares memory with
// packet and must be copied before packet is recycled; it describes the data
// channel that decrypted this packet, which is not always the newest one.
// errDataChannelNotReady means no data channel exists yet; any other error
// concerns only this packet.
func (c *Client) decryptDataPacket(packet []byte) (plain []byte, aliasesPacket bool, err error) {
	// Look the data channel up per packet, since a rekey may have swapped
	// c.data while the caller was waiting for the packet.
	c.dataLock.RLock()
	current, retiring, retiringExpiry := c.data, c.retiring, c.retiringExpiry
	c.dataLock.RUnlock()
	if current == nil {
		return nil, false, errDataChannelNotReady
	}
	if len(packet) == 0 {
		return nil, false, errors.New("empty openvpn data packet")
	}

	data := current
	if _, keyID := parseOpcodeKeyID(packet[0]); keyID != current.keyID {
		if retiring == nil || keyID != retiring.keyID || !time.Now().Before(retiringExpiry) {
			return nil, false, errUnknownDataKey
		}
		data = retiring
	}
	plain, err = data.Decrypt(packet)
	if err != nil {
		return nil, false, err
	}
	// Load first, so that the usual case does not write to a shared cache line.
	if data == current && !current.peerActive.Load() {
		current.peerActive.Store(true)
	}
	return plain, data.recvAEAD == nil, nil
}
