package shadowquic

import (
	"context"
	"net"
	"os"
	"sync"
	"time"

	"github.com/Miku0139oao/aster-core/common/atomic"
	"github.com/Miku0139oao/aster-core/common/net/deadline"

	"github.com/metacubex/jls-quic-go"
)

const packetInputQueue = 128

type sendEntry struct {
	mu         sync.Mutex
	id         uint16
	registered bool
	failed     error
	stream     *quic.SendStream
}

type association struct {
	parent  *connState
	mode    udpMode
	control *quic.Stream

	ctx    context.Context
	cancel context.CancelFunc

	input chan receivedPacket

	mu             sync.Mutex
	sendIDs        map[string]*sendEntry
	sendIDSet      map[uint16]struct{}
	recvIDSet      map[uint16]struct{}
	uniStreams     map[string]*quic.SendStream
	controlWriteMu sync.Mutex

	closed    chan struct{}
	closeOnce sync.Once
	closeErr  error

	readDeadline      deadline.PipeDeadline
	writeDeadline     deadline.PipeDeadline
	writeDeadlineTime atomic.TypedValue[time.Time]
}

func newAssociation(parent *connState, control *quic.Stream, mode udpMode) *association {
	ctx, cancel := context.WithCancel(parent.ctx)
	a := &association{
		parent:        parent,
		mode:          mode,
		control:       control,
		ctx:           ctx,
		cancel:        cancel,
		input:         make(chan receivedPacket, packetInputQueue),
		sendIDs:       make(map[string]*sendEntry),
		sendIDSet:     make(map[uint16]struct{}),
		recvIDSet:     make(map[uint16]struct{}),
		uniStreams:    make(map[string]*quic.SendStream),
		closed:        make(chan struct{}),
		readDeadline:  deadline.MakePipeDeadline(),
		writeDeadline: deadline.MakePipeDeadline(),
	}
	go a.readControl()
	go func() {
		select {
		case <-parent.ctx.Done():
			_ = a.Close()
		case <-a.closed:
		}
	}()
	return a
}

func (a *association) readControl() {
	defer a.Close()

	for {
		addr, id, err := ReadUDPControl(a.control)
		if err != nil {
			return
		}
		a.mu.Lock()
		a.recvIDSet[id] = struct{}{}
		a.mu.Unlock()
		a.parent.storeRecv(id, a, addr)
	}
}

func (a *association) deliver(packet receivedPacket) {
	select {
	case a.input <- packet:
	case <-a.closed:
	default:
	}
}

func (a *association) ReadFrom(p []byte) (int, net.Addr, error) {
	select {
	case packet := <-a.input:
		return copy(p, packet.data), packet.addr, nil
	case <-a.closed:
		return 0, nil, net.ErrClosed
	case <-a.readDeadline.Wait():
		return 0, nil, os.ErrDeadlineExceeded
	}
}

func (a *association) WaitReadFrom() ([]byte, func(), net.Addr, error) {
	select {
	case packet := <-a.input:
		return packet.data, nil, packet.addr, nil
	case <-a.closed:
		return nil, nil, nil, net.ErrClosed
	case <-a.readDeadline.Wait():
		return nil, nil, nil, os.ErrDeadlineExceeded
	}
}

