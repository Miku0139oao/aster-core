package dns

import (
	"context"
	"net"
	"net/netip"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Miku0139oao/aster-core/component/resolver"

	D "github.com/miekg/dns"
)

type staticDNSClient struct {
	aDelay, aaaaDelay time.Duration
	a, aaaa           []net.IP
}

func (c *staticDNSClient) ExchangeContext(ctx context.Context, m *D.Msg) (*D.Msg, error) {
	q := m.Question[0]
	var delay time.Duration
	var ips []net.IP
	switch q.Qtype {
	case D.TypeA:
		delay, ips = c.aDelay, c.a
	case D.TypeAAAA:
		delay, ips = c.aaaaDelay, c.aaaa
	default:
		msg := new(D.Msg)
		msg.SetRcode(m, D.RcodeNameError)
		return msg, nil
	}
	if delay > 0 {
		select {
		case <-time.After(delay):
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	msg := new(D.Msg)
	msg.SetReply(m)
	for _, ip := range ips {
		switch q.Qtype {
		case D.TypeA:
			msg.Answer = append(msg.Answer, &D.A{
				Hdr: D.RR_Header{Name: q.Name, Rrtype: D.TypeA, Class: D.ClassINET, Ttl: 60},
				A:   ip,
			})
		case D.TypeAAAA:
			msg.Answer = append(msg.Answer, &D.AAAA{
				Hdr:  D.RR_Header{Name: q.Name, Rrtype: D.TypeAAAA, Class: D.ClassINET, Ttl: 60},
				AAAA: ip,
			})
		}
	}
	return msg, nil
}

func (c *staticDNSClient) Address() string { return "static" }

func (c *staticDNSClient) ResetConnection() {}

func testResolver(client dnsClient, ipv6Timeout time.Duration) *Resolver {
	return &Resolver{
		ipv6:        true,
		ipv6Timeout: ipv6Timeout,
		main:        []dnsClient{client},
		cache:       Config{}.newCache(),
	}
}

func TestLookupIPWaitsForAAAAWhenAFails(t *testing.T) {
	client := &staticDNSClient{
		aaaaDelay: 200 * time.Millisecond,
		aaaa:      []net.IP{net.ParseIP("2001:db8::1")},
	}
	r := testResolver(client, 50*time.Millisecond)

	start := time.Now()
	ips, err := r.LookupIP(context.Background(), "ipv6-only.example")
	elapsed := time.Since(start)
	if err != nil {
		t.Fatalf("LookupIP returned error: %v", err)
	}
	if len(ips) != 1 || ips[0] != netip.MustParseAddr("2001:db8::1") {
		t.Fatalf("LookupIP ips = %v, want 2001:db8::1", ips)
	}
	if elapsed < 150*time.Millisecond {
		t.Fatalf("LookupIP returned too quickly (%v); AAAA should not be cut off by ipv6Timeout when A fails", elapsed)
	}
}

func TestLookupIPKeepsIPv6TimeoutAfterASucceeds(t *testing.T) {
	// The fake clock keeps a stalled test machine from counting as waiting time.
	synctest.Test(t, func(t *testing.T) {
		const (
			ipv6Timeout = 50 * time.Millisecond
			aaaaDelay   = 200 * time.Millisecond
		)
		client := &staticDNSClient{
			a:         []net.IP{net.ParseIP("192.0.2.1").To4()},
			aaaaDelay: aaaaDelay,
			aaaa:      []net.IP{net.ParseIP("2001:db8::1")},
		}
		r := testResolver(client, ipv6Timeout)
		// The shared AAAA query outlives LookupIP; let it finish inside the bubble.
		defer func() {
			time.Sleep(aaaaDelay)
			synctest.Wait()
		}()

		start := time.Now()
		ips, err := r.LookupIP(context.Background(), "dual.example")
		elapsed := time.Since(start)
		if err != nil {
			t.Fatalf("LookupIP returned error: %v", err)
		}
		if len(ips) != 1 || ips[0] != netip.MustParseAddr("192.0.2.1") {
			t.Fatalf("LookupIP ips = %v, want only IPv4 when AAAA exceeds ipv6Timeout", ips)
		}
		if elapsed != ipv6Timeout {
			t.Fatalf("LookupIP waited %v, want %v; ipv6Timeout should still apply after A succeeds", elapsed, ipv6Timeout)
		}
	})
}

func TestLookupIPBothFail(t *testing.T) {
	r := testResolver(&staticDNSClient{}, 50*time.Millisecond)
	ips, err := r.LookupIP(context.Background(), "missing.example")
	if err != resolver.ErrIPNotFound {
		t.Fatalf("LookupIP err = %v, want ErrIPNotFound", err)
	}
	if len(ips) != 0 {
		t.Fatalf("LookupIP ips = %v, want empty", ips)
	}
}

func cachedAResolver(t testing.TB) (*Resolver, *D.Msg) {
	t.Helper()
	client := &staticDNSClient{a: []net.IP{net.ParseIP("192.0.2.1").To4()}}
	r := testResolver(client, 50*time.Millisecond)
	req := new(D.Msg)
	req.SetQuestion("warm.example.", D.TypeA)
	if _, err := r.ExchangeContext(context.Background(), req); err != nil {
		t.Fatalf("warm cache: %v", err)
	}
	return r, req
}

func TestCacheHitDoesNotMutateStoredMessage(t *testing.T) {
	r, req := cachedAResolver(t)
	msg, err := r.ExchangeContext(context.Background(), req)
	if err != nil || len(msg.Answer) != 1 {
		t.Fatalf("first hit: msg=%v err=%v", msg, err)
	}
	msg.Answer[0].Header().Ttl = 1
	msg.Id = 0x1234
	a, ok := msg.Answer[0].(*D.A)
	if !ok || len(a.A) == 0 {
		t.Fatalf("first hit answer type %T", msg.Answer[0])
	}
	origOctet := a.A[0]
	a.A[0] ^= 0xff

	msg2, err := r.ExchangeContext(context.Background(), req)
	if err != nil || len(msg2.Answer) != 1 {
		t.Fatalf("second hit: msg=%v err=%v", msg2, err)
	}
	if msg2.Answer[0].Header().Ttl == 1 {
		t.Fatal("cached RR TTL was mutated by the previous caller")
	}
	if msg2.Id == 0x1234 {
		t.Fatal("cached message header was mutated by the previous caller")
	}
	a2, ok := msg2.Answer[0].(*D.A)
	if !ok || len(a2.A) == 0 {
		t.Fatalf("second hit answer type %T", msg2.Answer[0])
	}
	if a2.A[0] != origOctet {
		t.Fatal("cached A rdata was mutated by the previous caller")
	}
}

func TestDNSNameKeyStripsOneTrailingDot(t *testing.T) {
	if got := dnsNameKey("Example.COM."); got != "example.com" {
		t.Fatalf("dnsNameKey(Example.COM.) = %q", got)
	}
	// TrimSuffix, not TrimRight: keep extra dots so DNAME owners stay distinct.
	if got := dnsNameKey("foo.bar.."); got != "foo.bar." {
		t.Fatalf("dnsNameKey(foo.bar..) = %q, want foo.bar.", got)
	}
}

func TestCacheSeparatesAAndAAAA(t *testing.T) {
	client := &staticDNSClient{
		a:    []net.IP{net.ParseIP("192.0.2.1").To4()},
		aaaa: []net.IP{net.ParseIP("2001:db8::1")},
	}
	r := testResolver(client, 50*time.Millisecond)
	ctx := context.Background()
	v4, err := r.LookupIPv4(ctx, "dual.example")
	if err != nil || len(v4) != 1 || v4[0] != netip.MustParseAddr("192.0.2.1") {
		t.Fatalf("LookupIPv4 = %v, %v", v4, err)
	}
	v6, err := r.LookupIPv6(ctx, "dual.example")
	if err != nil || len(v6) != 1 || v6[0] != netip.MustParseAddr("2001:db8::1") {
		t.Fatalf("LookupIPv6 = %v, %v", v6, err)
	}
}

func extraHasOPT(rrs []D.RR) bool {
	for _, rr := range rrs {
		if rr != nil && rr.Header().Rrtype == D.TypeOPT {
			return true
		}
	}
	return false
}

func extraTailHasOPT(rrs []D.RR) bool {
	if rrs == nil {
		return false
	}
	tail := rrs[:cap(rrs)]
	for i := len(rrs); i < len(tail); i++ {
		if tail[i] != nil && tail[i].Header().Rrtype == D.TypeOPT {
			return true
		}
	}
	return false
}

func TestPutMsgToCacheStripsOPTKeepsCallerExtra(t *testing.T) {
	cache := Config{}.newCache()
	req := new(D.Msg)
	req.SetQuestion("example.com.", D.TypeA)
	resp := new(D.Msg)
	resp.SetReply(req)
	resp.Answer = []D.RR{&D.A{
		Hdr: D.RR_Header{Name: "example.com.", Rrtype: D.TypeA, Class: D.ClassINET, Ttl: 300},
		A:   net.IPv4(192, 0, 2, 1).To4(),
	}}
	opt := &D.OPT{Hdr: D.RR_Header{Name: ".", Rrtype: D.TypeOPT, Class: 1232, Ttl: 0}}
	glue := &D.A{
		Hdr: D.RR_Header{Name: "ns.example.com.", Rrtype: D.TypeA, Class: D.ClassINET, Ttl: 300},
		A:   net.IPv4(192, 0, 2, 53).To4(),
	}
	resp.Extra = []D.RR{glue, opt}

	putMsgToCache(cache, req.Question[0], resp)

	if len(resp.Extra) != 2 || resp.Extra[0] != glue || resp.Extra[1] != opt {
		t.Fatalf("caller Extra mutated: %#v", resp.Extra)
	}

	stored, _, hit := cache.GetWithExpire(cacheKey(req.Question[0]))
	if !hit || stored == nil {
		t.Fatal("expected cache hit after EDNS put")
	}
	if extraHasOPT(stored.Extra) {
		t.Fatal("stored Extra still contains OPT")
	}
	if extraTailHasOPT(stored.Extra) {
		t.Fatal("stored Extra backing array retained discarded OPT")
	}
	if len(stored.Extra) != 1 {
		t.Fatalf("stored Extra = %d, want glue only", len(stored.Extra))
	}

	got, _, hit := getMsgFromCache(cache, req.Question[0])
	if !hit || got == nil || extraHasOPT(got.Extra) {
		t.Fatalf("GET Extra has OPT: %#v hit=%v", got, hit)
	}
	a, ok := got.Answer[0].(*D.A)
	if !ok || !a.A.Equal(net.IPv4(192, 0, 2, 1)) {
		t.Fatalf("GET A = %v", got.Answer)
	}
	a.A[0] ^= 0xff
	got2, _, _ := getMsgFromCache(cache, req.Question[0])
	a2 := got2.Answer[0].(*D.A)
	if a2.A[0] != 192 {
		t.Fatal("cached A rdata mutated after EDNS put/get")
	}
}

func TestPutMsgToCacheEDNSZeroFlagsStillCaches(t *testing.T) {
	cache := Config{}.newCache()
	req := new(D.Msg)
	req.SetQuestion("edns-zero.example.", D.TypeA)
	resp := new(D.Msg)
	resp.SetReply(req)
	resp.Answer = []D.RR{&D.A{
		Hdr: D.RR_Header{Name: "edns-zero.example.", Rrtype: D.TypeA, Class: D.ClassINET, Ttl: 60},
		A:   net.IPv4(192, 0, 2, 9).To4(),
	}}
	resp.Extra = []D.RR{&D.OPT{Hdr: D.RR_Header{Name: ".", Rrtype: D.TypeOPT, Class: 1232, Ttl: 0}}}

	putMsgToCache(cache, req.Question[0], resp)
	got, _, hit := getMsgFromCache(cache, req.Question[0])
	if !hit || got == nil || len(got.Answer) != 1 {
		t.Fatal("OPT.Hdr.Ttl=0 (EDNS flags) must not prevent caching a positive TTL")
	}
}

func TestPutMsgToCacheTTLZeroNotCached(t *testing.T) {
	cache := Config{}.newCache()
	req := new(D.Msg)
	req.SetQuestion("zero-ttl.example.", D.TypeA)
	resp := new(D.Msg)
	resp.SetReply(req)
	resp.Answer = []D.RR{&D.A{
		Hdr: D.RR_Header{Name: "zero-ttl.example.", Rrtype: D.TypeA, Class: D.ClassINET, Ttl: 0},
		A:   net.IPv4(192, 0, 2, 8).To4(),
	}}
	putMsgToCache(cache, req.Question[0], resp)
	_, _, hit := getMsgFromCache(cache, req.Question[0])
	if hit {
		t.Fatal("ttl=0 answer must not be cached")
	}
}

func TestPutMsgToCacheTTLZeroInvalidatesStaleEntry(t *testing.T) {
	for _, algorithm := range []string{"lru", "arc"} {
		for _, tc := range []struct {
			name string
			msg  func(*D.Msg) *D.Msg
		}{
			{
				name: "empty-noerror",
				msg: func(req *D.Msg) *D.Msg {
					resp := new(D.Msg)
					resp.SetReply(req)
					return resp
				},
			},
			{
				name: "zero-ttl-answer",
				msg: func(req *D.Msg) *D.Msg {
					resp := new(D.Msg)
					resp.SetReply(req)
					resp.Answer = []D.RR{&D.A{
						Hdr: D.RR_Header{Name: req.Question[0].Name, Rrtype: D.TypeA, Class: D.ClassINET, Ttl: 0},
						A:   net.IPv4(192, 0, 2, 10).To4(),
					}}
					return resp
				},
			},
		} {
			t.Run(algorithm+"/"+tc.name, func(t *testing.T) {
				cache := Config{CacheAlgorithm: algorithm}.newCache()
				mc := cache.(*msgCache)
				req := new(D.Msg)
				req.SetQuestion("stale-zero.example.", D.TypeA)
				resp := new(D.Msg)
				resp.SetReply(req)
				resp.Answer = []D.RR{&D.A{
					Hdr: D.RR_Header{Name: "stale-zero.example.", Rrtype: D.TypeA, Class: D.ClassINET, Ttl: 60},
					A:   net.IPv4(192, 0, 2, 1).To4(),
				}}
				putMsgToCache(cache, req.Question[0], resp)
				entry, _, hit := mc.inner.GetWithExpire(cacheKey(req.Question[0]))
				if !hit || entry == nil {
					t.Fatal("warm cache miss")
				}
				// Age the entry like an expired stale answer awaiting refresh.
				mc.inner.SetWithExpire(cacheKey(req.Question[0]), entry, time.Now().Add(-time.Hour))

				putMsgToCache(cache, req.Question[0], tc.msg(req))

				if _, _, hit := getMsgFromCache(cache, req.Question[0]); hit {
					t.Fatal("ttl=0 refresh left the stale cached answer readable")
				}
				if _, _, hit := mc.inner.GetWithExpire(cacheKey(req.Question[0])); hit {
					t.Fatal("ttl=0 refresh left the stale entry in the inner cache")
				}
			})
		}
	}
}

func TestNegativeCacheNXDOMAINSOAIsolation(t *testing.T) {
	cache := Config{}.newCache()
	req := new(D.Msg)
	req.SetQuestion("missing.example.", D.TypeA)
	resp := new(D.Msg)
	resp.SetRcode(req, D.RcodeNameError)
	soa := &D.SOA{
		Hdr:     D.RR_Header{Name: "example.", Rrtype: D.TypeSOA, Class: D.ClassINET, Ttl: 30},
		Ns:      "ns.example.",
		Mbox:    "hostmaster.example.",
		Serial:  1,
		Refresh: 3600,
		Retry:   600,
		Expire:  86400,
		Minttl:  30,
	}
	resp.Ns = []D.RR{soa}
	resp.Extra = []D.RR{&D.OPT{Hdr: D.RR_Header{Name: ".", Rrtype: D.TypeOPT, Class: 1232, Ttl: 0}}}

	putMsgToCache(cache, req.Question[0], resp)

	got, _, hit := getMsgFromCache(cache, req.Question[0])
	if !hit || got == nil {
		t.Fatal("NXDOMAIN with SOA should be cached")
	}
	if got.Rcode != D.RcodeNameError {
		t.Fatalf("Rcode = %d, want NXDOMAIN", got.Rcode)
	}
	if extraHasOPT(got.Extra) {
		t.Fatal("NXDOMAIN GET Extra still has OPT")
	}
	gotSOA, ok := got.Ns[0].(*D.SOA)
	if !ok {
		t.Fatalf("Ns[0] type %T", got.Ns[0])
	}
	gotSOA.Serial = 99
	gotSOA.Hdr.Ttl = 1
	gotSOA.Ns = "mutated.example."

	got2, _, hit := getMsgFromCache(cache, req.Question[0])
	if !hit {
		t.Fatal("second NXDOMAIN GET missed")
	}
	soa2 := got2.Ns[0].(*D.SOA)
	if soa2.Serial != 1 || soa2.Hdr.Ttl == 1 || soa2.Ns != "ns.example." {
		t.Fatalf("cached SOA mutated: %+v", soa2)
	}
	if soa.Serial != 1 || soa.Ns != "ns.example." {
		t.Fatal("caller SOA mutated by cache put")
	}
}

func TestNegativeCacheNXDOMAINWithoutSOANotCached(t *testing.T) {
	cache := Config{}.newCache()
	req := new(D.Msg)
	req.SetQuestion("empty-nx.example.", D.TypeA)
	resp := new(D.Msg)
	resp.SetRcode(req, D.RcodeNameError)
	resp.Extra = []D.RR{&D.OPT{Hdr: D.RR_Header{Name: ".", Rrtype: D.TypeOPT, Class: 1232, Ttl: 0}}}
	putMsgToCache(cache, req.Question[0], resp)
	_, _, hit := getMsgFromCache(cache, req.Question[0])
	if hit {
		t.Fatal("NXDOMAIN without SOA/records must not be cached (ttl=0)")
	}
}

type countingDNSClient struct {
	mu    sync.Mutex
	calls int
	a     []net.IP
	aaaa  []net.IP
}

func (c *countingDNSClient) ExchangeContext(ctx context.Context, m *D.Msg) (*D.Msg, error) {
	c.mu.Lock()
	c.calls++
	c.mu.Unlock()
	q := m.Question[0]
	msg := new(D.Msg)
	msg.SetReply(m)
	switch q.Qtype {
	case D.TypeA:
		for _, ip := range c.a {
			msg.Answer = append(msg.Answer, &D.A{
				Hdr: D.RR_Header{Name: q.Name, Rrtype: D.TypeA, Class: D.ClassINET, Ttl: 60},
				A:   ip,
			})
		}
	case D.TypeAAAA:
		for _, ip := range c.aaaa {
			msg.Answer = append(msg.Answer, &D.AAAA{
				Hdr:  D.RR_Header{Name: q.Name, Rrtype: D.TypeAAAA, Class: D.ClassINET, Ttl: 60},
				AAAA: ip,
			})
		}
	default:
		msg.SetRcode(m, D.RcodeNameError)
	}
	return msg, nil
}

func (c *countingDNSClient) Address() string { return "counting" }

func (c *countingDNSClient) ResetConnection() {}

func (c *countingDNSClient) Calls() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.calls
}

func waitCalls(t *testing.T, c *countingDNSClient, min int) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if c.Calls() >= min {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("client calls = %d, want >= %d", c.Calls(), min)
}

func TestLookupIPCacheHitDoesNotMutateStoredRdata(t *testing.T) {
	r, req := cachedAResolver(t)
	ips, err := r.LookupIPv4(context.Background(), "warm.example")
	if err != nil || len(ips) != 1 || ips[0] != netip.MustParseAddr("192.0.2.1") {
		t.Fatalf("LookupIPv4 = %v, %v", ips, err)
	}

	msg, err := r.ExchangeContext(context.Background(), req)
	if err != nil || len(msg.Answer) != 1 {
		t.Fatalf("ExchangeContext after lookup: %v %v", msg, err)
	}
	a := msg.Answer[0].(*D.A)
	orig := a.A[0]
	a.A[0] ^= 0xff
	msg.Answer[0].Header().Ttl = 1

	msg2, err := r.ExchangeContext(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	a2 := msg2.Answer[0].(*D.A)
	if a2.A[0] != orig {
		t.Fatal("lookupIP peek mutated cached A octets")
	}
	if msg2.Answer[0].Header().Ttl == 1 {
		t.Fatal("lookupIP peek mutated cached TTL")
	}
}

func TestLookupIPv6CacheHitFresh(t *testing.T) {
	client := &countingDNSClient{aaaa: []net.IP{net.ParseIP("2001:db8::1")}}
	r := testResolver(client, 50*time.Millisecond)
	ctx := context.Background()
	got, err := r.LookupIPv6(ctx, "v6.example")
	if err != nil || len(got) != 1 || got[0] != netip.MustParseAddr("2001:db8::1") {
		t.Fatalf("warm LookupIPv6 = %v, %v", got, err)
	}
	calls := client.Calls()
	got, err = r.LookupIPv6(ctx, "v6.example")
	if err != nil || len(got) != 1 || got[0] != netip.MustParseAddr("2001:db8::1") {
		t.Fatalf("hit LookupIPv6 = %v, %v", got, err)
	}
	if client.Calls() != calls {
		t.Fatalf("AAAA cache hit queried upstream (%d -> %d)", calls, client.Calls())
	}
}

func TestLookupIPNegativeCachedNXDOMAIN(t *testing.T) {
	r := testResolver(&staticDNSClient{}, 50*time.Millisecond)
	req := new(D.Msg)
	req.SetQuestion("nx.example.", D.TypeA)
	resp := new(D.Msg)
	resp.SetRcode(req, D.RcodeNameError)
	resp.Ns = []D.RR{&D.SOA{
		Hdr:    D.RR_Header{Name: "example.", Rrtype: D.TypeSOA, Class: D.ClassINET, Ttl: 30},
		Ns:     "ns.example.",
		Mbox:   "hostmaster.example.",
		Minttl: 30,
	}}
	putMsgToCache(r.cache, req.Question[0], resp)

	ips, err := r.LookupIPv4(context.Background(), "nx.example")
	if err != resolver.ErrIPNotFound {
		t.Fatalf("LookupIPv4 NXDOMAIN err = %v, want ErrIPNotFound", err)
	}
	if len(ips) != 0 {
		t.Fatalf("LookupIPv4 NXDOMAIN ips = %v", ips)
	}

	req6 := new(D.Msg)
	req6.SetQuestion("nx.example.", D.TypeAAAA)
	resp6 := resp.Copy()
	resp6.SetQuestion("nx.example.", D.TypeAAAA)
	resp6.SetRcode(req6, D.RcodeNameError)
	putMsgToCache(r.cache, req6.Question[0], resp6)
	ips, err = r.LookupIPv6(context.Background(), "nx.example")
	if err != resolver.ErrIPNotFound || len(ips) != 0 {
		t.Fatalf("LookupIPv6 NXDOMAIN = %v, %v", ips, err)
	}
}

func TestLookupIPStaleRefreshesWithoutWAN(t *testing.T) {
	client := &countingDNSClient{a: []net.IP{net.ParseIP("192.0.2.1").To4()}}
	r := testResolver(client, 50*time.Millisecond)
	ctx := context.Background()
	if _, err := r.LookupIPv4(ctx, "stale.example"); err != nil {
		t.Fatalf("warm: %v", err)
	}
	warmCalls := client.Calls()

	q := D.Question{Name: D.Fqdn("stale.example"), Qtype: D.TypeA, Qclass: D.ClassINET}
	stored, _, hit := r.cache.GetWithExpire(cacheKey(q))
	if !hit || stored == nil {
		t.Fatal("warm cache miss")
	}
	r.cache.SetWithExpire(cacheKey(q), stored, time.Now().Add(-time.Second))

	ips, err := r.LookupIPv4(ctx, "stale.example")
	if err != nil || len(ips) != 1 || ips[0] != netip.MustParseAddr("192.0.2.1") {
		t.Fatalf("stale LookupIPv4 = %v, %v", ips, err)
	}
	waitCalls(t, client, warmCalls+1)
}

func TestLookupIPConcurrentCacheReplaceAndClear(t *testing.T) {
	client := &countingDNSClient{
		a:    []net.IP{net.ParseIP("192.0.2.1").To4()},
		aaaa: []net.IP{net.ParseIP("2001:db8::1")},
	}
	r := testResolver(client, 50*time.Millisecond)
	ctx := context.Background()
	if _, err := r.LookupIPv4(ctx, "conc.example"); err != nil {
		t.Fatal(err)
	}

	req := new(D.Msg)
	req.SetQuestion("conc.example.", D.TypeA)
	resp := new(D.Msg)
	resp.SetReply(req)
	resp.Answer = []D.RR{&D.A{
		Hdr: D.RR_Header{Name: "conc.example.", Rrtype: D.TypeA, Class: D.ClassINET, Ttl: 60},
		A:   net.IPv4(192, 0, 2, 1).To4(),
	}}

	const n = 64
	var wg sync.WaitGroup
	wg.Add(n + 1)
	go func() {
		defer wg.Done()
		for i := 0; i < n; i++ {
			putMsgToCache(r.cache, req.Question[0], resp)
			if i%3 == 0 {
				r.cache.Clear()
			}
		}
	}()
	for i := 0; i < n; i++ {
		go func() {
			defer wg.Done()
			_, _ = r.LookupIPv4(ctx, "conc.example")
			_, _ = r.LookupIPv6(ctx, "conc.example")
		}()
	}
	wg.Wait()
}

// switchableDNSClient holds the queries that arrive while stuck is set, like a
// server that became unreachable, and answers all others at once.
type switchableDNSClient struct {
	countingDNSClient
	stuck   atomic.Bool
	entered chan struct{} // one value per held query
	release chan struct{} // closed to fail the held queries
	waiting sync.WaitGroup
	onReset func()
}

func newSwitchableDNSClient(t *testing.T) *switchableDNSClient {
	t.Helper()
	c := &switchableDNSClient{
		entered: make(chan struct{}, 8),
		release: make(chan struct{}),
	}
	c.a = []net.IP{net.ParseIP("192.0.2.1").To4()}
	t.Cleanup(func() {
		close(c.release)
		c.waiting.Wait()
	})
	return c
}

func (c *switchableDNSClient) ExchangeContext(ctx context.Context, m *D.Msg) (*D.Msg, error) {
	if !c.stuck.Load() {
		return c.countingDNSClient.ExchangeContext(ctx, m)
	}
	c.entered <- struct{}{}
	select {
	case <-c.release:
		return nil, net.ErrClosed
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (c *switchableDNSClient) ResetConnection() {
	if c.onReset != nil {
		c.onReset()
	}
}

// startStuckLookup returns once a lookup is held by the client. Lookups sent to
// the client afterwards are answered again.
func (c *switchableDNSClient) startStuckLookup(t *testing.T, r *Resolver) {
	t.Helper()
	c.stuck.Store(true)
	defer c.stuck.Store(false)
	c.waiting.Add(1)
	go func() {
		defer c.waiting.Done()
		_, _ = r.LookupIPv4(context.Background(), "reset.example")
	}()
	select {
	case <-c.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("the lookup never reached the client")
	}
}

// requireFreshLookup fails when the lookup joins the held one: its deadline is
// well below the DefaultDNSTimeout the held lookup runs with.
func requireFreshLookup(t *testing.T, r *Resolver) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), resolver.DefaultDNSTimeout/2)
	defer cancel()
	ips, err := r.LookupIPv4(ctx, "reset.example")
	if err != nil || len(ips) != 1 || ips[0] != netip.MustParseAddr("192.0.2.1") {
		t.Fatalf("lookup joined the held one: %v, %v", ips, err)
	}
}

func TestResetConnectionReleasesInflightQuery(t *testing.T) {
	t.Run("lookup started before the reset", func(t *testing.T) {
		client := newSwitchableDNSClient(t)
		r := testResolver(client, 50*time.Millisecond)
		client.startStuckLookup(t, r)
		r.ResetConnection()
		requireFreshLookup(t, r)
	})

	t.Run("new lookup while a client reset is still running", func(t *testing.T) {
		client := newSwitchableDNSClient(t)
		r := testResolver(client, 50*time.Millisecond)
		client.startStuckLookup(t, r)
		called := false
		client.onReset = func() {
			called = true
			requireFreshLookup(t, r)
		}
		r.ResetConnection()
		if !called {
			t.Fatal("the client was not reset")
		}
	})

	t.Run("lookup started during the reset", func(t *testing.T) {
		client := newSwitchableDNSClient(t)
		r := testResolver(client, 50*time.Millisecond)
		client.onReset = func() { client.startStuckLookup(t, r) }
		r.ResetConnection()
		requireFreshLookup(t, r)
	})

	t.Run("proxy, direct and default resolvers", func(t *testing.T) {
		clients := make([]*switchableDNSClient, 4)
		resolvers := make([]*Resolver, 4)
		for i := range clients {
			clients[i] = newSwitchableDNSClient(t)
			resolvers[i] = testResolver(clients[i], 50*time.Millisecond)
			clients[i].startStuckLookup(t, resolvers[i])
		}
		rs := Resolvers{Resolver: resolvers[0], ProxyResolver: resolvers[1], DirectResolver: resolvers[2]}
		rs.Resolver.defaultResolver = resolvers[3]
		rs.ResetConnection()
		for _, r := range resolvers {
			requireFreshLookup(t, r)
		}
	})
}

type resetCountingClient struct {
	countingDNSClient
	resets atomic.Int32
}

func (c *resetCountingClient) ResetConnection() { c.resets.Add(1) }

func TestResetConnectionCoversPolicy(t *testing.T) {
	t.Run("every client is reset exactly once", func(t *testing.T) {
		clients := map[string]*resetCountingClient{}
		for _, name := range []string{"shared", "main", "fallback", "policy", "default", "proxy", "proxy policy", "direct"} {
			clients[name] = &resetCountingClient{}
		}
		withoutIPv6 := rewrapClient(clients["shared"], map[string]string{"disable-ipv6": "true"})
		withSubnet := rewrapClient(clients["shared"], map[string]string{"ecs": "198.51.100.0/24"})

		r := &Resolver{
			main:            []dnsClient{clients["main"], withoutIPv6},
			fallback:        []dnsClient{clients["fallback"], withSubnet},
			policyClients:   []dnsClient{clients["policy"], clients["shared"]},
			defaultResolver: &Resolver{main: []dnsClient{clients["default"]}},
		}
		rs := Resolvers{
			Resolver: r,
			ProxyResolver: &Resolver{
				main:          []dnsClient{clients["proxy"], withSubnet},
				policyClients: []dnsClient{clients["proxy policy"], clients["shared"]},
			},
			DirectResolver: &Resolver{
				main:          []dnsClient{clients["direct"], withoutIPv6},
				policyClients: r.policyClients,
			},
		}

		rs.ResetConnection()
		for name, client := range clients {
			if got := client.resets.Load(); got != 1 {
				t.Errorf("%s client reset %d times, want 1", name, got)
			}
		}

		rs.DirectResolver.ResetConnection()
		for name, want := range map[string]int32{"direct": 2, "policy": 2, "shared": 2, "main": 1} {
			if got := clients[name].resets.Load(); got != want {
				t.Errorf("after resetting the direct resolver: %s client reset %d times, want %d", name, got, want)
			}
		}
	})

	t.Run("resolvers without optional parts", func(t *testing.T) {
		client := &resetCountingClient{}
		Resolvers{Resolver: &Resolver{main: []dnsClient{client}}}.ResetConnection()
		if got := client.resets.Load(); got != 1 {
			t.Errorf("client reset %d times, want 1", got)
		}
		(*Resolver)(nil).ResetConnection()
		Resolvers{}.ResetConnection()
	})

	t.Run("policy clients are collected", func(t *testing.T) {
		server := func(addr string) NameServer { return NameServer{Net: "tls", Addr: addr} }
		config := Config{
			Main: []NameServer{server("192.0.2.1:853")},
			Policy: []Policy{
				{Domain: "a.example", NameServers: []NameServer{
					withParam(server("192.0.2.1:853"), "ecs", "198.51.100.0/24"),
					server("192.0.2.2:853"),
				}},
				{Matcher: fakeIPMappingMatcher("b.example"), NameServers: []NameServer{
					withParam(server("192.0.2.2:853"), "disable-ipv6", "true"),
					server("192.0.2.3:853"),
				}},
			},
			ProxyServer: []NameServer{server("192.0.2.4:853")},
			ProxyServerPolicy: []Policy{
				{Domain: "c.example", NameServers: []NameServer{server("192.0.2.5:853")}},
			},
			DirectServer:       []NameServer{server("192.0.2.6:853")},
			DirectFollowPolicy: true,
		}

		rs := NewResolver(config)
		want := []string{"tls://192.0.2.1:853", "tls://192.0.2.2:853", "tls://192.0.2.3:853"}
		if got := clientAddresses(rs.policyClients); !slices.Equal(got, want) {
			t.Errorf("policy clients = %v, want %v", got, want)
		}
		if got := clientAddresses(rs.DirectResolver.policyClients); !slices.Equal(got, want) {
			t.Errorf("direct policy clients = %v, want %v", got, want)
		}
		if got, want := clientAddresses(rs.ProxyResolver.policyClients), []string{"tls://192.0.2.5:853"}; !slices.Equal(got, want) {
			t.Errorf("proxy policy clients = %v, want %v", got, want)
		}

		config.DirectFollowPolicy = false
		if got := NewResolver(config).DirectResolver.policyClients; len(got) != 0 {
			t.Errorf("direct policy clients = %v without direct-nameserver-follow-policy", clientAddresses(got))
		}
	})
}

func BenchmarkGetMsgFromCacheHit(b *testing.B) {
	cache := Config{}.newCache()
	req := new(D.Msg)
	req.SetQuestion("example.com.", D.TypeA)
	resp := new(D.Msg)
	resp.SetReply(req)
	resp.Answer = []D.RR{&D.A{
		Hdr: D.RR_Header{Name: "example.com.", Rrtype: D.TypeA, Class: D.ClassINET, Ttl: 300},
		A:   net.IPv4(192, 0, 2, 1).To4(),
	}}
	putMsgToCache(cache, req.Question[0], resp)

	q := req.Question[0]
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		msg, _, hit := getMsgFromCache(cache, q)
		if !hit || msg == nil {
			b.Fatal("cache miss")
		}
	}
}

