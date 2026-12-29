package shadowquic

import (
	"context"
	"errors"
	"net"
	"sync"
	"time"

	C "github.com/Miku0139oao/aster-core/constant"

	"github.com/metacubex/jls-quic-go"
)

type DialFunc func(ctx context.Context) (*quic.Conn, error)

type ClientOption struct {
	Dial                 DialFunc
	UDPOverStream        bool
	CongestionController string
	SendBPS              uint64
	ReceiveBPS           uint64
	CWND                 int
	BBRProfile           string
}

type dialCall struct {
	done   chan struct{}
	cancel context.CancelFunc
}

type Client struct {
	option *ClientOption

	mu      sync.Mutex
	conn    *connState
	closed  bool
	dialing *dialCall
}

func NewClient(option *ClientOption) *Client {
	return &Client{option: option}
}

func (c *Client) getConn(ctx context.Context) (*connState, error) {
	for {
		c.mu.Lock()
		if c.closed {
			c.mu.Unlock()
			return nil, net.ErrClosed
		}
		if c.conn != nil && !c.conn.closed() {
			conn := c.conn
			c.mu.Unlock()
			return conn, nil
		}
		if c.option == nil || c.option.Dial == nil {
			c.mu.Unlock()
			return nil, errors.New("shadowquic: dial function is nil")
		}
		if call := c.dialing; call != nil {
			c.mu.Unlock()
			select {
			case <-call.done:
				// Re-check the shared result, honoring our own context and
				// retrying if another caller's dial attempt failed.
				continue
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
		if err := ctx.Err(); err != nil {
			c.mu.Unlock()
			return nil, err
		}
		dialCtx, cancel := context.WithCancel(ctx)
		call := &dialCall{done: make(chan struct{}), cancel: cancel}
		c.dialing = call
		c.mu.Unlock()

		quicConn, err := c.option.Dial(dialCtx)
		cancel()

		if err != nil {
			c.mu.Lock()
			closed := c.closed
			if c.dialing == call {
				c.dialing = nil
			}
			c.mu.Unlock()
			close(call.done)
			if closed {
				return nil, net.ErrClosed
			}
			return nil, err
		}

		c.mu.Lock()
		if c.closed {
			if c.dialing == call {
				c.dialing = nil
			}
			c.mu.Unlock()
			close(call.done)
			_ = quicConn.CloseWithError(0, "client closed")
			return nil, net.ErrClosed
		}
		SetCongestionController(quicConn, c.option.CongestionController, c.option.CWND, c.option.BBRProfile)
		c.conn = newConnState(quicConn)
		state := c.conn
		if c.dialing == call {
			c.dialing = nil
		}
		c.mu.Unlock()
		close(call.done)

		if c.brutalEnabled() {
			// Brutal is an optional upgrade; keep the connection usable while it is negotiated.
			go c.negotiateBrutal(state)
		}
		return state, nil
	}
}

func (c *Client) negotiateBrutal(state *connState) {
	ctx, cancel := context.WithTimeout(state.ctx, brutalNegotiationTimeout)
	defer cancel()
	stream, err := state.quicConn.OpenStreamSync(ctx)
	if err != nil {
		return
	}
	defer stream.Close()
	_ = stream.SetDeadline(time.Now().Add(brutalNegotiationTimeout))

	if err = WriteBrutalNegotiationRequest(stream, c.option.ReceiveBPS); err != nil {
		return
	}
	rx, rxAuto, err := ReadBrutalNegotiationResponse(stream)
	if err != nil {
		return
	}
	actualTx := rx
	if actualTx == 0 || actualTx > c.option.SendBPS {
		actualTx = c.option.SendBPS
	}
	if !rxAuto && actualTx > 0 {
		setBrutalCongestionController(state.quicConn, actualTx)
	} else {
		SetCongestionController(state.quicConn, "bbr", c.option.CWND, c.option.BBRProfile)
	}
}

func (c *Client) brutalEnabled() bool {
	return c.option.SendBPS > 0 || c.option.ReceiveBPS > 0
}

func (c *Client) DialContext(ctx context.Context, metadata *C.Metadata) (net.Conn, error) {
	state, err := c.getConn(ctx)
	if err != nil {
		return nil, err
	}
	target, err := MetadataAddr(metadata)
	if err != nil {
		return nil, err
	}
	stream, err := state.quicConn.OpenStreamSync(ctx)
	if err != nil {
		return nil, err
	}
	conn := NewQuicStreamConn(stream, state.quicConn.LocalAddr(), state.quicConn.RemoteAddr(), nil)
	if err = WriteRequest(conn, CommandConnect, target); err != nil {
		_ = conn.Close()
		return nil, err
	}
	return conn, nil
}

func (c *Client) ListenPacket(ctx context.Context, metadata *C.Metadata) (net.PacketConn, error) {
	state, err := c.getConn(ctx)
	if err != nil {
		return nil, err
	}
	stream, err := state.quicConn.OpenStreamSync(ctx)
	if err != nil {
		return nil, err
	}
	mode := udpModeDatagram
	command := CommandAssociateDatagram
	if c.option != nil && c.option.UDPOverStream {
		mode = udpModeStream
		command = CommandAssociateStream
	}
	if err = WriteRequest(stream, command, UnspecifiedAddr()); err != nil {
		_ = stream.Close()
		return nil, err
	}
	return newAssociation(state, stream, mode), nil
}

func (c *Client) Close() error {
	c.mu.Lock()
	c.closed = true
	call := c.dialing
	conn := c.conn
	c.dialing = nil
	c.conn = nil
	c.mu.Unlock()

	if call != nil {
		call.cancel()
	}
	if conn != nil {
		return conn.closeWithError(0, "client closed")
	}
	return nil
}
