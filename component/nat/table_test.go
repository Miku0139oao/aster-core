package nat

import (
	"errors"
	"fmt"
	"net"
	"net/netip"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	C "github.com/Miku0139oao/aster-core/constant"
)

func TestGetOrCreateLocalConnPromiseCannotMissCompletion(t *testing.T) {
	table := New()
	flow := C.UDPNatKey{AddrPort: netip.MustParseAddrPort("192.0.2.1:12345")}
	_, _, admitted := table.GetOrCreate(flow, func() C.PacketSender { return nil })
	if !admitted {
		t.Fatal("failed to create test NAT entry")
	}

	started := make(chan struct{})
	release := make(chan struct{})
	var calls atomic.Int64
	listener, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	maker := func() (*net.UDPConn, error) {
		if calls.Add(1) == 1 {
			close(started)
		}
		<-release
		return listener, nil
	}

	const waiters = 32
	results := make(chan *net.UDPConn, waiters)
	errs := make(chan error, waiters)
	var wg sync.WaitGroup
	wg.Add(waiters)
	for i := 0; i < waiters; i++ {
		go func() {
			defer wg.Done()
			conn, err := table.GetOrCreateLocalConn(flow, "198.51.100.1:53", maker)
			results <- conn
			errs <- err
		}()
	}
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("local connection maker did not start")
	}
	close(release)
	wg.Wait()
	close(results)
	close(errs)

	if calls.Load() != 1 {
		t.Fatalf("maker called %d times", calls.Load())
	}
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	for conn := range results {
		if conn != listener {
			t.Fatal("waiter received a different connection")
		}
	}
}

func TestTableAdmissionIsBoundedAndRecoversAfterDelete(t *testing.T) {
	table := New(2)
	keys := []C.UDPNatKey{
		{AddrPort: netip.MustParseAddrPort("192.0.2.1:1001")},
		{AddrPort: netip.MustParseAddrPort("192.0.2.2:1002")},
		{AddrPort: netip.MustParseAddrPort("192.0.2.3:1003")},
	}
	var makers atomic.Int64
	maker := func() C.PacketSender {
		makers.Add(1)
		return nil
	}
	for _, key := range keys[:2] {
		_, loaded, admitted := table.GetOrCreate(key, maker)
		if loaded || !admitted {
			t.Fatalf("initial admission loaded=%t admitted=%t", loaded, admitted)
		}
	}
	if _, _, admitted := table.GetOrCreate(keys[2], maker); admitted {
		t.Fatal("NAT entry beyond the limit was admitted")
	}
	if _, loaded, admitted := table.GetOrCreate(keys[0], maker); !loaded || !admitted {
		t.Fatal("existing NAT entry was rejected at capacity")
	}
	if makers.Load() != 2 || table.Size() != 2 || table.Rejected() != 1 {
		t.Fatalf("unexpected table metrics: makers=%d size=%d rejected=%d", makers.Load(), table.Size(), table.Rejected())
	}
	table.Delete(keys[0])
	if _, loaded, admitted := table.GetOrCreate(keys[2], maker); loaded || !admitted {
		t.Fatal("capacity was not released after delete")
	}
	if table.Size() != 2 {
		t.Fatalf("table size = %d", table.Size())
	}
}

func TestNatCacheSlotSpreadsSequentialPorts(t *testing.T) {
	seen := make(map[uint]struct{}, natHitSlots)
	for i := 0; i < natHitSlots; i++ {
		key := C.UDPNatKey{AddrPort: netip.AddrPortFrom(netip.AddrFrom4([4]byte{192, 0, 2, 1}), uint16(10000+i))}
		slot := natCacheSlot(key)
		if _, dup := seen[slot]; dup {
			t.Fatalf("slot %d collided for sequential client ports", slot)
		}
		seen[slot] = struct{}{}
	}
}

