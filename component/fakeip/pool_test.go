package fakeip

import (
	"fmt"
	"net/netip"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/Miku0139oao/aster-core/component/profile/cachefile"

	"github.com/metacubex/bbolt"
	"github.com/stretchr/testify/assert"
)

func createPools(options Options) ([]*Pool, string, error) {
	pool, err := New(options)
	if err != nil {
		return nil, "", err
	}
	filePool, tempfile, err := createCachefileStore(options)
	if err != nil {
		return nil, "", err
	}

	return []*Pool{pool, filePool}, tempfile, nil
}

func createCachefileStore(options Options) (*Pool, string, error) {
	pool, err := New(options)
	if err != nil {
		return nil, "", err
	}
	f, err := os.CreateTemp("", "mihomo")
	if err != nil {
		return nil, "", err
	}

	db, err := bbolt.Open(f.Name(), 0o666, &bbolt.Options{Timeout: time.Second, NoStatistics: true})
	if err != nil {
		return nil, "", err
	}

	pool.store = newCachefileStore(&cachefile.CacheFile{DB: db}, options.IPNet)
	return pool, f.Name(), nil
}

func TestPool_Basic(t *testing.T) {
	ipnet := netip.MustParsePrefix("192.168.0.0/28")
	pools, tempfile, err := createPools(Options{
		IPNet: ipnet,
		Size:  10,
	})
	assert.Nil(t, err)
	defer os.Remove(tempfile)

	for _, pool := range pools {
		first := pool.Lookup("foo.com")
		last := pool.Lookup("bar.com")
		bar, exist := pool.LookBack(last)

		assert.Equal(t, first, netip.AddrFrom4([4]byte{192, 168, 0, 4}))
		assert.Equal(t, pool.Lookup("foo.com"), netip.AddrFrom4([4]byte{192, 168, 0, 4}))
		assert.Equal(t, last, netip.AddrFrom4([4]byte{192, 168, 0, 5}))
		assert.True(t, exist)
		assert.Equal(t, bar, "bar.com")
		assert.Equal(t, pool.Gateway(), netip.AddrFrom4([4]byte{192, 168, 0, 1}))
		assert.Equal(t, pool.Broadcast(), netip.AddrFrom4([4]byte{192, 168, 0, 15}))
		assert.Equal(t, pool.IPNet().String(), ipnet.String())
		assert.True(t, pool.Exist(netip.AddrFrom4([4]byte{192, 168, 0, 5})))
		assert.False(t, pool.Exist(netip.AddrFrom4([4]byte{192, 168, 0, 6})))
		assert.False(t, pool.Exist(netip.MustParseAddr("::1")))
	}
}

func TestPool_BasicV6(t *testing.T) {
	ipnet := netip.MustParsePrefix("2001:4860:4860::8888/118")
	pools, tempfile, err := createPools(Options{
		IPNet: ipnet,
		Size:  10,
	})
	assert.Nil(t, err)
	defer os.Remove(tempfile)

	for _, pool := range pools {
		first := pool.Lookup("foo.com")
		last := pool.Lookup("bar.com")
		bar, exist := pool.LookBack(last)

		assert.Equal(t, first, netip.MustParseAddr("2001:4860:4860:0000:0000:0000:0000:8804"))
		assert.Equal(t, pool.Lookup("foo.com"), netip.MustParseAddr("2001:4860:4860:0000:0000:0000:0000:8804"))
		assert.Equal(t, last, netip.MustParseAddr("2001:4860:4860:0000:0000:0000:0000:8805"))
		assert.True(t, exist)
		assert.Equal(t, bar, "bar.com")
		assert.Equal(t, pool.Gateway(), netip.MustParseAddr("2001:4860:4860:0000:0000:0000:0000:8801"))
		assert.Equal(t, pool.Broadcast(), netip.MustParseAddr("2001:4860:4860:0000:0000:0000:0000:8bff"))
		assert.Equal(t, pool.IPNet().String(), ipnet.String())
		assert.True(t, pool.Exist(netip.MustParseAddr("2001:4860:4860:0000:0000:0000:0000:8805")))
		assert.False(t, pool.Exist(netip.MustParseAddr("2001:4860:4860:0000:0000:0000:0000:8806")))
		assert.False(t, pool.Exist(netip.MustParseAddr("127.0.0.1")))
	}
}

