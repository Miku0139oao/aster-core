// Package wgbind connects the userspace WireGuard devices to the core's dialers.
// It behaves like sing-wireguard's ClientBind, and additionally moves several
// datagrams per system call where the platform and the dialed socket allow it.
package wgbind

import (
	"context"
	"errors"
	"io"
	"net"
	"net/netip"
	"sync"
	"sync/atomic"

	wireguard "github.com/metacubex/sing-wireguard"
	"github.com/metacubex/sing/common"
	"github.com/metacubex/sing/common/bufio"
	E "github.com/metacubex/sing/common/exceptions"
	M "github.com/metacubex/sing/common/metadata"
	N "github.com/metacubex/sing/common/network"
	"github.com/metacubex/wireguard-go/conn"
	"golang.org/x/net/ipv4"
)

const (
	// maxBatchSize is the largest number of datagrams handed to one system
	// call. A device keeps a 64 KiB buffer per slot for each direction, so this
	// is a trade between system calls and about 4 MiB of memory per device.
	maxBatchSize = 32

	// socketBufferSize is what wireguard-go's StdNetBind asks for. The OS
	// default overflows on the bursts a server sends at line rate, and TCP
	// inside the tunnel takes every overflow for path loss.
	socketBufferSize = 7 << 20
)

var _ conn.Bind = (*Bind)(nil)

// Bind is a conn.Bind that opens its socket through a dialer and reopens it
// after an error. The device serializes Open and Close; every other method may
// be called concurrently.
type Bind struct {
	ctx          context.Context
	errorHandler E.Handler
	dialer       N.Dialer
	isConnect    bool
	reserved     [3]uint8

	closed        atomic.Bool
	parseReserved atomic.Bool

	connAccess  sync.Mutex
	bindCtx     context.Context
	bindDone    context.CancelFunc
	conn        *wireConn
	connectAddr netip.AddrPort

	reservedAccess      sync.RWMutex
	reservedForEndpoint map[netip.AddrPort][3]uint8
}

// New creates a Bind. With isConnect it dials connectAddr, otherwise it listens
// and serves any number of endpoints. reserved is written into the header of
// outgoing packets whose endpoint has no value of its own.
func New(ctx context.Context, errorHandler E.Handler, dialer N.Dialer, isConnect bool, connectAddr netip.AddrPort, reserved [3]uint8) *Bind {
	bind := &Bind{
		ctx:                 ctx,
		errorHandler:        errorHandler,
		dialer:              dialer,
		isConnect:           isConnect,
		reserved:            reserved,
		connectAddr:         connectAddr,
		reservedForEndpoint: make(map[netip.AddrPort][3]uint8),
	}
	bind.parseReserved.Store(true)
	return bind
}

func (c *Bind) connect() (*wireConn, error) {
	c.connAccess.Lock()
	defer c.connAccess.Unlock()
	if c.closed.Load() {
		return nil, net.ErrClosed
	}
	if c.conn != nil && !c.conn.closed.Load() {
		return c.conn, nil
	}
	if c.isConnect {
		udpConn, err := c.dialer.DialContext(c.bindCtx, N.NetworkUDP, M.SocksaddrFromNetIP(c.connectAddr))
		if err != nil {
			return nil, err
		}
		c.conn = newConnectedConn(udpConn)
	} else {
		udpConn, err := c.dialer.ListenPacket(c.bindCtx, M.Socksaddr{Addr: netip.IPv4Unspecified()})
		if err != nil {
			return nil, err
		}
		c.conn = newListeningConn(udpConn)
	}
	return c.conn, nil
}

func (c *Bind) Open(port uint16) (fns []conn.ReceiveFunc, actualPort uint16, err error) {
	c.connAccess.Lock()
	defer c.connAccess.Unlock()
	c.bindCtx, c.bindDone = context.WithCancel(c.ctx)
	c.closed.Store(false)
	return []conn.ReceiveFunc{c.receive}, 0, nil
}

