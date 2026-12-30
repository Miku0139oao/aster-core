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

type localConnMakerFunc func(touch func()) (*net.UDPConn, error)

func (f localConnMakerFunc) MakeLocalConn(_ netip.AddrPort, touch func()) (*net.UDPConn, error) {
	return f(touch)
}

func localConnMaker(f func(touch func()) (*net.UDPConn, error)) localConnMakerFunc {
	return f
}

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
	maker := localConnMaker(func(func()) (*net.UDPConn, error) {
		if calls.Add(1) == 1 {
			close(started)
		}
		<-release
		return listener, nil
	})

	const waiters = 32
	results := make(chan *net.UDPConn, waiters)
	errs := make(chan error, waiters)
	var wg sync.WaitGroup
	wg.Add(waiters)
	for i := 0; i < waiters; i++ {
		go func() {
			defer wg.Done()
			conn, err := table.GetOrCreateLocalConn(flow, netip.MustParseAddrPort("198.51.100.1:53"), maker)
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
		seen[natCacheSlot(key)] = struct{}{}
	}
	// Full-identity hashing spreads sequential ports like a random hash: about
	// 63% of 4096 slots are expected to be occupied (2589). The old port-only
	// mask filled all 4096 slots for one client but aliased every LAN client
	// reusing the same source port.
	if len(seen) < natHitSlots/2 {
		t.Fatalf("sequential ports spread across %d slots, want at least %d", len(seen), natHitSlots/2)
	}
	// A larger sequential sweep must approach full slot coverage.
	seen = make(map[uint]struct{}, natHitSlots)
	for i := 0; i < 65536; i++ {
		key := C.UDPNatKey{AddrPort: netip.AddrPortFrom(netip.AddrFrom4([4]byte{192, 0, 2, 1}), uint16(i))}
		seen[natCacheSlot(key)] = struct{}{}
	}
	if len(seen) < natHitSlots-64 {
		t.Fatalf("sequential port sweep occupied %d slots, want at least %d", len(seen), natHitSlots-64)
	}
}

func TestNatCacheSlotMixesClientAddressAndIngress(t *testing.T) {
	const flows = 256
	// Same fixed source port from many clients must not collapse onto one slot.
	slots := make(map[uint]struct{}, flows)
	for i := 0; i < flows; i++ {
		key := C.UDPNatKey{AddrPort: netip.AddrPortFrom(
			netip.AddrFrom4([4]byte{10, byte(i >> 8), byte(i), 1}), 3074)}
		slots[natCacheSlot(key)] = struct{}{}
	}
	if len(slots) < flows*3/4 {
		t.Fatalf("shared-port clients spread across %d slots, want at least %d", len(slots), flows*3/4)
	}

	// Same client address+port under different ingress namespaces must spread.
	slots = make(map[uint]struct{}, flows)
	for i := 0; i < flows; i++ {
		key := C.UDPNatKey{
			AddrPort:    netip.MustParseAddrPort("192.0.2.1:12345"),
			IngressType: C.TPROXY,
			IngressName: fmt.Sprintf("in-%d", i),
		}
		slots[natCacheSlot(key)] = struct{}{}
	}
	if len(slots) < flows*3/4 {
		t.Fatalf("ingress names spread across %d slots, want at least %d", len(slots), flows*3/4)
	}

	slots = make(map[uint]struct{}, flows)
	for i := 0; i < flows; i++ {
		key := C.UDPNatKey{
			AddrPort:        netip.MustParseAddrPort("192.0.2.1:12345"),
			IngressAddrPort: netip.AddrPortFrom(netip.AddrFrom4([4]byte{10, 0, byte(i >> 8), byte(i)}), 1000),
			IngressType:     C.TPROXY,
			IngressName:     "in",
		}
		slots[natCacheSlot(key)] = struct{}{}
	}
	if len(slots) < flows*3/4 {
		t.Fatalf("ingress addresses spread across %d slots, want at least %d", len(slots), flows*3/4)
	}
}

