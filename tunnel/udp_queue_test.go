package tunnel

import (
	"net/netip"
	"testing"

	"github.com/Miku0139oao/aster-core/common/utils"
	C "github.com/Miku0139oao/aster-core/constant"
	"github.com/Miku0139oao/aster-core/constant/features"
)

// BenchmarkUDPMapHashWholeKey shows the cost the shard selection was paying:
// hashing the full UDPNatKey touches two strings and two AddrPorts.
func BenchmarkUDPMapHashWholeKey(b *testing.B) {
	key := C.UDPNatKey{
		AddrPort:        netip.MustParseAddrPort("192.0.2.1:12345"),
		IngressAddrPort: netip.MustParseAddrPort("10.0.0.1:8080"),
		IngressName:     "mixed-in",
		Raw:             "",
		IngressRaw:      "",
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_ = utils.MapHashComparable(key)
	}
}

func BenchmarkUDPMapHashAddrPortOnly(b *testing.B) {
	key := C.UDPNatKey{
		AddrPort:        netip.MustParseAddrPort("192.0.2.1:12345"),
		IngressAddrPort: netip.MustParseAddrPort("10.0.0.1:8080"),
		IngressName:     "mixed-in",
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_ = utils.MapHashComparable(key.AddrPort)
	}
}

// TestUDPQueueIndexSpreadsAddrPortFlows guards the shard distribution the hash
// change depends on: a few hundred distinct flows must not collapse onto one
// worker, or UDP processing serialises.
func TestUDPQueueIndexSpreadsAddrPortFlows(t *testing.T) {
	queues := initUDPQueuesForTest()
	seen := make(map[uint]int, len(queues))
	for i := 0; i < 256; i++ {
		key := C.UDPNatKey{AddrPort: netip.AddrPortFrom(netip.AddrFrom4([4]byte{192, 0, 2, 1}), uint16(1024+i))}
		seen[udpQueueIndex(key)]++
	}
	if len(seen) < len(queues)/2 {
		t.Fatalf("256 flows only reached %d of %d queues: %v", 256, len(queues), seen)
	}
}

// TestUDPQueueIndexSpreadsRawFlows is the guard that matters most: sing
// inbounds use customAddr keys with no AddrPort. If those all hashed to one
// shard, every such flow would run on a single worker.
func TestUDPQueueIndexSpreadsRawFlows(t *testing.T) {
	queues := initUDPQueuesForTest()
	seen := make(map[uint]int, len(queues))
	for i := 0; i < 256; i++ {
		key := C.UDPNatKey{Raw: netip.AddrPortFrom(netip.AddrFrom4([4]byte{198, 51, 100, 1}), uint16(2048+i)).String()}
		seen[udpQueueIndex(key)]++
	}
	if len(seen) < len(queues)/2 {
		t.Fatalf("256 raw keys only reached %d of %d queues: %v", 256, len(queues), seen)
	}
}

func initUDPQueuesForTest() []chan C.PacketAdapter {
	udpInit.Do(initUDP)
	return udpQueues
}

func TestUDPWorkerQueueCapacityMatchesBuild(t *testing.T) {
	want := 256
	if features.WithLowMemory {
		want = 64
	}
	for i, queue := range initUDPQueuesForTest() {
		if got := cap(queue); got != want {
			t.Errorf("queue %d holds %d packets, want %d", i, got, want)
		}
	}
}

func TestUDPWorkerQueueFullIsCounted(t *testing.T) {
	const extra = 5
	restoreUDPDropCounter(t, &udpWorkerQueueDrops)
	// The packets that did fit reach one flow at once, which may be too many.
	restoreUDPDropCounter(t, &udpFlowQueueDrops)
	adapter, mapper := newFlowTestAdapter(), newGateTestMapper()
	setupFlowTest(t, adapter, mapper)
	flows := flowsOnOneWorker(t, 2)
	t.Cleanup(func() {
		adapter.endFlow(t, flows[0])
		adapter.endFlow(t, flows[1])
	})
	t.Cleanup(mapper.open)

	capacity := udpWorkerQueueCapacity()
	released := make(chan struct{}, 1+capacity+extra)
	blocking := mapper.blockWorker(t, flows[0], released)
	before := UDPDropStats().WorkerQueueFull
	packets := make([]*flowTestPacket, capacity+extra)
	for i := range packets {
		packets[i] = newFlowTestPacket(flows[1], 1, released)
		Tunnel.HandleUDPPacket(packets[i], flows[1].metadata(flowTestServer))
	}
	if got := UDPDropStats().WorkerQueueFull - before; got != extra {
		t.Errorf("%d drops counted, want %d", got, extra)
	}
	for i, packet := range packets {
		want := int32(0)
		if i >= capacity {
			want = 1
		}
		if got := packet.drops.Load(); got != want {
			t.Fatalf("packet %d was released %d times while the worker was busy, want %d", i, got, want)
		}
	}

	mapper.open()
	waitFlowReleases(t, released, 1+len(packets))
	for i, packet := range append(packets, blocking) {
		if got := packet.drops.Load(); got != 1 {
			t.Fatalf("packet %d was released %d times, want once", i, got)
		}
	}
}

// TestUDPQueuedPacketIsDroppedAfterSuspend suspends the tunnel while a packet
// waits in the worker queue.
func TestUDPQueuedPacketIsDroppedAfterSuspend(t *testing.T) {
	adapter, mapper := newFlowTestAdapter(), newGateTestMapper()
	setupFlowTest(t, adapter, mapper)
	flows := flowsOnOneWorker(t, 2)
	t.Cleanup(func() {
		adapter.endFlow(t, flows[0])
		adapter.endFlow(t, flows[1])
	})
	t.Cleanup(mapper.open)

	released := make(chan struct{}, 2)
	mapper.blockWorker(t, flows[0], released)
	dials := adapter.dialCount(flows[1])
	queued := newFlowTestPacket(flows[1], 1, released)
	Tunnel.HandleUDPPacket(queued, flows[1].metadata(flowTestServer))
	if got := queued.drops.Load(); got != 0 {
		t.Fatal("the packet was not queued")
	}

	OnSuspend()
	mapper.open()
	waitFlowReleases(t, released, 2)
	if flowExists(flows[1]) || adapter.dialCount(flows[1]) != dials {
		t.Error("a packet created a flow after the tunnel was suspended")
	}
	if routes, _ := adapter.takeRecords(); routes[1] != "" {
		t.Errorf("the packet was sent to %q after the tunnel was suspended", routes[1])
	}
}
