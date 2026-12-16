package kerneldirect

import (
	"io"
	"net/netip"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Miku0139oao/aster-core/component/resolver"

	"go4.org/netipx"
)

const (
	minimumTTL        = time.Second
	maximumTTL        = time.Hour
	DefaultMaxEntries = uint32(4096)
	MaximumMaxEntries = uint32(65536)
	// defaultMaxHostsPerAddress bounds per-address host concentration so
	// eviction, decision aggregation, and expiry work stay O(1) in the worst
	// case instead of scanning an unbounded shared-address host map under c.mu.
	defaultMaxHostsPerAddress = 256
)

// DNSAnswer is a real address returned by Aster's DNS service.
type DNSAnswer struct {
	Addr netip.Addr
	TTL  time.Duration
}

// Classifier returns true only when the destination can safely bypass Aster.
type Classifier func(host string, addr netip.Addr) bool

// Sink replaces the dynamic kernel DIRECT and PROXY decision sets. It must
// return and must not synchronously call ObserveDNS, ObserveFlow, or Flush;
// publication is deliberately serialized and those mutating calls wait for the
// current generation to finish. Read-only Statuses and asynchronous mutation
// are safe.
type Sink func(DecisionSets)

type record struct {
	direct  bool
	expires time.Time
}

type addressRecords struct {
	// hasPrimary is the occupancy flag for host/rec. ObserveDNS rejects empty
	// names, but fixtures and overflow promotion must not treat host=="" as
	// absent — an explicit flag keeps the invariant independent of that filter.
	hasPrimary bool
	host       string
	rec        record
	extra      map[string]record // nil unless a second host is stored
	addr       netip.Addr
	older      *addressRecords // toward lruCold
	newer      *addressRecords // toward lruHot
}

// expiryEntry schedules one host record's deadline. Entries are invalidated
// lazily: a refreshed record keeps an older entry in the heap, and the expiry
// path discards any entry whose deadline no longer matches the live record.
type expiryEntry struct {
	addr    netip.Addr
	host    string
	expires time.Time
}

type expiryHeap []expiryEntry

func (h *expiryHeap) push(entry expiryEntry) {
	*h = append(*h, entry)
	i := len(*h) - 1
	for i > 0 {
		parent := (i - 1) / 2
		if !(*h)[i].expires.Before((*h)[parent].expires) {
			break
		}
		(*h)[i], (*h)[parent] = (*h)[parent], (*h)[i]
		i = parent
	}
}

func (h *expiryHeap) pop() expiryEntry {
	old := *h
	top := old[0]
	last := len(old) - 1
	old[0] = old[last]
	old[last] = expiryEntry{}
	old = old[:last]
	*h = old
	if last == 0 {
		return top
	}
	i := 0
	for {
		left := i*2 + 1
		if left >= len(old) {
			break
		}
		smallest := left
		if right := left + 1; right < len(old) && old[right].expires.Before(old[left].expires) {
			smallest = right
		}
		if !old[smallest].expires.Before(old[i].expires) {
			break
		}
		old[i], old[smallest] = old[smallest], old[i]
		i = smallest
	}
	return top
}

func expiryHeapify(entries []expiryEntry) expiryHeap {
	h := expiryHeap(entries)
	for i := len(h)/2 - 1; i >= 0; i-- {
		for j := i; ; {
			left := j*2 + 1
			if left >= len(h) {
				break
			}
			smallest := left
			if right := left + 1; right < len(h) && h[right].expires.Before(h[left].expires) {
				smallest = right
			}
			if !h[smallest].expires.Before(h[j].expires) {
				break
			}
			h[j], h[smallest] = h[smallest], h[j]
			j = smallest
		}
	}
	return h
}

func (a *addressRecords) lookup(host string) (record, bool) {
	if a.hasPrimary && a.host == host {
		return a.rec, true
	}
	if a.extra == nil {
		return record{}, false
	}
	rec, ok := a.extra[host]
	return rec, ok
}

func (a *addressRecords) upsert(host string, rec record) (prev record, existed bool) {
	if a.hasPrimary && a.host == host {
		prev = a.rec
		a.rec = rec
		return prev, true
	}
	if a.extra != nil {
		if prev, existed = a.extra[host]; existed {
			a.extra[host] = rec
			return prev, true
		}
	}
	if !a.hasPrimary {
		a.host = host
		a.rec = rec
		a.hasPrimary = true
		return record{}, false
	}
	if a.extra == nil {
		a.extra = make(map[string]record)
	}
	a.extra[host] = rec
	return record{}, false
}

func (a *addressRecords) setExisting(host string, rec record) {
	if a.hasPrimary && a.host == host {
		a.rec = rec
		return
	}
	a.extra[host] = rec
}

func (a *addressRecords) remove(host string) bool {
	if a.hasPrimary && a.host == host {
		a.clearPrimary()
		a.promoteFromExtra()
		return true
	}
	if a.extra == nil {
		return false
	}
	if _, ok := a.extra[host]; !ok {
		return false
	}
	delete(a.extra, host)
	if len(a.extra) == 0 {
		a.extra = nil
	}
	return true
}

func (a *addressRecords) clearPrimary() {
	a.hasPrimary = false
	a.host = ""
	a.rec = record{}
}

func (a *addressRecords) promoteFromExtra() {
	if a.hasPrimary {
		return
	}
	for host, rec := range a.extra {
		a.host = host
		a.rec = rec
		a.hasPrimary = true
		delete(a.extra, host)
		break
	}
	if len(a.extra) == 0 {
		a.extra = nil
	}
}

