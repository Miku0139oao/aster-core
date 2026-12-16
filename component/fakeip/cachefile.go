package fakeip

import (
	"net/netip"
	"sync"
	"time"

	"github.com/Miku0139oao/aster-core/component/profile/cachefile"
)

const (
	// The read-through index bounds memory for pools whose fake-IP range is
	// very large (notably IPv6). Persistent mappings stay durable in bbolt and
	// are loaded back into the index on demand.
	minCachefileIndexEntries = 1024
	maxCachefileIndexEntries = 65536

	// cachefileWriteDelay is the write-behind coalescing window. Mappings are
	// visible in the index immediately; one bbolt update per window commits
	// everything queued, so per-allocation fsyncs leave the query mutex.
	cachefileWriteDelay = 10 * time.Millisecond

	// maxPendingFakeIPOps bounds the queue if allocations arrive faster than
	// the flush window. Schedule threshold only; the queue still flushes as a
	// single batch once the writer runs.
	maxPendingFakeIPOps = 4096

	// maxNegativeIPEntries bounds the small reverse-miss cache so a scan of
	// unallocated in-range addresses cannot fill the resolver with entries.
	maxNegativeIPEntries = 1024
)

type cachefileStore struct {
	cache *cachefile.FakeIpStore

	// mu protects the in-memory index, pending queue and scheduling state.
	// Reads hit the index under RLock; only cold read-through hits bbolt.
	mu         sync.RWMutex
	writeSeq   uint64
	gen        uint64
	maxEntries int

	hostIndex map[string]*indexHostEntry
	ipIndex   map[netip.Addr]*indexIPEntry
	hostOrder []indexHostOrder
	hostHead  int
	ipOrder   []indexIPOrder
	ipHead    int

	negativeIP  map[netip.Addr]uint64
	negOrder    []indexNegOrder
	negHead     int
	negGen      uint64
	negHost     map[string]uint64
	negHostList []indexNegHostOrder
	negHostHead int
	negHostGen  uint64

	pending    []pendingOp
	scheduled  bool
	flushTimer *time.Timer
	flushDelay time.Duration

	// flushMu serializes DB commits and flush/clear operations. Lock order is
	// always flushMu before mu.
	flushMu sync.Mutex
}

type indexHostEntry struct {
	ip       netip.Addr
	present  bool
	dirtySeq uint64
	gen      uint64
}

type indexIPEntry struct {
	host     string
	present  bool
	dirtySeq uint64
	gen      uint64
}

type indexHostOrder struct {
	key string
	gen uint64
}

type indexIPOrder struct {
	key netip.Addr
	gen uint64
}

type indexNegOrder struct {
	ip  netip.Addr
	gen uint64
}

type indexNegHostOrder struct {
	host string
	gen  uint64
}

// pendingOp is an ordered write queued for the next bbolt batch. hostKey and
// oldHostKey name in-memory forward keys whose dirty flag is cleared only if
// no newer write replaced them while the batch was being applied; ipKey marks
// the reverse key the same way.
type pendingOp struct {
	kind       cachefile.FakeIPOpKind
	host       string
	ip         netip.Addr
	hostKey    string
	oldHostKey string
	ipKey      bool
}

func cachefileIndexCapacity(prefix netip.Prefix) int {
	if !prefix.IsValid() {
		return minCachefileIndexEntries
	}
	hostBits := prefix.Addr().BitLen() - prefix.Bits()
	if hostBits <= 0 {
		return minCachefileIndexEntries
	}
	if hostBits >= 17 {
		return maxCachefileIndexEntries
	}
	n := 1 << uint(hostBits)
	if n < minCachefileIndexEntries {
		n = minCachefileIndexEntries
	}
	if n > maxCachefileIndexEntries {
		n = maxCachefileIndexEntries
	}
	return n
}

