package openvpn

import (
	"context"
	"errors"
)

// ReadIPPacket returns the next decrypted IP packet. The returned slice is
// owned by the caller. Packets that cannot be decrypted or decompressed are
// dropped.
func (c *Client) ReadIPPacket(ctx context.Context) ([]byte, error) {
	for {
		packet, pooled, err := c.mux.readPacketOwned(ctx, false)
		if err != nil {
			return nil, c.linkError(err)
		}
		plain, aliasesPacket, err := c.decryptDataPacket(packet)
		if err != nil {
			releasePooledPacket(packet, pooled)
			if errors.Is(err, errDataChannelNotReady) {
				return nil, err
			}
			continue
		}
		c.markReceive()
		if c.config.CompLZO == CompLzoYes && len(plain) > 0 {
			plain, err = lzo1xDecompressSafe(plain)
			if err != nil {
				// Only this packet is unusable, so the tunnel stays open.
				releasePooledPacket(packet, pooled)
				continue
			}
		}
		// A ping is framed like any other data packet, so it can only be
		// recognized once the comp-lzo header is gone.
		if IsPingPacket(plain) {
			releasePooledPacket(packet, pooled)
			continue
		}
		// AEAD decryption allocates a fresh plaintext buffer, so the pooled
		// input can be recycled immediately. CBC decryption (and pass-through
		// LZO) return a slice aliasing the input; detach it before recycling,
		// including the zero-length plaintext case (len==0, cap>0) whose slice
		// still references the pooled backing array.
		if pooled && aliasesPacket {
			plain = append([]byte(nil), plain...)
		}
		releasePooledPacket(packet, pooled)
		return plain, nil
	}
}
