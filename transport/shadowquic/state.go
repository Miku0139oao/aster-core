package shadowquic

import (
	"container/list"
	"context"
	"errors"
	"io"
	"net"
	"sync"
	"time"

	"github.com/Miku0139oao/aster-core/transport/socks5"

	"github.com/metacubex/jls-quic-go"
)

const maxPendingPacketsPerID = 32

var (
	errUDPContextExpired         = errors.New("shadowquic: udp context dropped without a control message")
	errTooManyPendingUDPContexts = errors.New("shadowquic: too many pending udp contexts")
)

type udpMode uint8

const (
	udpModeDatagram udpMode = iota
	udpModeStream
)

type receivedPacket struct {
	data      []byte
	addr      net.Addr
	socksAddr socks5.Addr
}

type connState struct {
	quicConn *quic.Conn
	ctx      context.Context
	cancel   context.CancelFunc

	// slotTimeout replaces pendingSlotTimeout when it is not zero. It must be
	// set before the state is in use.
	slotTimeout time.Duration

	mu         sync.Mutex
	nextID     uint16
	activeSend map[uint16]struct{}
	recv       map[uint16]*recvSlot

	// pendingSlots holds the *recvSlot in recv that have no target yet, oldest
	// first. pendingBytes is the size of the datagrams they retain.
	pendingSlots list.List
	pendingBytes int

	// waitingStreams counts the packet streams blocked in waitRecvTarget.
	waitingStreams int
}

// recvSlot is pending until target is set. A pending slot has an open ready
// channel, which is closed once when the slot is bound or dropped.
type recvSlot struct {
	id      uint16
	ready   chan struct{}
	created time.Time
	queued  *list.Element // position in connState.pendingSlots while pending
	target  *recvTarget
	pending [][]byte
}

type recvTarget struct {
	assoc *association
	addr  socks5.Addr
	net   net.Addr
}

func newConnState(quicConn *quic.Conn) *connState {
	ctx, cancel := context.WithCancel(quicConn.Context())
	state := &connState{
		quicConn:   quicConn,
		ctx:        ctx,
		cancel:     cancel,
		activeSend: make(map[uint16]struct{}),
		recv:       make(map[uint16]*recvSlot),
	}
	go state.handleDatagrams()
	go state.handleUniStreams()
	go func() {
		<-quicConn.Context().Done()
		cancel()
	}()
	return state
}

func (s *connState) closed() bool {
	select {
	case <-s.ctx.Done():
		return true
	default:
		return false
	}
}

func (s *connState) closeWithError(code quic.ApplicationErrorCode, message string) error {
	s.cancel()
	return s.quicConn.CloseWithError(code, message)
}

func (s *connState) handleDatagrams() {
	for {
		message, err := s.quicConn.ReceiveDatagram(s.ctx)
		if err != nil {
			s.cancel()
			return
		}
		id, payload, err := DecodeDatagram(message)
		if err != nil {
			continue
		}
		s.feedDatagram(id, payload)
	}
}

func (s *connState) handleUniStreams() {
	for {
		stream, err := s.quicConn.AcceptUniStream(s.ctx)
		if err != nil {
			s.cancel()
			return
		}
		go s.handleUniStream(stream)
	}
}

func (s *connState) handleUniStream(stream *quic.ReceiveStream) {
	defer stream.CancelRead(0)

	id, err := ReadUint16(stream)
	if err != nil {
		return
	}
	target, err := s.waitRecvTarget(id)
	if err != nil {
		return
	}

	for {
		length, err := ReadUint16(stream)
		if err != nil {
			return
		}
		payload := make([]byte, int(length))
		if _, err = io.ReadFull(stream, payload); err != nil {
			return
		}
		target.assoc.deliver(receivedPacket{
			data:      payload,
			addr:      target.net,
			socksAddr: target.addr,
		})
	}
}

func (s *connState) feedDatagram(id uint16, payload []byte) {
	s.mu.Lock()
	slot := s.recv[id]
	if slot != nil && slot.target != nil {
		target := slot.target
		s.mu.Unlock()
		target.assoc.deliver(receivedPacket{
			data:      payload,
			addr:      target.net,
			socksAddr: target.addr,
		})
		return
	}
	s.retainDatagramLocked(id, payload)
	s.mu.Unlock()
}

// retainDatagramLocked keeps a copy of payload until the control message for id
// arrives. Beyond the byte and per-context limits the datagram is dropped. A new
// context takes the place of the oldest pending one when all slots are in use.
func (s *connState) retainDatagramLocked(id uint16, payload []byte) {
	now := time.Now()
	s.expirePendingLocked(now)

	if s.pendingBytes+len(payload) > maxPendingBytes {
		return
	}
	slot := s.recv[id]
	if slot == nil {
		if s.pendingSlots.Len() >= maxPendingSlots {
			s.dropOldestPendingLocked()
		}
		slot = s.addPendingSlotLocked(id, now)
	}
	if len(slot.pending) >= maxPendingPacketsPerID {
		return
	}
	packet := make([]byte, len(payload))
	copy(packet, payload)
	slot.pending = append(slot.pending, packet)
	s.pendingBytes += len(packet)
}