func TestPool_Case_Insensitive(t *testing.T) {
	ipnet := netip.MustParsePrefix("192.168.0.1/29")
	pools, tempfile, err := createPools(Options{
		IPNet: ipnet,
		Size:  10,
	})
	assert.Nil(t, err)
	defer os.Remove(tempfile)

	for _, pool := range pools {
		first := pool.Lookup("foo.com")
		last := pool.Lookup("Foo.Com")
		foo, exist := pool.LookBack(last)

		assert.Equal(t, first, pool.Lookup("Foo.Com"))
		assert.Equal(t, pool.Lookup("fOo.cOM"), first)
		assert.True(t, exist)
		assert.Equal(t, foo, "foo.com")
	}
}

func TestPool_CycleUsed(t *testing.T) {
	ipnet := netip.MustParsePrefix("192.168.0.16/28")
	pools, tempfile, err := createPools(Options{
		IPNet: ipnet,
		Size:  10,
	})
	assert.Nil(t, err)
	defer os.Remove(tempfile)

	for _, pool := range pools {
		foo := pool.Lookup("foo.com")
		bar := pool.Lookup("bar.com")
		for i := 0; i < 9; i++ {
			pool.Lookup(fmt.Sprintf("%d.com", i))
		}
		baz := pool.Lookup("baz.com")
		next := pool.Lookup("foo.com")
		assert.Equal(t, foo, baz)
		assert.Equal(t, next, bar)
	}
}

func TestPool_MaxCacheSize(t *testing.T) {
	ipnet := netip.MustParsePrefix("192.168.0.1/24")
	pool, _ := New(Options{
		IPNet: ipnet,
		Size:  2,
	})

	first := pool.Lookup("foo.com")
	pool.Lookup("bar.com")
	pool.Lookup("baz.com")
	next := pool.Lookup("foo.com")

	assert.NotEqual(t, first, next)
}

func TestPool_DoubleMapping(t *testing.T) {
	ipnet := netip.MustParsePrefix("192.168.0.1/24")
	pool, _ := New(Options{
		IPNet: ipnet,
		Size:  2,
	})

	// fill cache
	fooIP := pool.Lookup("foo.com")
	bazIP := pool.Lookup("baz.com")

	// make foo.com hot
	pool.Lookup("foo.com")

	// should drop baz.com
	barIP := pool.Lookup("bar.com")

	_, fooExist := pool.LookBack(fooIP)
	_, bazExist := pool.LookBack(bazIP)
	_, barExist := pool.LookBack(barIP)

	newBazIP := pool.Lookup("baz.com")

	assert.True(t, fooExist)
	assert.False(t, bazExist)
	assert.True(t, barExist)

	assert.NotEqual(t, bazIP, newBazIP)
}

func TestPool_Clone(t *testing.T) {
	ipnet := netip.MustParsePrefix("192.168.0.1/24")
	pool, _ := New(Options{
		IPNet: ipnet,
		Size:  2,
	})

	first := pool.Lookup("foo.com")
	last := pool.Lookup("bar.com")
	assert.Equal(t, first, netip.AddrFrom4([4]byte{192, 168, 0, 4}))
	assert.Equal(t, last, netip.AddrFrom4([4]byte{192, 168, 0, 5}))

	newPool, _ := New(Options{
		IPNet: ipnet,
		Size:  2,
	})
	newPool.CloneFrom(pool)
	_, firstExist := newPool.LookBack(first)
	_, lastExist := newPool.LookBack(last)
	assert.True(t, firstExist)
	assert.True(t, lastExist)
}

func TestPool_ClonePreservesOffset(t *testing.T) {
	ipnet := netip.MustParsePrefix("192.168.0.1/24")
	pool, err := New(Options{
		IPNet: ipnet,
		Size:  10,
	})
	assert.Nil(t, err)

	first := pool.Lookup("foo.com")
	second := pool.Lookup("bar.com")
	assert.Equal(t, first, netip.AddrFrom4([4]byte{192, 168, 0, 4}))
	assert.Equal(t, second, netip.AddrFrom4([4]byte{192, 168, 0, 5}))

	newPool, err := New(Options{
		IPNet: ipnet,
		Size:  10,
	})
	assert.Nil(t, err)
	newPool.CloneFrom(pool)

	host, exist := newPool.LookBack(first)
	assert.True(t, exist)
	assert.Equal(t, "foo.com", host)

	third := newPool.Lookup("baz.com")
	assert.Equal(t, netip.AddrFrom4([4]byte{192, 168, 0, 6}), third)

	host, exist = newPool.LookBack(first)
	assert.True(t, exist)
	assert.Equal(t, "foo.com", host)
	host, exist = newPool.LookBack(second)
	assert.True(t, exist)
	assert.Equal(t, "bar.com", host)
}

