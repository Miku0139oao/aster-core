package tunnel

import (
	"net"
	"net/netip"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	C "github.com/Miku0139oao/aster-core/constant"
	"github.com/Miku0139oao/aster-core/constant/features"

	"github.com/sirupsen/logrus"
)

type dropCountPacket struct {
	drops *atomic.Int64
	local net.Addr
}

func (p *dropCountPacket) Data() []byte                            { return nil }
func (p *dropCountPacket) WriteBack([]byte, net.Addr) (int, error) { return 0, nil }
func (p *dropCountPacket) Drop()                                   { p.drops.Add(1) }
func (p *dropCountPacket) LocalAddr() net.Addr                     { return p.local }

func newDropCountAdapter(drops *atomic.Int64) C.PacketAdapter {
	return C.NewPacketAdapter(&dropCountPacket{
		drops: drops,
		local: net.UDPAddrFromAddrPort(netip.MustParseAddrPort("192.0.2.1:12345")),
	}, &C.Metadata{NetWork: C.UDP, DstIP: netip.MustParseAddr("198.51.100.1"), DstPort: 443})
}

func drainSenderChannel(sender *packetSender) int {
	leftover := 0
	for {
		select {
		case packet := <-sender.ch:
			leftover++
			packet.Drop()
		default:
			return leftover
		}
	}
}

func TestPacketSenderQueueCapacityMatchesBuild(t *testing.T) {
	want := senderCapacity
	if features.WithLowMemory {
		want = senderCapacityLowMemory
	}
	if got := packetSenderCapacity(); got != want {
		t.Fatalf("packetSenderCapacity() = %d, want %d", got, want)
	}
	sender := newPacketSender().(*packetSender)
	t.Cleanup(sender.Close)
	if got := cap(sender.ch); got != want {
		t.Fatalf("sender queue capacity = %d, want %d", got, want)
	}
	if senderCapacity != 128 || senderCapacityLowMemory != 16 {
		t.Fatalf("unexpected sender capacities: %d/%d", senderCapacity, senderCapacityLowMemory)
	}
}

func TestPacketSenderSendPreservesOrderAndCountsFullDrops(t *testing.T) {
	sender := newPacketSender().(*packetSender)
	t.Cleanup(sender.Close)
	wantCap := packetSenderCapacity()
	const extra = 8
	var drops atomic.Int64
	sent := make([]C.PacketAdapter, 0, wantCap+extra)
	for i := 0; i < wantCap+extra; i++ {
		packet := newDropCountAdapter(&drops)
		sent = append(sent, packet)
		sender.Send(packet)
	}
	if got := drops.Load(); got != extra {
		t.Fatalf("drops after overflow = %d, want %d", got, extra)
	}
	if got := sender.droppedFull.Load(); got != extra {
		t.Fatalf("droppedFull = %d, want %d", got, extra)
	}
	if got := len(sender.ch); got != wantCap {
		t.Fatalf("queued packets = %d, want %d", got, wantCap)
	}
	for i := 0; i < wantCap; i++ {
		select {
		case packet := <-sender.ch:
			if packet != sent[i] {
				t.Fatalf("FIFO order changed at index %d", i)
			}
			packet.Drop()
		default:
			t.Fatalf("queue empty at %d", i)
		}
	}
	if got := drops.Load(); got != int64(wantCap+extra) {
		t.Fatalf("total drops = %d, want %d", got, wantCap+extra)
	}
}

func TestPacketSenderSendAfterCloseDrops(t *testing.T) {
	sender := newPacketSender().(*packetSender)
	sender.Close()

	var drops atomic.Int64
	sender.Send(newDropCountAdapter(&drops))
	if got := drops.Load(); got != 1 {
		t.Fatalf("drops = %d, want 1", got)
	}
	if leftover := drainSenderChannel(sender); leftover != 0 {
		t.Fatalf("leaked %d packets in channel after Close", leftover)
	}
}

type captureWriteBack struct {
	addr net.Addr
	n    int
}

