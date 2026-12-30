package openvpn

import (
	"context"
	"errors"
	"fmt"
	"net"
	"slices"
	"sync"

	"github.com/Miku0139oao/aster-core/common/pool"
)

// releasePooledPacket returns a packet obtained from the shared allocator.
// Buffers that were not allocated by the pool are owned by the caller and
// must not be put back.
func releasePooledPacket(packet []byte, pooled bool) {
	if pooled && packet != nil {
		_ = pool.Put(packet)
	}
}

// ownedPacketReader is implemented by PacketIO values that hand out buffers
// from the shared allocator and report whether the caller must release them.
type ownedPacketReader interface {
	readPacketOwned() ([]byte, bool, error)
}

// readPacketOwnedFromIO reads one packet from io, returning ownership
// information when io supports it.
func readPacketOwnedFromIO(io PacketIO) ([]byte, bool, error) {
	if r, ok := io.(ownedPacketReader); ok {
		return r.readPacketOwned()
	}
	packet, err := io.ReadPacket()
	return packet, false, err
}

// readControlPacketOwned is readPacketOwnedFromIO for a ControlIO. Only a
// PacketMux returns pooled packets.
func readControlPacketOwned(ctx context.Context, io ControlIO) ([]byte, bool, error) {
	if mux, ok := io.(*PacketMux); ok {
		return mux.readPacketOwned(ctx, true)
	}
	packet, err := io.ReadPacket(ctx)
	return packet, false, err
}

type muxPacket struct {
	data   []byte
	pooled bool
}

// PacketMux shares one PacketIO between the control channel and the data channel.
// It adds contexts to the operations of the PacketIO, which only Close can
// interrupt.
type PacketMux struct {
	io PacketIO

	control chan muxPacket
	data    chan muxPacket
	gate    writeGate

	done chan struct{}
	once sync.Once
	// closeCause is the failure that closed the mux, or nil after Close. It is
	// set before done is closed and does not change afterwards.
	closeCause error
}

var _ ControlIO = (*PacketMux)(nil)

func NewPacketMux(io PacketIO) *PacketMux {
	return &PacketMux{
		io:      io,
		control: make(chan muxPacket, 64),
		data:    make(chan muxPacket, 256),
		done:    make(chan struct{}),
	}
}

// Run distributes incoming packets until the transport fails or ctx ends. The mux
// is closed when it returns.
func (m *PacketMux) Run(ctx context.Context) {
	stop := context.AfterFunc(ctx, func() { m.closeWith(nil) })
	defer stop()
	for {
		packet, pooled, err := readPacketOwnedFromIO(m.io)
		if err != nil {
			m.closeWith(err)
			return
		}
		if len(packet) == 0 {
			releasePooledPacket(packet, pooled)
			continue
		}
		opcode, _ := parseOpcodeKeyID(packet[0])
		ch := m.data
		if opcode.IsControl() {
			ch = m.control
		}
		select {
		case ch <- muxPacket{data: packet, pooled: pooled}:
		case <-m.done:
			releasePooledPacket(packet, pooled)
			return
		}
	}
}

func (m *PacketMux) readMuxPacket(ctx context.Context, control bool) (muxPacket, error) {
	ch := m.data
	if control {
		ch = m.control
	}
	select {
	case packet := <-ch:
		return packet, nil
	case <-ctx.Done():
		return muxPacket{}, ctx.Err()
	case <-m.done:
	}
	// Packets that arrived before the end are still valid. The last one often
	// says why the server closes the connection.
	select {
	case packet := <-ch:
		return packet, nil
	default:
		return muxPacket{}, m.closedError()
	}
}

// readPacketOwned returns one packet together with its pool ownership. When
// pooled is true the caller must call releasePooledPacket after the last use
// of any slice derived from the packet.
func (m *PacketMux) readPacketOwned(ctx context.Context, control bool) ([]byte, bool, error) {
	packet, err := m.readMuxPacket(ctx, control)
	if err != nil {
		return nil, false, err
	}
	return packet.data, packet.pooled, nil
}

// ReadPacket returns a control packet. The caller owns the returned slice;
// pooled buffers are not recycled because there is no release hook.
func (m *PacketMux) ReadPacket(ctx context.Context) ([]byte, error) {
	packet, err := m.readMuxPacket(ctx, true)
	if err != nil {
		return nil, err
	}
	return packet.data, nil
}

// ReadDataPacket returns a data packet. The caller owns the returned slice;
// pooled buffers are not recycled because there is no release hook.
func (m *PacketMux) ReadDataPacket(ctx context.Context) ([]byte, error) {
	packet, err := m.readMuxPacket(ctx, false)
	if err != nil {
		return nil, err
	}
	return packet.data, nil
}