func newCachefileStore(cache *cachefile.CacheFile, prefix netip.Prefix) *cachefileStore {
	var fp *cachefile.FakeIpStore
	if prefix.Addr().Is6() {
		fp = cache.FakeIpStore6()
	} else {
		fp = cache.FakeIpStore()
	}
	return &cachefileStore{
		cache:      fp,
		maxEntries: cachefileIndexCapacity(prefix),
		hostIndex:  make(map[string]*indexHostEntry),
		ipIndex:    make(map[netip.Addr]*indexIPEntry),
		negativeIP: make(map[netip.Addr]uint64),
		negHost:    make(map[string]uint64),
	}
}

// GetByHost implements store.GetByHost
func (c *cachefileStore) GetByHost(host string) (netip.Addr, bool) {
	c.mu.RLock()
	if e, ok := c.hostIndex[host]; ok {
		ip, present := e.ip, e.present
		c.mu.RUnlock()
		if !present {
			return netip.Addr{}, false
		}
		return ip, true
	}
	_, neg := c.negHost[host]
	c.mu.RUnlock()
	if neg {
		return netip.Addr{}, false
	}

	c.mu.Lock()
	defer c.mu.Unlock()
	if e, ok := c.hostIndex[host]; ok {
		if !e.present {
			return netip.Addr{}, false
		}
		return e.ip, true
	}
	if _, neg := c.negHost[host]; neg {
		return netip.Addr{}, false
	}
	if c.cache == nil || c.cache.DB == nil {
		return netip.Addr{}, false
	}
	ip, exist := c.cache.GetByHost(host)
	if exist {
		c.touchHostLocked(host, ip, true, 0)
		c.enforceBoundsLocked()
		return ip, true
	}
	c.addNegativeHostLocked(host)
	return netip.Addr{}, false
}

// PutByHost implements store.PutByHost
func (c *cachefileStore) PutByHost(host string, ip netip.Addr) {
	c.mu.Lock()
	defer c.mu.Unlock()
	seq := c.nextSeqLocked()
	c.clearNegativeHostLocked(host)
	c.touchHostLocked(host, ip, true, seq)
	c.enforceBoundsLocked()
	c.pending = append(c.pending, pendingOp{
		kind:    cachefile.FakeIPPutHost,
		host:    host,
		ip:      ip,
		hostKey: host,
	})
	c.scheduleFlushLocked()
}

// GetByIP implements store.GetByIP
func (c *cachefileStore) GetByIP(ip netip.Addr) (string, bool) {
	c.mu.RLock()
	if e, ok := c.ipIndex[ip]; ok {
		host, present := e.host, e.present
		c.mu.RUnlock()
		if !present {
			return "", false
		}
		return host, true
	}
	_, neg := c.negativeIP[ip]
	c.mu.RUnlock()
	if neg {
		return "", false
	}

	c.mu.Lock()
	defer c.mu.Unlock()
	if e, ok := c.ipIndex[ip]; ok {
		if !e.present {
			return "", false
		}
		return e.host, true
	}
	if _, neg := c.negativeIP[ip]; neg {
		return "", false
	}
	if c.cache == nil || c.cache.DB == nil {
		return "", false
	}
	host, exist := c.cache.GetByIP(ip)
	if exist {
		c.touchIPLocked(ip, host, true, 0)
		c.enforceBoundsLocked()
		return host, true
	}
	c.addNegativeIPLocked(ip)
	return "", false
}

// PutByIP implements store.PutByIP
func (c *cachefileStore) PutByIP(ip netip.Addr, host string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	seq := c.nextSeqLocked()
	c.clearNegativeIPLocked(ip)
	c.touchIPLocked(ip, host, true, seq)
	c.enforceBoundsLocked()
	c.pending = append(c.pending, pendingOp{
		kind:  cachefile.FakeIPPutIP,
		host:  host,
		ip:    ip,
		ipKey: true,
	})
	c.scheduleFlushLocked()
}

