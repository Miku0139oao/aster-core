package cachefile

import (
	"net/netip"
	"path/filepath"
	"testing"
	"time"

	"github.com/metacubex/bbolt"
)

func TestFakeIpStoreNilDB(t *testing.T) {
	cache := &CacheFile{}
	stores := []*FakeIpStore{cache.FakeIpStore(), cache.FakeIpStore6()}
	for _, store := range stores {
		if err := store.FlushFakeIP(); err != nil {
			t.Fatalf("FlushFakeIP with nil DB = %v, want nil", err)
		}
		if err := store.PurgeOutOfRange(netip.MustParseAddr("198.18.0.4"), netip.MustParseAddr("198.18.255.255")); err != nil {
			t.Fatalf("PurgeOutOfRange with nil DB = %v, want nil", err)
		}
		if host, ok := store.GetByIP(netip.MustParseAddr("198.18.0.4")); ok {
			t.Fatalf("GetByIP with nil DB = %q,true; want miss", host)
		}
	}
}

func openFakeIpTestStore(t *testing.T) *FakeIpStore {
	t.Helper()
	db, err := bbolt.Open(filepath.Join(t.TempDir(), "cache.db"), 0o600, &bbolt.Options{Timeout: time.Second, NoStatistics: true})
	if err != nil {
		t.Fatalf("open cache db: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return (&CacheFile{DB: db}).FakeIpStore()
}

func TestFakeIpStorePurgeKeepsIPShapedHostnamesInRange(t *testing.T) {
	store := openFakeIpTestStore(t)
	first := netip.MustParseAddr("198.18.0.4")
	last := netip.MustParseAddr("198.18.255.255")

	// Both hostnames parse as IP addresses by byte length but are in-window
	// forward mappings and must survive a range purge.
	shortHost := "abcd"
	shortIP := netip.MustParseAddr("198.18.0.4")
	longHost := "www.facebook.com"
	longIP := netip.MustParseAddr("198.18.0.5")
	store.PutByHost(shortHost, shortIP)
	store.PutByIP(shortIP, shortHost)
	store.PutByHost(longHost, longIP)
	store.PutByIP(longIP, longHost)

	staleIP := netip.MustParseAddr("10.99.0.4")
	store.PutByHost("stale.example.com", staleIP)
	store.PutByIP(staleIP, "stale.example.com")

	if err := store.PurgeOutOfRange(first, last); err != nil {
		t.Fatalf("PurgeOutOfRange: %v", err)
	}
	if ip, ok := store.GetByHost(shortHost); !ok || ip != shortIP {
		t.Fatalf("4-byte hostname mapping lost: ip=%v ok=%v", ip, ok)
	}
	if host, ok := store.GetByIP(shortIP); !ok || host != shortHost {
		t.Fatalf("4-byte hostname reverse mapping lost: host=%q ok=%v", host, ok)
	}
	if ip, ok := store.GetByHost(longHost); !ok || ip != longIP {
		t.Fatalf("16-byte hostname mapping lost: ip=%v ok=%v", ip, ok)
	}
	if host, ok := store.GetByIP(longIP); !ok || host != longHost {
		t.Fatalf("16-byte hostname reverse mapping lost: host=%q ok=%v", host, ok)
	}
	if _, ok := store.GetByHost("stale.example.com"); ok {
		t.Fatal("out-of-range forward mapping survived purge")
	}
	if _, ok := store.GetByIP(staleIP); ok {
		t.Fatal("out-of-range reverse mapping survived purge")
	}
}

func TestFakeIpStoreApplyBatch(t *testing.T) {
	store := openFakeIpTestStore(t)
	ip1 := netip.MustParseAddr("198.18.0.4")
	ip2 := netip.MustParseAddr("198.18.0.5")

	err := store.ApplyBatch([]FakeIPOp{
		{Kind: FakeIPPutPair, Host: "a.example.com", IP: ip1},
		{Kind: FakeIPPutPair, Host: "b.example.com", IP: ip1}, // recycles ip1
		{Kind: FakeIPPutIP, Host: "c.example.com", IP: ip2},
		{Kind: FakeIPPutHost, Host: "c.example.com", IP: ip2},
	})
	if err != nil {
		t.Fatalf("ApplyBatch: %v", err)
	}
	if _, ok := store.GetByHost("a.example.com"); ok {
		t.Fatal("recycled IP's old forward mapping survived batch")
	}
	if host, ok := store.GetByIP(ip1); !ok || host != "b.example.com" {
		t.Fatalf("GetByIP(%v) = %q,%v; want b.example.com", ip1, host, ok)
	}
	if ip, ok := store.GetByHost("b.example.com"); !ok || ip != ip1 {
		t.Fatalf("GetByHost(b.example.com) = %v,%v; want %v", ip, ok, ip1)
	}
	if host, ok := store.GetByIP(ip2); !ok || host != "c.example.com" {
		t.Fatalf("GetByIP(%v) = %q,%v; want c.example.com", ip2, host, ok)
	}

	if err := store.ApplyBatch([]FakeIPOp{{Kind: FakeIPDelIP, IP: ip2}}); err != nil {
		t.Fatalf("ApplyBatch del: %v", err)
	}
	if _, ok := store.GetByIP(ip2); ok {
		t.Fatal("deleted reverse mapping survived")
	}
	if _, ok := store.GetByHost("c.example.com"); ok {
		t.Fatal("forward mapping of deleted IP survived")
	}

	// Nil DB must be a no-op, matching the single-op methods.
	if err := (&CacheFile{}).FakeIpStore().ApplyBatch([]FakeIPOp{{Kind: FakeIPPutHost, Host: "x", IP: ip1}}); err != nil {
		t.Fatalf("ApplyBatch with nil DB = %v, want nil", err)
	}
}

func TestFakeIpStoreDelByIPKeepsRemappedForwardMapping(t *testing.T) {
	store := openFakeIpTestStore(t)
	oldIP := netip.MustParseAddr("198.18.0.4")
	newIP := netip.MustParseAddr("198.18.0.5")
	host := "example.com"
	store.PutByIP(oldIP, host)
	store.PutByIP(newIP, host)
	store.PutByHost(host, newIP)

	// Deleting the stale reverse entry for oldIP must not delete the host's
	// current forward mapping, which now points at newIP.
	store.DelByIP(oldIP)
	if ip, ok := store.GetByHost(host); !ok || ip != newIP {
		t.Fatalf("forward mapping after stale reverse delete: ip=%v ok=%v", ip, ok)
	}
	if _, ok := store.GetByIP(newIP); !ok {
		t.Fatal("current reverse mapping lost")
	}
}

func TestFakeIpStoreApplyBatchSkipsEmptyHostWithoutPoisoningBatch(t *testing.T) {
	store := openFakeIpTestStore(t)
	emptyIP := netip.MustParseAddr("198.18.0.4")
	validIP := netip.MustParseAddr("198.18.0.5")

	err := store.ApplyBatch([]FakeIPOp{
		{Kind: FakeIPPutPair, Host: "", IP: emptyIP},
		{Kind: FakeIPPutPair, Host: "valid.example.com", IP: validIP},
	})
	if err != nil {
		t.Fatalf("ApplyBatch with an empty-host op: %v", err)
	}
	if got, ok := store.GetByHost("valid.example.com"); !ok || got != validIP {
		t.Fatalf("legitimate mapping was lost: %v,%v", got, ok)
	}
	if host, ok := store.GetByIP(validIP); !ok || host != "valid.example.com" {
		t.Fatalf("legitimate reverse mapping = %q,%v", host, ok)
	}

	// An all-invalid batch is a no-op and must not create an empty key.
	if err := store.ApplyBatch([]FakeIPOp{{Kind: FakeIPPutPair, Host: "", IP: emptyIP}}); err != nil {
		t.Fatalf("all-invalid ApplyBatch error = %v", err)
	}
}