// WritePacket sends a control packet, ahead of data packets that are waiting. It
// returns when ctx ends, even if the transport is stuck. The packet may then
// still be sent, so the caller must not change it afterwards.
func (m *PacketMux) WritePacket(ctx context.Context, packet []byte) error {
	if err := m.beginWrite(ctx, true); err != nil {
		return err
	}
	result := make(chan error, 1)
	go func() { result <- m.finishWrite(packet) }()
	select {
	case err := <-result:
		return err
	case <-ctx.Done():
		return ctx.Err()
	}
}

// WriteDataPacket sends a data packet. It returns errPacketDropped when only
// this packet was lost and the transport is still usable. The end of ctx
// interrupts the wait for other writes. A packet that is already being written is
// only interrupted by Close, which saves a goroutine per packet.
func (m *PacketMux) WriteDataPacket(ctx context.Context, packet []byte) error {
	if err := m.beginWrite(ctx, false); err != nil {
		return err
	}
	return m.finishWrite(packet)
}

// beginWrite waits until the caller may use the transport. Unless it fails, the
// caller has to call finishWrite.
func (m *PacketMux) beginWrite(ctx context.Context, control bool) error {
	acquired := m.gate.acquire(ctx, m.done, control)
	err := ctx.Err()
	select {
	case <-m.done:
		err = m.closedError()
	default:
	}
	if acquired && err != nil {
		m.gate.release()
	}
	return err
}

// finishWrite writes packet and lets the next write start.
func (m *PacketMux) finishWrite(packet []byte) error {
	defer m.gate.release()
	err := m.io.WritePacket(packet)
	if err == nil || errors.Is(err, errPacketDropped) {
		return err
	}
	select {
	case <-m.done:
		return m.closedError()
	default:
		// A part of the packet may have been sent, so nothing can follow it.
		m.closeWith(err)
		return err
	}
}

func (m *PacketMux) Close() error {
	m.closeWith(nil)
	return nil
}

func (m *PacketMux) closeWith(cause error) {
	m.once.Do(func() {
		m.closeCause = cause
		close(m.done)
		_ = m.io.Close()
	})
}

// closedError is the error of operations on a closed mux. It matches
// net.ErrClosed, and the failure that closed the mux if there was one. It must
// only be called after done was closed.
func (m *PacketMux) closedError() error {
	if m.closeCause == nil || errors.Is(m.closeCause, net.ErrClosed) {
		return net.ErrClosed
	}
	return fmt.Errorf("%w: %w", net.ErrClosed, m.closeCause)
}

func (m *PacketMux) LocalAddr() net.Addr {
	return m.io.LocalAddr()
}

func (m *PacketMux) RemoteAddr() net.Addr {
	return m.io.RemoteAddr()
}

// writeGate lets one writer at a time use the transport. Waiting control packets
// go before waiting data packets, so that a busy tunnel cannot delay a key
// exchange. The zero value is ready to use.
type writeGate struct {
	mu   sync.Mutex
	busy bool
	// control and data are the waiting writers, oldest first. Closing the channel
	// of a writer hands the gate over to it.
	control []chan struct{}
	data    []chan struct{}
}

// acquire waits for the gate until ctx or done ends. When it returns true, the
// caller has to call release.
func (g *writeGate) acquire(ctx context.Context, done <-chan struct{}, control bool) bool {
	g.mu.Lock()
	if !g.busy {
		g.busy = true
		g.mu.Unlock()
		return true
	}
	queue := &g.data
	if control {
		queue = &g.control
	}
	turn := make(chan struct{})
	*queue = append(*queue, turn)
	g.mu.Unlock()

	select {
	case <-turn:
		return true
	case <-ctx.Done():
	case <-done:
	}

	g.mu.Lock()
	defer g.mu.Unlock()
	if i := slices.Index(*queue, turn); i >= 0 {
		*queue = slices.Delete(*queue, i, i+1)
	} else {
		// The gate was handed over at the same time. Pass it on.
		g.releaseLocked()
	}
	return false
}

func (g *writeGate) release() {
	g.mu.Lock()
	g.releaseLocked()
	g.mu.Unlock()
}

// releaseLocked hands the gate over to the next writer. g.mu must be held by the
// caller.
func (g *writeGate) releaseLocked() {
	queue := &g.control
	if len(*queue) == 0 {
		queue = &g.data
	}
	if len(*queue) == 0 {
		g.busy = false
		return
	}
	turn := (*queue)[0]
	*queue = slices.Delete(*queue, 0, 1)
	close(turn)
}
