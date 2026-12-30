package tunnel

import (
	"context"
	"errors"
	"net"
	"net/netip"
	"sync"
	"sync/atomic"
	"time"

	N "github.com/Miku0139oao/aster-core/common/net"
	"github.com/Miku0139oao/aster-core/component/resolver"
	C "github.com/Miku0139oao/aster-core/constant"
	"github.com/Miku0139oao/aster-core/constant/features"
	"github.com/Miku0139oao/aster-core/log"
)

type packetSender struct {
	ctx    context.Context
	cancel context.CancelFunc
	ch     chan C.PacketAdapter

	// droppedFull counts packets of this flow dropped because the non-blocking
	// Send found ch full while Process was busy.
	droppedFull atomic.Uint64

	// destination NAT mapping
	// Origin state is owned by the single Process goroutine (and the dial
	// goroutine before Process starts). Reverse lookups share reverse state with
	// the receive goroutine under reverseMu.
	// The first destination is stored inline with nil maps. A second distinct
	// origin or reverse target promotes that side into a map; the two sides
	// promote independently so a reverse collision can keep reverse inline.
	hasSingle        bool
	singleOrigin     destinationKey
	singleTarget     *net.UDPAddr
	singleTargetAddr netip.AddrPort
	singleOriginAddr netip.AddrPort
	singleLastUsed   time.Time
	// Once promoted, originToTarget holds the origin mappings and lruHead/lruTail
	// link the same mappings in least-recently-used order (front is oldest) so
	// lookup hits, eviction and TTL pruning stay O(1) without scanning the map.
	originToTarget map[destinationKey]*udpOriginMapping
	lruHead        *udpOriginMapping
	lruTail        *udpOriginMapping
	lastPrune      time.Time

	// accountMu guards mappingCount, the number of destination mappings this
	// sender retains. The count is mirrored into udpDestinationMappingCount.
	accountMu    sync.Mutex
	mappingCount int64

	reverseMu      sync.RWMutex
	hasSingleRev   bool
	singleRevFrom  netip.AddrPort
	singleRevTo    netip.AddrPort
	targetToOrigin map[netip.AddrPort]netip.AddrPort

	nextDeadlineRefresh atomic.Int64
}

type destinationKey struct {
	host string
	ip   netip.Addr
	port uint16
}

type udpOriginMapping struct {
	key        destinationKey
	target     *net.UDPAddr
	targetAddr netip.AddrPort
	origin     netip.AddrPort
	lastUsed   time.Time
	prev, next *udpOriginMapping
}

func metadataDestinationKey(metadata *C.Metadata) destinationKey {
	if metadata.Host != "" {
		return destinationKey{host: metadata.Host, port: metadata.DstPort}
	}
	return destinationKey{ip: metadata.DstIP.Unmap(), port: metadata.DstPort}
}

// packetSenderCapacity returns the per-flow PacketSender queue limit.
func packetSenderCapacity() int {
	if features.WithLowMemory {
		return senderCapacityLowMemory
	}
	return senderCapacity
}

// newPacketSender return a chan based C.PacketSender
// It ensures that packets can be sent sequentially and without blocking
func newPacketSender() C.PacketSender {
	ctx, cancel := context.WithCancel(context.Background())
	return &packetSender{
		ctx:    ctx,
		cancel: cancel,
		ch:     make(chan C.PacketAdapter, packetSenderCapacity()),
	}
}

const (
	maxUDPDestinationMappings = 4096
	// udpDestinationMappingsPerNATEntry sizes the process-wide destination
	// mapping budget against the UDP NAT association cap.
	udpDestinationMappingsPerNATEntry = 8
	// udpDestinationMappingTTL bounds how long an idle destination mapping is
	// retained on a long-lived UDP association (for example a P2P or game
	// socket that talks to thousands of peers from one source port).
	udpDestinationMappingTTL           = 5 * time.Minute
	udpDestinationMappingPruneInterval = time.Minute
)

// udpDestinationMappingCount counts the destination mappings retained by all
// packetSenders. maxUDPDestinationMappings only bounds one association, so
// natTable.MaxEntries() associations could otherwise retain millions of
// mappings.
var udpDestinationMappingCount atomic.Int64