func (c *captureWriteBack) WriteBack(b []byte, addr net.Addr) (int, error) {
	c.addr = addr
	c.n++
	return len(b), nil
}

func TestHandleUDPToLocalReusesWaitReadAddr(t *testing.T) {
	sender := newPacketSender().(*packetSender)
	from := net.UDPAddrFromAddrPort(netip.MustParseAddrPort("198.51.100.1:443"))
	wb := &captureWriteBack{}
	conn := &udpToLocalPacketConn{payload: []byte{1}, from: from, remain: 1}
	handleUDPToLocal(wb, conn, sender, C.UDPNatKey{}, from.AddrPort())
	if wb.n != 1 {
		t.Fatalf("WriteBack calls = %d, want 1", wb.n)
	}
	if wb.addr != from {
		t.Fatalf("WriteBack addr = %v, want reused WaitReadFrom pointer", wb.addr)
	}
}

func TestHandleUDPToLocalRestoresNATAddr(t *testing.T) {
	sender := newPacketSender().(*packetSender)
	origin := &C.Metadata{DstIP: netip.MustParseAddr("192.0.2.1"), DstPort: 53}
	target := &C.Metadata{DstIP: netip.MustParseAddr("198.51.100.1"), DstPort: 53}
	sender.AddMapping(origin, target)

	from := net.UDPAddrFromAddrPort(target.AddrPort())
	wb := &captureWriteBack{}
	conn := &udpToLocalPacketConn{payload: []byte{1, 2}, from: from, remain: 2}
	handleUDPToLocal(wb, conn, sender, C.UDPNatKey{}, origin.AddrPort())
	if wb.n != 2 {
		t.Fatalf("WriteBack calls = %d, want 2", wb.n)
	}
	got, ok := wb.addr.(*net.UDPAddr)
	if !ok || got == nil {
		t.Fatalf("WriteBack addr type = %T", wb.addr)
	}
	if got.AddrPort() != origin.AddrPort() {
		t.Fatalf("NAT restore WriteBack addr = %s, want %s", got.AddrPort(), origin.AddrPort())
	}
	if got == from {
		t.Fatal("NAT restore must not reuse the mapped WaitReadFrom addr")
	}
}

func TestUDPWriteAddrCacheUnmaps4in6(t *testing.T) {
	var cache udpWriteAddrCache
	from := &net.UDPAddr{IP: net.ParseIP("198.51.100.1"), Port: 443}
	if len(from.IP) != net.IPv6len {
		t.Fatalf("setup: ParseIP IPv4 len = %d, want %d", len(from.IP), net.IPv6len)
	}
	restored := netip.MustParseAddrPort("198.51.100.1:443")
	got := cache.resolve(from, restored)
	if got == from {
		t.Fatal("4in6 WaitReadFrom addr must be unmapped for WriteBack")
	}
	if got.AddrPort() != restored {
		t.Fatalf("unmapped addr = %s, want %s", got.AddrPort(), restored)
	}
	if len(got.IP) != net.IPv4len {
		t.Fatalf("unmapped IP len = %d, want %d", len(got.IP), net.IPv4len)
	}
	if cache.resolve(from, restored) != got {
		t.Fatal("unmapped 4in6 addr was reallocated")
	}
}

func TestUDPWriteAddrCacheReusesMappedAddr(t *testing.T) {
	var cache udpWriteAddrCache
	from := net.UDPAddrFromAddrPort(netip.MustParseAddrPort("198.51.100.1:53"))
	restored := netip.MustParseAddrPort("192.0.2.1:53")
	first := cache.resolve(from, restored)
	second := cache.resolve(from, restored)
	if first == from {
		t.Fatal("mapped endpoint reused WaitReadFrom addr")
	}
	if first != second {
		t.Fatal("mapped endpoint was reallocated")
	}
	if first.AddrPort() != restored {
		t.Fatalf("mapped addr = %s, want %s", first.AddrPort(), restored)
	}
}

