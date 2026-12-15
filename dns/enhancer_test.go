package dns

import (
	"net/netip"
	"path/filepath"
	"testing"

	"github.com/Miku0139oao/aster-core/component/fakeip"
	"github.com/Miku0139oao/aster-core/component/profile/cachefile"
	C "github.com/Miku0139oao/aster-core/constant"
)

func newTestPool(t *testing.T, prefix string) *fakeip.Pool {
	t.Helper()
	pool, err := fakeip.New(fakeip.Options{IPNet: netip.MustParsePrefix(prefix), Size: 64})
	if err != nil {
		t.Fatal(err)
	}
	return pool
}

// TestFindHostByIPResolvesInsideRange covers both the locked path (fake-ip
// enabled) and the fact that the fast-path range gate does not skip a pool
// that can actually hold the address.
func TestFindHostByIPResolvesInsideRange(t *testing.T) {
	pool := newTestPool(t, "198.18.0.0/16")
	h := NewEnhancer(EnhancerConfig{EnhancedMode: 1 /* DNSFakeIP set below */})
	h.mode = 3 // C.DNSFakeIP
	h.fakeIPPool = pool

	ip := pool.Lookup("example.com")
	if !pool.IPNet().Contains(ip) {
		t.Fatalf("pool handed out %v outside %v", ip, pool.IPNet())
	}
	host, ok := h.FindHostByIP(ip)
	if !ok || host != "example.com" {
		t.Fatalf("FindHostByIP(%v) = %q,%v; want example.com,true", ip, host, ok)
	}
}

// TestFindHostByIPTwoPoolsFiltersByRange pins the v4+v6 case: the fast path
// must not ask the wrong pool, and must still find the host in the right one.
func TestFindHostByIPTwoPoolsFiltersByRange(t *testing.T) {
	pool4 := newTestPool(t, "198.18.0.0/16")
	pool6 := newTestPool(t, "fc00::/18")
	h := NewEnhancer(EnhancerConfig{})
	h.fakeIPPool, h.fakeIPPool6 = pool4, pool6

	ip4 := pool4.Lookup("v4.example.com")
	ip6 := pool6.Lookup("v6.example.com")

	if host, ok := h.FindHostByIP(ip4); !ok || host != "v4.example.com" {
		t.Fatalf("v4 lookup = %q,%v", host, ok)
	}
	if host, ok := h.FindHostByIP(ip6); !ok || host != "v6.example.com" {
		t.Fatalf("v6 lookup = %q,%v", host, ok)
	}
	if _, ok := h.FindHostByIP(netip.MustParseAddr("192.0.2.1")); ok {
		t.Fatal("real address must not resolve through fake-ip pools")
	}
}

// TestFindHostByIPMappingResolvesOutsidePoolRange pins the mapping LRU
// semantics: explicit real-IP -> host mappings are not range-gated, even with
// a single pool. Pool lookups themselves are always range-gated (see
// TestFindHostByIPSinglePoolRejectsOutOfRangePoolEntry).
func TestFindHostByIPMappingResolvesOutsidePoolRange(t *testing.T) {
	pool := newTestPool(t, "198.18.0.0/16")
	h := NewEnhancer(EnhancerConfig{EnhancedMode: 3})
	h.fakeIPPool = pool

	// Simulate an explicit mapping entry from an older, different range.
	stale := netip.MustParseAddr("203.0.113.9")
	h.mapping.Set(stale, "stale.example.com")

	host, ok := h.FindHostByIP(stale)
	if !ok || host != "stale.example.com" {
		t.Fatalf("stale mapping = %q,%v; want stale.example.com,true", host, ok)
	}
}

// TestFindHostByIPSinglePoolRejectsOutOfRangePoolEntry pins that the pool
// range gate applies even when only one pool exists: a persisted binding from
// an older range must not resolve through the pool.
func TestFindHostByIPSinglePoolRejectsOutOfRangePoolEntry(t *testing.T) {
	prevHome := C.Path.HomeDir()
	tempDir := t.TempDir()
	C.SetHomeDir(tempDir)
	cache := cachefile.Cache()
	if cache.DB == nil || filepath.Clean(filepath.Dir(cache.DB.Path())) != filepath.Clean(tempDir) {
		C.SetHomeDir(prevHome)
		t.Skip("cachefile singleton was initialized before this test")
	}
	t.Cleanup(func() {
		db := cache.DB
		cache.DB = nil
		if db != nil {
			_ = db.Close()
		}
		C.SetHomeDir(prevHome)
	})

	pool, err := fakeip.New(fakeip.Options{
		IPNet:       netip.MustParsePrefix("198.18.0.0/16"),
		Size:        64,
		Persistence: true,
	})
	if err != nil {
		t.Fatal(err)
	}

	// Seed a binding outside the pool's current range, as if it came from a
	// previous configuration.
	stale := netip.MustParseAddr("203.0.113.9")
	store := cache.FakeIpStore()
	store.PutByHost("stale.example.com", stale)
	store.PutByIP(stale, "stale.example.com")
	if host, ok := pool.LookBack(stale); !ok || host != "stale.example.com" {
		t.Fatalf("seed LookBack = %q,%v; want stale.example.com,true", host, ok)
	}

	h := NewEnhancer(EnhancerConfig{})
	h.mode = 3 // C.DNSFakeIP
	h.fakeIPPool = pool
	if host, ok := h.FindHostByIP(stale); ok {
		t.Fatalf("FindHostByIP(%v) = %q,%v with a single pool; out-of-range pool entry must be rejected", stale, host, ok)
	}
}

func BenchmarkFindHostByIPRealAddress(b *testing.B) {
	pool := mustTestPool(b, "198.18.0.0/16")
	h := NewEnhancer(EnhancerConfig{})
	h.fakeIPPool, h.fakeIPPool6 = pool, mustTestPool(b, "fc00::/18")
	real := netip.MustParseAddr("192.0.2.1")
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_, _ = h.FindHostByIP(real)
	}
}

func mustTestPool(b *testing.B, prefix string) *fakeip.Pool {
	b.Helper()
	pool, err := fakeip.New(fakeip.Options{IPNet: netip.MustParsePrefix(prefix), Size: 64})
	if err != nil {
		b.Fatal(err)
	}
	return pool
}

// BenchmarkFindHostByIPRealAddressParallel shows the contention the range gate
// removes: without it every UDP packet takes the fake-ip pool mutex even for a
// real destination address.
func BenchmarkFindHostByIPRealAddressParallel(b *testing.B) {
	pool := mustTestPool(b, "198.18.0.0/16")
	h := NewEnhancer(EnhancerConfig{})
	h.fakeIPPool, h.fakeIPPool6 = pool, mustTestPool(b, "fc00::/18")
	real := netip.MustParseAddr("192.0.2.1")
	b.ReportAllocs()
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			_, _ = h.FindHostByIP(real)
		}
	})
}