// udpDestinationMappingDrops counts datagrams rejected because the
// process-wide destination-mapping budget is exhausted. The warning is sampled
// on power-of-two counts, like the NAT admission path, so a client cannot turn
// the rejection path into a per-packet synchronous log write.
var udpDestinationMappingDrops atomic.Uint64

// maxGlobalUDPDestinationMappings bounds destination mappings retained across
// all associations. It is a multiple of the NAT table cap so a single
// association can still reach maxUDPDestinationMappings while the aggregate
// stays bounded. It is a variable so tests can lower it.
var maxGlobalUDPDestinationMappings = func() int64 {
	limit := natTable.MaxEntries() * udpDestinationMappingsPerNATEntry
	if limit < maxUDPDestinationMappings {
		return maxUDPDestinationMappings
	}
	return limit
}()

// reserveMapping claims one slot from the process-wide destination-mapping
// budget and records it on this sender.
func (s *packetSender) reserveMapping() bool {
	s.accountMu.Lock()
	defer s.accountMu.Unlock()
	limit := maxGlobalUDPDestinationMappings
	for {
		current := udpDestinationMappingCount.Load()
		if current >= limit {
			return false
		}
		if udpDestinationMappingCount.CompareAndSwap(current, current+1) {
			s.mappingCount++
			return true
		}
	}
}

// releaseMapping returns n destination mappings to the process-wide budget.
// Releases are clamped to what this sender still accounts for, so a Close that
// already released its mappings cannot drive the shared counter negative.
func (s *packetSender) releaseMapping(n int64) {
	if n <= 0 {
		return
	}
	s.accountMu.Lock()
	if n > s.mappingCount {
		n = s.mappingCount
	}
	s.mappingCount -= n
	if n > 0 {
		udpDestinationMappingCount.Add(-n)
	}
	s.accountMu.Unlock()
}

// releaseAllMappings returns every mapping this sender still accounts for.
// Close and Process both call it so mappings retained by a flow that is no
// longer running cannot starve the process-wide budget.
func (s *packetSender) releaseAllMappings() {
	s.accountMu.Lock()
	n := s.mappingCount
	s.mappingCount = 0
	if n > 0 {
		udpDestinationMappingCount.Add(-n)
	}
	s.accountMu.Unlock()
}

func (s *packetSender) addMapping(originMetadata *C.Metadata, metadata *C.Metadata) bool {
	return s.addMappingAt(originMetadata, metadata, time.Now())
}

func (s *packetSender) addMappingAt(originMetadata *C.Metadata, metadata *C.Metadata, now time.Time) bool {
	originKey := metadataDestinationKey(originMetadata)
	if s.hasOrigin(originKey) {
		return true
	}
	s.maybePruneOriginMappings(now)
	if !s.reserveMapping() {
		return false
	}
	if s.originCount() >= maxUDPDestinationMappings && !s.evictOldestOriginMapping() {
		s.releaseMapping(1)
		return false
	}
	originAddrPort := originMetadata.AddrPort()
	targetAddrPort := metadata.AddrPort()
	if !s.storeOrigin(originKey, originAddrPort, net.UDPAddrFromAddrPort(targetAddrPort), targetAddrPort, now) {
		s.releaseMapping(1)
		return false
	}

	s.reverseMu.Lock()
	s.storeReverseLocked(targetAddrPort, originAddrPort)
	s.reverseMu.Unlock()
	return true
}

// maybePruneOriginMappings expires idle destination mappings at most once per
// udpDestinationMappingPruneInterval. It runs from targetAddress as well as
// addMapping so idle entries are reclaimed even when an association keeps
// sending only to destinations that are already mapped.
func (s *packetSender) maybePruneOriginMappings(now time.Time) {
	if s.lastPrune.IsZero() {
		s.lastPrune = now
		return
	}
	if now.Sub(s.lastPrune) < udpDestinationMappingPruneInterval {
		return
	}
	s.pruneOriginMappings(now)
	s.lastPrune = now
}

func (s *packetSender) hasOrigin(key destinationKey) bool {
	if s.originToTarget != nil {
		return s.originToTarget[key] != nil
	}
	return s.hasSingle && s.singleOrigin == key
}

func (s *packetSender) originCount() int {
	if s.originToTarget != nil {
		return len(s.originToTarget)
	}
	if s.hasSingle {
		return 1
	}
	return 0
}

