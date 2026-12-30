package packet

import (
	"errors"
	"net"
	"os"
	"sync"

	"github.com/Miku0139oao/aster-core/common/pool"
)

// withBufferPacketConn is implemented by the UDP connections of the userspace IP stacks (mipstack and our gVisor fork).
//
// getBuffer is called at most once per read, after a datagram has arrived, with the size of that datagram.
// The caller owns the returned buffer, even when the read fails.
type withBufferPacketConn interface {
	net.PacketConn
	ReadFromWithBuffer(getBuffer func(sizeHint int) []byte) (int, net.Addr, error)
}

// enhanceWithBufferPacketConn takes a buffer from the pool only when a datagram has arrived,
// so an idle connection waiting in WaitReadFrom holds none.
type enhanceWithBufferPacketConn struct {
	withBufferPacketConn
}

func (c *enhanceWithBufferPacketConn) WaitReadFrom() (data []byte, put func(), addr net.Addr, err error) {
	arrival := arrivalBufPool.Get().(*arrivalBuf)
	var readN int
	readN, addr, err = c.withBufferPacketConn.ReadFromWithBuffer(arrival.getFn)
	readBuf := arrival.take()
	arrivalBufPool.Put(arrival)
	if readN > 0 && readBuf != nil {
		data = readBuf[:readN]
		put = acquireBufPut(readBuf)
	} else if readBuf != nil {
		_ = pool.Put(readBuf)
	}
	return data, put, addr, normalizeTimeout(err)
}

func (c *enhanceWithBufferPacketConn) ReadFrom(p []byte) (n int, addr net.Addr, err error) {
	n, addr, err = c.withBufferPacketConn.ReadFrom(p)
	return n, addr, normalizeTimeout(err)
}

func (c *enhanceWithBufferPacketConn) Upstream() any {
	return c.withBufferPacketConn
}

func (c *enhanceWithBufferPacketConn) WriterReplaceable() bool {
	return true
}

func (c *enhanceWithBufferPacketConn) ReaderReplaceable() bool {
	return true
}

// arrivalBuf keeps the buffer requested by one ReadFromWithBuffer call.
// It is pooled together with its bound callback, so reading a datagram allocates neither.
type arrivalBuf struct {
	buf   []byte
	getFn func(sizeHint int) []byte
}

func (a *arrivalBuf) get(sizeHint int) []byte {
	a.buf = pool.Get(sizeHint)
	return a.buf
}

func (a *arrivalBuf) take() []byte {
	buf := a.buf
	a.buf = nil
	return buf
}

var arrivalBufPool = sync.Pool{
	New: func() any {
		a := new(arrivalBuf)
		a.getFn = a.get
		return a
	},
}

// normalizeTimeout turns an expired deadline into os.ErrDeadlineExceeded.
// The timeout error of gVisor only implements net.Error, but readers that retry after a timeout look for os.ErrDeadlineExceeded.
func normalizeTimeout(err error) error {
	if err == nil || errors.Is(err, os.ErrDeadlineExceeded) {
		return err
	}
	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
		return os.ErrDeadlineExceeded
	}
	return err
}
