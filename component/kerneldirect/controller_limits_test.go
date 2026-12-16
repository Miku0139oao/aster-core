package kerneldirect

import (
	"net/netip"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go4.org/netipx"
)

func decisionSetForTest(t *testing.T, addrs ...string) *netipx.IPSet {
	t.Helper()
	var builder netipx.IPSetBuilder
	for _, addr := range addrs {
		builder.Add(netip.MustParseAddr(addr))
	}
	set, err := builder.IPSet()
	require.NoError(t, err)
	return set
}

func TestNextDecisionSetsAppliesDeltasAndReset(t *testing.T) {
	addrA := netip.MustParseAddr("203.0.113.10")
	addrB := netip.MustParseAddr("203.0.113.11")
	addrC := netip.MustParseAddr("203.0.113.12")

	direct, proxy := nextDecisionSets(nil, nil, []addressDecisionChange{
		{addr: addrA, direct: true},
		{addr: addrB, proxy: true},
	}, false)
	require.True(t, ipSetEqual(direct, decisionSetForTest(t, addrA.String())))
	require.True(t, ipSetEqual(proxy, decisionSetForTest(t, addrB.String())))

	// A PROXY host on a DIRECT address must move it to PROXY; old immutable
	// sets stay untouched for the sink.
	direct2, proxy2 := nextDecisionSets(direct, proxy, []addressDecisionChange{
		{addr: addrA, beforeDirect: true, proxy: true},
	}, false)
	require.True(t, ipSetEqual(direct2, &netipx.IPSet{}))
	require.True(t, ipSetEqual(proxy2, decisionSetForTest(t, addrA.String(), addrB.String())))
	require.True(t, ipSetEqual(direct, decisionSetForTest(t, addrA.String())), "previous DIRECT set was mutated")

	// A flush reset drops the previous base but still applies observations
	// that arrived after the reset.
	direct3, proxy3 := nextDecisionSets(direct2, proxy2, []addressDecisionChange{
		{addr: addrC, direct: true},
	}, true)
	require.True(t, ipSetEqual(direct3, decisionSetForTest(t, addrC.String())))
	require.True(t, ipSetEqual(proxy3, &netipx.IPSet{}))

	direct4, proxy4 := nextDecisionSets(direct3, proxy3, nil, true)
	require.True(t, ipSetEqual(direct4, &netipx.IPSet{}))
	require.True(t, ipSetEqual(proxy4, &netipx.IPSet{}))

	// Net-equal delta sequences still produce equal sets (the publish loop
	// uses content equality to avoid sink calls).
	unchangedDirect, unchangedProxy := nextDecisionSets(direct4, proxy4, []addressDecisionChange{
		{addr: addrA, beforeDirect: true, direct: false},
	}, false)
	require.True(t, ipSetEqual(unchangedDirect, &netipx.IPSet{}))
	require.True(t, ipSetEqual(unchangedProxy, &netipx.IPSet{}))

	// No deltas reuses the previous immutable set pointers.
	sameDirect, sameProxy := nextDecisionSets(direct3, proxy3, nil, false)
	require.Same(t, direct3, sameDirect)
	require.Same(t, proxy3, sameProxy)
}

