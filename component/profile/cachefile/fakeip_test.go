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
