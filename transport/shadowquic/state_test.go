package shadowquic

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Miku0139oao/aster-core/transport/socks5"
)

func newTestConnState(t *testing.T) *connState {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	return &connState{
		ctx:        ctx,
		cancel:     cancel,
		activeSend: make(map[uint16]struct{}),
		recv:       make(map[uint16]*recvSlot),
	}
}

func newTestAssociation(queue int) *association {
	return &association{
		input:  make(chan receivedPacket, queue),
		closed: make(chan struct{}),
	}
}

func testTargetAddr(t *testing.T) socks5.Addr {
	t.Helper()
	addr := socks5.ParseAddr("192.0.2.1:53")
	if addr == nil {
		t.Fatal("parse target address")
	}
	return addr
}

// pendingUsage recounts the pending slots and checks the accounting and the
// limits against the result.
func pendingUsage(t *testing.T, state *connState) (slots, size int) {
	t.Helper()
	state.mu.Lock()
	defer state.mu.Unlock()

	for id, slot := range state.recv {
		if slot.target != nil {
			if len(slot.pending) != 0 {
				t.Fatalf("bound context %d still retains %d datagrams", id, len(slot.pending))
			}
			continue
		}
		slots++
		for _, packet := range slot.pending {
			size += len(packet)
		}
	}
	if state.pendingSlots.Len() != slots || state.pendingBytes != size {
		t.Fatalf("accounting = %d slots, %d bytes; actual = %d slots, %d bytes",
			state.pendingSlots.Len(), state.pendingBytes, slots, size)
	}
	if slots > maxPendingSlots || size > maxPendingBytes {
		t.Fatalf("pending usage = %d slots, %d bytes exceeds the limits", slots, size)
	}
	return slots, size
}

func hasContext(state *connState, id uint16) bool {
	state.mu.Lock()
	defer state.mu.Unlock()
	return state.recv[id] != nil
}

func waitingStreams(state *connState) int {
	state.mu.Lock()
	defer state.mu.Unlock()
	return state.waitingStreams
}

func expectPackets(t *testing.T, assoc *association, want ...[]byte) {
	t.Helper()
	for i, data := range want {
		select {
		case packet := <-assoc.input:
			if !bytes.Equal(packet.data, data) {
				t.Fatalf("packet %d has %d unexpected bytes, want %d", i, len(packet.data), len(data))
			}
		default:
			t.Fatalf("packet %d was not delivered", i)
		}
	}
	if extra := len(assoc.input); extra != 0 {
		t.Fatalf("%d unexpected packets were delivered", extra)
	}
}

type waitResult struct {
	target *recvTarget
	err    error
}

func startWait(state *connState, id uint16) <-chan waitResult {
	result := make(chan waitResult, 1)
	go func() {
		target, err := state.waitRecvTarget(id)
		result <- waitResult{target: target, err: err}
	}()
	return result
}

