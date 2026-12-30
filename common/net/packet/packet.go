package packet

import (
	"net"
	"sync"
	"sync/atomic"

	"github.com/Miku0139oao/aster-core/common/pool"
)

type WaitReadFrom interface {
	WaitReadFrom() (data []byte, put func(), addr net.Addr, err error)
}

// udpAddrWithIP keeps a datagram's source address and its IP bytes in one
// allocation. Building net.UDPAddr{IP: from.Addr[:]} separately allocates the
// address and the 4- or 16-byte slice backing it; this is on the per-datagram
// receive path of every *net.UDPConn-backed UDP inbound.
//
// A fresh object is still allocated per datagram on purpose:
// listener/socks documents that callers may retain the address past put(), so
// pooling it would hand out mutated memory.
type udpAddrWithIP struct {
	addr net.UDPAddr
	ip   [net.IPv6len]byte
}

func (u *udpAddrWithIP) setIPv4(ip [4]byte, port int) *net.UDPAddr {
	copy(u.ip[:], ip[:])
	// Three-index slice keeps len==cap==4, matching net.UDPAddrFromAddrPort.
	u.addr.IP = u.ip[:4:4]
	u.addr.Port = port
	u.addr.Zone = ""
	return &u.addr
}

func (u *udpAddrWithIP) setIPv6(ip [16]byte, port int, zone string) *net.UDPAddr {
	copy(u.ip[:], ip[:])
	u.addr.IP = u.ip[:net.IPv6len:net.IPv6len]
	u.addr.Port = port
	u.addr.Zone = zone
	return &u.addr
}

type EnhancePacketConn interface {
	net.PacketConn
	WaitReadFrom
}

func NewEnhancePacketConn(pc net.PacketConn) EnhancePacketConn {
	if udpConn, isUDPConn := pc.(*net.UDPConn); isUDPConn {
		return &enhanceUDPConn{UDPConn: udpConn}
	}
	if enhancePC, isEnhancePC := pc.(EnhancePacketConn); isEnhancePC {
		return enhancePC
	}
	if singPC, isSingPC := pc.(SingPacketConn); isSingPC {
		return newEnhanceSingPacketConn(singPC)
	}
	if withBufferPC, isWithBufferPC := pc.(withBufferPacketConn); isWithBufferPC {
		return &enhanceWithBufferPacketConn{withBufferPacketConn: withBufferPC}
	}
	return &enhancePacketConn{PacketConn: pc}
}

type enhancePacketConn struct {
	net.PacketConn
}

func (c *enhancePacketConn) WaitReadFrom() (data []byte, put func(), addr net.Addr, err error) {
	return waitReadFrom(c.PacketConn)
}

func (c *enhancePacketConn) Upstream() any {
	return c.PacketConn
}

func (c *enhancePacketConn) WriterReplaceable() bool {
	return true
}

func (c *enhancePacketConn) ReaderReplaceable() bool {
	return true
}

func (c *enhanceUDPConn) Upstream() any {
	return c.UDPConn
}

func (c *enhanceUDPConn) WriterReplaceable() bool {
	return true
}

func (c *enhanceUDPConn) ReaderReplaceable() bool {
	return true
}

type bufPutter struct {
	buf   []byte
	fn    func()
	armed atomic.Bool
}

func (p *bufPutter) release() {
	if !p.armed.CompareAndSwap(true, false) {
		return
	}
	buf := p.buf
	p.buf = nil
	if buf != nil {
		_ = pool.Put(buf)
	}
	bufPutterPool.Put(p)
}

var bufPutterPool = sync.Pool{
	New: func() any { return new(bufPutter) },
}

func acquireBufPut(buf []byte) func() {
	p := bufPutterPool.Get().(*bufPutter)
	p.buf = buf
	p.armed.Store(true)
	if p.fn == nil {
		p.fn = p.release
	}
	return p.fn
}

