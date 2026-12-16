package fakeip

import (
	"fmt"
	"net/netip"
	"path/filepath"
	"testing"
	"time"

	"github.com/Miku0139oao/aster-core/component/profile/cachefile"

	"github.com/metacubex/bbolt"
	"github.com/stretchr/testify/assert"
)

func newStatsCachefileStore(t *testing.T, prefixStr string) (*Pool, *cachefileStore, *cachefile.CacheFile) {
	t.Helper()
	db, err := bbolt.Open(filepath.Join(t.TempDir(), "cache.db"), 0o666, &bbolt.Options{Timeout: time.Second})
	if err != nil {
		t.Fatalf("open cache db: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	cache := &cachefile.CacheFile{DB: db}
	prefix := netip.MustParsePrefix(prefixStr)
	pool, err := New(Options{IPNet: prefix, Size: 1000})
	if err != nil {
		t.Fatalf("new pool: %v", err)
	}
	store := newCachefileStore(cache, prefix)
	pool.store = store
	return pool, store, cache
}

// TestCachefileStoreWarmLookupsDoNotOpenBboltTx pins that repeated lookups and
// reverse lookups are served from the in-memory index without a bbolt read
// transaction (the pool mutex is also read-mostly now).
func TestCachefileStoreWarmLookupsDoNotOpenBboltTx(t *testing.T) {
	pool, store, cache := newStatsCachefileStore(t, "198.18.0.0/16")

	ip := pool.Lookup("warm.example.com")
	if err := store.Sync(); err != nil {
		t.Fatalf("Sync: %v", err)
	}
	assert.Equal(t, "warm.example.com", mustLookBack(t, pool, ip))

	before := cache.DB.Stats()
	for i := 0; i < 1000; i++ {
		if got := pool.Lookup("warm.example.com"); got != ip {
			t.Fatalf("Lookup = %v, want %v", got, ip)
		}
		if host, ok := pool.LookBack(ip); !ok || host != "warm.example.com" {
			t.Fatalf("LookBack = %q,%v", host, ok)
		}
		if !pool.Exist(ip) {
			t.Fatal("Exist = false for live mapping")
		}
	}
	after := cache.DB.Stats()
	assert.Equal(t, before.TxN, after.TxN, "warm lookups must not open bbolt read transactions")
	assert.Equal(t, before.TxStats.Write, after.TxStats.Write, "warm lookups must not write")

	// With the DB closed, an index hit must still answer both directions.
	if err := cache.DB.Close(); err != nil {
		t.Fatalf("close cache db: %v", err)
	}
	if got := pool.Lookup("warm.example.com"); got != ip {
		t.Fatalf("Lookup after DB close = %v, want %v (index hit)", got, ip)
	}
	if host, ok := pool.LookBack(ip); !ok || host != "warm.example.com" {
		t.Fatalf("LookBack after DB close = %q,%v", host, ok)
	}
}

// TestCachefileStoreColdReadThroughCachesDBEntry covers read-through after the
// index is cold: one bbolt read per direction fills the index and later
// queries stay local.
func TestCachefileStoreColdReadThroughCachesDBEntry(t *testing.T) {
	pool, _, cache := newStatsCachefileStore(t, "198.18.0.0/16")

	seeded := netip.MustParseAddr("198.18.0.5")
	raw := cache.FakeIpStore()
	raw.PutPair("seed.example.com", seeded)

	before := cache.DB.Stats()
	if got := pool.Lookup("seed.example.com"); got != seeded {
		t.Fatalf("Lookup = %v, want seeded %v", got, seeded)
	}
	afterLookup := cache.DB.Stats()
	assert.Equal(t, before.TxN+1, afterLookup.TxN, "cold host lookup should read through once")

	if host, ok := pool.LookBack(seeded); !ok || host != "seed.example.com" {
		t.Fatalf("LookBack = %q,%v", host, ok)
	}
	warm := cache.DB.Stats()
	assert.Equal(t, afterLookup.TxN+1, warm.TxN, "cold reverse lookup should read through once")

	for i := 0; i < 100; i++ {
		if got := pool.Lookup("seed.example.com"); got != seeded {
			t.Fatalf("Lookup = %v, want %v", got, seeded)
		}
		if host, ok := pool.LookBack(seeded); !ok || host != "seed.example.com" {
			t.Fatalf("LookBack = %q,%v", host, ok)
		}
	}
	assert.Equal(t, warm.TxN, cache.DB.Stats().TxN, "cached entries must not re-read bbolt")
}

// TestCachefileStoreWriteBehindCoalescesBatch pins that mappings become visible
// in memory immediately while persistent writes are batched into one commit.
func TestCachefileStoreWriteBehindCoalescesBatch(t *testing.T) {
	pool, store, cache := newStatsCachefileStore(t, "198.18.0.0/16")
	store.flushDelay = time.Hour // keep the timer out of the test window

	before := cache.DB.Stats()
	allocated := make(map[string]netip.Addr, 100)
	for i := 0; i < 100; i++ {
		host := fmt.Sprintf("batch-%d.example.com", i)
		ip := pool.Lookup(host)
		allocated[host] = ip
		if got, ok := pool.LookBack(ip); !ok || got != host {
			t.Fatalf("LookBack(%v) = %q,%v; want %s", ip, got, ok, host)
		}
	}
	mid := cache.DB.Stats()
	assert.Equal(t, before.TxStats.Write, mid.TxStats.Write, "writes must be deferred")

	if _, ok := cache.FakeIpStore().GetByHost("batch-0.example.com"); ok {
		t.Fatal("deferred mapping must not be visible in bbolt before flush")
	}

	if err := store.Sync(); err != nil {
		t.Fatalf("Sync: %v", err)
	}
	after := cache.DB.Stats()
	writeDelta := after.TxStats.Write - before.TxStats.Write
	assert.Greater(t, writeDelta, int64(0), "Sync must commit queued mappings")
	// 100 separate commits would write at least two meta/data writes each;
	// one coalesced transaction only writes the touched pages plus the meta.
	assert.Less(t, writeDelta, int64(50), "mappings should coalesce into one bbolt update")

	raw := cache.FakeIpStore()
	for host, ip := range allocated {
		got, ok := raw.GetByHost(host)
		if !ok || got != ip {
			t.Fatalf("persisted GetByHost(%s) = %v,%v; want %v", host, got, ok, ip)
		}
		if gotHost, ok := raw.GetByIP(ip); !ok || gotHost != host {
			t.Fatalf("persisted GetByIP(%v) = %q,%v; want %s", ip, gotHost, ok, host)
		}
	}
}

// TestCachefileStoreReadThroughDoesNotResurrectPendingPutPairOldHost pins that
// a cold host lookup cannot cache the stale forward mapping that a queued
// PutPair is about to delete from bbolt when an IP is reassigned.
func TestCachefileStoreReadThroughDoesNotResurrectPendingPutPairOldHost(t *testing.T) {
	_, store, cache := newStatsCachefileStore(t, "198.18.0.0/16")
	store.flushDelay = time.Hour

	ip := netip.MustParseAddr("198.18.0.9")
	raw := cache.FakeIpStore()
	raw.PutPair("old.example.com", ip)

	store.PutPair("replacement.example.com", ip)
	if _, ok := store.GetByHost("old.example.com"); ok {
		t.Fatal("old host was served from the stale persisted mapping while its cleanup was pending")
	}
	if _, ok := store.GetByHost("replacement.example.com"); !ok {
		t.Fatal("replacement host missing from in-memory index")
	}
	// The persisted cleanup has not been flushed yet; the miss must come from
	// the tombstone rather than from the DB (which still holds old.example.com).
	if got, ok := raw.GetByHost("old.example.com"); !ok || got != ip {
		t.Fatalf("test setup: persisted old mapping = %v,%v; want %v", got, ok, ip)
	}

	if err := store.Sync(); err != nil {
		t.Fatalf("Sync: %v", err)
	}
	if _, ok := raw.GetByHost("old.example.com"); ok {
		t.Fatal("old host persisted mapping survived PutPair cleanup")
	}
	if got, ok := raw.GetByHost("replacement.example.com"); !ok || got != ip {
		t.Fatalf("persisted replacement = %v,%v; want %v", got, ok, ip)
	}
}

// TestCachefileStoreFlushDropsPendingAndResetsIndex pins FlushFakeIP: queued
// writes must not resurrect after the bucket was cleared.
func TestCachefileStoreFlushDropsPendingAndResetsIndex(t *testing.T) {
	pool, store, cache := newStatsCachefileStore(t, "198.18.0.0/16")
	store.flushDelay = time.Hour

	ip := pool.Lookup("flush.example.com")
	if err := store.FlushFakeIP(); err != nil {
		t.Fatalf("FlushFakeIP: %v", err)
	}
	if host, ok := pool.LookBack(ip); ok {
		t.Fatalf("LookBack after flush = %q,%v; want miss", host, ok)
	}
	_ = store.Sync()
	if ip, ok := cache.FakeIpStore().GetByHost("flush.example.com"); ok {
		t.Fatalf("flushed mapping resurrected in bbolt as %v", ip)
	}
	if host, ok := cache.FakeIpStore().GetByIP(ip); ok {
		t.Fatalf("flushed reverse mapping resurrected in bbolt as %q", host)
	}
}

func TestCachefileStoreClearsNegativeEntriesWithoutUnboundedOrderGrowth(t *testing.T) {
	_, store, _ := newStatsCachefileStore(t, "198.18.0.0/16")
	t.Cleanup(func() { _ = store.Sync() })

	for i := 0; i < 5000; i++ {
		host := fmt.Sprintf("neg-%d.example.com", i)
		ip := netip.AddrFrom4([4]byte{198, 18, byte(i >> 8), byte(i)})
		if _, ok := store.GetByHost(host); ok {
			t.Fatalf("unexpected host hit for %s", host)
		}
		if _, ok := store.GetByIP(ip); ok {
			t.Fatalf("unexpected IP hit for %s", ip)
		}
		store.PutPair(host, ip)
	}

	store.mu.RLock()
	hostOrder := len(store.negHostList) - store.negHostHead
	ipOrder := len(store.negOrder) - store.negHead
	hostNeg, ipNeg := len(store.negHost), len(store.negativeIP)
	store.mu.RUnlock()
	assert.Zero(t, hostNeg)
	assert.Zero(t, ipNeg)
	assert.LessOrEqual(t, hostOrder, 2*hostNeg+64, "cleared negative host order must stay bounded")
	assert.LessOrEqual(t, ipOrder, 2*ipNeg+64, "cleared negative IP order must stay bounded")
}

func TestCachefileStoreEmptyHostDoesNotPoisonWriteBehindBatch(t *testing.T) {
	_, store, cache := newStatsCachefileStore(t, "198.18.0.0/16")
	store.flushDelay = time.Hour

	emptyIP := netip.MustParseAddr("198.18.0.4")
	validIP := netip.MustParseAddr("198.18.0.5")
	store.PutPair("", emptyIP)
	store.PutPair("batch.example.com", validIP)
	if err := store.Sync(); err != nil {
		t.Fatalf("Sync: %v", err)
	}
	raw := cache.FakeIpStore()
	if got, ok := raw.GetByHost("batch.example.com"); !ok || got != validIP {
		t.Fatalf("persisted mapping after empty-host batch = %v,%v; want %v", got, ok, validIP)
	}
	if host, ok := raw.GetByIP(validIP); !ok || host != "batch.example.com" {
		t.Fatalf("persisted reverse mapping = %q,%v", host, ok)
	}
}
