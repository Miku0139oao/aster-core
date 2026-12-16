package openvpn

import (
	"context"
	"net"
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
	readPacketOwned(ctx context.Context) ([]byte, bool, error)
}

// readPacketOwnedFromIO reads one packet from io, returning ownership
// information when io supports it. A *PacketMux reads its control channel
// here, matching PacketMux.ReadPacket's historical behavior.
func readPacketOwnedFromIO(ctx context.Context, io PacketIO) ([]byte, bool, error) {
	switch r := io.(type) {
	case *PacketMux:
		return r.readPacketOwned(ctx, true)
	case ownedPacketReader:
		return r.readPacketOwned(ctx)
	default:
		packet, err := io.ReadPacket(ctx)
		return packet, false, err
	}
}

type muxPacket struct {
	data   []byte
	pooled bool
}

type PacketMux struct {
	io PacketIO

	control chan muxPacket
	data    chan muxPacket
	done    chan struct{}
	once    sync.Once
}

func NewPacketMux(io PacketIO) *PacketMux {
	return &PacketMux{
		io:      io,
		control: make(chan muxPacket, 64),
		data:    make(chan muxPacket, 256),
		done:    make(chan struct{}),
	}
}

func (m *PacketMux) Run(ctx context.Context) {
	defer m.Close()
	for ctx.Err() == nil {
		packet, pooled, err := readPacketOwnedFromIO(ctx, m.io)
		if err != nil {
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
		case <-ctx.Done():
			releasePooledPacket(packet, pooled)
			return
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
		return muxPacket{}, net.ErrClosed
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

func (m *PacketMux) WritePacket(ctx context.Context, packet []byte) error {
	return m.io.WritePacket(ctx, packet)
}

func (m *PacketMux) Close() error {
	m.once.Do(func() {
		close(m.done)
		_ = m.io.Close()
	})
	return nil
}

func (m *PacketMux) LocalAddr() net.Addr {
	return m.io.LocalAddr()
}

func (m *PacketMux) RemoteAddr() net.Addr {
	return m.io.RemoteAddr()
}