func TestNatCacheSlotSpreadsRawKeys(t *testing.T) {
	// UUID-style raw keys share their first byte; slot selection must use the
	// whole raw string, otherwise every flow collapses onto one slot.
	const keyCount = 256
	slots := make(map[uint]struct{}, keyCount)
	for i := 0; i < keyCount; i++ {
		key := C.UDPNatKey{Raw: fmt.Sprintf("00000000-0000-4000-8000-%012d", i)}
		slots[natCacheSlot(key)] = struct{}{}
	}
	if len(slots) < keyCount/2 {
		t.Fatalf("raw keys spread across %d slots, want at least %d", len(slots), keyCount/2)
	}
}

func TestGetOrCreateCacheComparesFullKey(t *testing.T) {
	table := New()
	a := C.UDPNatKey{AddrPort: netip.MustParseAddrPort("192.0.2.1:12345"), IngressType: 1, IngressName: "in-a"}
	b := C.UDPNatKey{AddrPort: netip.MustParseAddrPort("192.0.2.1:12345"), IngressType: 2, IngressName: "in-b"}
	sa := &benchmarkPacketSender{}
	sb := &benchmarkPacketSender{}
	gotA, loaded, admitted := table.GetOrCreate(a, func() C.PacketSender { return sa })
	if loaded || !admitted || gotA != sa {
		t.Fatal("failed to create flow A")
	}
	gotB, loaded, admitted := table.GetOrCreate(b, func() C.PacketSender { return sb })
	if loaded || !admitted || gotB != sb {
		t.Fatal("failed to create flow B")
	}
	for i := 0; i < 8; i++ {
		if got, loaded, admitted := table.GetOrCreate(a, func() C.PacketSender { return sa }); !loaded || !admitted || got != sa {
			t.Fatal("flow A lookup returned the wrong sender")
		}
		if got, loaded, admitted := table.GetOrCreate(b, func() C.PacketSender { return sb }); !loaded || !admitted || got != sb {
			t.Fatal("flow B lookup returned the wrong sender")
		}
	}
}

func TestGetOrCreateAfterDeleteDoesNotResurrectCachedFlow(t *testing.T) {
	table := New()
	key := C.UDPNatKey{AddrPort: netip.MustParseAddrPort("192.0.2.8:34567")}
	first := &benchmarkPacketSender{}
	got, loaded, admitted := table.GetOrCreate(key, func() C.PacketSender { return first })
	if loaded || !admitted || got != first {
		t.Fatal("failed to create first NAT entry")
	}
	// Prime the last-hit cache.
	if got, loaded, admitted = table.GetOrCreate(key, func() C.PacketSender { return first }); !loaded || !admitted || got != first {
		t.Fatal("existing NAT entry was not cached")
	}
	table.Delete(key)
	second := &benchmarkPacketSender{}
	got, loaded, admitted = table.GetOrCreate(key, func() C.PacketSender { return second })
	if loaded || !admitted || got != second {
		t.Fatalf("deleted NAT flow was resurrected: loaded=%t admitted=%t got=%v", loaded, admitted, got)
	}
	if table.Size() != 1 {
		t.Fatalf("table size = %d", table.Size())
	}
}

func TestGetOrCreateDeleteRecreateKeepsSizeNonNegative(t *testing.T) {
	table := New(8)
	key := C.UDPNatKey{AddrPort: netip.MustParseAddrPort("192.0.2.9:40000")}
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for n := 0; n < 1000; n++ {
				sender := &benchmarkPacketSender{}
				table.GetOrCreate(key, func() C.PacketSender { return sender })
				table.Delete(key)
			}
		}()
	}
	wg.Wait()
	if sz := table.Size(); sz < 0 || sz > 1 {
		t.Fatalf("table size = %d", sz)
	}
}

func assertLiveHitsMatchMapping(t *testing.T, table *Table) {
	t.Helper()
	for i := range table.hits {
		hit := table.hits[i].Load()
		if hit == nil {
			continue
		}
		if hit.entry == nil || hit.entry.dead.Load() {
			t.Fatalf("slot %d retains a dead last-hit", i)
		}
		got, ok := table.mapping.Load(hit.key)
		if !ok || got != hit.entry {
			t.Fatalf("slot %d last-hit is not the live mapping entry", i)
		}
	}
}