func (a *addressRecords) lenHosts() int {
	n := len(a.extra)
	if a.hasPrimary {
		n++
	}
	return n
}

func (a *addressRecords) empty() bool {
	return !a.hasPrimary && len(a.extra) == 0
}

func (a *addressRecords) forEach(fn func(host string, rec record) bool) {
	if a.hasPrimary {
		if !fn(a.host, a.rec) {
			return
		}
	}
	for host, rec := range a.extra {
		if !fn(host, rec) {
			return
		}
	}
}

func (a *addressRecords) proxyOrDirect() (proxy, direct bool) {
	a.forEach(func(_ string, rec record) bool {
		if rec.direct {
			direct = true
			return true
		}
		proxy = true
		return false
	})
	return proxy, direct
}

type ControllerOptions struct {
	MaxEntries uint32
	// ConcurrentClassifier declares that Classifier is safe to invoke from
	// multiple observe goroutines at once (for example the production tunnel
	// classifier reads only the immutable routing-state snapshot). When false
	// the default remains serialized for compatibility with stateful fakes.
	// Close still waits for every in-flight classifier call before returning.
	ConcurrentClassifier bool
}

type ControllerStatus struct {
	MaxEntries       uint32 `json:"max_entries"`
	MaxRecords       uint32 `json:"max_records"`
	LearnedAddresses int    `json:"learned_addresses"`
	DirectAddresses  int    `json:"direct_addresses"`
	ProxyAddresses   int    `json:"proxy_addresses"`
	LearnedDomains   int    `json:"learned_domains"`
	Evictions        uint64 `json:"evictions"`
}

type controller struct {
	mu                   sync.Mutex
	classifierMu         sync.Mutex
	classifierCond       *sync.Cond
	concurrentClassifier bool
	activeClassifiers    int
	classifier           Classifier
	sink                 Sink
	records              map[netip.Addr]*addressRecords
	maxEntries           uint32
	maxRecords           uint64
	maxHostsPerAddress   int
	recordsLen           uint64
	lruHot               *addressRecords
	lruCold              *addressRecords
	evictions            uint64
	directAddresses      int
	proxyAddresses       int
	// lastDirect/lastProxy hold the built set state (advanced by publishLoop
	// under mu). pendingDeltas/pendingReset describe changes not yet folded
	// into them.
	lastDirect      *netipx.IPSet
	lastProxy       *netipx.IPSet
	publishedDirect *netipx.IPSet
	publishedProxy  *netipx.IPSet
	pendingDeltas   []addressDecisionChange
	pendingReset    bool
	nextExpiry      time.Time
	expiry          expiryHeap
	generation      uint64
	applied         uint64
	flushSeq        uint64
	applyWaiters    map[uint64]chan struct{}
	closed          bool
	stop            chan struct{}
	done            chan struct{}
	publishReqs     chan publishRequest
	closeOnce       sync.Once
}

var activeControllers atomic.Int64

var registry = struct {
	sync.RWMutex
	controllers map[*controller]struct{}
}{controllers: make(map[*controller]struct{})}

// liveControllers is a copy-on-write snapshot so ObserveDNS/ObserveFlow/Flush
// do not allocate or take registry.RLock on the per-flow refresh path.
var liveControllers atomic.Pointer[[]*controller]

func liveControllerList() []*controller {
	list := liveControllers.Load()
	if list == nil {
		return nil
	}
	return *list
}

func publishLiveControllersLocked() {
	list := make([]*controller, 0, len(registry.controllers))
	for c := range registry.controllers {
		list = append(list, c)
	}
	liveControllers.Store(&list)
}

// Register installs one kernel DIRECT consumer. The returned closer unregisters
// it and stops its expiry worker.
func Register(classifier Classifier, sink Sink, options ...ControllerOptions) io.Closer {
	maxEntries := DefaultMaxEntries
	concurrentClassifier := false
	if len(options) > 0 {
		if options[0].MaxEntries != 0 {
			maxEntries = options[0].MaxEntries
		}
		concurrentClassifier = options[0].ConcurrentClassifier
	}
	if maxEntries > MaximumMaxEntries {
		maxEntries = MaximumMaxEntries
	}
	c := &controller{
		classifier:           classifier,
		sink:                 sink,
		records:              make(map[netip.Addr]*addressRecords),
		maxEntries:           maxEntries,
		maxRecords:           uint64(maxEntries) * 4,
		maxHostsPerAddress:   defaultMaxHostsPerAddress,
		concurrentClassifier: concurrentClassifier,
		publishReqs:          make(chan publishRequest),
		stop:                 make(chan struct{}),
		done:                 make(chan struct{}),
	}
	c.classifierCond = sync.NewCond(&c.mu)
	registry.Lock()
	registry.controllers[c] = struct{}{}
	publishLiveControllersLocked()
	registry.Unlock()
	activeControllers.Add(1)
	go c.expireLoop()
	go c.publishLoop()
	return c
}

// HasConsumers reports whether DNS observation work can affect an active
// controller. A false-negative during concurrent registration is fail-closed:
// that single response simply remains in userspace.
func HasConsumers() bool {
	return activeControllers.Load() > 0
}

// Statuses returns a control-plane snapshot of all active consumers.
// It holds each controller's mutex and scans its records, so it is not cheap.
func Statuses() []ControllerStatus {
	controllers := liveControllerList()
	statuses := make([]ControllerStatus, 0, len(controllers))
	for _, c := range controllers {
		if s := c.status(); s.MaxEntries != 0 {
			statuses = append(statuses, s)
		}
	}
	return statuses
}

