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
		t.Fatalf("sender channel capacity = %d, want %d", got, want)
	}
	if senderCapacity != 32 || senderCapacityLowMemory != 16 {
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
		packet, ok := <-sender.ch
		if !ok {
			t.Fatalf("queue closed at %d", i)
		}
		if packet != sent[i] {
			t.Fatalf("FIFO order changed at index %d", i)
		}
		packet.Drop()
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
