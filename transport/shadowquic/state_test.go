package shadowquic

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/Miku0139oao/aster-core/transport/socks5"
)

func newTestConnState() *connState {
	ctx, cancel := context.WithCancel(context.Background())
	return &connState{
		ctx:        ctx,
		cancel:     cancel,
		activeSend: make(map[uint16]struct{}),
		recv:       make(map[uint16]*recvSlot),
	}
}

func TestConnStatePendingRecvBudget(t *testing.T) {
	s := newTestConnState()
	defer s.cancel()

	payload := make([]byte, 1024)
	total := maxPendingRecvSlots + 64
	for i := 0; i < total; i++ {
		s.feedDatagram(uint16(i), payload)
	}

	s.mu.Lock()
	slots := len(s.recv)
	pendingSlots := s.pendingRecvSlots
	pendingBytes := s.pendingRecvBytes
	_, oldestPresent := s.recv[0]
	_, newestPresent := s.recv[uint16(total-1)]
	s.mu.Unlock()

	if slots > maxPendingRecvSlots || pendingSlots > maxPendingRecvSlots {
		t.Fatalf("pending recv slots = %d (counted %d), want at most %d", slots, pendingSlots, maxPendingRecvSlots)
	}
	if slots != pendingSlots {
		t.Fatalf("pending recv slots mismatch: map=%d counted=%d", slots, pendingSlots)
	}
	if pendingBytes > maxPendingRecvBytes {
		t.Fatalf("pending recv bytes = %d, want at most %d", pendingBytes, maxPendingRecvBytes)
	}
	if pendingBytes != slots*len(payload) {
		t.Fatalf("pending recv bytes = %d, want %d", pendingBytes, slots*len(payload))
	}
	if oldestPresent {
		t.Fatal("oldest orphan slot was not evicted")
	}
	if !newestPresent {
		t.Fatal("newest datagram was dropped after evicting the oldest orphan slot")
	}
}

func TestConnStatePendingRecvByteBudget(t *testing.T) {
	s := newTestConnState()
	defer s.cancel()

	payload := make([]byte, maxPendingRecvBytes/128)
	for i := 0; i < 160; i++ {
		s.feedDatagram(uint16(i), payload)
	}

	s.mu.Lock()
	pendingBytes := s.pendingRecvBytes
	slots := len(s.recv)
	s.mu.Unlock()

	if pendingBytes > maxPendingRecvBytes {
		t.Fatalf("pending recv bytes = %d, want at most %d", pendingBytes, maxPendingRecvBytes)
	}
	if want := maxPendingRecvBytes / len(payload); slots != want {
		t.Fatalf("buffered slots = %d, want %d", slots, want)
	}
}

func TestConnStateEvictWakesStreamWaiter(t *testing.T) {
	s := newTestConnState()
	defer s.cancel()

	const waiterID = 9999
	errCh := make(chan error, 1)
	go func() {
		_, err := s.waitRecvTarget(waiterID)
		errCh <- err
	}()
	waitForRecvSlot(t, s, waiterID)

	payload := make([]byte, 16)
	for i := 0; i < maxPendingRecvSlots-1; i++ {
		s.feedDatagram(uint16(i), payload)
	}
	if _, err := s.waitRecvTarget(uint16(60000)); !errors.Is(err, errTooManyPendingRecvSlots) {
		t.Fatalf("waitRecvTarget over budget error = %v, want %v", err, errTooManyPendingRecvSlots)
	}

	s.feedDatagram(60001, payload)

	select {
	case err := <-errCh:
		if !errors.Is(err, errPendingRecvClosed) {
			t.Fatalf("waitRecvTarget error = %v, want %v", err, errPendingRecvClosed)
		}
	case <-time.After(time.Second):
		t.Fatal("waitRecvTarget stayed blocked after its slot was evicted")
	}

	s.mu.Lock()
	_, recreated := s.recv[waiterID]
	s.mu.Unlock()
	if recreated {
		t.Fatal("waitRecvTarget recreated the evicted slot")
	}
}

func TestConnStateWaitRecvTargetSlotRemoved(t *testing.T) {
	s := newTestConnState()
	defer s.cancel()

	const id = 7
	errCh := make(chan error, 1)
	go func() {
		_, err := s.waitRecvTarget(id)
		errCh <- err
	}()
	waitForRecvSlot(t, s, id)

	// Simulate storeRecv followed by removeRecvIDs before the waiter reacquires s.mu.
	s.mu.Lock()
	slot := s.recv[id]
	if slot == nil || slot.target != nil {
		s.mu.Unlock()
		t.Fatal("expected an unassigned slot for the waiting stream")
	}
	slot.target = &recvTarget{assoc: &association{}, addr: socks5.ParseAddr("127.0.0.1:53")}
	s.pendingRecvSlots--
	close(slot.ready)
	delete(s.recv, id)
	s.mu.Unlock()

	select {
	case err := <-errCh:
		if !errors.Is(err, errPendingRecvClosed) {
			t.Fatalf("waitRecvTarget error = %v, want %v", err, errPendingRecvClosed)
		}
	case <-time.After(time.Second):
		t.Fatal("waitRecvTarget blocked forever after its slot was removed")
	}

	s.mu.Lock()
	_, recreated := s.recv[id]
	s.mu.Unlock()
	if recreated {
		t.Fatal("waitRecvTarget recreated a removed slot")
	}
}

func TestConnStateStoreRecvDrainsPending(t *testing.T) {
	s := newTestConnState()
	defer s.cancel()

	assoc := &association{
		input:  make(chan receivedPacket, 4),
		closed: make(chan struct{}),
	}
	addr := socks5.ParseAddr("127.0.0.1:53")
	s.feedDatagram(1, []byte("first"))
	s.feedDatagram(1, []byte("second"))

	s.mu.Lock()
	if s.pendingRecvSlots != 1 || s.pendingRecvBytes != len("first")+len("second") {
		s.mu.Unlock()
		t.Fatalf("pending accounting = %d slots / %d bytes", s.pendingRecvSlots, s.pendingRecvBytes)
	}
	s.mu.Unlock()

	s.storeRecv(1, assoc, addr)

	s.mu.Lock()
	pendingSlots := s.pendingRecvSlots
	pendingBytes := s.pendingRecvBytes
	target := s.recv[1].target
	s.mu.Unlock()
	if pendingSlots != 0 || pendingBytes != 0 {
		t.Fatalf("pending accounting after storeRecv = %d slots / %d bytes", pendingSlots, pendingBytes)
	}
	if target == nil || target.assoc != assoc {
		t.Fatalf("recv target = %+v, want association %p", target, assoc)
	}
	for _, want := range []string{"first", "second"} {
		select {
		case packet := <-assoc.input:
			if string(packet.data) != want {
				t.Fatalf("delivered %q, want %q", packet.data, want)
			}
		default:
			t.Fatalf("missing buffered packet %q", want)
		}
	}

	s.removeRecvIDs(assoc, map[uint16]struct{}{1: {}})
	s.mu.Lock()
	_, exists := s.recv[1]
	s.mu.Unlock()
	if exists {
		t.Fatal("removeRecvIDs left the slot behind")
	}
}

func waitForRecvSlot(t *testing.T, s *connState, id uint16) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for {
		s.mu.Lock()
		_, ok := s.recv[id]
		s.mu.Unlock()
		if ok {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for recv slot %d", id)
		}
		time.Sleep(time.Millisecond)
	}
}
