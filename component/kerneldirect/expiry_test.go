package kerneldirect

import (
	"net/netip"
	"testing"
	"time"
)

func TestExpiryHeapOrdersByDeadline(t *testing.T) {
	base := time.Unix(1000, 0)
	var deadlines = []time.Time{
		base.Add(50 * time.Second),
		base.Add(10 * time.Second),
		base.Add(70 * time.Second),
		base.Add(20 * time.Second),
		base.Add(30 * time.Second),
		base.Add(40 * time.Second),
		base.Add(60 * time.Second),
	}
	entries := make([]expiryEntry, 0, len(deadlines))
	for index, deadline := range deadlines {
		entries = append(entries, expiryEntry{host: string(rune('a' + index)), expires: deadline})
	}
	heap := expiryHeapify(entries)
	previous := time.Time{}
	for len(heap) > 0 {
		top := heap.pop()
		if top.expires.Before(previous) {
			t.Fatalf("heap popped %v after %v", top.expires, previous)
		}
		previous = top.expires
	}
}

func TestControllerRefreshExtendsExpiryWithoutReclassify(t *testing.T) {
	var publishes int
	c := Register(func(string, netip.Addr) bool { return true }, func(DecisionSets) {
		publishes++
	}, ControllerOptions{MaxEntries: 8}).(*controller)
	defer c.Close()

	base := time.Now()
	addr := netip.MustParseAddr("203.0.113.77")
	host := "refresh.example"
	c.mu.Lock()
	address := &addressRecords{addr: addr}
	c.records[addr] = address
	c.touchLocked(address)
	_, _ = address.upsert(host, record{direct: true, expires: base.Add(10 * time.Second)})
	c.recordsLen = 1
	c.scheduleExpiryLocked(addr, host, base.Add(10*time.Second))
	c.mu.Unlock()

	c.mu.Lock()
	handled, wait := c.refreshExistingLocked(host, []DNSAnswer{{Addr: addr, TTL: 30 * time.Second}}, base.Add(5*time.Second))
	next := c.nextExpiry
	c.mu.Unlock()
	if !handled || wait != nil {
		t.Fatalf("refresh handled=%v wait=%v", handled, wait != nil)
	}
	if !next.Equal(base.Add(35 * time.Second)) {
		t.Fatalf("nextExpiry = %v, want the refreshed deadline %v", next, base.Add(35*time.Second))
	}
	if publishes != 0 {
		t.Fatalf("refresh published %d times, want 0", publishes)
	}

	// The original deadline is now only a stale heap entry; it must neither
	// expire the refreshed record nor report a decision change.
	c.mu.Lock()
	dirty := c.removeExpiredLocked(base.Add(11 * time.Second))
	_, stillThere := c.records[addr].lookup(host)
	c.mu.Unlock()
	if dirty || !stillThere {
		t.Fatalf("stale deadline removed refreshed record: dirty=%v present=%v", dirty, stillThere)
	}

	c.mu.Lock()
	dirty = c.removeExpiredLocked(base.Add(36 * time.Second))
	_, stillThere = c.records[addr]
	c.mu.Unlock()
	if !dirty || stillThere {
		t.Fatalf("refreshed deadline did not expire record: dirty=%v present=%v", dirty, stillThere)
	}
}

func TestControllerHostOnlyChangeDoesNotRepublish(t *testing.T) {
	var publishes int
	c := Register(func(string, netip.Addr) bool { return true }, func(DecisionSets) {
		publishes++
	}, ControllerOptions{MaxEntries: 8}).(*controller)
	defer c.Close()

	addr := netip.MustParseAddr("203.0.113.88")
	ObserveDNS("one.example", []DNSAnswer{{Addr: addr, TTL: time.Minute}})
	if publishes != 1 {
		t.Fatalf("initial publish count = %d, want 1", publishes)
	}
	// A second host on the same already-DIRECT address keeps the published
	// set identical and must not reach the publisher again.
	ObserveDNS("two.example", []DNSAnswer{{Addr: addr, TTL: time.Minute}})
	if publishes != 1 {
		t.Fatalf("host-only publish count = %d, want 1", publishes)
	}

	c.mu.Lock()
	next := c.nextExpiry
	c.mu.Unlock()
	if next.IsZero() {
		t.Fatal("nextExpiry must stay scheduled after host-only observation")
	}
}