func TestDeleteReleasesLastHitOfExactEntry(t *testing.T) {
	table := New()
	key := C.UDPNatKey{AddrPort: netip.MustParseAddrPort("192.0.2.8:34567")}
	first := &benchmarkPacketSender{}
	if got, loaded, admitted := table.GetOrCreate(key, func() C.PacketSender { return first }); loaded || !admitted || got != first {
		t.Fatal("failed to create NAT entry")
	}
	if got, loaded, admitted := table.GetOrCreate(key, func() C.PacketSender { return first }); !loaded || !admitted || got != first {
		t.Fatal("failed to prime last-hit")
	}
	slot := natCacheSlot(key)
	hit := table.hits[slot].Load()
	if hit == nil || hit.entry == nil || hit.entry.dead.Load() || hit.key != key {
		t.Fatal("expected live last-hit before delete")
	}
	deleted := hit.entry
	table.Delete(key)
	after := table.hits[slot].Load()
	if after != nil && after.entry == deleted {
		t.Fatal("deleted entry still reachable from last-hit")
	}
	if after != nil && after.entry.dead.Load() {
		t.Fatal("slot retained a dead last-hit")
	}
	assertLiveHitsMatchMapping(t, table)
}

func TestDeleteDoesNotClearLiveOccupantOnSameSlot(t *testing.T) {
	table := New()
	a := C.UDPNatKey{AddrPort: netip.MustParseAddrPort("192.0.2.1:12345"), IngressType: 1, IngressName: "in-a"}
	b := C.UDPNatKey{AddrPort: netip.MustParseAddrPort("192.0.2.1:12345"), IngressType: 2, IngressName: "in-b"}
	if natCacheSlot(a) != natCacheSlot(b) {
		t.Fatal("expected A and B to share a last-hit slot")
	}
	sa := &benchmarkPacketSender{}
	sb := &benchmarkPacketSender{}
	if got, loaded, admitted := table.GetOrCreate(b, func() C.PacketSender { return sb }); loaded || !admitted || got != sb {
		t.Fatal("failed to create flow B")
	}
	if got, loaded, admitted := table.GetOrCreate(a, func() C.PacketSender { return sa }); loaded || !admitted || got != sa {
		t.Fatal("failed to create flow A")
	}
	if got, loaded, admitted := table.GetOrCreate(b, func() C.PacketSender { return sb }); !loaded || !admitted || got != sb {
		t.Fatal("failed to prime B last-hit")
	}
	slot := natCacheSlot(b)
	liveHit := table.hits[slot].Load()
	if liveHit == nil || liveHit.key != b || liveHit.entry == nil || liveHit.entry.PacketSender != sb {
		t.Fatal("expected B to own the last-hit slot")
	}
	if got, loaded, admitted := table.GetOrCreate(a, func() C.PacketSender { return sa }); !loaded || !admitted || got != sa {
		t.Fatal("flow A lookup failed")
	}
	if hit := table.hits[slot].Load(); hit != liveHit {
		t.Fatal("flow A displaced live B last-hit")
	}
	table.Delete(a)
	after := table.hits[slot].Load()
	if after != liveHit || after.entry != liveHit.entry || after.key != b || after.entry.dead.Load() {
		t.Fatal("delete of A removed live B last-hit")
	}
	if got, loaded, admitted := table.GetOrCreate(b, func() C.PacketSender { return sb }); !loaded || !admitted || got != sb {
		t.Fatal("flow B lookup failed after deleting A")
	}
	assertLiveHitsMatchMapping(t, table)
}