// PutPair implements store.PutPair
func (c *cachefileStore) PutPair(host string, ip netip.Addr) {
	c.mu.Lock()
	defer c.mu.Unlock()
	seq := c.nextSeqLocked()
	c.clearNegativeIPLocked(ip)
	c.clearNegativeHostLocked(host)

	oldHost := ""
	if e, ok := c.ipIndex[ip]; ok {
		if e.present && e.host != host {
			oldHost = e.host
		}
	} else if c.cache != nil && c.cache.DB != nil {
		// The reverse index entry may have been evicted while the mapping is
		// still persisted; PutPair will clean up that prior host in bbolt.
		if dbHost, exist := c.cache.GetByIP(ip); exist && dbHost != host {
			oldHost = dbHost
		}
	}
	if oldHost != "" {
		// Mirror PutPair's conditional cleanup of the prior host bound to the
		// recycled IP. Tombstoning a forward entry missing from the index keeps
		// a cold read-through from resurrecting it before the batch commits.
		if he, ok := c.hostIndex[oldHost]; ok {
			if he.present && he.ip == ip {
				c.touchHostLocked(oldHost, netip.Addr{}, false, seq)
			}
		} else if c.cache != nil && c.cache.DB != nil {
			if fip, exist := c.cache.GetByHost(oldHost); exist && fip == ip {
				c.touchHostLocked(oldHost, netip.Addr{}, false, seq)
			}
		}
	}
	c.touchIPLocked(ip, host, true, seq)
	c.touchHostLocked(host, ip, true, seq)
	c.enforceBoundsLocked()
	c.pending = append(c.pending, pendingOp{
		kind:       cachefile.FakeIPPutPair,
		host:       host,
		ip:         ip,
		hostKey:    host,
		oldHostKey: oldHost,
		ipKey:      true,
	})
	c.scheduleFlushLocked()
}

// DelByIP implements store.DelByIP
func (c *cachefileStore) DelByIP(ip netip.Addr) {
	c.mu.Lock()
	defer c.mu.Unlock()
	seq := c.nextSeqLocked()
	c.clearNegativeIPLocked(ip)

	deletedHost := ""
	if e, ok := c.ipIndex[ip]; ok {
		if e.present {
			deletedHost = e.host
		}
	} else if c.cache != nil && c.cache.DB != nil {
		if host, exist := c.cache.GetByIP(ip); exist {
			deletedHost = host
		}
	}
	c.touchIPLocked(ip, "", false, seq)
	if deletedHost != "" {
		he, ok := c.hostIndex[deletedHost]
		if ok {
			if he.present && he.ip == ip {
				c.touchHostLocked(deletedHost, netip.Addr{}, false, seq)
			}
		} else if c.cache != nil && c.cache.DB != nil {
			// Rare path (forward entry not in the index): only tombstone it
			// if the persisted mapping still points at ip.
			if fip, exist := c.cache.GetByHost(deletedHost); exist && fip == ip {
				c.touchHostLocked(deletedHost, netip.Addr{}, false, seq)
			}
		}
	}
	c.enforceBoundsLocked()
	hostKey := ""
	if e, ok := c.hostIndex[deletedHost]; ok && !e.present && e.dirtySeq == seq {
		hostKey = deletedHost
	}
	c.pending = append(c.pending, pendingOp{
		kind:    cachefile.FakeIPDelIP,
		ip:      ip,
		hostKey: hostKey,
		ipKey:   true,
	})
	c.scheduleFlushLocked()
}

// Exist implements store.Exist
func (c *cachefileStore) Exist(ip netip.Addr) bool {
	_, exist := c.GetByIP(ip)
	return exist
}

// CloneTo implements store.CloneTo
// Already persistent: both stores share the cache DB, but flush queued writes
// first so the replacement pool's read-through sees them.
func (c *cachefileStore) CloneTo(target store) {
	_ = c.Sync()
}

// FlushFakeIP implements store.FlushFakeIP
func (c *cachefileStore) FlushFakeIP() error {
	c.flushMu.Lock()
	defer c.flushMu.Unlock()

	c.mu.Lock()
	c.writeSeq++
	c.pending = nil
	c.stopFlushTimerLocked()
	c.resetIndexLocked()
	c.mu.Unlock()

	if c.cache == nil {
		return nil
	}
	return c.cache.FlushFakeIP()
}