// ObserveFlow records one live DIRECT/PROXY destination, including dests that
// never went through Aster DNS (pure-IP reconnects, lobby-issued battle IPs).
func ObserveFlow(host string, addr netip.Addr, ttl time.Duration) {
	if !HasConsumers() {
		return
	}
	addr = addr.Unmap()
	if isUnsafeAddress(addr) {
		return
	}
	if ttl <= 0 {
		ttl = 10 * time.Minute
	}
	if host == "" {
		host = addr.String()
	}
	ObserveDNS(host, []DNSAnswer{{Addr: addr, TTL: ttl}})
}

// ObserveDNS sends one DNS response to all active kernel DIRECT consumers.
func ObserveDNS(host string, answers []DNSAnswer) {
	if !HasConsumers() {
		return
	}
	host = strings.TrimSuffix(strings.ToLower(host), ".")
	if host == "" || len(answers) == 0 {
		return
	}
	for _, c := range liveControllerList() {
		c.observe(host, answers)
	}
}

// Flush removes all learned addresses. It is called whenever routing state may
// have changed, so stale DIRECT decisions can never survive a reload.
func Flush() {
	for _, c := range liveControllerList() {
		c.flush()
	}
}

func (c *controller) observe(host string, answers []DNSAnswer) {
	// Unexpired (host, addr) hits reuse the cached DIRECT/PROXY bit, touch LRU,
	// and extend TTL. Routing changes must Flush; reclassifying here would take
	// classifierMu and waitApplied on every live flow refresh.
	if c.tryRefreshExisting(host, answers) {
		return
	}
	// Classifier used to run under c.mu. Preserve its quiescent-on-Close
	// contract without holding the state mutex across a potentially expensive
	// routing callback. The production classifier is read-only over an
	// immutable routing snapshot, so it may run concurrently; other callers keep
	// the serialized default unless they opt into ConcurrentClassifier.
	if !c.beginClassify() {
		return
	}
	observedAt := time.Now()
	flushSeq := atomic.LoadUint64(&c.flushSeq)
	type classified struct {
		addr    netip.Addr
		expires time.Time
		direct  bool
	}
	var inlineItems [4]classified
	items := inlineItems[:0]
	if len(answers) > len(inlineItems) {
		items = make([]classified, 0, len(answers))
	}
	for _, answer := range answers {
		addr := answer.Addr.Unmap()
		if isUnsafeAddress(addr) {
			continue
		}
		ttl := answer.TTL
		if ttl < minimumTTL {
			ttl = minimumTTL
		} else if ttl > maximumTTL {
			ttl = maximumTTL
		}
		direct := false
		if c.classifier != nil {
			direct = c.classifier(host, addr)
		}
		items = append(items, classified{addr: addr, expires: observedAt.Add(ttl), direct: direct})
	}

	if c.concurrentClassifier {
		c.mu.Lock()
		c.activeClassifiers--
		if c.activeClassifiers == 0 {
			c.classifierCond.Broadcast()
		}
	} else {
		c.classifierMu.Unlock()
		c.mu.Lock()
	}
	if c.closed || atomic.LoadUint64(&c.flushSeq) != flushSeq {
		c.mu.Unlock()
		return
	}
	now := time.Now()
	dirty := c.removeExpiredLocked(now)
	for _, item := range items {
		if !item.expires.After(now) {
			continue
		}
		address := c.records[item.addr]
		hostExists := false
		if address != nil {
			_, hostExists = address.lookup(host)
		}
		if !hostExists && address != nil && address.lenHosts() >= c.maxHostsPerAddress {
			// Keep per-address work bounded even when many hostnames share a
			// CDN/anycast/NAT address. This applies before the global record
			// budget so stock addressRecords never grow unbounded maps.
			beforeProxy, beforeDirect := addressDecision(address)
			if !c.makeHostRoomLocked(address, item.direct, item.expires) {
				continue
			}
			afterProxy, afterDirect := addressDecision(address)
			if c.recordDecisionChangeLocked(item.addr, beforeProxy, beforeDirect, afterProxy, afterDirect) {
				dirty = true
			}
		}
		if !hostExists && c.recordsLen >= c.maxRecords {
			if address != nil {
				if item.direct {
					// Keep the existing decision rather than dropping a prior
					// PROXY observation to make room for another DIRECT host.
					continue
				}
				// A new PROXY host must be recorded, but still-valid PROXY
				// observations stay. Drop DIRECT hosts on this address first.
				beforeProxy, beforeDirect := addressDecision(address)
				before := c.recordsLen
				c.dropDirectHostsLocked(address)
				if address.empty() {
					c.unlinkLRULocked(address)
					delete(c.records, item.addr)
					address = nil
				}
				if c.recordsLen != before {
					afterProxy, afterDirect := addressDecision(address)
					if c.recordDecisionChangeLocked(item.addr, beforeProxy, beforeDirect, afterProxy, afterDirect) {
						dirty = true
					}
				}
				if address != nil && c.recordsLen >= c.maxRecords {
					beforeProxy, beforeDirect := addressDecision(address)
					if !c.dropOldestHostLocked(address, item.expires) {
						continue
					}
					afterProxy, afterDirect := addressDecision(address)
					if c.recordDecisionChangeLocked(item.addr, beforeProxy, beforeDirect, afterProxy, afterDirect) {
						dirty = true
					}
				}
			}
			if address == nil && c.recordsLen >= c.maxRecords {
				if !c.evictOldestLocked() {
					c.healRecordsLenLocked()
					if c.recordsLen >= c.maxRecords {
						continue
					}
				} else {
					dirty = true
				}
			}
		}
		if address == nil {
			if uint32(len(c.records)) >= c.maxEntries {
				if !c.evictOldestLocked() {
					continue
				}
				dirty = true
			}
			if uint32(len(c.records)) >= c.maxEntries {
				continue
			}
			address = &addressRecords{addr: item.addr}
			c.records[item.addr] = address
		}
		beforeProxy, beforeDirect := addressDecision(address)
		c.touchLocked(address)
		prev, exists := address.upsert(host, record{direct: item.direct, expires: item.expires})
		if !exists {
			c.recordsLen++
		}
		afterProxy, afterDirect := addressDecision(address)
		if c.recordDecisionChangeLocked(item.addr, beforeProxy, beforeDirect, afterProxy, afterDirect) {
			dirty = true
		}
		if !exists || !prev.expires.Equal(item.expires) {
			c.scheduleExpiryLocked(item.addr, host, item.expires)
		}
	}
	c.advanceExpiryLocked()
	c.compactExpiryIfNeededLocked()
	generation := c.generation
	if dirty {
		// Set construction, sorting, and equality checks are deferred to
		// publishLoop outside c.mu; the forced generation invalidates stale
		// builds and wakes waiters once the published state catches up.
		c.generation++
		generation = c.generation
	}
	c.mu.Unlock()
	c.commitPublish(generation, dirty)
}