// storeOrigin returns false only when there is no room to accept the mapping.
// The caller has already reserved budget for the new mapping and enforced the
// per-association cap.
func (s *packetSender) storeOrigin(key destinationKey, origin netip.AddrPort, target *net.UDPAddr, targetAddr netip.AddrPort, now time.Time) bool {
	if s.originToTarget != nil {
		if len(s.originToTarget) >= maxUDPDestinationMappings {
			return false
		}
		mapping := &udpOriginMapping{key: key, target: target, targetAddr: targetAddr, origin: origin, lastUsed: now}
		s.originToTarget[key] = mapping
		s.appendOriginLRU(mapping)
		return true
	}
	if !s.hasSingle {
		s.hasSingle = true
		s.singleOrigin = key
		s.singleTarget = target
		s.singleTargetAddr = targetAddr
		s.singleOriginAddr = origin
		s.singleLastUsed = now
		return true
	}
	originToTarget := make(map[destinationKey]*udpOriginMapping, 2)
	first := &udpOriginMapping{key: s.singleOrigin, target: s.singleTarget, targetAddr: s.singleTargetAddr, origin: s.singleOriginAddr, lastUsed: s.singleLastUsed}
	originToTarget[s.singleOrigin] = first
	s.appendOriginLRU(first)
	mapping := &udpOriginMapping{key: key, target: target, targetAddr: targetAddr, origin: origin, lastUsed: now}
	originToTarget[key] = mapping
	s.appendOriginLRU(mapping)
	s.originToTarget = originToTarget
	s.clearSingleOrigin()
	return true
}

// clearSingleOrigin drops the inline first-destination mapping.
func (s *packetSender) clearSingleOrigin() {
	s.hasSingle = false
	s.singleOrigin = destinationKey{}
	s.singleTarget = nil
	s.singleTargetAddr = netip.AddrPort{}
	s.singleOriginAddr = netip.AddrPort{}
	s.singleLastUsed = time.Time{}
}

// appendOriginLRU marks m as the most recently used destination mapping.
func (s *packetSender) appendOriginLRU(m *udpOriginMapping) {
	m.prev = s.lruTail
	m.next = nil
	if s.lruTail != nil {
		s.lruTail.next = m
	} else {
		s.lruHead = m
	}
	s.lruTail = m
}

// unlinkOriginLRU removes m from the LRU list.
func (s *packetSender) unlinkOriginLRU(m *udpOriginMapping) {
	if m.prev != nil {
		m.prev.next = m.next
	} else {
		s.lruHead = m.next
	}
	if m.next != nil {
		m.next.prev = m.prev
	} else {
		s.lruTail = m.prev
	}
	m.prev = nil
	m.next = nil
}

// touchOriginLRU moves m to the most recently used end of the LRU list.
func (s *packetSender) touchOriginLRU(m *udpOriginMapping) {
	if m == s.lruTail {
		return
	}
	s.unlinkOriginLRU(m)
	s.appendOriginLRU(m)
}

// removeReverseLocked drops one reverse mapping without disturbing other
// origins that may share the same target endpoint.
func (s *packetSender) removeReverseLocked(target, origin netip.AddrPort) {
	if !target.IsValid() {
		return
	}
	if s.targetToOrigin != nil {
		if current := s.targetToOrigin[target]; origin.IsValid() && current == origin {
			delete(s.targetToOrigin, target)
		}
		if len(s.targetToOrigin) == 0 {
			s.targetToOrigin = nil
			s.hasSingleRev = false
			s.singleRevFrom = netip.AddrPort{}
			s.singleRevTo = netip.AddrPort{}
		}
		return
	}
	if s.hasSingleRev && s.singleRevFrom == target && (!origin.IsValid() || s.singleRevTo == origin) {
		s.hasSingleRev = false
		s.singleRevFrom = netip.AddrPort{}
		s.singleRevTo = netip.AddrPort{}
	}
}