func TestPendingDatagramsAreBounded(t *testing.T) {
	// Few enough datagrams of these sizes fit in maxPendingBytes to leave slots unused.
	for _, size := range []int{8192, 32768} {
		t.Run(fmt.Sprintf("payload_%d", size), func(t *testing.T) {
			const (
				boundID = 40000
				earlyID = 9
				freeID  = 60000
			)
			state := newTestConnState(t)
			state.slotTimeout = time.Hour
			addr := testTargetAddr(t)

			bound := newTestAssociation(1)
			state.storeRecv(boundID, bound, addr)

			early := [][]byte{[]byte("first"), []byte("second"), []byte("third")}
			for _, packet := range early {
				state.feedDatagram(earlyID, packet)
			}

			payload := bytes.Repeat([]byte{0xa5}, size)
			for id := range 1 << 16 {
				state.feedDatagram(uint16(id), payload)
			}

			slots, used := pendingUsage(t, state)
			if used+size <= maxPendingBytes {
				t.Fatalf("datagrams were dropped below the limits: %d slots, %d bytes", slots, used)
			}
			if hasContext(state, freeID) {
				t.Fatalf("context %d is tracked although the limits were reached", freeID)
			}
			expectPackets(t, bound, payload)

			late := newTestAssociation(maxPendingPacketsPerID)
			state.storeRecv(earlyID, late, addr)
			expectPackets(t, late, early[0], early[1], early[2], payload)

			slotsAfter, usedAfter := pendingUsage(t, state)
			released := len(early[0]) + len(early[1]) + len(early[2]) + size
			if slotsAfter != slots-1 || usedAfter != used-released {
				t.Fatalf("usage after binding = %d slots, %d bytes; want %d slots, %d bytes",
					slotsAfter, usedAfter, slots-1, used-released)
			}

			state.feedDatagram(freeID, payload)
			if !hasContext(state, freeID) {
				t.Fatal("the released quota cannot be used by another context")
			}
			pendingUsage(t, state)

			state.feedDatagram(earlyID, payload)
			expectPackets(t, late, payload)
		})
	}

	for _, size := range []int{0, 1200} {
		t.Run(fmt.Sprintf("newest_contexts_payload_%d", size), func(t *testing.T) {
			state := newTestConnState(t)
			state.slotTimeout = time.Hour
			bound := newTestAssociation(1)
			state.storeRecv(40000, bound, testTargetAddr(t))

			payload := make([]byte, size)
			const total = maxPendingSlots + 64
			for id := range total {
				state.feedDatagram(uint16(id), payload)
				pendingUsage(t, state)
			}
			if slots, used := pendingUsage(t, state); slots != maxPendingSlots || used != maxPendingSlots*size {
				t.Fatalf("usage = %d slots, %d bytes; want %d slots, %d bytes", slots, used, maxPendingSlots, maxPendingSlots*size)
			}
			for id := range total {
				if want := id >= total-maxPendingSlots; hasContext(state, uint16(id)) != want {
					t.Fatalf("context %d tracked = %v, want only the newest contexts", id, !want)
				}
			}
			if !hasContext(state, 40000) {
				t.Fatal("a bound context was dropped to make room")
			}
		})
	}

	t.Run("packets_per_context", func(t *testing.T) {
		state := newTestConnState(t)
		state.slotTimeout = time.Hour

		var want [][]byte
		for i := range maxPendingPacketsPerID + 8 {
			packet := []byte{byte(i)}
			state.feedDatagram(1, packet)
			if i < maxPendingPacketsPerID {
				want = append(want, packet)
			}
		}
		if slots, used := pendingUsage(t, state); slots != 1 || used != maxPendingPacketsPerID {
			t.Fatalf("usage = %d slots, %d bytes; want 1 slot, %d bytes", slots, used, maxPendingPacketsPerID)
		}

		assoc := newTestAssociation(maxPendingPacketsPerID + 8)
		state.storeRecv(1, assoc, testTargetAddr(t))
		expectPackets(t, assoc, want...)
	})

	t.Run("repeated_binding", func(t *testing.T) {
		state := newTestConnState(t)
		state.slotTimeout = time.Hour
		addr := testTargetAddr(t)
		first, second := newTestAssociation(1), newTestAssociation(1)

		state.feedDatagram(1, []byte("bound"))
		state.feedDatagram(2, []byte("pending"))
		state.storeRecv(1, first, addr)
		state.storeRecv(1, second, addr)
		if slots, used := pendingUsage(t, state); slots != 1 || used != len("pending") {
			t.Fatalf("usage = %d slots, %d bytes; want 1 slot, %d bytes", slots, used, len("pending"))
		}
		expectPackets(t, first, []byte("bound"))
		state.feedDatagram(1, []byte("next"))
		expectPackets(t, first)
		expectPackets(t, second, []byte("next"))

		// Only the bound context goes away with its association.
		state.removeRecvIDs(second, map[uint16]struct{}{1: {}, 2: {}})
		if hasContext(state, 1) || !hasContext(state, 2) {
			t.Fatal("removing an association must drop its bound contexts and nothing else")
		}
		if slots, used := pendingUsage(t, state); slots != 1 || used != len("pending") {
			t.Fatalf("usage after removal = %d slots, %d bytes; want 1 slot, %d bytes", slots, used, len("pending"))
		}
	})
}

func TestBoundDatagramDoesNotAllocate(t *testing.T) {
	state := newTestConnState(t)
	assoc := newTestAssociation(1)
	state.storeRecv(1, assoc, testTargetAddr(t))

	payload := make([]byte, 1200)
	allocs := testing.AllocsPerRun(1000, func() {
		state.feedDatagram(1, payload)
		<-assoc.input
	})
	if allocs != 0 {
		t.Fatalf("allocations per bound datagram = %v, want 0", allocs)
	}
}