// receive reports recoverable errors as an empty read, because the device stops
// receiving for good after repeated errors. Only Close ends the receive loop.
func (c *Bind) receive(packets [][]byte, sizes []int, eps []conn.Endpoint) (count int, err error) {
	udpConn, err := c.connect()
	if err != nil {
		return c.receiveFailed(E.Cause(err, "connect to server"))
	}
	count, err = udpConn.receive(packets, sizes, eps)
	if err != nil {
		_ = udpConn.Close()
		return c.receiveFailed(E.Cause(err, "read packet"))
	}
	if c.parseReserved.Load() {
		for i, size := range sizes[:count] {
			if size > 3 {
				clear(packets[i][1:4])
			}
		}
	}
	return count, nil
}

func (c *Bind) receiveFailed(err error) (int, error) {
	if c.closed.Load() {
		return 0, net.ErrClosed
	}
	c.errorHandler.NewError(context.Background(), err)
	return 0, nil
}

func (c *Bind) Close() error {
	c.closed.Store(true)
	// Cancel before taking the lock: connect holds it while dialing.
	if c.bindDone != nil {
		c.bindDone()
	}
	c.connAccess.Lock()
	defer c.connAccess.Unlock()
	if c.conn != nil {
		_ = c.conn.Close()
	}
	c.conn = nil
	return nil
}

func (c *Bind) SetMark(mark uint32) error {
	return nil
}

// Send writes bufs to ep in order. bufs may be longer than BatchSize: the
// device takes its batch size from the larger of the bind and the IP stack.
func (c *Bind) Send(bufs [][]byte, ep conn.Endpoint) error {
	endpoint, ok := ep.(wireguard.Endpoint)
	if !ok {
		return conn.ErrWrongEndpointType
	}
	udpConn, err := c.connect()
	if err != nil {
		return err
	}
	destination := netip.AddrPort(endpoint)
	if c.parseReserved.Load() {
		reserved := c.reservedFor(destination)
		for _, b := range bufs {
			if len(b) > 3 {
				copy(b[1:4], reserved[:])
			}
		}
	}
	if err = udpConn.send(bufs, destination); err != nil {
		_ = udpConn.Close()
		return err
	}
	return nil
}

func (c *Bind) ParseEndpoint(s string) (conn.Endpoint, error) {
	ap, err := netip.ParseAddrPort(s)
	if err != nil {
		return nil, err
	}
	return wireguard.Endpoint(ap), nil
}

func (c *Bind) BatchSize() int {
	return batchSize()
}

// SetConnectAddr changes the server address. A connected socket to the previous
// address is closed, and the next send or receive dials the new one.
func (c *Bind) SetConnectAddr(connectAddr netip.AddrPort) {
	c.connAccess.Lock()
	defer c.connAccess.Unlock()
	if connectAddr == c.connectAddr {
		return
	}
	c.connectAddr = connectAddr
	if c.isConnect {
		if c.conn != nil {
			_ = c.conn.Close()
		}
		c.conn = nil
	}
}

func (c *Bind) SetReservedForEndpoint(destination netip.AddrPort, reserved [3]byte) {
	c.reservedAccess.Lock()
	defer c.reservedAccess.Unlock()
	c.reservedForEndpoint[reservedKey(destination)] = reserved
}

func (c *Bind) ResetReservedForEndpoint() {
	c.reservedAccess.Lock()
	defer c.reservedAccess.Unlock()
	clear(c.reservedForEndpoint)
}

func (c *Bind) reservedFor(destination netip.AddrPort) [3]uint8 {
	c.reservedAccess.RLock()
	defer c.reservedAccess.RUnlock()
	if reserved, loaded := c.reservedForEndpoint[reservedKey(destination)]; loaded {
		return reserved
	}
	return c.reserved
}