// pruneOriginMappings expires destination mappings that have not carried
// traffic within udpDestinationMappingTTL. The LRU list keeps mappings ordered
// by last activity, so the scan stops at the first live mapping instead of
// walking the whole map.
func (s *packetSender) pruneOriginMappings(now time.Time) int {
	if s.originToTarget == nil {
		if s.hasSingle && !s.singleLastUsed.IsZero() && now.Sub(s.singleLastUsed) > udpDestinationMappingTTL {
			origin, targetAddr := s.singleOriginAddr, s.singleTargetAddr
			s.clearSingleOrigin()
			s.reverseMu.Lock()
			s.removeReverseLocked(targetAddr, origin)
			s.reverseMu.Unlock()
			s.releaseMapping(1)
			return 1
		}
		return 0
	}
	var stale []*udpOriginMapping
	for m := s.lruHead; m != nil; m = m.next {
		if now.Sub(m.lastUsed) <= udpDestinationMappingTTL {
			break
		}
		stale = append(stale, m)
	}
	if len(stale) == 0 {
		return 0
	}
	for _, m := range stale {
		delete(s.originToTarget, m.key)
		s.unlinkOriginLRU(m)
	}
	if len(s.originToTarget) == 0 {
		s.originToTarget = nil
		s.lruHead = nil
		s.lruTail = nil
	}
	s.reverseMu.Lock()
	for _, m := range stale {
		s.removeReverseLocked(m.targetAddr, m.origin)
	}
	s.reverseMu.Unlock()
	s.releaseMapping(int64(len(stale)))
	return len(stale)
}

// evictOldestOriginMapping frees one slot at the per-association cap by
// dropping the least recently used destination instead of refusing new ones.
func (s *packetSender) evictOldestOriginMapping() bool {
	if s.originToTarget == nil {
		if !s.hasSingle {
			return false
		}
		origin, targetAddr := s.singleOriginAddr, s.singleTargetAddr
		s.clearSingleOrigin()
		s.reverseMu.Lock()
		s.removeReverseLocked(targetAddr, origin)
		s.reverseMu.Unlock()
		s.releaseMapping(1)
		return true
	}
	oldest := s.lruHead
	if oldest == nil {
		return false
	}
	delete(s.originToTarget, oldest.key)
	s.unlinkOriginLRU(oldest)
	if len(s.originToTarget) == 0 {
		s.originToTarget = nil
		s.lruHead = nil
		s.lruTail = nil
	}
	s.reverseMu.Lock()
	s.removeReverseLocked(oldest.targetAddr, oldest.origin)
	s.reverseMu.Unlock()
	s.releaseMapping(1)
	return true
}

func (s *packetSender) storeReverseLocked(target, origin netip.AddrPort) {
	if !origin.IsValid() {
		return
	}
	if s.targetToOrigin != nil {
		if addr := s.targetToOrigin[target]; !addr.IsValid() {
			s.targetToOrigin[target] = origin
		}
		return
	}
	if s.hasSingleRev {
		if s.singleRevFrom == target {
			return // first-wins
		}
		targetToOrigin := make(map[netip.AddrPort]netip.AddrPort, 2)
		targetToOrigin[s.singleRevFrom] = s.singleRevTo
		targetToOrigin[target] = origin
		s.targetToOrigin = targetToOrigin
		s.hasSingleRev = false
		s.singleRevFrom = netip.AddrPort{}
		s.singleRevTo = netip.AddrPort{}
		return
	}
	s.hasSingleRev = true
	s.singleRevFrom = target
	s.singleRevTo = origin
}

func (s *packetSender) AddMapping(originMetadata *C.Metadata, metadata *C.Metadata) {
	s.addMapping(originMetadata, metadata)
}

func (s *packetSender) RestoreReadFrom(addr netip.AddrPort) netip.AddrPort {
	addr = netip.AddrPortFrom(addr.Addr().Unmap(), addr.Port())
	s.reverseMu.RLock()
	var originAddr netip.AddrPort
	if s.targetToOrigin != nil {
		originAddr = s.targetToOrigin[addr]
	} else if s.hasSingleRev && s.singleRevFrom == addr {
		originAddr = s.singleRevTo
	}
	s.reverseMu.RUnlock()
	if originAddr.IsValid() {
		return originAddr
	}
	return addr
}

const udpDeadlineRefreshInterval = time.Second

var udpDeadlineEpoch = time.Now()

func (s *packetSender) RefreshReadDeadline(pc C.PacketConn) {
	s.refreshReadDeadlineAt(pc, time.Now())
}

