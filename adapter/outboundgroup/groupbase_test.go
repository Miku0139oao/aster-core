package outboundgroup

import (
	"context"
	"fmt"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Miku0139oao/aster-core/common/utils"
	C "github.com/Miku0139oao/aster-core/constant"
	P "github.com/Miku0139oao/aster-core/constant/provider"
)

// countingProvider counts how often a group reads its proxies. Only the methods
// GetProxies needs are implemented.
type countingProvider struct {
	P.ProxyProvider
	proxies []C.Proxy
	version uint32
	reads   int
}

func (p *countingProvider) Proxies() []C.Proxy {
	p.reads++
	return p.proxies
}

func (p *countingProvider) Version() uint32 {
	return p.version
}

func (p *countingProvider) VehicleType() P.VehicleType {
	return P.Inline
}

func (p *countingProvider) Touch() {}

func (p *countingProvider) update(proxies ...C.Proxy) {
	p.proxies = proxies
	p.version++
}

func expectProxies(t *testing.T, gb *GroupBase, want ...C.Proxy) {
	t.Helper()
	got := gb.GetProxies(true)
	if len(got) != len(want) {
		t.Fatalf("group has %d proxies, want %d", len(got), len(want))
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("proxy %d is %q, want %q", i, got[i].Name(), want[i].Name())
		}
	}
}

func TestEmptyResultIsCached(t *testing.T) {
	fallback := newURLTestProxyStub("fallback", true, 10)
	hk := newURLTestProxyStub("HK 1", true, 10)
	kr := newURLTestProxyStub("KR 1", true, 10)
	provider := &countingProvider{}
	provider.update(hk)
	gb := NewGroupBase(GroupBaseOption{
		Name:          "korea",
		Type:          C.Selector,
		Filter:        "KR",
		EmptyFallback: fallback,
		Providers:     []P.ProxyProvider{provider},
	})

	expectProxies(t, gb, fallback)
	reads := provider.reads
	expectProxies(t, gb, fallback)
	if provider.reads != reads {
		t.Fatal("the empty result was filtered again although the provider did not change")
	}

	// An update replaces the cached result, in both directions.
	provider.update(hk, kr)
	expectProxies(t, gb, kr)
	provider.update(hk)
	expectProxies(t, gb, fallback)

	expectProxies(t, NewGroupBase(GroupBaseOption{Name: "no-provider", Type: C.Selector, EmptyFallback: fallback}))
}

// timedURLTestProxy needs a second for every URL test.
type timedURLTestProxy struct {
	*urlTestProxyStub
	started, running, peak *atomic.Int64
}

func (p *timedURLTestProxy) URLTest(ctx context.Context, _ string, _ utils.IntRanges[uint16]) (uint16, error) {
	p.started.Add(1)
	now := p.running.Add(1)
	defer p.running.Add(-1)
	for seen := p.peak.Load(); now > seen && !p.peak.CompareAndSwap(seen, now); seen = p.peak.Load() {
	}
	select {
	case <-time.After(time.Second):
		return p.delay, nil
	case <-ctx.Done():
		return 0, ctx.Err()
	}
}

func TestGroupURLTestLimit(t *testing.T) {
	const proxyCount = 8
	run := func(t *testing.T, limit int, timeout time.Duration, wantDelays int, wantStarted, wantPeak int64) {
		synctest.Test(t, func(t *testing.T) {
			var started, running, peak atomic.Int64
			provider := &countingProvider{}
			var proxies []C.Proxy
			for i := range proxyCount {
				proxies = append(proxies, &timedURLTestProxy{
					urlTestProxyStub: newURLTestProxyStub(fmt.Sprintf("proxy-%d", i), true, 10).(*urlTestProxyStub),
					started:          &started,
					running:          &running,
					peak:             &peak,
				})
			}
			provider.update(proxies...)
			gb := NewGroupBase(GroupBaseOption{Name: "group", Type: C.Selector, Providers: []P.ProxyProvider{provider}})
			gb.urlTestLimit = limit

			ctx, cancel := context.WithTimeout(context.Background(), timeout)
			defer cancel()
			delays, err := gb.URLTest(ctx, "https://example.com", nil)
			if err != nil {
				t.Fatal(err)
			}
			if len(delays) != wantDelays {
				t.Errorf("got %d delays, want %d", len(delays), wantDelays)
			}
			if got := started.Load(); got != wantStarted {
				t.Errorf("%d tests were started, want %d", got, wantStarted)
			}
			if got := peak.Load(); got != wantPeak {
				t.Errorf("%d tests ran at once, want %d", got, wantPeak)
			}
		})
	}

	t.Run("unlimited", func(t *testing.T) {
		run(t, 0, 1500*time.Millisecond, proxyCount, proxyCount, proxyCount)
	})
	t.Run("limited", func(t *testing.T) {
		run(t, 3, time.Minute, proxyCount, proxyCount, 3)
	})
	// Two rounds finish and the third is cut off. The last two proxies are not
	// tested at all, so they are not marked as dead either.
	t.Run("deadline", func(t *testing.T) {
		run(t, 2, 2500*time.Millisecond, 4, 6, 2)
	})
}

// referenceEmptyGroup reads the proxies the way groups did when they never kept
// an empty result: every call filters again.
func referenceEmptyGroup(gb *GroupBase) []C.Proxy {
	gb.getProxiesMutex.Lock()
	gb.providerVersions = nil
	gb.getProxiesMutex.Unlock()
	return gb.GetProxies(false)
}

func BenchmarkEmptyGroup(b *testing.B) {
	proxies := make([]C.Proxy, 500)
	for i := range proxies {
		proxies[i] = newURLTestProxyStub(fmt.Sprintf("HK Premium %03d", i), true, 10)
	}
	provider := &countingProvider{}
	provider.update(proxies...)
	fallback := newURLTestProxyStub("fallback", true, 10)
	gb := NewGroupBase(GroupBaseOption{
		Name:          "korea",
		Type:          C.Selector,
		Filter:        "(?i)korea`(?i)seoul`KR",
		EmptyFallback: fallback,
		Providers:     []P.ProxyProvider{provider},
	})

	run := func(getProxies func() []C.Proxy) func(b *testing.B) {
		return func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				if got := getProxies(); len(got) != 1 || got[0] != fallback {
					b.Fatal("the group is not empty")
				}
			}
		}
	}
	b.Run("old", run(func() []C.Proxy { return referenceEmptyGroup(gb) }))
	b.Run("new", run(func() []C.Proxy { return gb.GetProxies(false) }))
}
