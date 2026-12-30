package openvpn

import (
	"context"
	"net"
	"sync"
	"time"
)

// ControlConn is the net.Conn that carries TLS over a ControlChannel. The
// channel outlives every TLS session, so closing the connection ends only the
// TLS session of the current key epoch.
type ControlConn struct {
	channel *ControlChannel

	mu      sync.Mutex
	readBuf []byte
	closed  bool
	// epochCtx ends on Close or Reset and interrupts the pending Read and Write
	// calls of the epoch.
	epochCtx    context.Context
	epochCancel context.CancelFunc
}

var _ net.Conn = (*ControlConn)(nil)

func NewControlConn(channel *ControlChannel) *ControlConn {
	ctx, cancel := context.WithCancel(context.Background())
	return &ControlConn{channel: channel, epochCtx: ctx, epochCancel: cancel}
}

// Reset reopens the connection for the TLS session of the next key epoch and
// drops bytes that were buffered for the previous one.
func (c *ControlConn) Reset() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.epochCancel()
	c.epochCtx, c.epochCancel = context.WithCancel(context.Background())
	c.closed = false
	c.readBuf = nil
}

// UnsafeFeed appends control payload that was already taken from the channel to
// the read buffer. No Read or Write may be in progress on the TLS connection.
func (c *ControlConn) UnsafeFeed(payload []byte) {
	c.mu.Lock()
	c.readBuf = append(c.readBuf, payload...)
	c.mu.Unlock()
}

// Read returns the next TLS bytes. An expired read deadline is returned as the
// plain context.DeadlineExceeded: crypto/tls treats a wrapped one as permanent
// and never reads from the connection again.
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
	ctx := c.epochCtx
	c.mu.Unlock()

	for {
		packet, err := c.channel.Read(ctx)
		if err != nil {
			return 0, epochError(ctx, err)
		}
		var payload []byte
		if packet.Opcode == PControlV1 {
			payload = packet.Payload
		}
		if err := c.channel.SendAck(ctx); err != nil {
			// The payload already left the channel. Keep it, so that a later
			// Read continues the TLS stream without a gap.
			c.UnsafeFeed(payload)
			return 0, epochError(ctx, err)
		}
		if len(payload) == 0 {
			continue
		}
		n := copy(b, payload)
		if n < len(payload) {
			c.UnsafeFeed(payload[n:])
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
	ctx := c.epochCtx
	c.mu.Unlock()

	n, err := c.channel.SendStream(ctx, b)
	return n, epochError(ctx, err)
}

// epochError reports an operation that was interrupted by the end of its epoch
// as net.ErrClosed. Every other error is returned unchanged.
func epochError(ctx context.Context, err error) error {
	if err != nil && ctx.Err() != nil {
		return net.ErrClosed
	}
	return err
}

// Close ends the TLS session of the current key epoch. The control channel and
// its transport stay open.
func (c *ControlConn) Close() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.closed = true
	c.readBuf = nil
	c.epochCancel()
	return nil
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