// TestPool_CloneKeepsAllocationState covers the reload path where both pools
// cover the same range: the new pool must continue allocating right after the
// old one instead of overwriting the retained mappings from the start.
func TestPool_CloneKeepsAllocationState(t *testing.T) {
	ipnet := netip.MustParsePrefix("192.168.0.1/24")
	pool, err := New(Options{
		IPNet: ipnet,
		Size:  10,
	})
	assert.Nil(t, err)

	foo := pool.Lookup("foo.com")
	bar := pool.Lookup("bar.com")

	newPool, err := New(Options{
		IPNet: ipnet,
		Size:  10,
	})
	assert.Nil(t, err)
	newPool.CloneFrom(pool)

	// a fresh allocation must not overwrite the retained mappings
	baz := newPool.Lookup("baz.com")
	assert.NotEqual(t, foo, baz)
	assert.NotEqual(t, bar, baz)
	assert.Equal(t, foo, newPool.Lookup("foo.com"))
	assert.Equal(t, bar, newPool.Lookup("bar.com"))
	host, ok := newPool.LookBack(foo)
	assert.True(t, ok)
	assert.Equal(t, "foo.com", host)
}

// TestPool_CloneChangedRangeResetsAllocationState covers a reload that changes
// the fake-ip range: carrying the old offset over would make new allocations
// land outside the new pool, where IsFakeIP rejects them.
func TestPool_CloneChangedRangeResetsAllocationState(t *testing.T) {
	oldNet := netip.MustParsePrefix("10.99.0.0/24")
	pool, err := New(Options{
		IPNet: oldNet,
		Size:  10,
	})
	assert.Nil(t, err)
	for i := 0; i < 10; i++ {
		assert.True(t, oldNet.Contains(pool.Lookup(fmt.Sprintf("old%d.com", i))))
	}

	newNet := netip.MustParsePrefix("198.18.0.0/16")
	newPool, err := New(Options{
		IPNet: newNet,
		Size:  10,
	})
	assert.Nil(t, err)
	newPool.CloneFrom(pool)

	for i := 0; i < 50; i++ {
		ip := newPool.Lookup(fmt.Sprintf("new%d.com", i))
		assert.True(t, newNet.Contains(ip), "allocation %s escaped the new pool %s", ip, newNet)
	}
}

func TestPool_Error(t *testing.T) {
	ipnet := netip.MustParsePrefix("192.168.0.1/31")
	_, err := New(Options{
		IPNet: ipnet,
		Size:  10,
	})

	assert.Error(t, err)
}

func TestPool_FlushFileCache(t *testing.T) {
	ipnet := netip.MustParsePrefix("192.168.0.1/28")
	pools, tempfile, err := createPools(Options{
		IPNet: ipnet,
		Size:  10,
	})
	assert.Nil(t, err)
	defer os.Remove(tempfile)

	for _, pool := range pools {
		foo := pool.Lookup("foo.com")
		bar := pool.Lookup("baz.com")
		bax := pool.Lookup("baz.com")
		fox := pool.Lookup("foo.com")

		err = pool.FlushFakeIP()
		assert.Nil(t, err)

		next := pool.Lookup("baz.com")
		baz := pool.Lookup("foo.com")
		nero := pool.Lookup("foo.com")

		assert.Equal(t, foo, fox)
		assert.Equal(t, foo, next)
		assert.NotEqual(t, foo, baz)
		assert.Equal(t, bar, bax)
		assert.Equal(t, bar, baz)
		assert.NotEqual(t, bar, next)
		assert.Equal(t, baz, nero)
	}
}

func TestPool_FlushMemoryCache(t *testing.T) {
	ipnet := netip.MustParsePrefix("192.168.0.1/28")
	pool, _ := New(Options{
		IPNet: ipnet,
		Size:  10,
	})

	foo := pool.Lookup("foo.com")
	bar := pool.Lookup("baz.com")
	bax := pool.Lookup("baz.com")
	fox := pool.Lookup("foo.com")

	err := pool.FlushFakeIP()
	assert.Nil(t, err)

	next := pool.Lookup("baz.com")
	baz := pool.Lookup("foo.com")
	nero := pool.Lookup("foo.com")

	assert.Equal(t, foo, fox)
	assert.Equal(t, foo, next)
	assert.NotEqual(t, foo, baz)
	assert.Equal(t, bar, bax)
	assert.Equal(t, bar, baz)
	assert.NotEqual(t, bar, next)
	assert.Equal(t, baz, nero)
}