// reservedKey makes an IPv4 endpoint equal to its IPv4-mapped form. Peers are
// configured with the former, but once a peer has answered, the device uses the
// source address reported by the socket, which is mapped on dual-stack sockets.
func reservedKey(endpoint netip.AddrPort) netip.AddrPort {
	return netip.AddrPortFrom(endpoint.Addr().Unmap(), endpoint.Port())
}

// SetParseReserved controls whether the three reserved header bytes are written
// on send and cleared on receive.
func (c *Bind) SetParseReserved(parseReserved bool) {
	c.parseReserved.Store(parseReserved)
}

// batchIO is the part of ipv4.PacketConn that moves several datagrams at once.
// Its batch calls do not depend on the address family of the socket.
type batchIO interface {
	ReadBatch(ms []ipv4.Message, flags int) (int, error)
	WriteBatch(ms []ipv4.Message, flags int) (int, error)
}

// wireConn is one opened socket.
type wireConn struct {
	net.PacketConn
	// batch is nil when datagrams have to pass through PacketConn one by one.
	batch batchIO
	// A connected socket only talks to endpoint, and rejects sends that name an
	// address.
	connected bool
	endpoint  conn.Endpoint
	closed    atomic.Bool
}

func newConnectedConn(rawConn net.Conn) *wireConn {
	setSocketBuffers(rawConn)
	remote := M.SocksaddrFromNet(rawConn.RemoteAddr())
	return &wireConn{
		PacketConn: bufio.NewUnbindPacketConn(rawConn),
		batch:      socketBatchIO(rawConn),
		connected:  true,
		endpoint:   wireguard.Endpoint(M.AddrPortFromNet(remote.UDPAddr())),
	}
}

func newListeningConn(rawConn net.PacketConn) *wireConn {
	setSocketBuffers(rawConn)
	return &wireConn{
		PacketConn: rawConn,
		batch:      socketBatchIO(rawConn),
	}
}

// socketBatchIO returns nil unless rawConn itself is a system socket. Wrappers
// are not looked through: the Upstream chain of a dialer-proxy connection ends
// at a system socket too, and using that one would skip the proxy's framing,
// encryption and traffic accounting.
func socketBatchIO(rawConn any) batchIO {
	udpConn, ok := rawConn.(*net.UDPConn)
	if !ok {
		return nil
	}
	return newBatchIO(udpConn)
}

func (w *wireConn) Close() error {
	if w.closed.Swap(true) {
		return nil
	}
	return w.PacketConn.Close()
}

func (w *wireConn) receive(packets [][]byte, sizes []int, eps []conn.Endpoint) (int, error) {
	if w.batch != nil {
		return w.receiveBatch(packets, sizes, eps)
	}
	n, addr, err := w.ReadFrom(packets[0])
	if err != nil {
		return 0, err
	}
	sizes[0] = n
	if w.connected {
		eps[0] = w.endpoint
	} else {
		eps[0] = wireguard.Endpoint(M.AddrPortFromNet(addr))
	}
	return 1, nil
}

func (w *wireConn) receiveBatch(packets [][]byte, sizes []int, eps []conn.Endpoint) (int, error) {
	batch := acquireMessageBatch()
	defer batch.release()
	messages := batch.fill(packets, nil)
	count, err := w.batch.ReadBatch(messages, 0)
	if err != nil {
		return 0, err
	}
	var previous netip.AddrPort
	for i := range messages[:count] {
		sizes[i] = messages[i].N
		if w.connected {
			eps[i] = w.endpoint
			continue
		}
		source := M.AddrPortFromNet(messages[i].Addr)
		if i > 0 && source == previous {
			eps[i] = eps[i-1]
			continue
		}
		eps[i] = wireguard.Endpoint(source)
		previous = source
	}
	return count, nil
}

func (w *wireConn) send(bufs [][]byte, destination netip.AddrPort) error {
	if w.batch != nil {
		return w.sendBatch(bufs, destination)
	}
	var addr net.Addr
	if !w.connected {
		// Not pooled: a wrapped connection may keep the address after WriteTo.
		addr = net.UDPAddrFromAddrPort(destination)
	}
	for _, b := range bufs {
		if _, err := w.WriteTo(b, addr); err != nil {
			return err
		}
	}
	return nil
}

