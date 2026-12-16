package nat

import (
	"errors"
	"net"
	"net/netip"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Miku0139oao/aster-core/common/utils"
	"github.com/Miku0139oao/aster-core/common/xsync"
	C "github.com/Miku0139oao/aster-core/constant"
	"github.com/Miku0139oao/aster-core/constant/features"
)

// natHitSlots is the number of last-hit cache slots. Each slot is sticky: once
// a live flow occupies it, another flow mapping to the same slot never replaces
// it, so an undersized table degrades to a full xsync lookup on every packet
// for every other flow. 64 slots thrashed badly with a few hundred concurrent
// UDP flows; 4096 keeps the common case in the one-entry fast path.
// The slot array is a heap slice (32 KiB) rather than an inline array so Table
// stays small; it is allocated once when the table is created.
const natHitSlots = 4096

const (
	defaultLocalConnMaxPerFlow        = 256
	defaultLocalConnMaxTotal          = 2048
	defaultLocalConnMaxTotalLowMemory = 1024
	defaultLocalConnIdleTTL           = 2 * time.Minute
	defaultLocalConnPruneEvery        = 30 * time.Second
)

type Table struct {
	mapping                xsync.Map[C.UDPNatKey, *entry]
	hits                   []atomic.Pointer[lastHit]
	maxEntries             int64
	size                   atomic.Int64
	rejected               atomic.Uint64
	localConnMaxPerFlow    int
	localConnMaxTotal      int
	localConns             atomic.Int64 // stored + pending local sockets
	localConnRejected      atomic.Uint64
	localConnIdleTTL       time.Duration
	localConnPruneInterval time.Duration
	now                    func() time.Time
	clockEpoch             time.Time
	localSweepMu           sync.Mutex
	lastLocalSweep         time.Time
}

type lastHit struct {
	key   C.UDPNatKey
	entry *entry
}

type entry struct {
	PacketSender   C.PacketSender
	dead           atomic.Bool
	localMu        sync.Mutex
	localConns     map[netip.AddrPort]*localConn
	localPending   map[netip.AddrPort]*localConnPromise
	lastLocalPrune time.Time
}

// localConn owns a transparent reply socket for one flow destination. lastUsed
// is an atomic table-relative time reading (derived from time.Time.Sub, which
// preserves Go's monotonic clock in production) so the socket's reader
// goroutine can refresh it through the touch callback without taking
// entry.localMu or looking the entry up, and wall-clock steps cannot reorder
// idle/LRU decisions.
type localConn struct {
	conn     *net.UDPConn
	lastUsed atomic.Int64
}

func (lc *localConn) touch(nowTicks int64) {
	lc.lastUsed.Store(nowTicks)
}

func (t *Table) localTicks(now time.Time) int64 {
	return int64(now.Sub(t.clockEpoch))
}

type localConnPromise struct {
	done chan struct{}
	conn *net.UDPConn
	err  error
}

func natCacheSlot(key C.UDPNatKey) uint {
	// Hash the full flow identity (client address+port, raw key if any, and the
	// ingress namespace). Hashing only the source port made every LAN client
	// using the same fixed port (3074, 51820, 4500, ...) alias one sticky slot
	// and permanently pay a full xsync lookup on each packet.
	return uint(utils.MapHashComparable(key)) & (natHitSlots - 1)
}

func (t *Table) GetOrCreate(key C.UDPNatKey, maker func() C.PacketSender) (C.PacketSender, bool, bool) {
	slot := natCacheSlot(key)
	if hit := t.hits[slot].Load(); hit != nil && hit.key == key && !hit.entry.dead.Load() {
		return hit.entry.PacketSender, true, true
	}
	if item, loaded := t.mapping.Load(key); loaded {
		t.remember(slot, key, item)
		return item.PacketSender, true, true
	}
	for {
		count := t.size.Load()
		if count >= t.maxEntries {
			t.rejected.Add(1)
			return nil, false, false
		}
		if t.size.CompareAndSwap(count, count+1) {
			break
		}
	}
	item, loaded := t.mapping.LoadOrStoreFn(key, func() *entry {
		return &entry{PacketSender: maker()}
	})
	if loaded {
		t.size.Add(-1)
	}
	return item.PacketSender, loaded, true
}