// Sync flushes every queued mapping write to bbolt synchronously.
func (c *cachefileStore) Sync() error {
	c.flushMu.Lock()
	defer c.flushMu.Unlock()

	for {
		c.mu.Lock()
		hasPending := len(c.pending) != 0
		if !hasPending {
			c.stopFlushTimerLocked()
		}
		c.mu.Unlock()
		if !hasPending {
			return nil
		}
		if err := c.flushPendingLocked(); err != nil {
			return err
		}
	}
}

func (c *cachefileStore) nextSeqLocked() uint64 {
	c.writeSeq++
	return c.writeSeq
}

func (c *cachefileStore) touchHostLocked(host string, ip netip.Addr, present bool, seq uint64) {
	if e, ok := c.hostIndex[host]; ok {
		e.ip, e.present = ip, present
		if seq != 0 {
			e.dirtySeq = seq
		}
		return
	}
	c.gen++
	c.hostIndex[host] = &indexHostEntry{ip: ip, present: present, dirtySeq: seq, gen: c.gen}
	c.hostOrder = append(c.hostOrder, indexHostOrder{key: host, gen: c.gen})
}

func (c *cachefileStore) touchIPLocked(ip netip.Addr, host string, present bool, seq uint64) {
	if e, ok := c.ipIndex[ip]; ok {
		e.host, e.present = host, present
		if seq != 0 {
			e.dirtySeq = seq
		}
		return
	}
	c.gen++
	c.ipIndex[ip] = &indexIPEntry{host: host, present: present, dirtySeq: seq, gen: c.gen}
	c.ipOrder = append(c.ipOrder, indexIPOrder{key: ip, gen: c.gen})
}

func (c *cachefileStore) hostDirtyLocked(e *indexHostEntry) bool {
	if e.dirtySeq != 0 {
		return true
	}
	if e.present {
		if ie, ok := c.ipIndex[e.ip]; ok && ie.dirtySeq != 0 {
			return true
		}
	}
	return false
}

func (c *cachefileStore) ipDirtyLocked(e *indexIPEntry) bool {
	if e.dirtySeq != 0 {
		return true
	}
	if e.present {
		if he, ok := c.hostIndex[e.host]; ok && he.dirtySeq != 0 {
			return true
		}
	}
	return false
}

func (c *cachefileStore) enforceBoundsLocked() {
	if c.maxEntries <= 0 {
		return
	}
	c.evictHostLocked()
	c.evictIPLocked()
}

func (c *cachefileStore) evictHostLocked() {
	skips := 0
	for len(c.hostIndex) > c.maxEntries && c.hostHead < len(c.hostOrder) && skips <= len(c.hostIndex) {
		item := c.hostOrder[c.hostHead]
		c.hostHead++
		e, ok := c.hostIndex[item.key]
		if !ok || e.gen != item.gen {
			skips++
			continue
		}
		if c.hostDirtyLocked(e) {
			// Keep mutations that are still queued for the writer; they are
			// pinned only for the short flush window.
			c.hostOrder = append(c.hostOrder, item)
			skips++
			continue
		}
		delete(c.hostIndex, item.key)
		if e.present {
			if ie, ok := c.ipIndex[e.ip]; ok && ie.present && ie.host == item.key && !c.ipDirtyLocked(ie) {
				delete(c.ipIndex, e.ip)
			}
		}
		skips = 0
	}
	c.compactHostOrderLocked()
}

func (c *cachefileStore) evictIPLocked() {
	skips := 0
	for len(c.ipIndex) > c.maxEntries && c.ipHead < len(c.ipOrder) && skips <= len(c.ipIndex) {
		item := c.ipOrder[c.ipHead]
		c.ipHead++
		e, ok := c.ipIndex[item.key]
		if !ok || e.gen != item.gen {
			skips++
			continue
		}
		if c.ipDirtyLocked(e) {
			c.ipOrder = append(c.ipOrder, item)
			skips++
			continue
		}
		delete(c.ipIndex, item.key)
		if e.present {
			if he, ok := c.hostIndex[e.host]; ok && he.present && he.ip == item.key && !c.hostDirtyLocked(he) {
				delete(c.hostIndex, e.host)
			}
		}
		skips = 0
	}
	c.compactIPOrderLocked()
}