func TestPacketSenderSingleDestinationKeepsMapsNil(t *testing.T) {
	sender := newPacketSender().(*packetSender)
	t.Cleanup(sender.Close)

	origin := &C.Metadata{DstIP: netip.MustParseAddr("192.0.2.1"), DstPort: 53}
	target := &C.Metadata{DstIP: netip.MustParseAddr("198.51.100.1"), DstPort: 53}
	if !sender.addMapping(origin, target) {
		t.Fatal("first mapping rejected")
	}
	if sender.originToTarget != nil || sender.targetToOrigin != nil {
		t.Fatal("single destination allocated maps")
	}
	if !sender.hasSingle || sender.singleTarget == nil || sender.singleTarget.AddrPort() != target.AddrPort() {
		t.Fatal("single destination not stored inline")
	}
	if !sender.hasSingleRev || sender.singleRevFrom != target.AddrPort() || sender.singleRevTo != origin.AddrPort() {
		t.Fatal("single reverse mapping not stored inline")
	}
	if got := sender.targetAddress(origin); got == nil || got.AddrPort() != target.AddrPort() {
		t.Fatalf("inline targetAddress = %v", got)
	}
	if got := sender.RestoreReadFrom(target.AddrPort()); got != origin.AddrPort() {
		t.Fatalf("inline RestoreReadFrom = %s", got)
	}

	// Duplicate origin must not promote.
	if !sender.addMapping(origin, target) {
		t.Fatal("duplicate origin rejected")
	}
	if sender.originToTarget != nil || sender.targetToOrigin != nil {
		t.Fatal("duplicate origin allocated maps")
	}
}

func TestPacketSenderReverseMappingFirstWins(t *testing.T) {
	sender := newPacketSender().(*packetSender)
	t.Cleanup(sender.Close)
	target := &C.Metadata{DstIP: netip.MustParseAddr("198.51.100.1"), DstPort: 53}
	firstOrigin := &C.Metadata{DstIP: netip.MustParseAddr("192.0.2.1"), DstPort: 53}
	secondOrigin := &C.Metadata{DstIP: netip.MustParseAddr("192.0.2.2"), DstPort: 53}
	sender.AddMapping(firstOrigin, target)
	sender.AddMapping(secondOrigin, target)

	if got := sender.RestoreReadFrom(target.AddrPort()); got != firstOrigin.AddrPort() {
		t.Fatalf("reverse collision restored %s, want first origin", got)
	}
	if got := sender.targetAddress(secondOrigin); got == nil || got.AddrPort() != target.AddrPort() {
		t.Fatalf("second origin lost forward mapping: %v", got)
	}
	if sender.originToTarget == nil {
		t.Fatal("two origins should promote origin map")
	}
	if sender.targetToOrigin != nil || !sender.hasSingleRev {
		t.Fatal("same target should keep reverse inline (first-wins)")
	}
}

func TestPacketSenderPromoteWithConcurrentRestore(t *testing.T) {
	sender := newPacketSender().(*packetSender)
	t.Cleanup(sender.Close)

	firstOrigin := &C.Metadata{DstIP: netip.MustParseAddr("192.0.2.10"), DstPort: 53}
	firstTarget := &C.Metadata{DstIP: netip.MustParseAddr("198.51.100.10"), DstPort: 53}
	secondOrigin := &C.Metadata{DstIP: netip.MustParseAddr("192.0.2.11"), DstPort: 443}
	secondTarget := &C.Metadata{DstIP: netip.MustParseAddr("198.51.100.11"), DstPort: 443}
	if !sender.addMapping(firstOrigin, firstTarget) {
		t.Fatal("first mapping rejected")
	}

	const readers = 8
	var wg sync.WaitGroup
	var ready sync.WaitGroup
	var failed atomic.Int64
	start := make(chan struct{})
	stop := make(chan struct{})
	wg.Add(readers)
	ready.Add(readers)
	for i := 0; i < readers; i++ {
		go func() {
			defer wg.Done()
			<-start
			for n := 0; n < 64; n++ {
				if got := sender.RestoreReadFrom(firstTarget.AddrPort()); got != firstOrigin.AddrPort() {
					failed.Add(1)
					ready.Done()
					return
				}
			}
			ready.Done()
			for {
				select {
				case <-stop:
					return
				default:
				}
				if got := sender.RestoreReadFrom(firstTarget.AddrPort()); got != firstOrigin.AddrPort() {
					failed.Add(1)
					return
				}
			}
		}()
	}
	close(start)
	ready.Wait()
	if !sender.addMapping(secondOrigin, secondTarget) {
		close(stop)
		wg.Wait()
		t.Fatal("second mapping rejected")
	}
	close(stop)
	wg.Wait()
	if n := failed.Load(); n != 0 {
		t.Fatalf("restore observed missing first mapping during promote (%d)", n)
	}
	if got := sender.RestoreReadFrom(secondTarget.AddrPort()); got != secondOrigin.AddrPort() {
		t.Fatalf("second restore = %s", got)
	}
	if sender.targetToOrigin == nil {
		t.Fatal("expected reverse map after second distinct target")
	}
}