func (t *Table) remember(slot uint, key C.UDPNatKey, item *entry) {
	if item == nil || item.dead.Load() {
		return
	}
	hit := t.hits[slot].Load()
	if hit != nil && !hit.entry.dead.Load() {
		// Sticky per slot: a live occupant is left in place so interleaved
		// flows cannot allocate a lastHit on every packet.
		return
	}
	// CAS from the observed empty/dead pointer so a concurrently published
	// live occupant is not overwritten. Store would win that race and pin a
	// dead entry if Delete already ran forget.
	newHit := &lastHit{key: key, entry: item}
	if !t.hits[slot].CompareAndSwap(hit, newHit) {
		return
	}
	if item.dead.Load() {
		t.hits[slot].CompareAndSwap(newHit, nil)
	}
}

func (t *Table) Delete(key C.UDPNatKey) {
	if item, loaded := t.mapping.LoadAndDelete(key); loaded {
		item.dead.Store(true)
		t.size.Add(-1)
		t.forget(key, item)
		conns := item.takeLocalConns()
		if n := len(conns); n > 0 {
			t.localConns.Add(-int64(n))
		}
		closeLocalConns(conns)
	}
}

func (t *Table) forget(key C.UDPNatKey, item *entry) {
	slot := natCacheSlot(key)
	hit := t.hits[slot].Load()
	if hit == nil || hit.entry != item {
		return
	}
	t.hits[slot].CompareAndSwap(hit, nil)
}

func (t *Table) Size() int64       { return t.size.Load() }
func (t *Table) MaxEntries() int64 { return t.maxEntries }
func (t *Table) Rejected() uint64  { return t.rejected.Load() }

// LocalConnCount returns the table-wide number of transparent local reply
// sockets, including pending creations that have already reserved capacity.
func (t *Table) LocalConnCount() int64 { return t.localConns.Load() }

// LocalConnMax returns the table-wide cap on local reply sockets (0 means
// unbounded, which only tests use).
func (t *Table) LocalConnMax() int { return t.localConnMaxTotal }

// LocalConnRejected returns how many local socket creations were refused
// because the table-wide cap had no free reservation.
func (t *Table) LocalConnRejected() uint64 { return t.localConnRejected.Load() }

// reserveLocalConn atomically accounts for one new local socket, including a
// pending creation, against the table-wide cap.
func (t *Table) reserveLocalConn() bool {
	max := t.localConnMaxTotal
	if max <= 0 {
		t.localConns.Add(1)
		return true
	}
	for {
		n := t.localConns.Load()
		if n >= int64(max) {
			return false
		}
		if t.localConns.CompareAndSwap(n, n+1) {
			return true
		}
	}
}