func (c *cachefileStore) compactHostOrderLocked() {
	if c.hostHead == 0 {
		return
	}
	if c.hostHead >= len(c.hostOrder) {
		c.hostOrder = c.hostOrder[:0]
		c.hostHead = 0
		return
	}
	if c.hostHead >= 1024 && c.hostHead*2 >= len(c.hostOrder) {
		n := copy(c.hostOrder, c.hostOrder[c.hostHead:])
		c.hostOrder = c.hostOrder[:n]
		c.hostHead = 0
	}
}

func (c *cachefileStore) compactIPOrderLocked() {
	if c.ipHead == 0 {
		return
	}
	if c.ipHead >= len(c.ipOrder) {
		c.ipOrder = c.ipOrder[:0]
		c.ipHead = 0
		return
	}
	if c.ipHead >= 1024 && c.ipHead*2 >= len(c.ipOrder) {
		n := copy(c.ipOrder, c.ipOrder[c.ipHead:])
		c.ipOrder = c.ipOrder[:n]
		c.ipHead = 0
	}
}

func (c *cachefileStore) addNegativeIPLocked(ip netip.Addr) {
	if _, ok := c.negativeIP[ip]; ok {
		return
	}
	c.negGen++
	c.negativeIP[ip] = c.negGen
	c.negOrder = append(c.negOrder, indexNegOrder{ip: ip, gen: c.negGen})
	for len(c.negativeIP) > maxNegativeIPEntries && c.negHead < len(c.negOrder) {
		item := c.negOrder[c.negHead]
		c.negHead++
		if gen, ok := c.negativeIP[item.ip]; ok && gen == item.gen {
			delete(c.negativeIP, item.ip)
		}
	}
	if c.negHead >= len(c.negOrder) {
		c.negOrder = c.negOrder[:0]
		c.negHead = 0
	} else if c.negHead >= 1024 && c.negHead*2 >= len(c.negOrder) {
		n := copy(c.negOrder, c.negOrder[c.negHead:])
		c.negOrder = c.negOrder[:n]
		c.negHead = 0
	}
}

func (c *cachefileStore) clearNegativeIPLocked(ip netip.Addr) {
	if _, ok := c.negativeIP[ip]; !ok {
		return
	}
	delete(c.negativeIP, ip)
	c.compactNegativeIPOrderLocked()
}

// compactNegativeIPOrderLocked drops order entries that no longer reference a
// live negative-cache entry. Clearing on Put and evicting at the cap keep the
// map bounded, but the FIFO order slice would otherwise retain one stale entry
// per cleared miss forever when the map itself stays small.
func (c *cachefileStore) compactNegativeIPOrderLocked() {
	live := len(c.negOrder) - c.negHead
	if live <= 2*len(c.negativeIP)+64 {
		return
	}
	dst := c.negOrder[:0]
	for _, item := range c.negOrder[c.negHead:] {
		if gen, ok := c.negativeIP[item.ip]; ok && gen == item.gen {
			dst = append(dst, item)
		}
	}
	c.negOrder = dst
	c.negHead = 0
}

func (c *cachefileStore) addNegativeHostLocked(host string) {
	if _, ok := c.negHost[host]; ok {
		return
	}
	c.negHostGen++
	c.negHost[host] = c.negHostGen
	c.negHostList = append(c.negHostList, indexNegHostOrder{host: host, gen: c.negHostGen})
	for len(c.negHost) > maxNegativeIPEntries && c.negHostHead < len(c.negHostList) {
		item := c.negHostList[c.negHostHead]
		c.negHostHead++
		if gen, ok := c.negHost[item.host]; ok && gen == item.gen {
			delete(c.negHost, item.host)
		}
	}
	if c.negHostHead >= len(c.negHostList) {
		c.negHostList = c.negHostList[:0]
		c.negHostHead = 0
	} else if c.negHostHead >= 1024 && c.negHostHead*2 >= len(c.negHostList) {
		n := copy(c.negHostList, c.negHostList[c.negHostHead:])
		c.negHostList = c.negHostList[:n]
		c.negHostHead = 0
	}
}