func TestPacketSenderCloseDoesNotStrandInflightSend(t *testing.T) {
	const packets = 256
	for i := 0; i < 50; i++ {
		sender := newPacketSender().(*packetSender)
		var drops atomic.Int64
		var wg sync.WaitGroup
		wg.Add(packets)
		for n := 0; n < packets; n++ {
			go func() {
				defer wg.Done()
				sender.Send(newDropCountAdapter(&drops))
			}()
		}
		sender.Close()
		wg.Wait()

		if leftover := drainSenderChannel(sender); leftover != 0 {
			t.Fatalf("iteration %d leaked %d packets in channel after Close", i, leftover)
		}
		if got := drops.Load(); got != packets {
			t.Fatalf("iteration %d drops = %d, want %d", i, got, packets)
		}
	}
}

func TestPacketSenderDestinationMappingsExpireAfterIdleTTL(t *testing.T) {
	originA := &C.Metadata{DstIP: netip.MustParseAddr("192.0.2.10"), DstPort: 53}
	originB := &C.Metadata{DstIP: netip.MustParseAddr("192.0.2.11"), DstPort: 443}
	targetA := &C.Metadata{DstIP: netip.MustParseAddr("198.51.100.10"), DstPort: 53}
	targetB := &C.Metadata{DstIP: netip.MustParseAddr("198.51.100.11"), DstPort: 443}

	sender := newPacketSender().(*packetSender)
	t.Cleanup(sender.Close)
	if !sender.addMapping(originA, targetA) || !sender.addMapping(originB, targetB) {
		t.Fatal("initial mappings rejected")
	}
	keyA := metadataDestinationKey(originA)
	mappingA := sender.originToTarget[keyA]
	if mappingA == nil {
		t.Fatal("second mapping did not promote origin map")
	}
	now := time.Now()
	mappingA.lastUsed = now.Add(-udpDestinationMappingTTL - time.Second)
	if removed := sender.pruneOriginMappings(now); removed != 1 {
		t.Fatalf("pruned mappings = %d, want 1", removed)
	}
	if sender.originCount() != 1 {
		t.Fatalf("origin count after expiry = %d, want 1", sender.originCount())
	}
	if got := sender.targetAddress(originA); got != nil {
		t.Fatalf("expired mapping still resolved to %v", got)
	}
	if got := sender.RestoreReadFrom(targetA.AddrPort()); got != targetA.AddrPort() {
		t.Fatalf("expired reverse mapping restored %s", got)
	}
	if got := sender.targetAddress(originB); got == nil || got.AddrPort() != targetB.AddrPort() {
		t.Fatalf("live mapping lost after prune: %v", got)
	}
	if got := sender.RestoreReadFrom(targetB.AddrPort()); got != originB.AddrPort() {
		t.Fatalf("live reverse mapping = %s", got)
	}

	// Inline single mapping expiry clears both directions.
	single := newPacketSender().(*packetSender)
	t.Cleanup(single.Close)
	if !single.addMapping(originA, targetA) {
		t.Fatal("single mapping rejected")
	}
	single.singleLastUsed = now.Add(-udpDestinationMappingTTL - time.Second)
	if removed := single.pruneOriginMappings(now); removed != 1 {
		t.Fatalf("single pruned mappings = %d, want 1", removed)
	}
	if single.originCount() != 0 || single.hasSingleRev {
		t.Fatalf("single mapping not fully expired: origins=%d reverse=%v", single.originCount(), single.hasSingleRev)
	}
	if got := single.RestoreReadFrom(targetA.AddrPort()); got != targetA.AddrPort() {
		t.Fatalf("expired single reverse mapping restored %s", got)
	}
}