// GetOrCreateLocalConn uses a close-once promise instead of sync.Cond. A
// waiter cannot miss completion if the creator finishes between lookup and
// waiting, and all waiters observe the same connection or error.
//
// Each transparent per-destination socket carries a blocked read goroutine and
// a receive buffer, so a single long-lived flow talking to many destinations
// must not accumulate them forever. Entries are bounded per flow (LRU
// eviction), by a table-wide cap across flows (pending creations reserve a
// slot before dialing), and idle entries are pruned; eviction closes the
// socket so its reader exits.
//
// remote is a comparable netip.AddrPort so the reply path never formats a
// remote string. maker.MakeLocalConn receives a touch callback bound to the
// created socket, letting the socket's reader refresh lastUsed without a table
// lookup or lock.
func (t *Table) GetOrCreateLocalConn(flow C.UDPNatKey, remote netip.AddrPort, maker C.LocalConnMaker) (*net.UDPConn, error) {
	for {
		entry, exists := t.getEntry(flow)
		if !exists {
			return nil, errors.New("UDP NAT entry no longer exists")
		}
		now := t.now()
		nowTicks := t.localTicks(now)
		var closeList []*net.UDPConn
		entry.localMu.Lock()
		if entry.dead.Load() {
			entry.localMu.Unlock()
			return nil, errors.New("UDP NAT entry no longer exists")
		}
		if lc, loaded := entry.localConns[remote]; loaded {
			lc.touch(nowTicks)
			pruned := entry.pruneLocalLocked(now, nowTicks, t.localConnIdleTTL, t.localConnPruneInterval)
			if n := len(pruned); n > 0 {
				t.localConns.Add(-int64(n))
			}
			conn := lc.conn
			entry.localMu.Unlock()
			closeLocalConns(pruned)
			return conn, nil
		}
		if promise, loaded := entry.localPending[remote]; loaded {
			entry.localMu.Unlock()
			<-promise.done
			return promise.conn, promise.err
		}
		// Reclaim idle sockets on this flow before asking for a global slot;
		// misses used to reserve first and reject at the cap without pruning.
		pruned := entry.pruneLocalLocked(now, nowTicks, t.localConnIdleTTL, t.localConnPruneInterval)
		closeList = append(closeList, pruned...)
		if n := len(pruned); n > 0 {
			t.localConns.Add(-int64(n))
		}
		// A new destination replaces the flow's LRU socket when the flow is
		// already at its per-flow cap, so release that reservation before the
		// global admission check instead of failing it first.
		evicted := 0
		for t.localConnMaxPerFlow > 0 && len(entry.localConns) >= t.localConnMaxPerFlow {
			c := entry.removeOldestLocalLocked()
			if c == nil {
				break
			}
			closeList = append(closeList, c)
			evicted++
		}
		if evicted > 0 {
			t.localConns.Add(-int64(evicted))
		}
		if !t.reserveLocalConn() {
			entry.localMu.Unlock()
			closeLocalConns(closeList)
			// The table-wide cap may be held by expired sockets on flows that
			// receive no existing-destination hits to trigger their own prune.
			if t.reclaimIdleLocalConns(now) {
				continue
			}
			t.localConnRejected.Add(1)
			return nil, C.ErrLocalConnLimit
		}
		if entry.localPending == nil {
			entry.localPending = make(map[netip.AddrPort]*localConnPromise)
		}
		promise := &localConnPromise{done: make(chan struct{})}
		entry.localPending[remote] = promise
		lc := &localConn{}
		touch := func() { lc.touch(t.localTicks(t.now())) }
		// The reservation above accounts for this pending socket; it becomes the
		// stored entry's reservation once maker succeeds, or is released on error.
		entry.localMu.Unlock()

		conn, err := maker.MakeLocalConn(remote, touch)
		if err == nil {
			if current, active := t.getEntry(flow); !active || current != entry {
				_ = conn.Close()
				conn = nil
				err = errors.New("UDP NAT entry closed while creating local connection")
			}
		}

		entry.localMu.Lock()
		if err == nil && entry.dead.Load() {
			_ = conn.Close()
			conn = nil
			err = errors.New("UDP NAT entry closed while creating local connection")
		}
		if err == nil {
			// No concurrent creator exists for this remote: it is guarded by the
			// pending promise above. Update the time again so a slow dial does not
			// start already near its idle expiry.
			now = t.now()
			nowTicks = t.localTicks(now)
			if entry.localConns == nil {
				entry.localConns = make(map[netip.AddrPort]*localConn)
			}
			lc.conn = conn
			lc.touch(nowTicks)
			entry.localConns[remote] = lc
			pruned := entry.pruneLocalLocked(now, nowTicks, t.localConnIdleTTL, t.localConnPruneInterval)
			closeList = append(closeList, pruned...)
			evicted := 0
			for t.localConnMaxPerFlow > 0 && len(entry.localConns) > t.localConnMaxPerFlow {
				c := entry.removeOldestLocalLocked()
				if c == nil {
					break
				}
				closeList = append(closeList, c)
				evicted++
			}
			if n := len(pruned) + evicted; n > 0 {
				t.localConns.Add(-int64(n))
			}
		} else {
			t.localConns.Add(-1)
		}
		promise.conn, promise.err = conn, err
		delete(entry.localPending, remote)
		close(promise.done)
		entry.localMu.Unlock()
		closeLocalConns(closeList)
		return conn, err
	}
}

func (t *Table) RangeForLocalConn(flow C.UDPNatKey, f func(key netip.AddrPort, value *net.UDPConn) bool) {
	entry, exist := t.getEntry(flow)
	if !exist {
		return
	}
	entry.localMu.Lock()
	if len(entry.localConns) == 0 {
		entry.localMu.Unlock()
		return
	}
	snapshot := make(map[netip.AddrPort]*net.UDPConn, len(entry.localConns))
	for remote, lc := range entry.localConns {
		snapshot[remote] = lc.conn
	}
	entry.localMu.Unlock()
	for remote, conn := range snapshot {
		if !f(remote, conn) {
			return
		}
	}
}

// getEntry uses the last-hit slot before falling back to a full-key xsync
// lookup and primes the slot on a mapping hit.
func (t *Table) getEntry(key C.UDPNatKey) (*entry, bool) {
	slot := natCacheSlot(key)
	if hit := t.hits[slot].Load(); hit != nil && hit.key == key && !hit.entry.dead.Load() {
		return hit.entry, true
	}
	item, loaded := t.mapping.Load(key)
	if loaded {
		t.remember(slot, key, item)
	}
	return item, loaded
}

