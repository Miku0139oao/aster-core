package fakeip

import (
	"errors"
	"net/netip"
	"strings"
	"sync"

	"github.com/Miku0139oao/aster-core/component/profile/cachefile"

	"go4.org/netipx"
)

const (
	offsetKey = "key-offset-fake-ip"
	cycleKey  = "key-cycle-fake-ip"
)

type store interface {
	GetByHost(host string) (netip.Addr, bool)
	PutByHost(host string, ip netip.Addr)
	GetByIP(ip netip.Addr) (string, bool)
	PutByIP(ip netip.Addr, host string)
	DelByIP(ip netip.Addr)
	Exist(ip netip.Addr) bool
	CloneTo(store)
	FlushFakeIP() error
}

// Pool is an implementation about fake ip generator without storage
type Pool struct {
	gateway netip.Addr
	first   netip.Addr
	last    netip.Addr
	offset  netip.Addr
	cycle   bool
	mux     sync.RWMutex
	ipnet   netip.Prefix
	store   store
}

// Lookup return a fake ip with host
func (p *Pool) Lookup(host string) netip.Addr {
	// RFC4343: DNS Case Insensitive, we SHOULD return result with all cases.
	host = strings.ToLower(host)

	// Existing bindings only need a shared lock so concurrent DNS queries do
	// not serialize behind one exclusive pool mutex.
	p.mux.RLock()
	ip, exist := p.store.GetByHost(host)
	if exist && p.inRange(ip) {
		p.mux.RUnlock()
		return ip
	}
	p.mux.RUnlock()

	p.mux.Lock()
	defer p.mux.Unlock()
	if ip, exist = p.store.GetByHost(host); exist {
		if p.inRange(ip) {
			return ip
		}
		// A persisted binding from another range must not be handed out:
		// IsFakeIP would reject it and the TUN would treat it as real.
		p.store.DelByIP(ip)
	}

	ip = p.get(host)
	if _, paired := p.store.(pairStore); !paired {
		p.store.PutByHost(host, ip)
	}
	return ip
}

// inRange reports whether ip belongs to the allocation window of the pool.
func (p *Pool) inRange(ip netip.Addr) bool {
	return !ip.Less(p.first) && ip.Less(p.last)
}

// LookBack return host with the fake ip
func (p *Pool) LookBack(ip netip.Addr) (string, bool) {
	p.mux.RLock()
	defer p.mux.RUnlock()

	return p.store.GetByIP(ip)
}

// Exist returns if given ip exists in fake-ip pool
func (p *Pool) Exist(ip netip.Addr) bool {
	p.mux.RLock()
	defer p.mux.RUnlock()

	return p.store.Exist(ip)
}

// Gateway return gateway ip
func (p *Pool) Gateway() netip.Addr {
	return p.gateway
}

// Broadcast return the last ip
func (p *Pool) Broadcast() netip.Addr {
	return p.last
}

// IPNet return raw ipnet
func (p *Pool) IPNet() netip.Prefix {
	return p.ipnet
}

// CloneFrom clone cache from old pool
func (p *Pool) CloneFrom(o *Pool) {
	if o == nil || p == o {
		return
	}
	// Preserve offset/cycle so a config reload does not restart allocation at
	// first and evict live fake-ip bindings while free addresses remain.
	o.mux.Lock()
	defer o.mux.Unlock()
	p.mux.Lock()
	defer p.mux.Unlock()
	o.store.CloneTo(p.store)
	// The allocation state only matches the cloned entries if both pools cover
	// the same range; otherwise o.offset can land outside p's range and new
	// allocations would be rejected by IsFakeIP.
	if o.first == p.first && o.last == p.last {
		p.offset, p.cycle = o.offset, o.cycle
	} else {
		// The address space changed, so the cloned host->ip entries no longer
		// belong to this pool. Drop them and start allocating from the new
		// first address: keeping them would make Lookup return an address that
		// IsFakeIP rejects, and the TUN would treat it as a real destination.
		p.store.FlushFakeIP()
		p.offset = p.first.Prev()
		p.cycle = false
	}
}

type pairStore interface {
	PutPair(host string, ip netip.Addr)
}

func (p *Pool) get(host string) netip.Addr {
	p.offset = p.offset.Next()

	if !p.offset.Less(p.last) {
		p.cycle = true
		p.offset = p.first
	}

	if pair, ok := p.store.(pairStore); ok {
		pair.PutPair(host, p.offset)
		return p.offset
	}

	if p.cycle || p.store.Exist(p.offset) {
		p.store.DelByIP(p.offset)
	}

	p.store.PutByIP(p.offset, host)
	return p.offset
}

func (p *Pool) FlushFakeIP() error {
	p.mux.Lock()
	defer p.mux.Unlock()

	err := p.store.FlushFakeIP()
	if err == nil {
		p.cycle = false
		p.offset = p.first.Prev()
	}
	return err
}

func (p *Pool) StoreState() {
	p.mux.Lock()
	defer p.mux.Unlock()

	if s, ok := p.store.(*cachefileStore); ok {
		s.PutByHost(offsetKey, p.offset)
		if p.cycle {
			s.PutByHost(cycleKey, p.offset)
		}
		// Persist queued mapping writes with the allocation state; StoreState
		// is the shutdown hook and must not leave a write-behind batch unsaved.
		_ = s.Sync()
	}
}

func (p *Pool) restoreState() {
	if s, ok := p.store.(*cachefileStore); ok {
		// Drop persisted bindings outside the current allocation window before
		// restoring the offset: an unclean shutdown or a narrowed range can
		// leave host->IP pairs that IsFakeIP rejects. Sentinel keys are kept.
		_ = s.cache.PurgeOutOfRange(p.first, p.last, offsetKey, cycleKey)

		if _, exist := s.GetByHost(cycleKey); exist {
			p.cycle = true
		}

		if offset, exist := s.GetByHost(offsetKey); exist {
			if p.ipnet.Contains(offset) {
				p.offset = offset
			} else {
				_ = p.FlushFakeIP()
			}
		} else if s.Exist(p.first) {
			_ = p.FlushFakeIP()
		}
	}
}

type Options struct {
	IPNet netip.Prefix

	// Size sets the maximum number of entries in memory
	// and does not work if Persistence is true
	Size int

	// Persistence will save the data to disk.
	// Size will not work and record will be fully stored.
	Persistence bool
}

// New return Pool instance
func New(options Options) (*Pool, error) {
	var (
		hostAddr = options.IPNet.Masked().Addr()
		gateway  = hostAddr.Next()
		first    = gateway.Next().Next().Next() // default start with 198.18.0.4
		last     = netipx.PrefixLastIP(options.IPNet)
	)

	if !options.IPNet.IsValid() || !first.IsValid() || !first.Less(last) {
		return nil, errors.New("ipnet don't have valid ip")
	}

	pool := &Pool{
		gateway: gateway,
		first:   first,
		last:    last,
		offset:  first.Prev(),
		cycle:   false,
		ipnet:   options.IPNet,
	}
	if options.Persistence {
		cache := cachefile.Cache()
		if cache != nil && cache.DB != nil {
			pool.store = newCachefileStore(cache, options.IPNet)
		} else {
			// Persistence requested but the cache file is unavailable: fall
			// back to an in-memory store so repeated Lookups for the same host
			// return a stable address instead of allocating (and logging a
			// failed write) forever.
			pool.store = newMemoryStore(options.Size)
		}
	} else {
		pool.store = newMemoryStore(options.Size)
	}

	pool.restoreState()

	return pool, nil
}