func TestPacketSenderDestinationMappingsPruneOnHit(t *testing.T) {
	originA := &C.Metadata{DstIP: netip.MustParseAddr("192.0.2.10"), DstPort: 53}
	originB := &C.Metadata{DstIP: netip.MustParseAddr("192.0.2.11"), DstPort: 443}
	targetA := &C.Metadata{DstIP: netip.MustParseAddr("198.51.100.10"), DstPort: 53}
	targetB := &C.Metadata{DstIP: netip.MustParseAddr("198.51.100.11"), DstPort: 443}

	sender := newPacketSender().(*packetSender)
	t.Cleanup(sender.Close)
	if !sender.addMapping(originA, targetA) || !sender.addMapping(originB, targetB) {
		t.Fatal("initial mappings rejected")
	}
	keyA := metadataDestinationKey(originA)
	mappingA := sender.originToTarget[keyA]
	if mappingA == nil {
		t.Fatal("second mapping did not promote origin map")
	}
	mappingA.lastUsed = time.Now().Add(-udpDestinationMappingTTL - time.Second)
	sender.lastPrune = time.Now().Add(-udpDestinationMappingPruneInterval - time.Second)

	if got := sender.targetAddress(originB); got == nil || got.AddrPort() != targetB.AddrPort() {
		t.Fatalf("live mapping hit = %v", got)
	}
	if sender.originCount() != 1 {
		t.Fatalf("origin count after hit-triggered prune = %d, want 1", sender.originCount())
	}
	if got := sender.targetAddress(originA); got != nil {
		t.Fatalf("expired mapping still resolved after hit-triggered prune: %v", got)
	}
	if got := sender.RestoreReadFrom(targetA.AddrPort()); got != targetA.AddrPort() {
		t.Fatalf("expired reverse mapping restored %s", got)
	}
}

func TestPacketSenderEvictionUsesLeastRecentlyUsed(t *testing.T) {
	sender := newPacketSender().(*packetSender)
	t.Cleanup(sender.Close)
	origins := make([]*C.Metadata, 0, maxUDPDestinationMappings)
	for i := 0; i < maxUDPDestinationMappings; i++ {
		origin := &C.Metadata{DstIP: netip.AddrFrom4([4]byte{10, byte(i >> 16), byte(i >> 8), byte(i)}), DstPort: uint16(i)}
		target := &C.Metadata{DstIP: netip.AddrFrom4([4]byte{11, byte(i >> 16), byte(i >> 8), byte(i)}), DstPort: uint16(i)}
		if !sender.addMapping(origin, target) {
			t.Fatalf("mapping %d rejected before limit", i)
		}
		origins = append(origins, origin)
	}
	// Touch the oldest mapping so it is no longer the eviction candidate.
	if got := sender.targetAddress(origins[0]); got == nil {
		t.Fatal("oldest mapping missing before touch")
	}
	overflowOrigin := &C.Metadata{DstIP: netip.MustParseAddr("192.0.2.1"), DstPort: 1}
	overflowTarget := &C.Metadata{DstIP: netip.MustParseAddr("198.51.100.1"), DstPort: 1}
	if !sender.addMapping(overflowOrigin, overflowTarget) {
		t.Fatal("mapping at the per-association cap was rejected")
	}
	if got := sender.targetAddress(origins[0]); got == nil {
		t.Fatal("recently used mapping was evicted")
	}
	if got := sender.targetAddress(origins[1]); got != nil {
		t.Fatalf("least recently used mapping survived eviction: %v", got)
	}
}