// openPersistentPoolAt creates a cachefile-backed pool over dbPath and runs the
// same restore path as New with Persistence enabled.
func openPersistentPoolAt(t *testing.T, dbPath, prefix string) (*Pool, *cachefile.CacheFile) {
	t.Helper()
	ipnet := netip.MustParsePrefix(prefix)
	db, err := bbolt.Open(dbPath, 0o666, &bbolt.Options{Timeout: time.Second, NoStatistics: true})
	if err != nil {
		t.Fatalf("open cache db: %v", err)
	}
	cache := &cachefile.CacheFile{DB: db}
	pool, err := New(Options{IPNet: ipnet, Size: 10})
	if err != nil {
		_ = db.Close()
		t.Fatalf("new pool: %v", err)
	}
	pool.store = newCachefileStore(cache, ipnet)
	pool.restoreState()
	return pool, cache
}

func closeCacheDB(t *testing.T, cache *cachefile.CacheFile) {
	t.Helper()
	if err := cache.DB.Close(); err != nil {
		t.Fatalf("close cache db: %v", err)
	}
}

func mustLookBack(t *testing.T, pool *Pool, ip netip.Addr) string {
	t.Helper()
	host, ok := pool.LookBack(ip)
	if !ok {
		t.Fatalf("LookBack(%s) missing", ip)
	}
	return host
}

// TestPool_LookupRejectsOutOfRangeCachedIP covers persistent residue in both
// store implementations: a cached address outside the allocation window is
// dropped and reallocated instead of being returned.
func TestPool_LookupRejectsOutOfRangeCachedIP(t *testing.T) {
	memPool, err := New(Options{IPNet: netip.MustParsePrefix("198.18.0.0/16"), Size: 10})
	assert.Nil(t, err)
	dbPath := filepath.Join(t.TempDir(), "cache.db")
	filePool, cache := openPersistentPoolAt(t, dbPath, "198.18.0.0/16")
	t.Cleanup(func() { _ = cache.DB.Close() })

	for name, pool := range map[string]*Pool{"memory": memPool, "cachefile": filePool} {
		t.Run(name, func(t *testing.T) {
			stale := netip.MustParseAddr("10.99.0.4")
			pool.store.PutByHost("stale.example.com", stale)
			pool.store.PutByIP(stale, "stale.example.com")

			got := pool.Lookup("stale.example.com")
			assert.True(t, pool.IPNet().Contains(got), "allocation %s escaped %s", got, pool.IPNet())
			assert.NotEqual(t, stale, got)
			_, staleExist := pool.LookBack(stale)
			assert.False(t, staleExist, "stale reverse mapping must be deleted")
			assert.Equal(t, "stale.example.com", mustLookBack(t, pool, got))

			// The allocation window excludes the broadcast address too.
			broadcast := pool.Broadcast()
			pool.store.PutByHost("broadcast.example.com", broadcast)
			pool.store.PutByIP(broadcast, "broadcast.example.com")

			gotBroadcast := pool.Lookup("broadcast.example.com")
			assert.True(t, pool.IPNet().Contains(gotBroadcast), "allocation %s escaped %s", gotBroadcast, pool.IPNet())
			assert.NotEqual(t, broadcast, gotBroadcast)
			_, broadcastExist := pool.LookBack(broadcast)
			assert.False(t, broadcastExist, "broadcast reverse mapping must be deleted")
		})
	}
}

// TestPool_CloneChangedRangeWithNilCachefile covers an unopenable cache.db:
// with store-fake-ip enabled the cachefile store has a nil DB, and a range
// change must not panic while flushing it.
func TestPool_CloneChangedRangeWithNilCachefile(t *testing.T) {
	oldPool, err := New(Options{IPNet: netip.MustParsePrefix("10.99.0.0/24"), Size: 10})
	assert.Nil(t, err)
	newPool, err := New(Options{IPNet: netip.MustParsePrefix("198.18.0.0/16"), Size: 10})
	assert.Nil(t, err)

	oldPool.store = newCachefileStore(&cachefile.CacheFile{}, oldPool.IPNet())
	newPool.store = newCachefileStore(&cachefile.CacheFile{}, newPool.IPNet())

	assert.NotPanics(t, func() { newPool.restoreState() })
	assert.NotPanics(t, func() { newPool.CloneFrom(oldPool) })

	ip := newPool.Lookup("new.example.com")
	assert.True(t, newPool.IPNet().Contains(ip), "allocation %s escaped %s", ip, newPool.IPNet())
}

