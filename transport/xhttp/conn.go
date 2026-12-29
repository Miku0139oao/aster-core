package xhttp

import (
	"errors"
	"io"
	"net"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Miku0139oao/aster-core/common/httputils"
)

type Conn struct {
	writer io.WriteCloser
	reader io.ReadCloser

	// abort ends the requests that reader depends on. Close calls it before it
	// closes reader: closing an HTTP/2 response body waits until the stream is
	// cleaned up or its request is canceled, and a stalled connection holds the
	// cleanup up until the connection itself fails.
	abort func()

	// onClose releases what has to outlive reader. Close calls it last, so it may
	// take locks that must not be held while reader is still closing.
	onClose func()

	httputils.NetAddr

	closeOnce  sync.Once
	closeErr   error
	closed     atomic.Bool
	deadline   *time.Timer
	deadlineMu sync.Mutex
}

func (c *Conn) Write(b []byte) (int, error) {
	return c.writer.Write(b)
}

func (c *Conn) Read(b []byte) (int, error) {
	return c.reader.Read(b)
}

func (c *Conn) Close() error {
	c.closeOnce.Do(func() {
		c.closed.Store(true)
		c.deadlineMu.Lock()
		if c.deadline != nil {
			c.deadline.Stop()
			c.deadline = nil
		}
		c.deadlineMu.Unlock()

		writerErr := c.writer.Close()
		if c.abort != nil {
			c.abort()
		}
		c.closeErr = errors.Join(writerErr, c.reader.Close())
		if c.onClose != nil {
			c.onClose()
		}
	})
	return c.closeErr
}

func (c *Conn) SetReadDeadline(t time.Time) error  { return c.SetDeadline(t) }
func (c *Conn) SetWriteDeadline(t time.Time) error { return c.SetDeadline(t) }

func (c *Conn) SetDeadline(t time.Time) error {
	c.deadlineMu.Lock()
	defer c.deadlineMu.Unlock()
	if c.closed.Load() {
		return net.ErrClosed
	}
	if t.IsZero() {
		if c.deadline != nil {
			c.deadline.Stop()
			c.deadline = nil
		}
		return nil
	}
	d := time.Until(t)
	if c.deadline != nil {
		c.deadline.Reset(d)
		return nil
	}
	c.deadline = time.AfterFunc(d, func() {
		c.Close()
	})
	return nil
}