// collidingNatKey returns a distinct key that shares base's sticky last-hit
// slot, so occupancy/delete tests can exercise slot sharing with full-identity
// hashing.
func collidingNatKey(t *testing.T, base C.UDPNatKey) C.UDPNatKey {
	t.Helper()
	slot := natCacheSlot(base)
	for i := 1; i < 1<<20; i++ {
		candidate := base
		candidate.IngressName = fmt.Sprintf("collide-%d", i)
		if natCacheSlot(candidate) == slot {
			return candidate
		}
	}
	t.Fatal("could not find a colliding NAT hit slot")
	return C.UDPNatKey{}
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

func TestGetOrCreateExistingFlowDoesNotAllocate(t *testing.T) {
	table := New()
	cached := C.UDPNatKey{AddrPort: netip.MustParseAddrPort("192.0.2.8:34567"), IngressType: C.TPROXY, IngressName: "in"}
	// The second flow shares the cache slot of the first one, so it is found
	// through the mapping.
	uncached := collidingNatKey(t, cached)
	for _, flow := range []struct {
		name string
		key  C.UDPNatKey
	}{{"cached", cached}, {"uncached", uncached}} {
		sender := &benchmarkPacketSender{}
		maker := func() C.PacketSender { return sender }
		if _, loaded, admitted := table.GetOrCreate(flow.key, maker); loaded || !admitted {
			t.Fatalf("failed to create the %s flow", flow.name)
		}
		if allocs := testing.AllocsPerRun(1000, func() {
			if got, loaded, admitted := table.GetOrCreate(flow.key, maker); !loaded || !admitted || got != sender {
				t.Fatalf("the %s flow was not found", flow.name)
			}
		}); allocs != 0 {
			t.Errorf("finding the %s flow allocates %v times", flow.name, allocs)
		}
	}
	if hit := table.hits[natCacheSlot(cached)].Load(); hit == nil || hit.key != cached {
		t.Error("the first flow does not own the shared cache slot")
	}
	assertLiveHitsMatchMapping(t, table)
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
	b := collidingNatKey(t, a)
	if natCacheSlot(a) != natCacheSlot(b) || a == b {
		t.Fatal("expected distinct A and B sharing a last-hit slot")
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
	if _, err := table.GetOrCreateLocalConn(flow, netip.MustParseAddrPort("198.51.100.2:53"), localConnMaker(func(func()) (*net.UDPConn, error) {
		return nil, expected
	})); !errors.Is(err, expected) {
		t.Fatalf("unexpected first error: %v", err)
	}
	if got := table.LocalConnCount(); got != 0 {
		t.Fatalf("failed creation leaked local conn reservation: count = %d", got)
	}

	listener, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	conn, err := table.GetOrCreateLocalConn(flow, netip.MustParseAddrPort("198.51.100.2:53"), localConnMaker(func(func()) (*net.UDPConn, error) {
		return listener, nil
	}))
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
	table.RangeForLocalConn(flow, func(netip.AddrPort, *net.UDPConn) bool {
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
	maker := localConnMaker(func(func()) (*net.UDPConn, error) { return newLoopbackUDP(t), nil })

	var conns []*net.UDPConn
	for i := 1; i <= 4; i++ {
		clock = clock.Add(time.Second)
		conn, err := table.GetOrCreateLocalConn(flow, netip.MustParseAddrPort(fmt.Sprintf("198.51.100.%d:53", i)), maker)
		if err != nil {
			t.Fatal(err)
		}
		conns = append(conns, conn)
	}
	if got := table.LocalConnCount(); got != 3 {
		t.Fatalf("local conn count = %d, want 3", got)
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
	touched, err := table.GetOrCreateLocalConn(flow, netip.MustParseAddrPort("198.51.100.2:53"), maker)
	if err != nil || touched != conns[1] {
		t.Fatalf("lookup of live local conn failed: conn=%v err=%v", touched, err)
	}
	clock = clock.Add(time.Second)
	fifth, err := table.GetOrCreateLocalConn(flow, netip.MustParseAddrPort("198.51.100.5:53"), maker)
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
	if got := table.LocalConnCount(); got != 0 {
		t.Fatalf("local conn table count after Delete = %d, want 0", got)
	}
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
	touches := make(map[netip.AddrPort]func())
	maker := localConnMaker(func(touch func()) (*net.UDPConn, error) {
		return newLoopbackUDP(t), nil
	})
	makeRemote := func(remote netip.AddrPort) (*net.UDPConn, error) {
		return table.GetOrCreateLocalConn(flow, remote, localConnMaker(func(touch func()) (*net.UDPConn, error) {
			touches[remote] = touch
			return maker(touch)
		}))
	}

	firstAddr := netip.MustParseAddrPort("198.51.100.1:53")
	secondAddr := netip.MustParseAddrPort("198.51.100.2:53")
	thirdAddr := netip.MustParseAddrPort("198.51.100.3:53")
	first, err := makeRemote(firstAddr)
	if err != nil {
		t.Fatal(err)
	}
	clock = clock.Add(40 * time.Second)
	touches[firstAddr]()
	clock = clock.Add(31 * time.Second)
	second, err := makeRemote(secondAddr)
	if err != nil {
		t.Fatal(err)
	}
	if localConnClosed(t, first) || localConnClosed(t, second) {
		t.Fatal("touch did not keep the local conn alive")
	}
	clock = clock.Add(30 * time.Second)
	third, err := makeRemote(thirdAddr)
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
	if got := table.LocalConnCount(); got != 2 {
		t.Fatalf("local conn table count = %d, want 2", got)
	}
	table.Delete(flow)
	if got := table.LocalConnCount(); got != 0 {
		t.Fatalf("local conn table count after Delete = %d, want 0", got)
	}
}

func TestGetOrCreateLocalConnRejectsDeletedFlowAndDeleteClosesConns(t *testing.T) {
	table := New()
	flow := newLocalConnTestFlow(t, table)
	conn, err := table.GetOrCreateLocalConn(flow, netip.MustParseAddrPort("198.51.100.9:53"), localConnMaker(func(func()) (*net.UDPConn, error) {
		return newLoopbackUDP(t), nil
	}))
	if err != nil {
		t.Fatal(err)
	}
	table.Delete(flow)
	if !localConnClosed(t, conn) {
		t.Fatal("Delete did not close the local conn")
	}
	if _, err := table.GetOrCreateLocalConn(flow, netip.MustParseAddrPort("198.51.100.9:53"), localConnMaker(func(func()) (*net.UDPConn, error) {
		t.Fatal("maker must not run for a deleted flow")
		return nil, nil
	})); err == nil {
		t.Fatal("GetOrCreateLocalConn succeeded for a deleted flow")
	}
	if got := table.LocalConnCount(); got != 0 {
		t.Fatalf("local conn table count after Delete = %d, want 0", got)
	}
}

func TestLocalConnsBoundedGloballyAcrossFlows(t *testing.T) {
	table := New()
	table.localConnMaxTotal = 2
	table.localConnIdleTTL = time.Hour
	flowA := newLocalConnTestFlow(t, table)
	flowB := C.UDPNatKey{AddrPort: netip.MustParseAddrPort("192.0.2.11:40001")}
	if _, _, admitted := table.GetOrCreate(flowB, func() C.PacketSender { return nil }); !admitted {
		t.Fatal("failed to create second NAT entry")
	}
	maker := localConnMaker(func(func()) (*net.UDPConn, error) { return newLoopbackUDP(t), nil })
	if _, err := table.GetOrCreateLocalConn(flowA, netip.MustParseAddrPort("198.51.100.1:53"), maker); err != nil {
		t.Fatal(err)
	}
	if _, err := table.GetOrCreateLocalConn(flowB, netip.MustParseAddrPort("198.51.100.2:53"), maker); err != nil {
		t.Fatal(err)
	}
	if got := table.LocalConnCount(); got != 2 || table.LocalConnMax() != 2 {
		t.Fatalf("local conn count/max = %d/%d, want 2/2", got, table.LocalConnMax())
	}
	if _, err := table.GetOrCreateLocalConn(flowB, netip.MustParseAddrPort("198.51.100.3:53"), maker); !errors.Is(err, C.ErrLocalConnLimit) {
		t.Fatalf("third local conn error = %v, want ErrLocalConnLimit", err)
	}
	if got := table.LocalConnRejected(); got != 1 {
		t.Fatalf("local conn rejected = %d, want 1", got)
	}
	// Existing destinations still work at the cap without reserving a new slot.
	if _, err := table.GetOrCreateLocalConn(flowA, netip.MustParseAddrPort("198.51.100.1:53"), maker); err != nil {
		t.Fatalf("existing local conn lookup at cap failed: %v", err)
	}
	table.Delete(flowA)
	if got := table.LocalConnCount(); got != 1 {
		t.Fatalf("local conn count after deleting flow A = %d, want 1", got)
	}
	if _, err := table.GetOrCreateLocalConn(flowB, netip.MustParseAddrPort("198.51.100.3:53"), maker); err != nil {
		t.Fatalf("reservation was not released by Delete: %v", err)
	}
	if got := table.LocalConnCount(); got != 2 {
		t.Fatalf("local conn count after recreate = %d, want 2", got)
	}
	table.Delete(flowB)
	if got := table.LocalConnCount(); got != 0 {
		t.Fatalf("local conn count after final Delete = %d, want 0", got)
	}
}

func TestLocalConnGlobalCapReservesPendingCreations(t *testing.T) {
	table := New()
	table.localConnMaxTotal = 1
	flowA := newLocalConnTestFlow(t, table)
	flowB := C.UDPNatKey{AddrPort: netip.MustParseAddrPort("192.0.2.12:40002")}
	if _, _, admitted := table.GetOrCreate(flowB, func() C.PacketSender { return nil }); !admitted {
		t.Fatal("failed to create second NAT entry")
	}
	started := make(chan struct{})
	release := make(chan struct{})
	firstDone := make(chan error, 1)
	go func() {
		_, err := table.GetOrCreateLocalConn(flowA, netip.MustParseAddrPort("198.51.100.1:53"), localConnMaker(func(func()) (*net.UDPConn, error) {
			close(started)
			<-release
			return newLoopbackUDP(t), nil
		}))
		firstDone <- err
	}()
	<-started
	if got := table.LocalConnCount(); got != 1 {
		t.Fatalf("pending creation reservation count = %d, want 1", got)
	}
	if _, err := table.GetOrCreateLocalConn(flowB, netip.MustParseAddrPort("198.51.100.2:53"), localConnMaker(func(func()) (*net.UDPConn, error) {
		t.Fatal("maker must not run without a reservation")
		return nil, nil
	})); !errors.Is(err, C.ErrLocalConnLimit) {
		t.Fatalf("concurrent creation error = %v, want ErrLocalConnLimit", err)
	}
	close(release)
	if err := <-firstDone; err != nil {
		t.Fatal(err)
	}
	if got := table.LocalConnCount(); got != 1 {
		t.Fatalf("local conn count after pending success = %d, want 1", got)
	}
	table.Delete(flowA)
	if got := table.LocalConnCount(); got != 0 {
		t.Fatalf("local conn count after Delete = %d, want 0", got)
	}
}

func TestLocalConnGlobalCapConcurrentAdmission(t *testing.T) {
	const maxLocal = 8
	table := New()
	table.localConnMaxTotal = maxLocal
	table.localConnIdleTTL = time.Hour
	const flows = 16
	keys := make([]C.UDPNatKey, flows)
	for i := range keys {
		keys[i] = C.UDPNatKey{AddrPort: netip.AddrPortFrom(netip.AddrFrom4([4]byte{192, 0, 2, 1}), uint16(45000+i))}
		if _, _, admitted := table.GetOrCreate(keys[i], func() C.PacketSender { return nil }); !admitted {
			t.Fatal("failed to create NAT entry")
		}
	}
	var wg sync.WaitGroup
	var maxSeen atomic.Int64
	for i := range keys {
		wg.Add(1)
		go func(flow C.UDPNatKey) {
			defer wg.Done()
			conn, err := table.GetOrCreateLocalConn(flow, netip.MustParseAddrPort("198.51.100.1:53"), localConnMaker(func(func()) (*net.UDPConn, error) {
				return newLoopbackUDP(t), nil
			}))
			if err != nil && !errors.Is(err, C.ErrLocalConnLimit) {
				t.Errorf("unexpected error: %v", err)
			}
			if err == nil && conn == nil {
				t.Error("nil conn without error")
			}
			if n := table.LocalConnCount(); n > maxSeen.Load() {
				for {
					cur := maxSeen.Load()
					if n <= cur || maxSeen.CompareAndSwap(cur, n) {
						break
					}
				}
			}
		}(keys[i])
	}
	wg.Wait()
	if got := table.LocalConnCount(); got > maxLocal {
		t.Fatalf("local conn count %d exceeded global cap %d", got, maxLocal)
	}
	if got := table.LocalConnCount(); got != int64(maxLocal) {
		t.Fatalf("local conn count = %d, want %d", got, maxLocal)
	}
	if got := table.LocalConnRejected(); got != flows-maxLocal {
		t.Fatalf("rejected = %d, want %d", got, flows-maxLocal)
	}
	for _, key := range keys {
		table.Delete(key)
	}
	if got := table.LocalConnCount(); got != 0 {
		t.Fatalf("local conn count after deletes = %d, want 0", got)
	}
}

func TestLocalConnsAtGlobalCapReclaimIdleSockets(t *testing.T) {
	table := New()
	table.localConnMaxTotal = 1
	table.localConnIdleTTL = time.Minute
	table.localConnPruneInterval = 10 * time.Second
	clock := time.Unix(3000, 0)
	table.now = func() time.Time { return clock }

	flowA := newLocalConnTestFlow(t, table)
	flowB := C.UDPNatKey{AddrPort: netip.MustParseAddrPort("192.0.2.13:40003")}
	if _, _, admitted := table.GetOrCreate(flowB, func() C.PacketSender { return nil }); !admitted {
		t.Fatal("failed to create second NAT entry")
	}
	maker := localConnMaker(func(func()) (*net.UDPConn, error) { return newLoopbackUDP(t), nil })
	first, err := table.GetOrCreateLocalConn(flowA, netip.MustParseAddrPort("198.51.100.1:53"), maker)
	if err != nil {
		t.Fatal(err)
	}

	// Flow A's socket is idle beyond the TTL while the table is at its global
	// cap. A new destination on flow B must prune that idle socket instead of
	// rejecting before any prune runs.
	clock = clock.Add(61 * time.Second)
	second, err := table.GetOrCreateLocalConn(flowB, netip.MustParseAddrPort("198.51.100.2:53"), maker)
	if err != nil {
		t.Fatalf("new destination at global cap with idle sockets: %v", err)
	}
	if !localConnClosed(t, first) {
		t.Fatal("idle socket on another flow was not reclaimed")
	}
	if localConnClosed(t, second) {
		t.Fatal("newly created socket was closed")
	}
	if got := table.LocalConnCount(); got != 1 {
		t.Fatalf("local conn count = %d, want 1", got)
	}
	if got := table.LocalConnRejected(); got != 0 {
		t.Fatalf("local conn rejected = %d, want 0", got)
	}
	table.Delete(flowA)
	table.Delete(flowB)
}

func TestLocalConnsPerFlowLRUEvictsBeforeGlobalReservation(t *testing.T) {
	table := New()
	table.localConnMaxTotal = 2
	table.localConnMaxPerFlow = 1
	table.localConnIdleTTL = time.Hour
	clock := time.Unix(4000, 0)
	table.now = func() time.Time { return clock }

	flowA := newLocalConnTestFlow(t, table)
	flowB := C.UDPNatKey{AddrPort: netip.MustParseAddrPort("192.0.2.14:40004")}
	if _, _, admitted := table.GetOrCreate(flowB, func() C.PacketSender { return nil }); !admitted {
		t.Fatal("failed to create second NAT entry")
	}
	maker := localConnMaker(func(func()) (*net.UDPConn, error) { return newLoopbackUDP(t), nil })
	connA, err := table.GetOrCreateLocalConn(flowA, netip.MustParseAddrPort("198.51.100.1:53"), maker)
	if err != nil {
		t.Fatal(err)
	}
	connB, err := table.GetOrCreateLocalConn(flowB, netip.MustParseAddrPort("198.51.100.2:53"), maker)
	if err != nil {
		t.Fatal(err)
	}
	if got := table.LocalConnCount(); got != 2 {
		t.Fatalf("local conn count = %d, want 2", got)
	}

	// Both the table-wide and flow A's per-flow caps are full. Replacing flow
	// A's LRU destination must free its own reservation before the global
	// admission check rather than failing with ErrLocalConnLimit.
	clock = clock.Add(time.Second)
	replacement, err := table.GetOrCreateLocalConn(flowA, netip.MustParseAddrPort("198.51.100.3:53"), maker)
	if err != nil {
		t.Fatalf("replacement at per-flow and global cap: %v", err)
	}
	if !localConnClosed(t, connA) {
		t.Fatal("LRU socket on flow A was not evicted")
	}
	if localConnClosed(t, replacement) || localConnClosed(t, connB) {
		t.Fatal("live socket was closed during replacement")
	}
	if got := table.LocalConnCount(); got != 2 {
		t.Fatalf("local conn count after replacement = %d, want 2", got)
	}
	if got := table.LocalConnRejected(); got != 0 {
		t.Fatalf("local conn rejected = %d, want 0", got)
	}
	table.Delete(flowA)
	table.Delete(flowB)
}