// TestPool_PersistentRestoreDropsStaleRange simulates an unclean exit (no
// StoreState) followed by a restart with a different fake-ip range.
func TestPool_PersistentRestoreDropsStaleRange(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "cache.db")

	poolA, cacheA := openPersistentPoolAt(t, dbPath, "10.99.0.0/24")
	oldIP := poolA.Lookup("example.com")
	assert.True(t, poolA.IPNet().Contains(oldIP))
	// No StoreState: simulate an unclean shutdown.
	closeCacheDB(t, cacheA)

	poolB, cacheB := openPersistentPoolAt(t, dbPath, "198.18.0.0/16")
	newIP := poolB.Lookup("example.com")
	assert.True(t, poolB.IPNet().Contains(newIP), "allocation %s escaped %s", newIP, poolB.IPNet())
	assert.NotEqual(t, oldIP, newIP)
	_, oldExist := poolB.LookBack(oldIP)
	assert.False(t, oldExist, "stale binding from the old range survived restore")
	assert.Equal(t, "example.com", mustLookBack(t, poolB, newIP))
	poolB.StoreState()
	closeCacheDB(t, cacheB)

	poolC, cacheC := openPersistentPoolAt(t, dbPath, "198.18.0.0/16")
	defer closeCacheDB(t, cacheC)
	assert.Equal(t, newIP, poolC.Lookup("example.com"))
	assert.Equal(t, "example.com", mustLookBack(t, poolC, newIP))
}

// TestPool_PersistentRestoreNarrowedRangeKeepsInRangeEntries covers a clean
// restart with a narrowed prefix: out-of-window pairs are purged, in-window
// entries and the offset/cycle sentinel keys are preserved.
func TestPool_PersistentRestoreNarrowedRangeKeepsInRangeEntries(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "cache.db")

	poolOld, cacheOld := openPersistentPoolAt(t, dbPath, "10.99.0.0/16")
	inIP := netip.MustParseAddr("10.99.0.4")
	outIP := netip.MustParseAddr("10.99.1.4")
	gatewayIP := netip.MustParseAddr("10.99.0.1")
	poolOld.store.PutByHost("in.example.com", inIP)
	poolOld.store.PutByIP(inIP, "in.example.com")
	poolOld.store.PutByHost("out.example.com", outIP)
	poolOld.store.PutByIP(outIP, "out.example.com")
	poolOld.store.PutByHost("gateway.example.com", gatewayIP)
	poolOld.store.PutByIP(gatewayIP, "gateway.example.com")

	// Persist allocation state (offset and cycle) inside the narrowed prefix.
	poolOld.offset = netip.MustParseAddr("10.99.0.5")
	poolOld.cycle = true
	poolOld.StoreState()
	closeCacheDB(t, cacheOld)

	poolNew, cacheNew := openPersistentPoolAt(t, dbPath, "10.99.0.0/24")
	defer closeCacheDB(t, cacheNew)

	assert.Equal(t, "in.example.com", mustLookBack(t, poolNew, inIP))
	_, outExist := poolNew.LookBack(outIP)
	assert.False(t, outExist, "out-of-prefix entry must be purged")
	_, gatewayExist := poolNew.LookBack(gatewayIP)
	assert.False(t, gatewayExist, "entry outside the allocation window must be purged")

	store := poolNew.store.(*cachefileStore)
	offset, exist := store.GetByHost(offsetKey)
	assert.True(t, exist)
	assert.Equal(t, netip.MustParseAddr("10.99.0.5"), offset)
	cycle, exist := store.GetByHost(cycleKey)
	assert.True(t, exist)
	assert.Equal(t, netip.MustParseAddr("10.99.0.5"), cycle)
	assert.Equal(t, netip.MustParseAddr("10.99.0.5"), poolNew.offset)
	assert.True(t, poolNew.cycle)

	// The restored state must be respected: the next allocation continues after
	// the persisted offset and the kept in-range entry stays resolvable.
	next := poolNew.Lookup("next.example.com")
	assert.Equal(t, netip.MustParseAddr("10.99.0.6"), next)
	assert.Equal(t, inIP, poolNew.Lookup("in.example.com"))
	assert.Equal(t, "in.example.com", mustLookBack(t, poolNew, inIP))
}