func (s *packetSender) refreshReadDeadlineAt(pc C.PacketConn, now time.Time) {
	elapsed := now.Sub(udpDeadlineEpoch).Nanoseconds()
	nextRefresh := s.nextDeadlineRefresh.Load()
	if elapsed < nextRefresh || !s.nextDeadlineRefresh.CompareAndSwap(nextRefresh, elapsed+udpDeadlineRefreshInterval.Nanoseconds()) {
		return
	}
	// The extra refresh interval ensures an active association never expires
	// before udpTimeout even when its last packet arrives just after a refresh.
	_ = pc.SetReadDeadline(now.Add(udpTimeout + udpDeadlineRefreshInterval))
}

func (s *packetSender) targetAddress(metadata *C.Metadata) *net.UDPAddr {
	return s.targetAddressAt(metadata, time.Now())
}

func (s *packetSender) targetAddressAt(metadata *C.Metadata, now time.Time) *net.UDPAddr {
	key := metadataDestinationKey(metadata)
	if s.originToTarget != nil {
		if mapping := s.originToTarget[key]; mapping != nil {
			mapping.lastUsed = now
			s.touchOriginLRU(mapping)
			// Refresh the hit before pruning so it cannot expire itself, and
			// reclaim idle destinations on a schedule even when no new
			// destination is ever added.
			s.maybePruneOriginMappings(now)
			return mapping.target
		}
		return nil
	}
	if s.hasSingle && s.singleOrigin == key {
		s.singleLastUsed = now
		s.maybePruneOriginMappings(now)
		return s.singleTarget
	}
	return nil
}

func (s *packetSender) processPacket(pc C.PacketConn, packet C.PacketAdapter) {
	defer packet.Drop()
	metadata := packet.Metadata()

	// One clock reading serves both the mapping and the read deadline. Reading
	// the clock is a system call on routers without a vDSO clock.
	now := time.Now()
	addr := s.targetAddressAt(metadata, now)

	if addr == nil {
		originMetadata := metadata  // save origin metadata
		metadata = metadata.Clone() // don't modify PacketAdapter's metadata

		if err := preHandleMetadata(metadata); err != nil {
			log.Warnln("[UDP] Destination metadata became invalid: %s", err)
			return
		}
		metadata = metadata.Pure()
		if metadata.Host != "" {
			// TODO: ResolveUDP may take a long time to block the Process loop
			//       but we want keep sequence sending so can't open a new goroutine
			// Bound the lookup so a stuck DNS server cannot freeze this UDP
			// association's upload loop indefinitely; ResolveUDP still runs
			// inline to preserve per-destination packet ordering.
			resolveCtx, resolveCancel := context.WithTimeout(s.ctx, resolver.DefaultDNSTimeout)
			err := pc.ResolveUDP(resolveCtx, metadata)
			resolveCancel()
			if err != nil {
				log.Warnln("[UDP] Resolve Ip error: %s", err)
				return
			}
			// The lookup may have taken seconds. Keeping the old reading would
			// shorten the read deadline by that time.
			now = time.Now()
		}

		if !metadata.DstIP.IsValid() {
			log.Warnln("[UDP] Destination ip not valid: %#v", metadata)
			return
		}
		if !s.addMappingAt(originMetadata, metadata, now) {
			drops := udpDestinationMappingDrops.Add(1)
			if drops&(drops-1) == 0 {
				log.Warnln("[UDP] Destination mapping limit reached; dropped %d packets (per-flow %d, total %d)", drops, maxUDPDestinationMappings, maxGlobalUDPDestinationMappings)
			}
			return
		}
		addr = metadata.UDPAddr()
	}
	if handleUDPToRemote(packet, pc, addr) == nil {
		s.refreshReadDeadlineAt(pc, now)
	}
}

func (s *packetSender) Process(pc C.PacketConn, proxy C.WriteBackProxy) {
	defer s.dropAll()
	defer s.releaseAllMappings()
	for {
		select {
		case <-s.ctx.Done():
			return // sender closed
		case packet := <-s.ch:
			if proxy != nil {
				proxy.UpdateWriteBack(packet.WriteBackTarget())
			}
			s.processPacket(pc, packet)
		}
	}
}

// dropAll drops the packets still queued. It may run concurrently with itself
// and with Process; each packet is received, and so released, only once.
func (s *packetSender) dropAll() {
	for {
		select {
		case packet := <-s.ch:
			packet.Drop()
		default:
			return
		}
	}
}