// pruneLocalLocked drops local sockets idle beyond idleTTL. It is rate limited
// by interval because it is invoked from the per-packet local lookup path.
func (e *entry) pruneLocalLocked(now time.Time, nowTicks int64, idleTTL, interval time.Duration) []*net.UDPConn {
	if !e.lastLocalPrune.IsZero() && interval > 0 && now.Sub(e.lastLocalPrune) < interval {
		return nil
	}
	return e.pruneLocalNowLocked(now, nowTicks, idleTTL)
}

// pruneLocalNowLocked prunes idle sockets without the per-entry rate limit;
// table-wide reclamation uses it when admission pressure stalls at the cap.
func (e *entry) pruneLocalNowLocked(now time.Time, nowTicks int64, idleTTL time.Duration) []*net.UDPConn {
	e.lastLocalPrune = now
	if idleTTL <= 0 || len(e.localConns) == 0 {
		return nil
	}
	nowNano := nowTicks
	ttl := idleTTL.Nanoseconds()
	var evicted []*net.UDPConn
	for remote, lc := range e.localConns {
		if nowNano-lc.lastUsed.Load() >= ttl {
			evicted = append(evicted, lc.conn)
			delete(e.localConns, remote)
		}
	}
	return evicted
}

// reclaimIdleLocalConns scans all NAT flows for sockets idle beyond the TTL
// when a reservation is refused at the table-wide cap. It is serialized and
// throttled by localConnPruneInterval so saturated-but-active tables do not
// scan on every rejected datagram. Returns true when at least one socket was
// released.
func (t *Table) reclaimIdleLocalConns(now time.Time) bool {
	t.localSweepMu.Lock()
	defer t.localSweepMu.Unlock()
	if !t.lastLocalSweep.IsZero() && t.localConnPruneInterval > 0 && now.Sub(t.lastLocalSweep) < t.localConnPruneInterval {
		return false
	}
	t.lastLocalSweep = now
	nowTicks := t.localTicks(now)
	freed := 0
	var closeList []*net.UDPConn
	t.mapping.Range(func(_ C.UDPNatKey, entry *entry) bool {
		if entry == nil {
			return true
		}
		entry.localMu.Lock()
		if entry.dead.Load() {
			entry.localMu.Unlock()
			return true
		}
		conns := entry.pruneLocalNowLocked(now, nowTicks, t.localConnIdleTTL)
		entry.localMu.Unlock()
		if len(conns) > 0 {
			freed += len(conns)
			t.localConns.Add(-int64(len(conns)))
			closeList = append(closeList, conns...)
		}
		return true
	})
	closeLocalConns(closeList)
	return freed > 0
}

func (e *entry) removeOldestLocalLocked() *net.UDPConn {
	var (
		oldestRemote netip.AddrPort
		oldest       *localConn
		oldestUsed   int64
	)
	for remote, lc := range e.localConns {
		used := lc.lastUsed.Load()
		if oldest == nil || used < oldestUsed {
			oldestRemote = remote
			oldest = lc
			oldestUsed = used
		}
	}
	if oldest == nil {
		return nil
	}
	delete(e.localConns, oldestRemote)
	return oldest.conn
}

func (e *entry) takeLocalConns() []*net.UDPConn {
	e.localMu.Lock()
	defer e.localMu.Unlock()
	if len(e.localConns) == 0 {
		return nil
	}
	conns := make([]*net.UDPConn, 0, len(e.localConns))
	for remote, lc := range e.localConns {
		delete(e.localConns, remote)
		conns = append(conns, lc.conn)
	}
	return conns
}

func closeLocalConns(conns []*net.UDPConn) {
	for _, conn := range conns {
		if conn != nil {
			_ = conn.Close()
		}
	}
}

// New returns a bounded UDP NAT table. The optional limit is intended for
// tests; production uses a lower default under with_low_memory.
func New(limit ...int) *Table {
	maxEntries := int64(8192)
	localConnMaxTotal := defaultLocalConnMaxTotal
	if features.WithLowMemory {
		maxEntries = 2048
		localConnMaxTotal = defaultLocalConnMaxTotalLowMemory
	}
	if len(limit) > 0 && limit[0] > 0 {
		maxEntries = int64(limit[0])
	}
	return &Table{
		maxEntries:             maxEntries,
		hits:                   make([]atomic.Pointer[lastHit], natHitSlots),
		localConnMaxPerFlow:    defaultLocalConnMaxPerFlow,
		localConnMaxTotal:      localConnMaxTotal,
		localConnIdleTTL:       defaultLocalConnIdleTTL,
		localConnPruneInterval: defaultLocalConnPruneEvery,
		now:                    time.Now,
		clockEpoch:             time.Now(),
	}
}