func TestConcurrentRememberDeleteLeavesNoDeadHits(t *testing.T) {
	table := New(1024)
	keys := make([]C.UDPNatKey, 128)
	for i := range keys {
		keys[i] = C.UDPNatKey{
			AddrPort:    netip.AddrPortFrom(netip.AddrFrom4([4]byte{192, 0, 2, 1}), uint16(10000+i)),
			IngressType: C.Type(i%3 + 1),
			IngressName: "in",
		}
	}
	var wg sync.WaitGroup
	const workers = 8
	const iters = 500
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for n := 0; n < iters; n++ {
				key := keys[(id+n)%len(keys)]
				sender := &benchmarkPacketSender{}
				table.GetOrCreate(key, func() C.PacketSender { return sender })
				table.GetOrCreate(key, func() C.PacketSender { return sender })
				table.Delete(key)
			}
		}(w)
	}
	wg.Wait()
	assertLiveHitsMatchMapping(t, table)
	if sz := table.Size(); sz < 0 || sz > int64(len(keys)) {
		t.Fatalf("table size = %d", sz)
	}
}

func TestGetOrCreateLocalConnRetriesAfterFailure(t *testing.T) {
	table := New()
	flow := C.UDPNatKey{AddrPort: netip.MustParseAddrPort("192.0.2.2:23456")}
	_, _, admitted := table.GetOrCreate(flow, func() C.PacketSender { return nil })
	if !admitted {
		t.Fatal("failed to create test NAT entry")
	}
	expected := errors.New("listen failed")
	if _, err := table.GetOrCreateLocalConn(flow, "198.51.100.2:53", func() (*net.UDPConn, error) {
		return nil, expected
	}); !errors.Is(err, expected) {
		t.Fatalf("unexpected first error: %v", err)
	}

	listener, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	conn, err := table.GetOrCreateLocalConn(flow, "198.51.100.2:53", func() (*net.UDPConn, error) {
		return listener, nil
	})
	if err != nil || conn != listener {
		t.Fatalf("retry failed: conn=%v err=%v", conn, err)
	}
}

func newLoopbackUDP(t *testing.T) *net.UDPConn {
	t.Helper()
	conn, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	return conn
}

func localConnClosed(t *testing.T, conn *net.UDPConn) bool {
	t.Helper()
	_ = conn.SetReadDeadline(time.Now())
	_, err := conn.Read(make([]byte, 1))
	return errors.Is(err, net.ErrClosed)
}

func newLocalConnTestFlow(t *testing.T, table *Table) C.UDPNatKey {
	t.Helper()
	flow := C.UDPNatKey{AddrPort: netip.MustParseAddrPort("192.0.2.10:40000")}
	if _, _, admitted := table.GetOrCreate(flow, func() C.PacketSender { return nil }); !admitted {
		t.Fatal("failed to create test NAT entry")
	}
	return flow
}

func countLocalConns(table *Table, flow C.UDPNatKey) int {
	count := 0
	table.RangeForLocalConn(flow, func(string, *net.UDPConn) bool {
		count++
		return true
	})
	return count
}