// beginClassify fences Close against new classifier invocations. In the
// default serialized mode it holds classifierMu across classification; in
// ConcurrentClassifier mode it counts active callback invocations so Close can
// wait for all of them without serializing callers.
func (c *controller) beginClassify() bool {
	if c.concurrentClassifier {
		c.mu.Lock()
		defer c.mu.Unlock()
		if c.closed {
			return false
		}
		c.activeClassifiers++
		return true
	}
	c.classifierMu.Lock()
	c.mu.Lock()
	closed := c.closed
	c.mu.Unlock()
	if closed {
		c.classifierMu.Unlock()
		return false
	}
	return true
}

func (c *controller) tryRefreshExisting(host string, answers []DNSAnswer) bool {
	c.mu.Lock()
	handled, wait := c.refreshExistingLocked(host, answers, time.Now())
	c.mu.Unlock()
	if handled && wait != nil {
		c.waitStop(wait)
	}
	return handled
}

func (c *controller) refreshExistingLocked(host string, answers []DNSAnswer, now time.Time) (handled bool, wait <-chan struct{}) {
	if c.closed {
		return true, nil
	}
	if c.nextExpiry.IsZero() || !now.Before(c.nextExpiry) {
		return false, nil
	}
	safe := 0
	for _, answer := range answers {
		addr := answer.Addr.Unmap()
		if isUnsafeAddress(addr) {
			continue
		}
		address := c.records[addr]
		if address == nil {
			return false, nil
		}
		prev, exists := address.lookup(host)
		if !exists || !prev.expires.After(now) {
			return false, nil
		}
		safe++
	}
	if safe == 0 {
		return false, nil
	}
	for _, answer := range answers {
		addr := answer.Addr.Unmap()
		if isUnsafeAddress(addr) {
			continue
		}
		ttl := answer.TTL
		if ttl < minimumTTL {
			ttl = minimumTTL
		} else if ttl > maximumTTL {
			ttl = maximumTTL
		}
		expires := now.Add(ttl)
		address := c.records[addr]
		prev, _ := address.lookup(host)
		address.setExisting(host, record{direct: prev.direct, expires: expires})
		c.touchLocked(address)
		c.scheduleExpiryLocked(addr, host, expires)
	}
	c.advanceExpiryLocked()
	c.compactExpiryIfNeededLocked()
	generation := c.generation
	if generation <= atomic.LoadUint64(&c.applied) {
		return true, nil
	}
	done := c.applyWaiters[generation]
	if done == nil {
		if c.applyWaiters == nil {
			c.applyWaiters = make(map[uint64]chan struct{})
		}
		done = make(chan struct{})
		c.applyWaiters[generation] = done
	}
	return true, done
}

var (
	// Keep these aligned with the TC classifier's fail-closed skips so the
	// nftables learned exclude cannot hijack fake-IP, CGNAT, or this-network.
	ipv4ThisNetwork     = netip.MustParsePrefix("0.0.0.0/8")
	ipv4SharedNet       = netip.MustParsePrefix("100.64.0.0/10")
	ipv4BenchmarkingNet = netip.MustParsePrefix("198.18.0.0/15")
)

func isUnsafeAddress(addr netip.Addr) bool {
	if !addr.IsValid() || resolver.IsFakeIP(addr) {
		return true
	}
	if !addr.IsGlobalUnicast() || addr.IsPrivate() || addr.IsLoopback() || addr.IsLinkLocalUnicast() {
		return true
	}
	return addr.Is4() && (ipv4ThisNetwork.Contains(addr) || ipv4SharedNet.Contains(addr) || ipv4BenchmarkingNet.Contains(addr))
}