func (s *packetSender) Send(packet C.PacketAdapter) {
	select {
	case <-s.ctx.Done():
		packet.Drop() // sender closed before Send()
		return
	default:
	}

	select {
	case s.ch <- packet:
		// The packet belongs to the queue now and may already be recycled. When
		// Close ran between the check above and the push, its dropAll may have
		// missed this packet, so drain again.
		select {
		case <-s.ctx.Done():
			s.dropAll()
		default:
		}
	case <-s.ctx.Done():
		packet.Drop() // sender closed
	default:
		packet.Drop() // chan is full
		s.droppedFull.Add(1)
		recordUDPDrop(&udpFlowQueueDrops, "flow queue limit reached")
	}
}

func (s *packetSender) Close() {
	s.cancel()
	s.dropAll()
	s.releaseAllMappings()
}

func (s *packetSender) DoSniff(metadata *C.Metadata) error { return nil }

func handleUDPToRemote(packet C.UDPPacket, pc C.PacketConn, addr *net.UDPAddr) error {
	if addr == nil {
		return errors.New("udp addr invalid")
	}

	if _, err := pc.WriteTo(packet.Data(), addr); err != nil {
		return err
	}
	return nil
}

type udpWriteAddrCache struct {
	addr     *net.UDPAddr
	addrPort netip.AddrPort
}

// resolve returns a *net.UDPAddr for WriteBack. Destination NAT that leaves the
// WaitReadFrom endpoint unchanged reuses that address, so the per-packet
// UDPAddr+IP allocation from net.UDPAddrFromAddrPort is skipped in the common
// identity path. A mapped endpoint is cached for the association.
func (c *udpWriteAddrCache) resolve(from *net.UDPAddr, restored netip.AddrPort) *net.UDPAddr {
	if from != nil && from.AddrPort() == restored {
		if ip, ok := netip.AddrFromSlice(from.IP); ok && !ip.Is4In6() {
			return from
		}
	}
	if c.addr != nil && c.addrPort == restored {
		return c.addr
	}
	c.addr = net.UDPAddrFromAddrPort(restored)
	c.addrPort = restored
	return c.addr
}

func handleUDPToLocal(writeBack C.WriteBack, pc C.PacketConn, sender C.PacketSender, key C.UDPNatKey, oAddrPort netip.AddrPort) {
	defer func() {
		sender.Close()
		_ = pc.Close()
		closeAllLocalCoon(key)
		natTable.Delete(key)
	}()

	var (
		writeCache   udpWriteAddrCache
		fallbackAddr *net.UDPAddr
	)

	for {
		sender.RefreshReadDeadline(pc)
		data, put, from, err := pc.WaitReadFrom()
		if err != nil {
			return
		}

		fromUDPAddr, isUDPAddr := from.(*net.UDPAddr)
		if !isUDPAddr {
			if fallbackAddr == nil {
				fallbackAddr = net.UDPAddrFromAddrPort(oAddrPort) // oAddrPort was Unmapped
			}
			fromUDPAddr = fallbackAddr
			log.Warnln("server return a [%T](%s) which isn't a *net.UDPAddr, force replace to (%s), this may be caused by a wrongly implemented server", from, from, oAddrPort)
		} else if fromUDPAddr == nil {
			if fallbackAddr == nil {
				fallbackAddr = net.UDPAddrFromAddrPort(oAddrPort) // oAddrPort was Unmapped
			}
			fromUDPAddr = fallbackAddr
			log.Warnln("server return a nil *net.UDPAddr, force replace to (%s), this may be caused by a wrongly implemented server", oAddrPort)
		}

		fromAddrPort := fromUDPAddr.AddrPort()

		// restore DestinationNAT, including the original port when aliases share
		// one resolved IP but target different services.
		restored := sender.RestoreReadFrom(fromAddrPort)

		_, err = writeBack.WriteBack(data, writeCache.resolve(fromUDPAddr, restored))
		if put != nil {
			put()
		}
		if err != nil {
			return
		}
	}
}

func closeAllLocalCoon(flow C.UDPNatKey) {
	natTable.RangeForLocalConn(flow, func(key netip.AddrPort, value *net.UDPConn) bool {
		conn := value

		conn.Close()
		log.Debugln("Closing TProxy local conn... flow=%s rAddr=%s", flow.String(), key)
		return true
	})
}

func handleSocket(inbound, outbound net.Conn) {
	N.Relay(inbound, outbound)
}
