package openvpn

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/Miku0139oao/aster-core/common/pool"
)

// ControlIO carries whole control packets for a ControlChannel. Cancelling ctx
// ends the logical operation. PacketMux is the production implementation.
type ControlIO interface {
	ReadPacket(ctx context.Context) ([]byte, error)
	WritePacket(ctx context.Context, packet []byte) error
	Close() error
	LocalAddr() net.Addr
	RemoteAddr() net.Addr
}

// PacketIO moves whole OpenVPN packets over the underlying connection. Its reads
// and writes do not use the deadlines of that connection, which not every
// connection through another proxy supports. Close is the only way to interrupt
// them. PacketMux adds contexts on top.
type PacketIO interface {
	ReadPacket() ([]byte, error)
	WritePacket(packet []byte) error
	Close() error
	LocalAddr() net.Addr
	RemoteAddr() net.Addr
}

// errPacketDropped marks a write that lost one datagram without breaking the
// transport. Callers treat it like ordinary packet loss.
var errPacketDropped = errors.New("openvpn packet dropped")

// maxDatagramFailureTime is how long the writes of a UDP socket may keep failing
// before the socket counts as broken. A new one may have to use another local
// address, for example after the device moved to another network.
const maxDatagramFailureTime = 10 * time.Second

type streamPacketIO struct {
	conn net.Conn
}

type datagramPacketIO struct {
	conn net.Conn
	// isSocket is set for a real UDP socket, where a failed write says nothing
	// about the next one. Behind another proxy, an error can mean that the
	// connection to that proxy is gone.
	isSocket bool
	// received is set once a packet from the server arrived.
	received atomic.Bool
	// failingSince is when the first write failed after the last one that
	// succeeded, or nil.
	failingSince atomic.Pointer[time.Time]

	// readMu guards readBuf. datagramPacketIO is normally read only by
	// PacketMux.Run, but direct ReadPacket callers can race with it.
	readMu  sync.Mutex
	readBuf []byte
}

func NewDatagramPacketIO(conn net.Conn) PacketIO {
	_, isSocket := conn.(syscall.Conn)
	return &datagramPacketIO{conn: conn, isSocket: isSocket}
}

// readPacketOwned reads one datagram. The returned packet is a right-sized
// copy from the shared allocator with its own lifetime; when pooled is true
// the caller returns it with releasePooledPacket once finished. The 64 KiB
// read scratch is reused across datagrams because UDP conn.Read requires a
// buffer large enough for any datagram.
func (d *datagramPacketIO) readPacketOwned() ([]byte, bool, error) {
	d.readMu.Lock()
	defer d.readMu.Unlock()
	if d.readBuf == nil {
		d.readBuf = make([]byte, 64*1024)
	}
	n, err := d.conn.Read(d.readBuf)
	if err != nil {
		return nil, false, err
	}
	if n == 0 {
		return nil, false, nil
	}
	if !d.received.Load() {
		d.received.Store(true)
	}
	packet := pool.Get(n)
	copy(packet, d.readBuf[:n])
	return packet, true, nil
}

func (d *datagramPacketIO) ReadPacket() ([]byte, error) {
	packet, _, err := d.readPacketOwned()
	return packet, err
}

// WritePacket sends one datagram. An error that only concerns this datagram
// matches errPacketDropped.
func (d *datagramPacketIO) WritePacket(packet []byte) error {
	n, err := d.conn.Write(packet)
	if err == nil {
		if d.failingSince.Load() != nil {
			d.failingSince.Store(nil)
		}
		return nil
	}
	if n != 0 || !d.isTransient(err) {
		return err
	}
	return fmt.Errorf("%w: %w", errPacketDropped, err)
}

// isTransient reports whether later writes may succeed after one failed with
// err.
func (d *datagramPacketIO) isTransient(err error) bool {
	if !d.isSocket || errors.Is(err, net.ErrClosed) || errors.Is(err, os.ErrDeadlineExceeded) {
		return false
	}
	if !d.received.Load() && isNetworkUnreachable(err) {
		// Without a network, fail now instead of at the end of the handshake
		// timeout. Once the server has answered, the network may come back.
		return false
	}
	now := time.Now()
	if d.failingSince.CompareAndSwap(nil, &now) {
		return true
	}
	since := d.failingSince.Load()
	return since == nil || now.Sub(*since) < maxDatagramFailureTime
}

func isNetworkUnreachable(err error) bool {
	// Windows reports the Winsock code, which syscall.ENETUNREACH does not match.
	const wsaENETUNREACH = syscall.Errno(10051)
	return errors.Is(err, syscall.ENETUNREACH) || errors.Is(err, wsaENETUNREACH)
}

func (d *datagramPacketIO) Close() error {
	return d.conn.Close()
}

func (d *datagramPacketIO) LocalAddr() net.Addr {
	return d.conn.LocalAddr()
}

func (d *datagramPacketIO) RemoteAddr() net.Addr {
	return d.conn.RemoteAddr()
}

func NewTCPPacketIO(conn net.Conn) PacketIO {
	return &streamPacketIO{conn: conn}
}

func (s *streamPacketIO) readPacketOwned() ([]byte, bool, error) {
	var lenBuf [2]byte
	if _, err := io.ReadFull(s.conn, lenBuf[:]); err != nil {
		return nil, false, err
	}
	size := int(lenBuf[0])<<8 | int(lenBuf[1])
	if size == 0 {
		return nil, false, errors.New("empty openvpn tcp packet")
	}
	packet := pool.Get(size)
	if _, err := io.ReadFull(s.conn, packet); err != nil {
		_ = pool.Put(packet)
		return nil, false, err
	}
	return packet, true, nil
}

func (s *streamPacketIO) ReadPacket() ([]byte, error) {
	packet, _, err := s.readPacketOwned()
	return packet, err
}

func (s *streamPacketIO) WritePacket(packet []byte) error {
	if len(packet) > 0xffff {
		return fmt.Errorf("openvpn tcp packet too large: %d", len(packet))
	}
	frame := pool.Get(2 + len(packet))
	defer pool.Put(frame)
	frame[0] = byte(len(packet) >> 8)
	frame[1] = byte(len(packet))
	copy(frame[2:], packet)
	_, err := s.conn.Write(frame)
	return err
}

func (s *streamPacketIO) Close() error {
	return s.conn.Close()
}

func (s *streamPacketIO) LocalAddr() net.Addr {
	return s.conn.LocalAddr()
}

func (s *streamPacketIO) RemoteAddr() net.Addr {
	return s.conn.RemoteAddr()
}