func (c *controller) expireLoop() {
	ticker := time.NewTicker(time.Second)
	defer func() {
		ticker.Stop()
		close(c.done)
	}()
	for {
		select {
		case now := <-ticker.C:
			c.mu.Lock()
			if c.closed {
				c.mu.Unlock()
				return
			}
			changed := c.removeExpiredLocked(now)
			generation := c.generation
			if changed {
				// Set construction moves to publishLoop outside c.mu.
				c.generation++
				generation = c.generation
			}
			c.mu.Unlock()
			if changed {
				c.publish(generation)
			}
		case <-c.stop:
			return
		}
	}
}

// scheduleExpiryLocked adds a deadline for one host record. Refreshed records
// leave their previous heap entry behind; it is discarded lazily when its
// deadline arrives or when the top of the heap no longer matches the record.
func (c *controller) scheduleExpiryLocked(addr netip.Addr, host string, expires time.Time) {
	c.expiry.push(expiryEntry{addr: addr, host: host, expires: expires})
	if c.nextExpiry.IsZero() || expires.Before(c.nextExpiry) {
		c.nextExpiry = expires
	}
}

// advanceExpiryLocked drops stale heap tops (records refreshed or removed
// since their entry was scheduled) and refreshes nextExpiry from the live
// minimum. It is O(stale entries popped), not a full record scan.
func (c *controller) advanceExpiryLocked() {
	for len(c.expiry) > 0 {
		top := c.expiry[0]
		address := c.records[top.addr]
		if address != nil {
			if rec, exists := address.lookup(top.host); exists && rec.expires.Equal(top.expires) {
				break
			}
		}
		c.expiry.pop()
	}
	if len(c.expiry) == 0 {
		c.nextExpiry = time.Time{}
	} else {
		c.nextExpiry = c.expiry[0].expires
	}
}

// compactExpiryIfNeededLocked bounds the heap: heavy TTL refreshes leave stale
// entries until their old deadline, so rebuild once they outnumber live
// records two-to-one. Amortized O(1) per scheduled entry.
func (c *controller) compactExpiryIfNeededLocked() {
	if len(c.expiry) <= 2*int(c.recordsLen)+64 {
		return
	}
	entries := make([]expiryEntry, 0, int(c.recordsLen))
	for addr, address := range c.records {
		address.forEach(func(host string, rec record) bool {
			entries = append(entries, expiryEntry{addr: addr, host: host, expires: rec.expires})
			return true
		})
	}
	c.expiry = expiryHeapify(entries)
	if len(c.expiry) == 0 {
		c.nextExpiry = time.Time{}
	} else {
		c.nextExpiry = c.expiry[0].expires
	}
}

// removeExpiredLocked reports whether the DIRECT/PROXY address decisions
// changed, not merely whether a host record disappeared: host-only changes
// cannot alter the published sets.
func (c *controller) removeExpiredLocked(now time.Time) bool {
	if len(c.records) == 0 {
		c.nextExpiry = time.Time{}
		c.expiry = c.expiry[:0]
		return false
	}
	if c.nextExpiry.IsZero() {
		// nextExpiry is only zero here when records exist but a test (or direct
		// fixture mutation) forced an immediate scan. Rebuild the heap from the
		// surviving records so the deadline index heals.
		return c.scanExpiredLocked(now)
	}
	if now.Before(c.nextExpiry) {
		return false
	}

	dirty := false
	for len(c.expiry) > 0 && !c.expiry[0].expires.After(now) {
		entry := c.expiry.pop()
		address := c.records[entry.addr]
		if address == nil {
			continue
		}
		rec, exists := address.lookup(entry.host)
		if !exists || !rec.expires.Equal(entry.expires) {
			continue // refreshed since this entry was scheduled
		}
		beforeProxy, beforeDirect := addressDecision(address)
		if !address.remove(entry.host) {
			continue
		}
		c.decRecordsLenLocked(1)
		if address.empty() {
			c.unlinkLRULocked(address)
			delete(c.records, entry.addr)
		}
		afterProxy, afterDirect := addressDecision(address)
		if c.recordDecisionChangeLocked(entry.addr, beforeProxy, beforeDirect, afterProxy, afterDirect) {
			dirty = true
		}
	}
	c.advanceExpiryLocked()
	c.compactExpiryIfNeededLocked()
	return dirty
}

// scanExpiredLocked is the full rescan fallback used when a fixture backdates
// record deadlines and clears nextExpiry to force expiry. It also rebuilds the
// deadline heap from the surviving records.
func (c *controller) scanExpiredLocked(now time.Time) bool {
	dirty := false
	entries := make([]expiryEntry, 0, len(c.records))
	for addr, address := range c.records {
		beforeProxy, beforeDirect := addressDecision(address)
		changed := false
		if address.extra != nil {
			for host, item := range address.extra {
				if !item.expires.After(now) {
					delete(address.extra, host)
					c.decRecordsLenLocked(1)
					changed = true
				}
			}
			if len(address.extra) == 0 {
				address.extra = nil
			}
		}
		if address.hasPrimary && !address.rec.expires.After(now) {
			address.clearPrimary()
			address.promoteFromExtra()
			c.decRecordsLenLocked(1)
			changed = true
		}
		if changed {
			afterProxy, afterDirect := addressDecision(address)
			if c.recordDecisionChangeLocked(addr, beforeProxy, beforeDirect, afterProxy, afterDirect) {
				dirty = true
			}
		}
		if address.empty() {
			c.unlinkLRULocked(address)
			delete(c.records, addr)
			continue
		}
		address.forEach(func(host string, rec record) bool {
			entries = append(entries, expiryEntry{addr: addr, host: host, expires: rec.expires})
			return true
		})
	}
	c.expiry = expiryHeapify(entries)
	if len(c.expiry) == 0 {
		c.nextExpiry = time.Time{}
	} else {
		c.nextExpiry = c.expiry[0].expires
	}
	return dirty
}