func (c *cachefileStore) clearNegativeHostLocked(host string) {
	if _, ok := c.negHost[host]; !ok {
		return
	}
	delete(c.negHost, host)
	c.compactNegativeHostOrderLocked()
}

func (c *cachefileStore) compactNegativeHostOrderLocked() {
	live := len(c.negHostList) - c.negHostHead
	if live <= 2*len(c.negHost)+64 {
		return
	}
	dst := c.negHostList[:0]
	for _, item := range c.negHostList[c.negHostHead:] {
		if gen, ok := c.negHost[item.host]; ok && gen == item.gen {
			dst = append(dst, item)
		}
	}
	c.negHostList = dst
	c.negHostHead = 0
}

func (c *cachefileStore) resetIndexLocked() {
	c.hostIndex = make(map[string]*indexHostEntry)
	c.ipIndex = make(map[netip.Addr]*indexIPEntry)
	c.hostOrder = c.hostOrder[:0]
	c.hostHead = 0
	c.ipOrder = c.ipOrder[:0]
	c.ipHead = 0
	c.negativeIP = make(map[netip.Addr]uint64)
	c.negOrder = c.negOrder[:0]
	c.negHead = 0
	c.negHost = make(map[string]uint64)
	c.negHostList = c.negHostList[:0]
	c.negHostHead = 0
}

func (c *cachefileStore) stopFlushTimerLocked() {
	if c.flushTimer != nil {
		c.flushTimer.Stop()
		c.flushTimer = nil
	}
	c.scheduled = false
}

func (c *cachefileStore) scheduleFlushLocked() {
	if c.scheduled || len(c.pending) == 0 {
		return
	}
	c.scheduled = true
	if len(c.pending) >= maxPendingFakeIPOps {
		go c.flushPending()
		return
	}
	delay := c.flushDelay
	if delay <= 0 {
		delay = cachefileWriteDelay
	}
	c.flushTimer = time.AfterFunc(delay, c.flushPending)
}

func (c *cachefileStore) flushPending() {
	c.flushMu.Lock()
	defer c.flushMu.Unlock()
	_ = c.flushPendingLocked()
}

// flushPendingLocked applies the current pending queue in one bbolt update.
// The caller must hold flushMu.
func (c *cachefileStore) flushPendingLocked() error {
	c.mu.Lock()
	c.stopFlushTimerLocked()
	batch := c.pending
	c.pending = nil
	batchSeq := c.writeSeq
	c.mu.Unlock()

	if len(batch) == 0 {
		return nil
	}
	ops := make([]cachefile.FakeIPOp, len(batch))
	for i := range batch {
		ops[i] = cachefile.FakeIPOp{Kind: batch[i].kind, Host: batch[i].host, IP: batch[i].ip}
	}
	var err error
	if c.cache != nil {
		err = c.cache.ApplyBatch(ops)
	}

	c.mu.Lock()
	for i := range batch {
		op := &batch[i]
		if op.hostKey != "" {
			c.clearHostDirtyLocked(op.hostKey, batchSeq)
		}
		if op.oldHostKey != "" {
			c.clearHostDirtyLocked(op.oldHostKey, batchSeq)
		}
		if op.ipKey {
			c.clearIPDirtyLocked(op.ip, batchSeq)
		}
	}
	c.enforceBoundsLocked()
	c.mu.Unlock()
	return err
}

func (c *cachefileStore) clearHostDirtyLocked(host string, seq uint64) {
	if e, ok := c.hostIndex[host]; ok && e.dirtySeq != 0 && e.dirtySeq <= seq {
		e.dirtySeq = 0
	}
}

func (c *cachefileStore) clearIPDirtyLocked(ip netip.Addr, seq uint64) {
	if e, ok := c.ipIndex[ip]; ok && e.dirtySeq != 0 && e.dirtySeq <= seq {
		e.dirtySeq = 0
	}
}
