package cachefile

import (
	"net/netip"
	"testing"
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