func TestPacketSenderDestinationMappingGlobalBudget(t *testing.T) {
	previousLimit := maxGlobalUDPDestinationMappings
	baseline := udpDestinationMappingCount.Load()
	maxGlobalUDPDestinationMappings = baseline + 3
	t.Cleanup(func() {
		maxGlobalUDPDestinationMappings = previousLimit
		if got := udpDestinationMappingCount.Load(); got != baseline {
			t.Errorf("destination mapping accounting leaked: count=%d, baseline=%d", got, baseline)
		}
	})
	newMapping := func(originPort, targetPort uint16) (*C.Metadata, *C.Metadata) {
		return &C.Metadata{DstIP: netip.MustParseAddr("192.0.2.1"), DstPort: originPort},
			&C.Metadata{DstIP: netip.MustParseAddr("198.51.100.1"), DstPort: targetPort}
	}
	first := newPacketSender().(*packetSender)
	t.Cleanup(first.Close)
	second := newPacketSender().(*packetSender)
	t.Cleanup(second.Close)

	o1, t1 := newMapping(1000, 1)
	o2, t2 := newMapping(1001, 2)
	o3, t3 := newMapping(2000, 3)
	o4, t4 := newMapping(2001, 4)
	if !first.addMapping(o1, t1) || !first.addMapping(o2, t2) || !second.addMapping(o3, t3) {
		t.Fatal("mapping rejected before the global budget was exhausted")
	}
	if second.addMapping(o4, t4) {
		t.Fatal("mapping accepted beyond the global destination-mapping budget")
	}
	if got := second.originCount(); got != 1 {
		t.Fatalf("second sender origin count = %d, want 1", got)
	}
	if got := udpDestinationMappingCount.Load(); got != baseline+3 {
		t.Fatalf("global destination mapping count = %d, want %d", got, baseline+3)
	}
	first.Close()
	if got := udpDestinationMappingCount.Load(); got != baseline+1 {
		t.Fatalf("global count after close = %d, want %d", got, baseline+1)
	}
	if !second.addMapping(o4, t4) {
		t.Fatal("mapping rejected after the budget was released by Close")
	}
}

type countingLogWriter struct {
	writes atomic.Uint64
}

func (w *countingLogWriter) Write(p []byte) (int, error) {
	w.writes.Add(1)
	return len(p), nil
}

func TestPacketSenderDestinationMappingLimitWarnIsSampled(t *testing.T) {
	previousLimit := maxGlobalUDPDestinationMappings
	maxGlobalUDPDestinationMappings = udpDestinationMappingCount.Load()
	t.Cleanup(func() { maxGlobalUDPDestinationMappings = previousLimit })

	sender := newPacketSender().(*packetSender)
	t.Cleanup(sender.Close)

	oldOut := logrus.StandardLogger().Out
	writer := &countingLogWriter{}
	logrus.SetOutput(writer)
	t.Cleanup(func() { logrus.SetOutput(oldOut) })

	baselineDrops := udpDestinationMappingDrops.Load()
	const rejections = 100
	var dropped atomic.Int64
	for i := 0; i < rejections; i++ {
		sender.processPacket(&stubUDPPacketConn{}, newDropCountAdapter(&dropped))
	}
	if got := dropped.Load(); got != rejections {
		t.Fatalf("rejected packets = %d, want %d", got, rejections)
	}
	if got := udpDestinationMappingDrops.Load() - baselineDrops; got != rejections {
		t.Fatalf("destination mapping drop count = %d, want %d", got, rejections)
	}
	wantLogs := uint64(0)
	for k := baselineDrops + 1; k <= baselineDrops+rejections; k++ {
		if k&(k-1) == 0 {
			wantLogs++
		}
	}
	if got := writer.writes.Load(); got != wantLogs {
		t.Fatalf("limit warnings logged = %d, want %d sampled warnings", got, wantLogs)
	}
}