func BenchmarkExchangeContextCacheHit(b *testing.B) {
	r, req := cachedAResolver(b)
	ctx := context.Background()
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		msg, err := r.ExchangeContext(ctx, req)
		if err != nil || msg == nil {
			b.Fatalf("ExchangeContext: %v", err)
		}
	}
}

func BenchmarkLookupIPv4CacheHit(b *testing.B) {
	r, _ := cachedAResolver(b)
	ctx := context.Background()
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		ips, err := r.LookupIPv4(ctx, "warm.example")
		if err != nil || len(ips) != 1 {
			b.Fatalf("LookupIPv4: %v %v", ips, err)
		}
	}
}

func TestACacheStoresCompactIPs(t *testing.T) {
	cache := Config{}.newCache()
	req := new(D.Msg)
	req.SetQuestion("compact.example.", D.TypeA)
	resp := new(D.Msg)
	resp.SetReply(req)
	resp.Answer = []D.RR{&D.A{
		Hdr: D.RR_Header{Name: "compact.example.", Rrtype: D.TypeA, Class: D.ClassINET, Ttl: 300},
		A:   net.IPv4(192, 0, 2, 7).To4(),
	}}
	putMsgToCache(cache, req.Question[0], resp)

	mc, ok := cache.(*msgCache)
	if !ok {
		t.Fatalf("cache type %T", cache)
	}
	entry, _, hit := mc.inner.GetWithExpire(cacheKey(req.Question[0]))
	if !hit || entry == nil {
		t.Fatal("expected cache hit")
	}
	if entry.msg != nil {
		t.Fatal("pure A answer retained a full DNS message tree")
	}
	if len(entry.ips) != 1 || entry.ips[0] != netip.MustParseAddr("192.0.2.7") {
		t.Fatalf("compact ips = %v", entry.ips)
	}

	got, _, hit := getMsgFromCache(cache, req.Question[0])
	if !hit || got == nil {
		t.Fatal("expand miss")
	}
	a, ok := got.Answer[0].(*D.A)
	if !ok || !a.A.Equal(net.IPv4(192, 0, 2, 7)) {
		t.Fatalf("expanded A = %v", got.Answer)
	}
	a.A[0] ^= 0xff
	ips, _, hit := peekIPsFromCache(cache, req.Question[0])
	if !hit || len(ips) != 1 || ips[0] != netip.MustParseAddr("192.0.2.7") {
		t.Fatalf("peek after mutate = %v hit=%v", ips, hit)
	}
}