func (a *association) WriteTo(p []byte, addr net.Addr) (n int, err error) {
	if len(p) > maxUDPPacketSize {
		return 0, errPacketTooLarge
	}
	select {
	case <-a.closed:
		return 0, net.ErrClosed
	case <-a.writeDeadline.Wait():
		return 0, os.ErrDeadlineExceeded
	default:
	}

	socksAddr, err := AddrFromNetAddr(addr)
	if err != nil {
		return 0, err
	}
	key := string(socksAddr)

	a.mu.Lock()
	select {
	case <-a.closed:
		a.mu.Unlock()
		return 0, net.ErrClosed
	default:
	}
	entry := a.sendIDs[key]
	if entry == nil {
		id, err := a.parent.allocSendID()
		if err != nil {
			a.mu.Unlock()
			return 0, err
		}
		entry = &sendEntry{id: id}
		a.sendIDs[key] = entry
		a.sendIDSet[id] = struct{}{}
	}
	a.mu.Unlock()

	// Only map bookkeeping is guarded by a.mu. Control registration and
	// stream writes are serialized per target so Close can interrupt them
	// without waiting for a stalled peer.
	entry.mu.Lock()
	defer entry.mu.Unlock()

	if entry.failed != nil {
		return 0, entry.failed
	}
	select {
	case <-a.closed:
		return 0, net.ErrClosed
	default:
	}

	if !entry.registered {
		a.controlWriteMu.Lock()
		err = WriteUDPControl(a.control, socksAddr, entry.id)
		a.controlWriteMu.Unlock()
		if err != nil {
			a.dropSendEntry(key, entry, err)
			return 0, err
		}
		entry.registered = true
	}

	switch a.mode {
	case udpModeStream:
		stream := entry.stream
		if stream == nil {
			stream, err = a.parent.quicConn.OpenUniStreamSync(a.ctx)
			if err != nil {
				return 0, err
			}
			a.mu.Lock()
			select {
			case <-a.closed:
				a.mu.Unlock()
				stream.CancelWrite(0)
				return 0, net.ErrClosed
			default:
			}
			a.uniStreams[key] = stream
			_ = stream.SetWriteDeadline(a.writeDeadlineTime.Load())
			a.mu.Unlock()
			entry.stream = stream
			if err = WritePacketStreamHeader(stream, entry.id); err != nil {
				a.resetSendStream(key, entry, stream)
				return 0, err
			}
		} else {
			a.mu.Lock()
			_ = stream.SetWriteDeadline(a.writeDeadlineTime.Load())
			a.mu.Unlock()
		}
		if err = WritePacketStreamPayload(stream, p); err != nil {
			a.resetSendStream(key, entry, stream)
			return 0, err
		}
	default:
		packet, err := EncodeDatagram(entry.id, p)
		if err != nil {
			return 0, err
		}
		if err = a.parent.quicConn.SendDatagram(packet); err != nil {
			return 0, err
		}
	}

	return len(p), nil
}

func (a *association) dropSendEntry(key string, entry *sendEntry, err error) {
	entry.failed = err
	a.mu.Lock()
	var id uint16
	released := false
	if a.sendIDs[key] == entry {
		delete(a.sendIDs, key)
		if _, ok := a.sendIDSet[entry.id]; ok {
			delete(a.sendIDSet, entry.id)
			id = entry.id
			released = true
		}
	}
	a.mu.Unlock()
	if released {
		a.parent.releaseSendIDs(map[uint16]struct{}{id: {}})
	}
}

func (a *association) resetSendStream(key string, entry *sendEntry, stream *quic.SendStream) {
	entry.stream = nil
	a.mu.Lock()
	if a.uniStreams[key] == stream {
		delete(a.uniStreams, key)
	}
	a.mu.Unlock()
	stream.CancelWrite(0)
}

func (a *association) Close() error {
	a.closeOnce.Do(func() {
		close(a.closed)
		a.closeErr = a.close()
	})
	return a.closeErr
}

func (a *association) close() error {
	a.cancel()
	a.control.CancelRead(0)
	_ = a.control.SetWriteDeadline(time.Now())

	a.mu.Lock()
	sendIDSet := make(map[uint16]struct{}, len(a.sendIDSet))
	for id := range a.sendIDSet {
		sendIDSet[id] = struct{}{}
	}
	recvIDSet := make(map[uint16]struct{}, len(a.recvIDSet))
	for id := range a.recvIDSet {
		recvIDSet[id] = struct{}{}
	}
	streams := make([]*quic.SendStream, 0, len(a.uniStreams))
	for _, stream := range a.uniStreams {
		streams = append(streams, stream)
	}
	clear(a.sendIDs)
	clear(a.sendIDSet)
	clear(a.recvIDSet)
	clear(a.uniStreams)
	a.mu.Unlock()

	// CancelWrite unblocks any writer stalled on stream or connection flow
	// control and aborts the streams being torn down with the association.
	for _, stream := range streams {
		stream.CancelWrite(0)
	}

	a.parent.releaseSendIDs(sendIDSet)
	a.parent.removeRecvIDs(a, recvIDSet)

	a.controlWriteMu.Lock()
	err := a.control.Close()
	a.controlWriteMu.Unlock()
	return err
}

func (a *association) LocalAddr() net.Addr {
	return a.parent.quicConn.LocalAddr()
}

func (a *association) SetDeadline(t time.Time) error {
	a.readDeadline.Set(t)
	return a.SetWriteDeadline(t)
}

func (a *association) SetReadDeadline(t time.Time) error {
	a.readDeadline.Set(t)
	return nil
}

func (a *association) SetWriteDeadline(t time.Time) error {
	a.mu.Lock()
	a.writeDeadlineTime.Store(t)
	a.writeDeadline.Set(t)
	for _, stream := range a.uniStreams {
		_ = stream.SetWriteDeadline(t)
	}
	a.mu.Unlock()
	return nil
}

var _ net.PacketConn = (*association)(nil)