type udpWaitSlot struct {
	buf     []byte
	data    []byte
	addr    net.Addr
	readErr error
	readFn  func(uintptr) bool
	putFn   func()
	hasData bool
	armed   atomic.Bool
}

func (s *udpWaitSlot) dropBuf() {
	if s.buf != nil {
		_ = pool.Put(s.buf)
		s.buf = nil
	}
	s.data = nil
}

func (s *udpWaitSlot) reset() {
	s.dropBuf()
	s.addr = nil
	s.readErr = nil
	s.hasData = false
}

func (s *udpWaitSlot) release() {
	if !s.armed.CompareAndSwap(true, false) {
		return
	}
	s.dropBuf()
	s.addr = nil
	s.readErr = nil
	s.hasData = false
	udpWaitSlotPool.Put(s)
}

var udpWaitSlotPool = sync.Pool{
	New: func() any { return new(udpWaitSlot) },
}

func acquireUDPWaitSlot() *udpWaitSlot {
	s := udpWaitSlotPool.Get().(*udpWaitSlot)
	s.reset()
	s.armed.Store(true)
	if s.putFn == nil {
		s.putFn = s.release
		s.readFn = s.rawRead
	}
	return s
}

// udpRightSizeThreshold is the largest datagram payload copied into a
// right-sized pooled buffer after a read. Internet UDP payloads fit in 2 KiB;
// the allocator size classes up to 2 KiB are ordinary sync.Pool buckets.
const udpRightSizeThreshold = 2 << 10

// RightSizeBuf shrinks a received datagram that currently occupies a full
// pool.Get(pool.UDPBufferSize) read slab: when 0 < n <= udpRightSizeThreshold
// and n < len(buf), the first n bytes are copied into a pool.Get(n) buffer,
// the full slab is returned to the pool immediately, and the smaller buffer
// (len n, cap equal to the allocator's power-of-two class >= n) is returned.
// In-place consumers such as shadowaead.Unpack rely on cap >= len and are
// satisfied by pool.Get(n).
//
// For n <= 0, n > udpRightSizeThreshold or n >= len(buf) buf is returned
// unchanged so callers keep their existing slicing and pool.Put behavior.
func RightSizeBuf(buf []byte, n int) []byte {
	if n <= 0 || n > udpRightSizeThreshold || n >= len(buf) {
		return buf
	}
	small := pool.Get(n)
	copy(small, buf[:n])
	_ = pool.Put(buf)
	return small
}

func (c *enhanceUDPConn) WaitReadFrom() (data []byte, put func(), addr net.Addr, err error) {
	if c.rawConn == nil {
		c.rawConn, _ = c.UDPConn.SyscallConn()
	}
	s := acquireUDPWaitSlot()
	err = c.rawConn.Read(s.readFn)
	if err != nil {
		s.release()
		return
	}
	if s.readErr != nil {
		err = s.readErr
		s.release()
		return
	}
	// rawRead only leaves s.buf set after a successful recv, so the slab can be
	// swapped here without touching the platform read paths. s.buf is what put
	// returns to the pool, so it must hold the right-sized buffer.
	if s.buf != nil {
		if n := len(s.data); n > 0 {
			s.buf = RightSizeBuf(s.buf, n)
			s.data = s.buf[:n]
		}
	}
	data, addr = s.data, s.addr
	if s.buf != nil {
		put = s.putFn
	} else {
		s.release()
	}
	return
}

func waitReadFrom(pc net.PacketConn) (data []byte, put func(), addr net.Addr, err error) {
	readBuf := pool.Get(pool.UDPBufferSize)
	var readN int
	readN, addr, err = pc.ReadFrom(readBuf)
	if readN > 0 {
		readBuf = RightSizeBuf(readBuf, readN)
		data = readBuf[:readN]
		put = acquireBufPut(readBuf)
	} else {
		_ = pool.Put(readBuf)
	}
	return
}