func (w *wireConn) sendBatch(bufs [][]byte, destination netip.AddrPort) error {
	batch := acquireMessageBatch()
	defer batch.release()
	var addr net.Addr
	if !w.connected {
		addr = batch.setDestination(destination)
	}
	if len(bufs) == 1 {
		// A plain write is cheaper than a batch of one, and the gVisor stack
		// never hands out more than one packet at a time.
		_, err := w.WriteTo(bufs[0], addr)
		if err != nil && !w.connected {
			// The error holds addr and outlives this call, while the next send
			// that takes the batch from the pool overwrites addr.
			var opErr *net.OpError
			if errors.As(err, &opErr) {
				opErr.Addr = net.UDPAddrFromAddrPort(destination)
			}
		}
		return err
	}
	for len(bufs) > 0 {
		messages := batch.fill(bufs, addr)
		if err := writeMessages(w.batch, messages); err != nil {
			return err
		}
		bufs = bufs[len(messages):]
	}
	return nil
}

// writeMessages sends every message in order. The kernel may accept only the
// first part of a batch, so the rest is submitted again.
func writeMessages(writer batchIO, messages []ipv4.Message) error {
	for len(messages) > 0 {
		n, err := writer.WriteBatch(messages, 0)
		if err != nil {
			return err
		}
		if n <= 0 {
			return io.ErrNoProgress
		}
		messages = messages[n:]
	}
	return nil
}

// messageBatch is the reusable argument of one batched system call. Concurrent
// sends each take their own from the pool.
type messageBatch struct {
	messages [maxBatchSize]ipv4.Message
	buffers  [maxBatchSize][]byte // messages[i].Buffers is buffers[i : i+1]
	used     int
	address  net.UDPAddr
	ip       [net.IPv6len]byte // backs address.IP
}

var messageBatchPool = sync.Pool{
	New: func() any {
		batch := new(messageBatch)
		for i := range batch.messages {
			batch.messages[i].Buffers = batch.buffers[i : i+1 : i+1]
		}
		return batch
	},
}

func acquireMessageBatch() *messageBatch {
	return messageBatchPool.Get().(*messageBatch)
}

// release drops the references to packet buffers and returns b to the pool.
func (b *messageBatch) release() {
	for i := range b.messages[:b.used] {
		b.buffers[i] = nil
		b.messages[i] = ipv4.Message{Buffers: b.messages[i].Buffers}
	}
	b.used = 0
	messageBatchPool.Put(b)
}

// fill assigns as many bufs as fit, one per message, and returns those messages.
func (b *messageBatch) fill(bufs [][]byte, addr net.Addr) []ipv4.Message {
	count := min(len(bufs), maxBatchSize)
	for i, buf := range bufs[:count] {
		b.buffers[i] = buf
		b.messages[i].Addr = addr
	}
	b.used = max(b.used, count)
	return b.messages[:count]
}

func (b *messageBatch) setDestination(destination netip.AddrPort) *net.UDPAddr {
	addr := destination.Addr()
	if addr.Is4() {
		ip4 := addr.As4()
		copy(b.ip[:], ip4[:])
		b.address.IP = b.ip[:net.IPv4len]
	} else {
		b.ip = addr.As16()
		b.address.IP = b.ip[:]
	}
	b.address.Port = int(destination.Port())
	b.address.Zone = addr.Zone()
	return &b.address
}

func setSocketBuffers(udpConn any) {
	if c, ok := common.Cast[interface{ SetReadBuffer(int) error }](udpConn); ok {
		_ = c.SetReadBuffer(socketBufferSize)
	}
	if c, ok := common.Cast[interface{ SetWriteBuffer(int) error }](udpConn); ok {
		_ = c.SetWriteBuffer(socketBufferSize)
	}
}
