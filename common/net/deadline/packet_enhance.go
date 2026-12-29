package deadline

import (
	"net"
	"os"
	"runtime"
	"sync"

	"github.com/Miku0139oao/aster-core/common/net/packet"
)

type EnhancePacketConn struct {
	*NetPacketConn
	enhancePacketConn
}

var _ packet.EnhancePacketConn = (*EnhancePacketConn)(nil)

func NewEnhancePacketConn(pc packet.EnhancePacketConn) packet.EnhancePacketConn {
	return NewNetPacketConn(pc).(packet.EnhancePacketConn)
}

type enhanceReadResult struct {
	data []byte
	put  func()
	addr net.Addr
	err  error
}

var enhanceReadResultPool = sync.Pool{
	New: func() any { return new(enhanceReadResult) },
}

func acquireEnhanceReadResult() *enhanceReadResult {
	return enhanceReadResultPool.Get().(*enhanceReadResult)
}

func releaseEnhanceReadResult(result *enhanceReadResult) {
	result.data = nil
	result.put = nil
	result.addr = nil
	result.err = nil
	enhanceReadResultPool.Put(result)
}

type enhancePacketConn struct {
	netPacketConn     *NetPacketConn
	enhancePacketConn packet.EnhancePacketConn
}

func (c *enhancePacketConn) WaitReadFrom() (data []byte, put func(), addr net.Addr, err error) {
FOR:
	for {
		select {
		case result := <-c.netPacketConn.resultCh:
			if result != nil {
				if result, ok := result.(*enhanceReadResult); ok {
					data = result.data
					put = result.put
					addr = result.addr
					err = result.err
					releaseEnhanceReadResult(result)
					c.netPacketConn.resultCh <- nil // finish cache read
					return
				}
				c.netPacketConn.resultCh <- result // another type of read
				runtime.Gosched()                  // allowing other goroutines to run
				continue FOR
			} else {
				c.netPacketConn.resultCh <- nil
				break FOR
			}
		case <-c.netPacketConn.pipeDeadline.Wait():
			return nil, nil, nil, os.ErrDeadlineExceeded
		}
	}

	c.netPacketConn.mu.Lock()
	if c.netPacketConn.disablePipe.Load() {
		c.netPacketConn.mu.Unlock()
		return c.enhancePacketConn.WaitReadFrom()
	}
	if c.netPacketConn.deadline.Load().IsZero() {
		c.netPacketConn.inRead.Store(true)
		c.netPacketConn.mu.Unlock()
		defer c.netPacketConn.inRead.Store(false)
		data, put, addr, err = c.enhancePacketConn.WaitReadFrom()
		return
	}
	c.netPacketConn.mu.Unlock()

	<-c.netPacketConn.resultCh
	go c.pipeWaitReadFrom()

	return c.WaitReadFrom()
}

func (c *enhancePacketConn) pipeWaitReadFrom() {
	data, put, addr, err := c.enhancePacketConn.WaitReadFrom()
	result := acquireEnhanceReadResult()
	result.data = data
	result.put = put
	result.addr = addr
	result.err = err
	c.netPacketConn.resultCh <- result
}