func TestControllerSharedAddressHostCap(t *testing.T) {
	c := Register(func(host string, _ netip.Addr) bool {
		return !strings.HasPrefix(host, "proxy-")
	}, func(DecisionSets) {}, ControllerOptions{MaxEntries: 8}).(*controller)
	defer c.Close()
	c.mu.Lock()
	c.maxHostsPerAddress = 4
	c.mu.Unlock()

	hostCount := func(addr netip.Addr) int {
		c.mu.Lock()
		defer c.mu.Unlock()
		if a := c.records[addr]; a != nil {
			return a.lenHosts()
		}
		return 0
	}
	hasHost := func(addr netip.Addr, host string) bool {
		c.mu.Lock()
		defer c.mu.Unlock()
		a := c.records[addr]
		if a == nil {
			return false
		}
		_, ok := a.lookup(host)
		return ok
	}
	decision := func(addr netip.Addr) (proxy, direct bool) {
		c.mu.Lock()
		defer c.mu.Unlock()
		return addressDecision(c.records[addr])
	}

	addr := netip.MustParseAddr("203.0.113.10")
	for i, ttl := range []time.Duration{10 * time.Minute, 20 * time.Minute, 30 * time.Minute, 40 * time.Minute} {
		ObserveDNS("direct-"+strconv.Itoa(i)+".example", []DNSAnswer{{Addr: addr, TTL: ttl}})
	}
	if got := hostCount(addr); got != 4 {
		t.Fatalf("hosts on shared address = %d, want cap 4", got)
	}

	// Shorter DIRECT observation must not displace longer-lived DIRECT hosts.
	ObserveDNS("short.example", []DNSAnswer{{Addr: addr, TTL: time.Minute}})
	if hasHost(addr, "short.example") {
		t.Fatal("shorter DIRECT host must be rejected at the per-address cap")
	}
	// Longer DIRECT observation replaces the earliest-expiring DIRECT host.
	ObserveDNS("long.example", []DNSAnswer{{Addr: addr, TTL: time.Hour}})
	if hasHost(addr, "direct-0.example") {
		t.Fatal("earliest DIRECT host should be evicted at the per-address cap")
	}
	if !hasHost(addr, "long.example") {
		t.Fatal("longer DIRECT host should fit at the per-address cap")
	}
	if got := hostCount(addr); got != 4 {
		t.Fatalf("hosts after DIRECT replacement = %d, want 4", got)
	}

	// A PROXY observation displaces a DIRECT host and flips the address.
	ObserveDNS("proxy-new.example", []DNSAnswer{{Addr: addr, TTL: time.Minute}})
	if !hasHost(addr, "proxy-new.example") {
		t.Fatal("PROXY host should displace a DIRECT host at the per-address cap")
	}
	proxy, direct := decision(addr)
	if !proxy || direct {
		t.Fatalf("address decision = proxy:%v direct:%v, want PROXY", proxy, direct)
	}
	if got := hostCount(addr); got != 4 {
		t.Fatalf("hosts after PROXY replacement = %d, want 4", got)
	}
	assertHostInvariants(t, c)

	// An address filled only with PROXY hosts keeps the longest-lived proxy
	// hosts, matching the global host-budget retention policy.
	proxyAddr := netip.MustParseAddr("203.0.113.11")
	for i, ttl := range []time.Duration{10 * time.Minute, 20 * time.Minute, 30 * time.Minute, 40 * time.Minute} {
		ObserveDNS("proxy-"+strconv.Itoa(i)+".example", []DNSAnswer{{Addr: proxyAddr, TTL: ttl}})
	}
	ObserveDNS("proxy-short.example", []DNSAnswer{{Addr: proxyAddr, TTL: time.Second}})
	if hasHost(proxyAddr, "proxy-short.example") {
		t.Fatal("shorter PROXY host must be rejected at the per-address cap")
	}
	ObserveDNS("direct-on-proxy.example", []DNSAnswer{{Addr: proxyAddr, TTL: time.Hour}})
	if hasHost(proxyAddr, "direct-on-proxy.example") {
		t.Fatal("DIRECT host must not displace PROXY hosts at the per-address cap")
	}
	ObserveDNS("proxy-long.example", []DNSAnswer{{Addr: proxyAddr, TTL: time.Hour}})
	if hasHost(proxyAddr, "proxy-0.example") {
		t.Fatal("earliest PROXY host should be evicted for a longer PROXY observation")
	}
	if !hasHost(proxyAddr, "proxy-long.example") {
		t.Fatal("longer PROXY host should fit at the per-address cap")
	}
	if got := hostCount(proxyAddr); got != 4 {
		t.Fatalf("hosts on proxy address = %d, want 4", got)
	}
	c.mu.Lock()
	recordsLen := c.recordsLen
	c.mu.Unlock()
	status := c.status()
	if status.LearnedDomains != int(recordsLen) {
		t.Fatalf("LearnedDomains = %d, recordsLen = %d", status.LearnedDomains, recordsLen)
	}
	assertHostInvariants(t, c)
}