func TestLocalConnsAreBoundedPerFlowWithLRU(t *testing.T) {
	table := New()
	table.localConnMaxPerFlow = 3
	table.localConnIdleTTL = time.Hour
	clock := time.Unix(1000, 0)
	table.now = func() time.Time { return clock }
	flow := newLocalConnTestFlow(t, table)
	maker := func() (*net.UDPConn, error) { return newLoopbackUDP(t), nil }

	var conns []*net.UDPConn
	for i := 1; i <= 4; i++ {
		clock = clock.Add(time.Second)
		conn, err := table.GetOrCreateLocalConn(flow, fmt.Sprintf("198.51.100.%d:53", i), maker)
		if err != nil {
			t.Fatal(err)
		}
		conns = append(conns, conn)
	}
	if !localConnClosed(t, conns[0]) {
		t.Fatal("oldest local conn was not evicted at the per-flow cap")
	}
	for i := 1; i < 4; i++ {
		if localConnClosed(t, conns[i]) {
			t.Fatalf("local conn %d was evicted prematurely", i+1)
		}
	}

	// Refresh the oldest surviving destination; adding another entry must then
	// evict .3 rather than .2.
	clock = clock.Add(time.Second)
	touched, err := table.GetOrCreateLocalConn(flow, "198.51.100.2:53", maker)
	if err != nil || touched != conns[1] {
		t.Fatalf("lookup of live local conn failed: conn=%v err=%v", touched, err)
	}
	clock = clock.Add(time.Second)
	fifth, err := table.GetOrCreateLocalConn(flow, "198.51.100.5:53", maker)
	if err != nil {
		t.Fatal(err)
	}
	if !localConnClosed(t, conns[2]) {
		t.Fatal("least recently used local conn was not evicted")
	}
	if localConnClosed(t, conns[1]) || localConnClosed(t, conns[3]) || localConnClosed(t, fifth) {
		t.Fatal("recently used local conn was evicted")
	}
	if got := countLocalConns(table, flow); got != 3 {
		t.Fatalf("local conn count = %d, want 3", got)
	}

	table.Delete(flow)
	for _, conn := range []*net.UDPConn{conns[1], conns[3], fifth} {
		if !localConnClosed(t, conn) {
			t.Fatal("Delete left a local conn open")
		}
	}
	if got := countLocalConns(table, flow); got != 0 {
		t.Fatalf("local conn count after Delete = %d, want 0", got)
	}
}

func TestLocalConnsPruneIdleAndTouchExtendsLife(t *testing.T) {
	table := New()
	table.localConnMaxPerFlow = 10
	table.localConnIdleTTL = time.Minute
	table.localConnPruneInterval = 10 * time.Second
	clock := time.Unix(2000, 0)
	table.now = func() time.Time { return clock }
	flow := newLocalConnTestFlow(t, table)
	maker := func() (*net.UDPConn, error) { return newLoopbackUDP(t), nil }

	first, err := table.GetOrCreateLocalConn(flow, "198.51.100.1:53", maker)
	if err != nil {
		t.Fatal(err)
	}
	clock = clock.Add(40 * time.Second)
	table.TouchLocalConn(flow, "198.51.100.1:53")
	clock = clock.Add(31 * time.Second)
	second, err := table.GetOrCreateLocalConn(flow, "198.51.100.2:53", maker)
	if err != nil {
		t.Fatal(err)
	}
	if localConnClosed(t, first) || localConnClosed(t, second) {
		t.Fatal("touch did not keep the local conn alive")
	}
	clock = clock.Add(30 * time.Second)
	third, err := table.GetOrCreateLocalConn(flow, "198.51.100.3:53", maker)
	if err != nil {
		t.Fatal(err)
	}
	if !localConnClosed(t, first) {
		t.Fatal("idle local conn was not pruned")
	}
	if localConnClosed(t, second) || localConnClosed(t, third) {
		t.Fatal("active local conn was pruned")
	}
	if got := countLocalConns(table, flow); got != 2 {
		t.Fatalf("local conn count = %d, want 2", got)
	}
	table.Delete(flow)
}

func TestGetOrCreateLocalConnRejectsDeletedFlowAndDeleteClosesConns(t *testing.T) {
	table := New()
	flow := newLocalConnTestFlow(t, table)
	conn, err := table.GetOrCreateLocalConn(flow, "198.51.100.9:53", func() (*net.UDPConn, error) {
		return newLoopbackUDP(t), nil
	})
	if err != nil {
		t.Fatal(err)
	}
	table.Delete(flow)
	if !localConnClosed(t, conn) {
		t.Fatal("Delete did not close the local conn")
	}
	if _, err := table.GetOrCreateLocalConn(flow, "198.51.100.9:53", func() (*net.UDPConn, error) {
		t.Fatal("maker must not run for a deleted flow")
		return nil, nil
	}); err == nil {
		t.Fatal("GetOrCreateLocalConn succeeded for a deleted flow")
	}
}
