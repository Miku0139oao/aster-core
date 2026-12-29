package deadline

import (
	"net"
	"os"
	"sync"
	"time"

	"github.com/Miku0139oao/aster-core/common/atomic"
	"github.com/Miku0139oao/aster-core/common/pool"

	"github.com/metacubex/sing/common/buf"
	"github.com/metacubex/sing/common/bufio"
	"github.com/metacubex/sing/common/network"
)

type connReadResult struct {
	buffer []byte
	err    error
	pooled []byte
}

var connReadResultPool = sync.Pool{
	New: func() any { return new(connReadResult) },
}

func acquireConnReadResult() *connReadResult {
	return connReadResultPool.Get().(*connReadResult)
}

func releaseConnReadResult(result *connReadResult) {
	if result.pooled != nil {
		_ = pool.Put(result.pooled)
	}
	result.buffer = nil
	result.err = nil
	result.pooled = nil
	connReadResultPool.Put(result)
}

type Conn struct {
	network.ExtendedConn
	// mu serializes the read-mode decision in Read/ReadBuffer with
	// SetReadDeadline so a deadline cannot slip into the gap between the
	// zero-deadline check and the inRead flag.
	mu           sync.Mutex
	deadline     atomic.TypedValue[time.Time]
	pipeDeadline PipeDeadline
	disablePipe  atomic.Bool
	inRead       atomic.Bool
	resultCh     chan *connReadResult
}

func IsConn(conn any) bool {
	_, ok := conn.(*Conn)
	return ok
}

func NewConn(conn net.Conn) *Conn {
	c := &Conn{
		ExtendedConn: bufio.NewExtendedConn(conn),
		pipeDeadline: MakePipeDeadline(),
		resultCh:     make(chan *connReadResult, 1),
	}
	c.resultCh <- nil
	return c
}

func (c *Conn) Read(p []byte) (n int, err error) {
	select {
	case result := <-c.resultCh:
		if result != nil {
			n = copy(p, result.buffer)
			err = result.err
			if n >= len(result.buffer) {
				releaseConnReadResult(result)
				c.resultCh <- nil // finish cache read
			} else {
				result.buffer = result.buffer[n:]
				c.resultCh <- result // push back for next call
			}
			return
		} else {
			c.resultCh <- nil
			break
		}
	case <-c.pipeDeadline.Wait():
		return 0, os.ErrDeadlineExceeded
	}

	c.mu.Lock()
	if c.disablePipe.Load() {
		c.mu.Unlock()
		return c.ExtendedConn.Read(p)
	}
	if c.deadline.Load().IsZero() {
		c.inRead.Store(true)
		c.mu.Unlock()
		defer c.inRead.Store(false)
		return c.ExtendedConn.Read(p)
	}
	c.mu.Unlock()

	<-c.resultCh
	go c.pipeRead(len(p))

	return c.Read(p)
}

func (c *Conn) pipeRead(size int) {
	buffer := pool.Get(size)
	n, err := c.ExtendedConn.Read(buffer)
	result := acquireConnReadResult()
	result.err = err
	if n > 0 {
		result.buffer = buffer[:n]
		result.pooled = buffer
	} else {
		_ = pool.Put(buffer)
		result.buffer = nil
		result.pooled = nil
	}
	c.resultCh <- result
}

func (c *Conn) ReadBuffer(buffer *buf.Buffer) (err error) {
	select {
	case result := <-c.resultCh:
		if result != nil {
			n, _ := buffer.Write(result.buffer)
			err = result.err

			if n >= len(result.buffer) {
				releaseConnReadResult(result)
				c.resultCh <- nil // finish cache read
			} else {
				result.buffer = result.buffer[n:]
				c.resultCh <- result // push back for next call
			}
			return
		} else {
			c.resultCh <- nil
			break
		}
	case <-c.pipeDeadline.Wait():
		return os.ErrDeadlineExceeded
	}

	c.mu.Lock()
	if c.disablePipe.Load() {
		c.mu.Unlock()
		return c.ExtendedConn.ReadBuffer(buffer)
	}
	if c.deadline.Load().IsZero() {
		c.inRead.Store(true)
		c.mu.Unlock()
		defer c.inRead.Store(false)
		return c.ExtendedConn.ReadBuffer(buffer)
	}
	c.mu.Unlock()

	<-c.resultCh
	go c.pipeRead(buffer.FreeLen())

	return c.ReadBuffer(buffer)
}

func (c *Conn) SetReadDeadline(t time.Time) error {
	c.mu.Lock()
	if c.disablePipe.Load() {
		c.mu.Unlock()
		return c.ExtendedConn.SetReadDeadline(t)
	}
	if c.inRead.Load() {
		// A read is already blocked in the underlying conn; let the
		// underlying implementation interrupt it and stop emulating.
		c.disablePipe.Store(true)
		c.mu.Unlock()
		return c.ExtendedConn.SetReadDeadline(t)
	}
	c.deadline.Store(t)
	c.pipeDeadline.Set(t)
	c.mu.Unlock()
	return nil
}

func (c *Conn) SetDeadline(t time.Time) error {
	if err := c.SetReadDeadline(t); err != nil {
		return err
	}
	return c.ExtendedConn.SetWriteDeadline(t)
}

func (c *Conn) ReaderReplaceable() bool {
	select {
	case result := <-c.resultCh:
		c.resultCh <- result
		if result != nil {
			return false // cache reading
		} else {
			break
		}
	default:
		return false // pipe reading
	}
	return c.disablePipe.Load() || c.deadline.Load().IsZero()
}

func (c *Conn) WriterReplaceable() bool {
	return true
}

func (c *Conn) Upstream() any {
	return c.ExtendedConn
}