func TestPendingDatagramsExpire(t *testing.T) {
	payload := []byte("payload")

	t.Run("releases_quota", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			state := newTestConnState(t)
			for id := range maxPendingSlots {
				state.feedDatagram(uint16(id), payload)
			}
			if slots, _ := pendingUsage(t, state); slots != maxPendingSlots {
				t.Fatalf("pending slots = %d, want %d", slots, maxPendingSlots)
			}

			time.Sleep(pendingSlotTimeout - time.Nanosecond)
			state.feedDatagram(0, payload)
			if slots, _ := pendingUsage(t, state); slots != maxPendingSlots {
				t.Fatalf("pending slots = %d before the timeout, want %d", slots, maxPendingSlots)
			}

			time.Sleep(time.Nanosecond)
			state.feedDatagram(maxPendingSlots, payload)
			if !hasContext(state, maxPendingSlots) {
				t.Fatal("a context was rejected after the retained ones expired")
			}
			if slots, used := pendingUsage(t, state); slots != 1 || used != len(payload) {
				t.Fatalf("usage = %d slots, %d bytes; want 1 slot, %d bytes", slots, used, len(payload))
			}
		})
	})

	t.Run("keeps_newer_and_bound_contexts", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			state := newTestConnState(t)
			addr := testTargetAddr(t)
			bound := newTestAssociation(1)
			state.storeRecv(1, bound, addr)
			state.feedDatagram(2, payload)
			time.Sleep(pendingSlotTimeout / 2)
			state.feedDatagram(3, payload)
			time.Sleep(pendingSlotTimeout / 2)
			state.feedDatagram(4, payload)

			if !hasContext(state, 1) || hasContext(state, 2) || !hasContext(state, 3) || !hasContext(state, 4) {
				t.Fatal("only the context that reached the timeout must be dropped")
			}
			if slots, _ := pendingUsage(t, state); slots != 2 {
				t.Fatalf("pending slots = %d, want 2", slots)
			}

			// The next expiry follows the oldest context that is left.
			time.Sleep(pendingSlotTimeout / 2)
			state.feedDatagram(4, payload)
			if hasContext(state, 3) || !hasContext(state, 4) {
				t.Fatal("the remaining contexts must expire by their own age")
			}
			state.feedDatagram(1, payload)
			expectPackets(t, bound, payload)
		})
	})

	t.Run("waiting_streams_are_limited", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			state := newTestConnState(t)
			state.slotTimeout = time.Second

			results := make(chan error, maxPendingSlots)
			for id := range maxPendingSlots {
				go func() {
					_, err := state.waitRecvTarget(uint16(id))
					results <- err
				}()
			}
			synctest.Wait()
			if waiting := waitingStreams(state); waiting != maxPendingSlots {
				t.Fatalf("waiting streams = %d, want %d", waiting, maxPendingSlots)
			}
			if slots, _ := pendingUsage(t, state); slots != maxPendingSlots {
				t.Fatalf("pending slots = %d, want %d", slots, maxPendingSlots)
			}

			start := time.Now()
			if _, err := state.waitRecvTarget(0); !errors.Is(err, errTooManyPendingUDPContexts) {
				t.Fatalf("wait beyond the limit = %v, want %v", err, errTooManyPendingUDPContexts)
			}
			for range maxPendingSlots {
				if err := <-results; !errors.Is(err, errUDPContextExpired) {
					t.Fatalf("wait = %v, want %v", err, errUDPContextExpired)
				}
			}
			if elapsed := time.Since(start); elapsed != time.Second {
				t.Fatalf("waiting streams ended after %v, want %v", elapsed, time.Second)
			}
			if waiting := waitingStreams(state); waiting != 0 {
				t.Fatalf("waiting streams = %d after the timeout, want 0", waiting)
			}
			if slots, used := pendingUsage(t, state); slots != 0 || used != 0 {
				t.Fatalf("usage after the timeout = %d slots, %d bytes; want none", slots, used)
			}
		})
	})

	t.Run("wait_needs_a_slot", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			state := newTestConnState(t)
			for id := range maxPendingSlots {
				state.feedDatagram(uint16(id), payload)
			}
			if _, err := state.waitRecvTarget(maxPendingSlots); !errors.Is(err, errTooManyPendingUDPContexts) {
				t.Fatalf("wait without a free slot = %v, want %v", err, errTooManyPendingUDPContexts)
			}
			if waiting := waitingStreams(state); waiting != 0 {
				t.Fatalf("waiting streams = %d, want 0", waiting)
			}
		})
	})

	t.Run("binding_wakes_waiter", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			state := newTestConnState(t)
			result := startWait(state, 1)
			synctest.Wait()
			if slots, _ := pendingUsage(t, state); slots != 1 {
				t.Fatalf("pending slots = %d, want 1", slots)
			}

			time.Sleep(pendingSlotTimeout / 2)
			assoc := newTestAssociation(1)
			state.storeRecv(1, assoc, testTargetAddr(t))
			got := <-result
			if got.err != nil {
				t.Fatalf("wait: %v", got.err)
			}
			if got.target.assoc != assoc {
				t.Fatal("wait returned another association")
			}
			if waiting := waitingStreams(state); waiting != 0 {
				t.Fatalf("waiting streams = %d, want 0", waiting)
			}
			if slots, _ := pendingUsage(t, state); slots != 0 {
				t.Fatalf("pending slots = %d, want 0", slots)
			}
		})
	})

	t.Run("dropped_slot_ends_wait", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			state := newTestConnState(t)
			state.feedDatagram(1, payload)
			time.Sleep(pendingSlotTimeout / 2)
			result := startWait(state, 1)
			synctest.Wait()

			time.Sleep(pendingSlotTimeout / 2)
			state.feedDatagram(2, payload)
			synctest.Wait()
			select {
			case got := <-result:
				if !errors.Is(got.err, errUDPContextExpired) {
					t.Fatalf("wait = %v, want %v", got.err, errUDPContextExpired)
				}
			default:
				t.Fatal("the stream keeps waiting for a dropped context")
			}
		})
	})

	t.Run("evicted_slot_ends_wait", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			const waiterID = 9999
			state := newTestConnState(t)
			result := startWait(state, waiterID)
			synctest.Wait()
			for id := range maxPendingSlots - 1 {
				state.feedDatagram(uint16(id), payload)
			}
			if _, err := state.waitRecvTarget(60000); !errors.Is(err, errTooManyPendingUDPContexts) {
				t.Fatalf("wait without a free slot = %v, want %v", err, errTooManyPendingUDPContexts)
			}

			// The waiting stream holds the oldest slot.
			start := time.Now()
			state.feedDatagram(60001, payload)
			if got := <-result; !errors.Is(got.err, errUDPContextExpired) {
				t.Fatalf("wait = %v, want %v", got.err, errUDPContextExpired)
			}
			if elapsed := time.Since(start); elapsed != 0 {
				t.Fatalf("wait ended %v after its slot was evicted", elapsed)
			}
			if hasContext(state, waiterID) {
				t.Fatal("the wait opened the evicted slot again")
			}
			if waiting := waitingStreams(state); waiting != 0 {
				t.Fatalf("waiting streams = %d, want 0", waiting)
			}
			pendingUsage(t, state)
		})
	})

	t.Run("binding_removed_before_wakeup", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			const id = 7
			state := newTestConnState(t)
			result := startWait(state, id)
			synctest.Wait()

			// The association is bound and closed again before the waiter gets the lock.
			state.mu.Lock()
			slot := state.recv[id]
			state.settlePendingLocked(slot)
			slot.target = &recvTarget{assoc: newTestAssociation(1), addr: testTargetAddr(t)}
			delete(state.recv, id)
			state.mu.Unlock()

			start := time.Now()
			if got := <-result; !errors.Is(got.err, errUDPContextExpired) {
				t.Fatalf("wait = %v, want %v", got.err, errUDPContextExpired)
			}
			if elapsed := time.Since(start); elapsed != 0 {
				t.Fatalf("wait ended %v after its slot was removed", elapsed)
			}
			if hasContext(state, id) {
				t.Fatal("the wait opened the removed slot again")
			}
			pendingUsage(t, state)
		})
	})

	t.Run("reopened_slot_keeps_deadline", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			state := newTestConnState(t)
			state.feedDatagram(1, []byte("old"))
			time.Sleep(pendingSlotTimeout / 2)
			start := time.Now()
			expiring, binding := startWait(state, 1), startWait(state, 2)
			synctest.Wait()

			// Context 1 expires and is opened again by the same datagram.
			time.Sleep(pendingSlotTimeout / 2)
			state.feedDatagram(1, []byte("new"))
			synctest.Wait()
			if waiting := waitingStreams(state); waiting != 2 {
				t.Fatalf("waiting streams = %d, want 2", waiting)
			}
			state.storeRecv(2, newTestAssociation(1), testTargetAddr(t))
			if got := <-binding; got.err != nil {
				t.Fatalf("wait for the bound context: %v", got.err)
			}

			if got := <-expiring; !errors.Is(got.err, errUDPContextExpired) {
				t.Fatalf("wait = %v, want %v", got.err, errUDPContextExpired)
			}
			if elapsed := time.Since(start); elapsed != pendingSlotTimeout {
				t.Fatalf("wait ended after %v, want %v", elapsed, pendingSlotTimeout)
			}

			// The newer datagram is still within its own lifetime.
			assoc := newTestAssociation(2)
			state.storeRecv(1, assoc, testTargetAddr(t))
			expectPackets(t, assoc, []byte("new"))
		})
	})

	t.Run("closed_connection_ends_wait", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			state := newTestConnState(t)
			result := startWait(state, 1)
			synctest.Wait()
			state.cancel()
			if got := <-result; !errors.Is(got.err, net.ErrClosed) {
				t.Fatalf("wait = %v, want %v", got.err, net.ErrClosed)
			}
			if waiting := waitingStreams(state); waiting != 0 {
				t.Fatalf("waiting streams = %d, want 0", waiting)
			}
		})
	})
}