func TestGetMsgFromCacheCompactAllocs(t *testing.T) {
	cache := Config{}.newCache()
	req := new(D.Msg)
	req.SetQuestion("alloc.example.", D.TypeA)
	resp := new(D.Msg)
	resp.SetReply(req)
	resp.Answer = []D.RR{&D.A{
		Hdr: D.RR_Header{Name: "alloc.example.", Rrtype: D.TypeA, Class: D.ClassINET, Ttl: 300},
		A:   net.IPv4(192, 0, 2, 13).To4(),
	}}
	putMsgToCache(cache, req.Question[0], resp)
	q := req.Question[0]
	msg, _, hit := getMsgFromCache(cache, q)
	if !hit || msg == nil {
		t.Fatal("warmup miss")
	}

	allocs := testing.AllocsPerRun(200, func() {
		got, _, ok := getMsgFromCache(cache, q)
		if !ok || got == nil {
			panic("cache miss")
		}
	})
	// expand() builds a unique Msg (about 5 allocs). A second cloneMsg was 10.
	if allocs > 6 {
		t.Fatalf("compact getMsgFromCache allocs = %.1f, want <= 6 (single expand)", allocs)
	}
}

func TestCNAMEAnswerIsNotCompacted(t *testing.T) {
	cache := Config{}.newCache()
	req := new(D.Msg)
	req.SetQuestion("alias.example.", D.TypeA)
	resp := new(D.Msg)
	resp.SetReply(req)
	resp.Answer = []D.RR{
		&D.CNAME{
			Hdr:    D.RR_Header{Name: "alias.example.", Rrtype: D.TypeCNAME, Class: D.ClassINET, Ttl: 60},
			Target: "canonical.example.",
		},
		&D.A{
			Hdr: D.RR_Header{Name: "canonical.example.", Rrtype: D.TypeA, Class: D.ClassINET, Ttl: 60},
			A:   net.IPv4(192, 0, 2, 9).To4(),
		},
	}
	putMsgToCache(cache, req.Question[0], resp)

	mc := cache.(*msgCache)
	entry, _, hit := mc.inner.GetWithExpire(cacheKey(req.Question[0]))
	if !hit || entry == nil || entry.msg == nil {
		t.Fatal("CNAME chain must stay a full message")
	}
	if _, ok := entry.msg.Answer[0].(*D.CNAME); !ok {
		t.Fatalf("Answer[0] type %T", entry.msg.Answer[0])
	}
}