func addressDecision(address *addressRecords) (proxy, direct bool) {
	if address == nil {
		return false, false
	}
	proxy, direct = address.proxyOrDirect()
	// Proxy wins when domains of both directions share an address, matching
	// the published DIRECT/PROXY sets; collapse the aggregate to one
	// effective decision so change detection and status counters see a
	// transition only on a real DIRECT<->PROXY flip.
	if proxy {
		return true, false
	}
	return false, direct
}

// addressDecisionChange records one effective DIRECT/PROXY decision flip for
// deferred set construction in publishLoop.
type addressDecisionChange struct {
	addr         netip.Addr
	beforeProxy  bool
	beforeDirect bool
	proxy        bool
	direct       bool
}

// recordDecisionChangeLocked updates the aggregate DIRECT/PROXY address
// counters that back Statuses, queues the decision flip for publishLoop, and
// reports whether the address's effective decision changed.
func (c *controller) recordDecisionChangeLocked(addr netip.Addr, beforeProxy, beforeDirect, afterProxy, afterDirect bool) bool {
	if beforeProxy == afterProxy && beforeDirect == afterDirect {
		return false
	}
	if beforeProxy != afterProxy {
		if afterProxy {
			c.proxyAddresses++
		} else {
			c.proxyAddresses--
		}
	}
	if beforeDirect != afterDirect {
		if afterDirect {
			c.directAddresses++
		} else {
			c.directAddresses--
		}
	}
	c.pendingDeltas = append(c.pendingDeltas, addressDecisionChange{
		addr:         addr,
		beforeProxy:  beforeProxy,
		beforeDirect: beforeDirect,
		proxy:        afterProxy,
		direct:       afterDirect,
	})
	return true
}

func (c *controller) touchLocked(address *addressRecords) {
	if address == c.lruHot {
		return
	}
	c.unlinkLRULocked(address)
	address.older = c.lruHot
	address.newer = nil
	if c.lruHot != nil {
		c.lruHot.newer = address
	} else {
		c.lruCold = address
	}
	c.lruHot = address
}

func (c *controller) unlinkLRULocked(address *addressRecords) {
	if address.older != nil {
		address.older.newer = address.newer
	} else if c.lruCold == address {
		c.lruCold = address.newer
	}
	if address.newer != nil {
		address.newer.older = address.older
	} else if c.lruHot == address {
		c.lruHot = address.older
	}
	address.older = nil
	address.newer = nil
}

func (c *controller) dropDirectHostsLocked(address *addressRecords) {
	if address.extra != nil {
		for host, item := range address.extra {
			if item.direct {
				delete(address.extra, host)
				c.decRecordsLenLocked(1)
			}
		}
		if len(address.extra) == 0 {
			address.extra = nil
		}
	}
	if address.hasPrimary && address.rec.direct {
		address.clearPrimary()
		address.promoteFromExtra()
		c.decRecordsLenLocked(1)
	}
}

func (c *controller) dropOldestHostLocked(address *addressRecords, incomingExpires time.Time) bool {
	return c.dropOldestHostMatchingLocked(address, incomingExpires, nil)
}

// dropOldestHostMatchingLocked evicts the earliest-expiring host accepted by
// eligible, but never replaces it with an observation that expires sooner.
func (c *controller) dropOldestHostMatchingLocked(address *addressRecords, incomingExpires time.Time, eligible func(record) bool) bool {
	var oldestHost string
	var oldestExpires time.Time
	found := false
	address.forEach(func(host string, item record) bool {
		if eligible != nil && !eligible(item) {
			return true
		}
		if !found || item.expires.Before(oldestExpires) {
			oldestHost = host
			oldestExpires = item.expires
			found = true
		}
		return true
	})
	if !found {
		return false
	}
	// Keep a longer-lived record instead of replacing it with a shorter
	// incoming observation that would forget the address early.
	if oldestExpires.After(incomingExpires) {
		return false
	}
	if !address.remove(oldestHost) {
		return false
	}
	c.decRecordsLenLocked(1)
	return true
}

// makeHostRoomLocked frees one host slot on an address at the per-address cap.
// DIRECT observations may only displace a DIRECT host, so a PROXY observation
// can never be lost. PROXY observations keep their precedence and displace a
// DIRECT host when one is present; otherwise the oldest PROXY host is replaced
// only when the incoming observation lives at least as long.
func (c *controller) makeHostRoomLocked(address *addressRecords, incomingDirect bool, incomingExpires time.Time) bool {
	if incomingDirect {
		return c.dropOldestHostMatchingLocked(address, incomingExpires, func(rec record) bool {
			return rec.direct
		})
	}
	if address.hasPrimary && address.rec.direct {
		address.clearPrimary()
		address.promoteFromExtra()
		c.decRecordsLenLocked(1)
		return true
	}
	for host, item := range address.extra {
		if item.direct {
			delete(address.extra, host)
			if len(address.extra) == 0 {
				address.extra = nil
			}
			c.decRecordsLenLocked(1)
			return true
		}
	}
	return c.dropOldestHostLocked(address, incomingExpires)
}

