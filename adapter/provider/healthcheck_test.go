package provider

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/Miku0139oao/aster-core/adapter/outbound"
	"github.com/Miku0139oao/aster-core/common/utils"
	C "github.com/Miku0139oao/aster-core/constant"
)

type blockingHealthCheckProxy struct {
	*outbound.Base
	entered chan struct{}
	release chan struct{}
}

func (p *blockingHealthCheckProxy) Adapter() C.ProxyAdapter {
	return p.Base
}

func (p *blockingHealthCheckProxy) AliveForTestUrl(string) bool {
	return true
}

func (p *blockingHealthCheckProxy) DelayHistory() []C.DelayHistory {
	return nil
}

func (p *blockingHealthCheckProxy) ExtraDelayHistories() map[string]C.ProxyState {
	return nil
}

func (p *blockingHealthCheckProxy) LastDelayForTestUrl(string) uint16 {
	return 0
}

func (p *blockingHealthCheckProxy) URLTest(ctx context.Context, _ string, _ utils.IntRanges[uint16]) (uint16, error) {
	select {
	case p.entered <- struct{}{}:
	default:
	}
	select {
	case <-p.release:
		return 1, nil
	case <-ctx.Done():
		return 0, ctx.Err()
	}
}

func newBlockingHealthCheckProxy(name string) *blockingHealthCheckProxy {
	return &blockingHealthCheckProxy{
		Base:    outbound.NewBase(outbound.BaseOption{Name: name, Type: C.Direct}),
		entered: make(chan struct{}, 1),
		release: make(chan struct{}),
	}
}

func TestHealthCheckProxiesConcurrent(t *testing.T) {
	proxy := newBlockingHealthCheckProxy("blocking")
	hc := NewHealthCheck([]C.Proxy{proxy}, "https://example.com", 0, 0, false, nil)

	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(proxy.release) }) }
	defer release()

	// Hold the single-flight health check inside URLTest so updates and
	// additional checks race with an in-flight execute().
	leaderDone := make(chan struct{})
	go func() {
		defer close(leaderDone)
		hc.check()
	}()
	select {
	case <-proxy.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("health check did not reach URLTest")
	}

	const (
		workers    = 8
		iterations = 500
	)
	var wg sync.WaitGroup
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			for i := 0; i < iterations; i++ {
				if (i+w)%2 == 0 {
					hc.setProxies([]C.Proxy{proxy})
				} else {
					hc.setProxies([]C.Proxy{proxy, proxy})
				}
				hc.check()
			}
		}(w)
	}

	release()

	waitDone := make(chan struct{})
	go func() {
		wg.Wait()
		close(waitDone)
	}()
	select {
	case <-waitDone:
	case <-time.After(30 * time.Second):
		t.Fatal("workers did not finish")
	}
	select {
	case <-leaderDone:
	case <-time.After(5 * time.Second):
		t.Fatal("health check did not finish")
	}
}