func TestCompactACacheRetainsLessThanFullClone(t *testing.T) {
	req := new(D.Msg)
	req.SetQuestion("heap.example.", D.TypeA)
	resp := new(D.Msg)
	resp.SetReply(req)
	resp.Answer = []D.RR{&D.A{
		Hdr: D.RR_Header{Name: "heap.example.", Rrtype: D.TypeA, Class: D.ClassINET, Ttl: 300},
		A:   net.IPv4(192, 0, 2, 11).To4(),
	}}
	tmp := *resp
	tmp.Extra = extraWithoutOPT(resp.Extra)
	full := cloneMsg(&tmp)
	compact := compactIPs(cacheKey(req.Question[0]), full)
	if compact == nil {
		t.Fatal("expected compact encoding")
	}
	if estimateCacheBytes(full) <= estimateCompactBytes(compact)*2 {
		t.Fatalf("compact encoding is not smaller: full=%d compact=%d",
			estimateCacheBytes(full), estimateCompactBytes(compact))
	}
}

func estimateCacheBytes(msg *D.Msg) int {
	if msg == nil {
		return 0
	}
	n := 128 // Msg + header
	n += len(msg.Question) * 32
	for _, rr := range msg.Answer {
		n += 64
		if a, ok := rr.(*D.A); ok {
			n += len(a.Hdr.Name) + len(a.A)
		}
		if a, ok := rr.(*D.AAAA); ok {
			n += len(a.Hdr.Name) + len(a.AAAA)
		}
	}
	return n
}

func estimateCompactBytes(e *cacheEntry) int {
	if e == nil {
		return 0
	}
	n := 48 + len(e.ips)*16
	return n
}