func (c *controller) evictOldestLocked() bool {
	address := c.lruCold
	if address == nil {
		c.healRecordsLenLocked()
		return false
	}
	oldProxy, oldDirect := addressDecision(address)
	c.decRecordsLenLocked(uint64(address.lenHosts()))
	delete(c.records, address.addr)
	c.unlinkLRULocked(address)
	c.recordDecisionChangeLocked(address.addr, oldProxy, oldDirect, false, false)
	c.evictions++
	return true
}

func (c *controller) decRecordsLenLocked(n uint64) {
	if n == 0 {
		return
	}
	if c.recordsLen >= n {
		c.recordsLen -= n
		return
	}
	c.recordsLen = 0
}

func (c *controller) healRecordsLenLocked() {
	if len(c.records) == 0 {
		c.recordsLen = 0
	}
}

// buildDecisionSet applies the relevant decision deltas to a previous immutable
// set and returns a new immutable set. It runs only on the publishLoop
// goroutine, outside c.mu, so the sorting IPSetBuilder.IPSet performs never
// blocks observers or expiry work.
func buildDecisionSet(prev *netipx.IPSet, deltas []addressDecisionChange, proxySet bool) *netipx.IPSet {
	var builder netipx.IPSetBuilder
	if prev != nil {
		builder.AddSet(prev)
	}
	applied := false
	for _, delta := range deltas {
		if proxySet {
			if delta.beforeProxy == delta.proxy {
				continue
			}
			if delta.proxy {
				builder.Add(delta.addr)
			} else {
				builder.Remove(delta.addr)
			}
		} else {
			if delta.beforeDirect == delta.direct {
				continue
			}
			if delta.direct {
				builder.Add(delta.addr)
			} else {
				builder.Remove(delta.addr)
			}
		}
		applied = true
	}
	if !applied && prev != nil {
		return prev
	}
	set, err := builder.IPSet()
	if err != nil {
		return &netipx.IPSet{}
	}
	return set
}

func nextDecisionSets(prevDirect, prevProxy *netipx.IPSet, deltas []addressDecisionChange, reset bool) (nextDirect, nextProxy *netipx.IPSet) {
	baseDirect, baseProxy := prevDirect, prevProxy
	if reset {
		baseDirect, baseProxy = nil, nil
	}
	directTouched, proxyTouched := reset, reset
	for _, delta := range deltas {
		if delta.beforeDirect != delta.direct {
			directTouched = true
		}
		if delta.beforeProxy != delta.proxy {
			proxyTouched = true
		}
	}
	if directTouched {
		nextDirect = buildDecisionSet(baseDirect, deltas, false)
	} else {
		nextDirect = baseDirect
	}
	if proxyTouched {
		nextProxy = buildDecisionSet(baseProxy, deltas, true)
	} else {
		nextProxy = baseProxy
	}
	if nextDirect == nil {
		nextDirect = &netipx.IPSet{}
	}
	if nextProxy == nil {
		nextProxy = &netipx.IPSet{}
	}
	return nextDirect, nextProxy
}

func buildDecisionSetFromAddresses(addrs []netip.Addr) *netipx.IPSet {
	var builder netipx.IPSetBuilder
	for _, addr := range addrs {
		builder.Add(addr)
	}
	set, err := builder.IPSet()
	if err != nil {
		return &netipx.IPSet{}
	}
	return set
}

func (c *controller) status() ControllerStatus {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return ControllerStatus{}
	}
	// The aggregate counters are maintained on every decision change, so a
	// status poll no longer walks all learned records while holding c.mu.
	status := ControllerStatus{MaxEntries: c.maxEntries, MaxRecords: uint32(c.maxRecords), LearnedAddresses: len(c.records), LearnedDomains: int(c.recordsLen), Evictions: c.evictions, DirectAddresses: c.directAddresses, ProxyAddresses: c.proxyAddresses}
	return status
}

func ipSetEqual(a, b *netipx.IPSet) bool {
	if a == nil {
		a = &netipx.IPSet{}
	}
	if b == nil {
		b = &netipx.IPSet{}
	}
	return a.Equal(b)
}

func ipSetEmpty(s *netipx.IPSet) bool {
	return ipSetEqual(s, &netipx.IPSet{})
}

type publishRequest struct {
	generation uint64
	done       chan struct{}
}

func (c *controller) publishLoop() {
	for {
		select {
		case req := <-c.publishReqs:
			c.applyPublish(req)
		case <-c.stop:
			c.drainPublishReqs()
			return
		}
	}
}