func (s *connState) pendingTimeout() time.Duration {
	if s.slotTimeout != 0 {
		return s.slotTimeout
	}
	return pendingSlotTimeout
}

// addPendingSlotLocked creates the slot for an id that has none. The caller
// makes sure that fewer than maxPendingSlots are pending.
func (s *connState) addPendingSlotLocked(id uint16, now time.Time) *recvSlot {
	slot := &recvSlot{id: id, ready: make(chan struct{}), created: now}
	slot.queued = s.pendingSlots.PushBack(slot)
	s.recv[id] = slot
	return slot
}

// settlePendingLocked takes a pending slot out of the accounting, wakes its
// waiters and returns the datagrams it retained.
func (s *connState) settlePendingLocked(slot *recvSlot) [][]byte {
	pending := slot.pending
	slot.pending = nil
	for _, packet := range pending {
		s.pendingBytes -= len(packet)
	}
	s.pendingSlots.Remove(slot.queued)
	slot.queued = nil
	close(slot.ready)
	return pending
}

// dropOldestPendingLocked forgets the slot that has been pending for longest,
// together with its datagrams. A stream that waits for it is woken.
func (s *connState) dropOldestPendingLocked() {
	slot := s.pendingSlots.Front().Value.(*recvSlot)
	delete(s.recv, slot.id)
	s.settlePendingLocked(slot)
}

// expirePendingLocked drops the slots that stayed pending for too long.
func (s *connState) expirePendingLocked(now time.Time) {
	timeout := s.pendingTimeout()
	for {
		oldest := s.pendingSlots.Front()
		if oldest == nil || now.Sub(oldest.Value.(*recvSlot).created) < timeout {
			return
		}
		s.dropOldestPendingLocked()
	}
}

// waitRecvTarget returns the target of id, waiting for its control message for
// at most one pending timeout in total.
func (s *connState) waitRecvTarget(id uint16) (*recvTarget, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	slot := s.recv[id]
	if slot != nil && slot.target != nil {
		return slot.target, nil
	}

	now := time.Now()
	s.expirePendingLocked(now)
	if s.waitingStreams >= maxPendingSlots {
		return nil, errTooManyPendingUDPContexts
	}
	if slot = s.recv[id]; slot == nil {
		if s.pendingSlots.Len() >= maxPendingSlots {
			return nil, errTooManyPendingUDPContexts
		}
		slot = s.addPendingSlotLocked(id, now)
	}

	s.waitingStreams++
	defer func() { s.waitingStreams-- }()
	timer := time.NewTimer(s.pendingTimeout())
	defer timer.Stop()

	for {
		ready := slot.ready
		timedOut := false

		s.mu.Unlock()
		select {
		case <-ready:
		case <-timer.C:
			timedOut = true
		case <-s.ctx.Done():
			s.mu.Lock()
			return nil, net.ErrClosed
		}
		s.mu.Lock()

		slot = s.recv[id]
		if slot != nil && slot.target != nil {
			return slot.target, nil
		}
		if timedOut {
			// Usually this is the slot created above; release it right away
			// instead of leaving it to the next datagram.
			s.expirePendingLocked(time.Now())
			return nil, errUDPContextExpired
		}
		if slot == nil {
			return nil, errUDPContextExpired
		}
		// The slot was dropped and a newer datagram opened another one for the
		// same id: keep waiting on that one within the original deadline.
	}
}

func (s *connState) storeRecv(id uint16, assoc *association, addr socks5.Addr) {
	netAddr := AddrToNetAddr(addr)

	s.mu.Lock()
	defer s.mu.Unlock()

	var pending [][]byte
	slot := s.recv[id]
	if slot == nil {
		// Bound from the start, so nothing can wait on ready.
		slot = &recvSlot{id: id}
		s.recv[id] = slot
	} else if slot.target == nil {
		pending = s.settlePendingLocked(slot)
	}
	slot.target = &recvTarget{assoc: assoc, addr: addr, net: netAddr}

	// deliver never blocks. Holding mu keeps the retained datagrams ahead of the
	// ones that arrive from now on.
	for _, packet := range pending {
		assoc.deliver(receivedPacket{
			data:      packet,
			addr:      netAddr,
			socksAddr: addr,
		})
	}
}

func (s *connState) removeRecvIDs(assoc *association, ids map[uint16]struct{}) {
	s.mu.Lock()
	defer s.mu.Unlock()

	for id := range ids {
		slot := s.recv[id]
		if slot != nil && slot.target != nil && slot.target.assoc == assoc {
			delete(s.recv, id)
		}
	}
}

func (s *connState) allocSendID() (uint16, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	start := s.nextID
	for {
		id := s.nextID
		s.nextID++
		if _, exists := s.activeSend[id]; !exists {
			s.activeSend[id] = struct{}{}
			return id, nil
		}
		if s.nextID == start {
			return 0, errorsTooManyUDPContexts{}
		}
	}
}

func (s *connState) releaseSendIDs(ids map[uint16]struct{}) {
	s.mu.Lock()
	defer s.mu.Unlock()

	for id := range ids {
		delete(s.activeSend, id)
	}
}

type errorsTooManyUDPContexts struct{}

func (errorsTooManyUDPContexts) Error() string {
	return "shadowquic: too many udp contexts"
}
