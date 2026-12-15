package dialer

import (
	"context"
	"io"
	"net"
	"sync"
	"time"

	"github.com/metacubex/tfo-go"
)

var DisableTFO = false

type tfoConn struct {
	net.Conn
	mutex   sync.Mutex
	closed  bool
	dialing bool
	dialed  chan struct{} // closed once the first dial attempt finishes
	dialErr error
	cancel  context.CancelFunc
	ctx     context.Context
	dialFn  func(ctx context.Context, earlyData []byte) (net.Conn, error)
}

// dial ensures the underlying connection is established. dialed reports that
// this call performed the dial attempt itself, in which case earlyData has
// already been sent by dialFn. Concurrent callers wait for the in-flight dial
// and then use the established connection or receive its error. A failed dial
// is not retried: later callers observe the same error.
func (c *tfoConn) dial(earlyData []byte) (conn net.Conn, dialed bool, err error) {
	c.mutex.Lock()
	if c.closed {
		c.mutex.Unlock()
		return nil, false, net.ErrClosed
	}
	if c.Conn != nil {
		conn = c.Conn
		c.mutex.Unlock()
		return conn, false, nil
	}
	if c.dialing {
		dialedCh := c.dialed
		c.mutex.Unlock()
		select {
		case <-dialedCh:
		case <-c.ctx.Done():
			c.mutex.Lock()
			closed := c.closed
			dialing := c.dialing
			c.mutex.Unlock()
			if closed {
				return nil, false, net.ErrClosed
			}
			if dialing {
				// The dial timeout fired before dialFn returned.
				return nil, false, c.ctx.Err()
			}
		}
		c.mutex.Lock()
		conn, err, closed := c.Conn, c.dialErr, c.closed
		c.mutex.Unlock()
		if closed {
			return nil, false, net.ErrClosed
		}
		return conn, false, err
	}
	select {
	case <-c.dialed:
		// An earlier dial attempt has already finished.
		conn, err, closed := c.Conn, c.dialErr, c.closed
		c.mutex.Unlock()
		if closed {
			return nil, false, net.ErrClosed
		}
		return conn, false, err
	default:
	}
	c.dialing = true
	c.mutex.Unlock()

	conn, err = c.dialFn(c.ctx, earlyData)

	c.mutex.Lock()
	c.dialing = false
	c.dialErr = err
	closed := c.closed
	if err == nil && !closed {
		c.Conn = conn
	}
	close(c.dialed)
	c.mutex.Unlock()

	if closed {
		// Close ran while dialing: the freshly dialed conn is never published.
		if conn != nil {
			_ = conn.Close()
		}
		return nil, false, net.ErrClosed
	}
	if err != nil {
		return nil, false, err
	}
	return conn, true, nil
}

// Dial establishes the connection if it is not dialed yet.
func (c *tfoConn) Dial(earlyData []byte) error {
	_, _, err := c.dial(earlyData)
	return err
}

func (c *tfoConn) Read(b []byte) (n int, err error) {
	c.mutex.Lock()
	if c.closed {
		c.mutex.Unlock()
		return 0, io.ErrClosedPipe
	}
	if conn := c.Conn; conn != nil {
		c.mutex.Unlock()
		return conn.Read(b)
	}
	dialedCh := c.dialed
	c.mutex.Unlock()
	select {
	case <-c.ctx.Done():
	case <-dialedCh:
	}
	c.mutex.Lock()
	conn, err, closed := c.Conn, c.dialErr, c.closed
	c.mutex.Unlock()
	if closed {
		return 0, io.ErrClosedPipe
	}
	if err != nil {
		return 0, err
	}
	if conn == nil {
		return 0, io.ErrUnexpectedEOF
	}
	return conn.Read(b)
}

func (c *tfoConn) Write(b []byte) (n int, err error) {
	conn, dialed, err := c.dial(b)
	if err != nil {
		return 0, err
	}
	if dialed {
		return len(b), nil
	}
	if conn == nil {
		return 0, net.ErrClosed
	}
	return conn.Write(b)
}

func (c *tfoConn) Close() error {
	c.mutex.Lock()
	if c.closed {
		c.mutex.Unlock()
		return nil
	}
	c.closed = true
	conn := c.Conn
	c.mutex.Unlock()

	c.cancel()
	if conn == nil {
		return nil
	}
	return conn.Close()
}

func (c *tfoConn) conn() net.Conn {
	c.mutex.Lock()
	defer c.mutex.Unlock()
	return c.Conn
}

func (c *tfoConn) LocalAddr() net.Addr {
	if conn := c.conn(); conn != nil {
		return conn.LocalAddr()
	}
	return &net.TCPAddr{}
}

func (c *tfoConn) RemoteAddr() net.Addr {
	if conn := c.conn(); conn != nil {
		return conn.RemoteAddr()
	}
	return &net.TCPAddr{}
}

func (c *tfoConn) SetDeadline(t time.Time) error {
	if err := c.SetReadDeadline(t); err != nil {
		return err
	}
	return c.SetWriteDeadline(t)
}

func (c *tfoConn) SetReadDeadline(t time.Time) error {
	if conn := c.conn(); conn != nil {
		return conn.SetReadDeadline(t)
	}
	return nil
}

func (c *tfoConn) SetWriteDeadline(t time.Time) error {
	if conn := c.conn(); conn != nil {
		return conn.SetWriteDeadline(t)
	}
	return nil
}

func (c *tfoConn) Upstream() any {
	if conn := c.conn(); conn != nil { // ensure return a nil interface not an interface with nil value
		return conn
	}
	return nil
}

func (c *tfoConn) NeedAdditionalReadDeadline() bool {
	return c.conn() == nil
}

func (c *tfoConn) NeedHandshake() bool {
	return c.conn() == nil
}

func (c *tfoConn) ReaderReplaceable() bool {
	return c.conn() != nil
}

func (c *tfoConn) WriterReplaceable() bool {
	return c.conn() != nil
}

func dialTFO(ctx context.Context, netDialer net.Dialer, network, address string) (net.Conn, error) {
	ctx, cancel := context.WithTimeout(ctx, DefaultTCPTimeout)
	dialer := tfo.Dialer{Dialer: netDialer, DisableTFO: false}
	return &tfoConn{
		dialed: make(chan struct{}),
		cancel: cancel,
		ctx:    ctx,
		dialFn: func(ctx context.Context, earlyData []byte) (net.Conn, error) {
			return dialer.DialContext(ctx, network, address, earlyData)
		},
	}, nil
}