func (c *controller) applyPublish(req publishRequest) {
	c.mu.Lock()
	if c.closed || req.generation != c.generation {
		c.mu.Unlock()
		close(req.done)
		return
	}
	deltas := c.pendingDeltas
	c.pendingDeltas = nil
	reset := c.pendingReset
	c.pendingReset = false
	prevDirect, prevProxy := c.lastDirect, c.lastProxy
	// The delta log normally mirrors the effective directory exactly. Test
	// fixtures (or future callers) may seed addressRecords directly without
	// going through the mutation helpers; when the aggregate counters disagree
	// with the record map, fall back to a consistent snapshot so published sets
	// still match the records exactly as the previous full-rebuild path did.
	full := c.directAddresses < 0 || c.proxyAddresses < 0 ||
		int64(c.directAddresses)+int64(c.proxyAddresses) != int64(len(c.records))
	var snapshotDirect, snapshotProxy []netip.Addr
	if full {
		snapshotDirect = make([]netip.Addr, 0, len(c.records))
		snapshotProxy = make([]netip.Addr, 0, len(c.records))
		for addr, address := range c.records {
			proxy, direct := addressDecision(address)
			if proxy {
				snapshotProxy = append(snapshotProxy, addr)
			} else if direct {
				snapshotDirect = append(snapshotDirect, addr)
			}
		}
	}
	c.mu.Unlock()

	// Build and compare outside c.mu. publishLoop is the only writer of the
	// built/published snapshots, so prevDirect/prevProxy stay stable.
	var nextDirect, nextProxy *netipx.IPSet
	if full {
		nextDirect = buildDecisionSetFromAddresses(snapshotDirect)
		nextProxy = buildDecisionSetFromAddresses(snapshotProxy)
	} else {
		nextDirect, nextProxy = nextDecisionSets(prevDirect, prevProxy, deltas, reset)
	}
	changed := !ipSetEqual(nextDirect, c.publishedDirect) || !ipSetEqual(nextProxy, c.publishedProxy)

	// Advance the built snapshot even when a newer generation arrived while
	// building: the newer publish will apply its own deltas on top of this
	// state. The sink call below is still skipped for stale generations.
	c.mu.Lock()
	c.lastDirect = nextDirect
	c.lastProxy = nextProxy
	apply := !c.closed && req.generation == c.generation
	c.mu.Unlock()

	if apply && changed && c.sink != nil {
		c.sink(DecisionSets{Direct: nextDirect, Proxy: nextProxy})
	}
	c.mu.Lock()
	if apply && changed {
		c.publishedDirect = nextDirect
		c.publishedProxy = nextProxy
	}
	if !c.closed && req.generation == c.generation {
		atomic.StoreUint64(&c.applied, req.generation)
		c.releaseWaitersLocked()
	}
	c.mu.Unlock()
	close(req.done)
}

func (c *controller) releaseWaitersLocked() {
	applied := atomic.LoadUint64(&c.applied)
	for generation, done := range c.applyWaiters {
		if generation <= applied || c.closed {
			close(done)
			delete(c.applyWaiters, generation)
		}
	}
	if len(c.applyWaiters) == 0 {
		c.applyWaiters = nil
	}
}

func (c *controller) waitStop(done <-chan struct{}) {
	select {
	case <-done:
	case <-c.stop:
	}
}

func (c *controller) waitApplied(generation uint64) {
	if generation <= atomic.LoadUint64(&c.applied) {
		return
	}
	c.mu.Lock()
	if c.closed || generation <= atomic.LoadUint64(&c.applied) {
		c.mu.Unlock()
		return
	}
	done := c.applyWaiters[generation]
	if done == nil {
		if c.applyWaiters == nil {
			c.applyWaiters = make(map[uint64]chan struct{})
		}
		done = make(chan struct{})
		c.applyWaiters[generation] = done
	}
	c.mu.Unlock()
	c.waitStop(done)
}

func (c *controller) commitPublish(generation uint64, changed bool) {
	if changed {
		c.waitStop(c.publish(generation))
	}
	c.waitApplied(generation)
}

func (c *controller) drainPublishReqs() {
	for {
		select {
		case req := <-c.publishReqs:
			close(req.done)
		default:
			return
		}
	}
}

func (c *controller) publish(generation uint64) <-chan struct{} {
	done := make(chan struct{})
	c.mu.Lock()
	if c.closed || generation != c.generation {
		c.mu.Unlock()
		close(done)
		return done
	}
	c.mu.Unlock()
	select {
	case <-c.stop:
		close(done)
	case c.publishReqs <- publishRequest{generation: generation, done: done}:
	}
	return done
}

func (c *controller) flush() {
	atomic.AddUint64(&c.flushSeq, 1)
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return
	}
	// lastDirect/lastProxy reflect the latest built sets under c.mu; pending
	// deltas and remaining records cover changes publishLoop has not folded
	// in or is currently building outside the lock.
	changed := len(c.records) > 0 || len(c.pendingDeltas) > 0 || !ipSetEmpty(c.lastDirect) || !ipSetEmpty(c.lastProxy)
	c.records = make(map[netip.Addr]*addressRecords)
	c.recordsLen = 0
	c.lruHot = nil
	c.lruCold = nil
	c.nextExpiry = time.Time{}
	c.expiry = nil
	c.directAddresses = 0
	c.proxyAddresses = 0
	c.pendingDeltas = nil
	if changed {
		c.pendingReset = true
		c.generation++
	}
	generation := c.generation
	c.mu.Unlock()
	c.commitPublish(generation, changed)
}

func (c *controller) Close() error {
	c.closeOnce.Do(func() {
		registry.Lock()
		delete(registry.controllers, c)
		publishLiveControllersLocked()
		registry.Unlock()
		activeControllers.Add(-1)
		atomic.AddUint64(&c.flushSeq, 1)
		var waiters map[uint64]chan struct{}
		if c.concurrentClassifier {
			c.mu.Lock()
			c.closed = true
			c.generation++
			waiters = c.applyWaiters
			c.applyWaiters = nil
			// Fence: wait for every classifier call that entered before closed
			// was published. New observes see closed and never classify.
			for c.activeClassifiers > 0 {
				c.classifierCond.Wait()
			}
			c.mu.Unlock()
		} else {
			c.classifierMu.Lock()
			c.mu.Lock()
			c.closed = true
			c.generation++
			waiters = c.applyWaiters
			c.applyWaiters = nil
			c.mu.Unlock()
			c.classifierMu.Unlock()
		}
		close(c.stop)
		for _, done := range waiters {
			close(done)
		}
		<-c.done
	})
	return nil
}