func TestControllerConcurrentClassifierCallbacks(t *testing.T) {
	started := make(chan struct{}, 2)
	release := make(chan struct{})
	var releaseOnce sync.Once
	unblock := func() { releaseOnce.Do(func() { close(release) }) }

	var inFlight, maxInFlight atomic.Int64
	var mu sync.Mutex
	var current DecisionSets
	c := Register(func(string, netip.Addr) bool {
		n := inFlight.Add(1)
		for {
			old := maxInFlight.Load()
			if n <= old || maxInFlight.CompareAndSwap(old, n) {
				break
			}
		}
		started <- struct{}{}
		<-release
		inFlight.Add(-1)
		return true
	}, func(sets DecisionSets) {
		mu.Lock()
		current = sets
		mu.Unlock()
	}, ControllerOptions{MaxEntries: 8, ConcurrentClassifier: true})
	defer c.Close()

	var wg sync.WaitGroup
	defer wg.Wait()
	defer unblock()
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			ObserveDNS("concurrent-"+strconv.Itoa(i)+".example", []DNSAnswer{{Addr: netip.AddrFrom4([4]byte{203, 0, 113, byte(60 + i)}), TTL: time.Minute}})
		}(i)
	}
	for i := 0; i < 2; i++ {
		select {
		case <-started:
		case <-time.After(2 * time.Second):
			t.Fatal("concurrent classifier callbacks did not overlap")
		}
	}
	if got := maxInFlight.Load(); got < 2 {
		t.Fatalf("max concurrent classifier calls = %d, want 2", got)
	}
	unblock()
	wg.Wait()

	mu.Lock()
	defer mu.Unlock()
	for i := 0; i < 2; i++ {
		addr := netip.AddrFrom4([4]byte{203, 0, 113, byte(60 + i)})
		if current.Direct == nil || !current.Direct.Contains(addr) {
			t.Fatalf("learned address %s missing from last published set", addr)
		}
	}
}

func TestControllerConcurrentCloseFencesClassifier(t *testing.T) {
	entered := make(chan struct{}, 2)
	release := make(chan struct{})
	var calls atomic.Int64
	c := Register(func(string, netip.Addr) bool {
		calls.Add(1)
		entered <- struct{}{}
		<-release
		return true
	}, func(DecisionSets) {}, ControllerOptions{MaxEntries: 8, ConcurrentClassifier: true}).(*controller)

	var wg sync.WaitGroup
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			ObserveDNS("fence-"+strconv.Itoa(i)+".example", []DNSAnswer{{Addr: netip.AddrFrom4([4]byte{203, 0, 113, byte(70 + i)}), TTL: time.Minute}})
		}(i)
	}
	for i := 0; i < 2; i++ {
		select {
		case <-entered:
		case <-time.After(2 * time.Second):
			close(release)
			wg.Wait()
			t.Fatal("classifier did not start")
		}
	}

	closed := make(chan struct{})
	go func() {
		_ = c.Close()
		close(closed)
	}()
	select {
	case <-closed:
		close(release)
		wg.Wait()
		t.Fatal("Close returned while classifier callbacks were still in flight")
	case <-time.After(100 * time.Millisecond):
	}
	close(release)
	select {
	case <-closed:
	case <-time.After(2 * time.Second):
		wg.Wait()
		t.Fatal("Close did not return after classifier callbacks completed")
	}
	wg.Wait()
	if got := calls.Load(); got != 2 {
		t.Fatalf("classifier calls = %d, want 2", got)
	}
	c.observe("after-close.example", []DNSAnswer{{Addr: netip.MustParseAddr("203.0.113.80"), TTL: time.Minute}})
	if got := calls.Load(); got != 2 {
		t.Fatalf("classifier ran after Close: calls=%d", got)
	}
}

func BenchmarkControllerSharedAddressAtCap(b *testing.B) {
	c := Register(func(string, netip.Addr) bool { return true }, func(DecisionSets) {}, ControllerOptions{MaxEntries: 1024}).(*controller)
	defer c.Close()
	addr := netip.MustParseAddr("203.0.113.10")
	for i := 0; i < c.maxHostsPerAddress; i++ {
		host := "fill-" + strconv.Itoa(i) + ".example"
		ObserveDNS(host, []DNSAnswer{{Addr: addr, TTL: time.Hour}})
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		ObserveDNS("next-"+strconv.Itoa(i)+".example", []DNSAnswer{{Addr: addr, TTL: time.Hour}})
	}
}
