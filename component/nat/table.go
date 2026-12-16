package nat

import (
	"errors"
	"net"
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
	defaultLocalConnMaxPerFlow = 256
	defaultLocalConnIdleTTL    = 2 * time.Minute
	defaultLocalConnPruneEvery = 30 * time.Second
)

type Table struct {
	mapping                xsync.Map[C.UDPNatKey, *entry]
	hits                   []atomic.Pointer[lastHit]
	maxEntries             int64
	size                   atomic.Int64
	rejected               atomic.Uint64
	localConnMaxPerFlow    int
	localConnIdleTTL       time.Duration
	localConnPruneInterval time.Duration
	now                    func() time.Time
}

type lastHit struct {
	key   C.UDPNatKey
	entry *entry
}

type entry struct {
	PacketSender   C.PacketSender
	dead           atomic.Bool
	localMu        sync.Mutex
	localConns     map[string]*localConn
	localPending   map[string]*localConnPromise
	lastLocalPrune time.Time
}

type localConn struct {
	conn     *net.UDPConn
	lastUsed time.Time
}

type localConnPromise struct {
	done chan struct{}
	conn *net.UDPConn
	err  error
}

func natCacheSlot(key C.UDPNatKey) uint {
	// Client source ports are the NAT key's hot discriminator and need no extra
	// hashing. Full-key equality still rejects a slot occupant from another flow.
	if key.AddrPort.IsValid() {
		return uint(key.AddrPort.Port()) & (natHitSlots - 1)
	}
	if n := len(key.Raw); n > 0 {
		// Raw keys start with a nearly constant prefix (UUIDs, listener ids,
		// protocol tags), so the whole string must select the slot.
		return uint(utils.MapHashComparable(key.Raw)) & (natHitSlots - 1)
	}
	return uint(key.IngressType) & (natHitSlots - 1)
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
		closeLocalConns(item.takeLocalConns())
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

// GetOrCreateLocalConn uses a close-once promise instead of sync.Cond. A
// waiter cannot miss completion if the creator finishes between lookup and
// waiting, and all waiters observe the same connection or error.
//
// Each transparent per-destination socket carries a blocked read goroutine and
// a receive buffer, so a single long-lived flow talking to many destinations
// must not accumulate them forever. Entries are bounded per flow (LRU eviction)
// and idle entries are pruned; eviction closes the socket so its reader exits.
func (t *Table) GetOrCreateLocalConn(flow C.UDPNatKey, remote string, maker func() (*net.UDPConn, error)) (*net.UDPConn, error) {
	entry, exists := t.getEntry(flow)
	if !exists {
		return nil, errors.New("UDP NAT entry no longer exists")
	}
	now := t.now()
	var closeList []*net.UDPConn
	entry.localMu.Lock()
	if entry.dead.Load() {
		entry.localMu.Unlock()
		return nil, errors.New("UDP NAT entry no longer exists")
	}
	if lc, loaded := entry.localConns[remote]; loaded {
		lc.lastUsed = now
		closeList = entry.pruneLocalLocked(now, t.localConnIdleTTL, t.localConnPruneInterval)
		conn := lc.conn
		entry.localMu.Unlock()
		closeLocalConns(closeList)
		return conn, nil
	}
	if promise, loaded := entry.localPending[remote]; loaded {
		entry.localMu.Unlock()
		<-promise.done
		return promise.conn, promise.err
	}
	if entry.localPending == nil {
		entry.localPending = make(map[string]*localConnPromise)
	}
	promise := &localConnPromise{done: make(chan struct{})}
	entry.localPending[remote] = promise
	entry.localMu.Unlock()

	conn, err := maker()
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
		if entry.localConns == nil {
			entry.localConns = make(map[string]*localConn)
		}
		entry.localConns[remote] = &localConn{conn: conn, lastUsed: now}
		closeList = entry.pruneLocalLocked(now, t.localConnIdleTTL, t.localConnPruneInterval)
		for t.localConnMaxPerFlow > 0 && len(entry.localConns) > t.localConnMaxPerFlow {
			evicted := entry.removeOldestLocalLocked()
			if evicted == nil {
				break
			}
			closeList = append(closeList, evicted)
		}
	}
	promise.conn, promise.err = conn, err
	delete(entry.localPending, remote)
	close(promise.done)
	entry.localMu.Unlock()
	closeLocalConns(closeList)
	return conn, err
}

// TouchLocalConn refreshes the idle timestamp of an active local socket. It is
// called on reads from the transparent socket as well as through
// GetOrCreateLocalConn, so a destination that is still sending or receiving is
// not pruned while a sibling destination is idle.
func (t *Table) TouchLocalConn(flow C.UDPNatKey, remote string) {
	entry, exist := t.getEntry(flow)
	if !exist {
		return
	}
	now := t.now()
	entry.localMu.Lock()
	if lc, loaded := entry.localConns[remote]; loaded {
		lc.lastUsed = now
	}
	entry.localMu.Unlock()
}

func (t *Table) RangeForLocalConn(flow C.UDPNatKey, f func(key string, value *net.UDPConn) bool) {
	entry, exist := t.getEntry(flow)
	if !exist {
		return
	}
	entry.localMu.Lock()
	if len(entry.localConns) == 0 {
		entry.localMu.Unlock()
		return
	}
	snapshot := make(map[string]*net.UDPConn, len(entry.localConns))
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

func (t *Table) getEntry(key C.UDPNatKey) (*entry, bool) {
	return t.mapping.Load(key)
}

// pruneLocalLocked drops local sockets idle beyond idleTTL. It is rate limited
// by interval because it is invoked from the per-packet local lookup path.
func (e *entry) pruneLocalLocked(now time.Time, idleTTL, interval time.Duration) []*net.UDPConn {
	if !e.lastLocalPrune.IsZero() && interval > 0 && now.Sub(e.lastLocalPrune) < interval {
		return nil
	}
	e.lastLocalPrune = now
	if idleTTL <= 0 || len(e.localConns) == 0 {
		return nil
	}
	var evicted []*net.UDPConn
	for remote, lc := range e.localConns {
		if now.Sub(lc.lastUsed) >= idleTTL {
			evicted = append(evicted, lc.conn)
			delete(e.localConns, remote)
		}
	}
	return evicted
}

func (e *entry) removeOldestLocalLocked() *net.UDPConn {
	var (
		oldestRemote string
		oldest       *localConn
	)
	for remote, lc := range e.localConns {
		if oldest == nil || lc.lastUsed.Before(oldest.lastUsed) {
			oldestRemote = remote
			oldest = lc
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
	if features.WithLowMemory {
		maxEntries = 2048
	}
	if len(limit) > 0 && limit[0] > 0 {
		maxEntries = int64(limit[0])
	}
	return &Table{
		maxEntries:             maxEntries,
		hits:                   make([]atomic.Pointer[lastHit], natHitSlots),
		localConnMaxPerFlow:    defaultLocalConnMaxPerFlow,
		localConnIdleTTL:       defaultLocalConnIdleTTL,
		localConnPruneInterval: defaultLocalConnPruneEvery,
		now:                    time.Now,
	}
}
