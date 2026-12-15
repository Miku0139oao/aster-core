package outboundgroup

import (
	"encoding/json"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	adapterprovider "github.com/Miku0139oao/aster-core/adapter/provider"
	C "github.com/Miku0139oao/aster-core/constant"
	P "github.com/Miku0139oao/aster-core/constant/provider"
)

const selectedRaceIterations = 300

func newGroupTestProvider(t *testing.T, name string, proxies ...C.Proxy) P.ProxyProvider {
	t.Helper()
	healthCheck := adapterprovider.NewHealthCheck(proxies, "https://example.com", 0, 0, true, nil)
	provider, err := adapterprovider.NewCompatibleProvider(name, proxies, healthCheck)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = provider.Close() })
	return provider
}

func waitForGroupTest(t *testing.T, wg *sync.WaitGroup, timeout time.Duration) {
	t.Helper()
	done := make(chan struct{})
	go func() {
		wg.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(timeout):
		t.Fatal("group concurrency test timed out")
	}
}

func waitForCondition(t *testing.T, timeout time.Duration, cond func() bool) {
	t.Helper()
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	ticker := time.NewTicker(time.Millisecond)
	defer ticker.Stop()
	for {
		if cond() {
			return
		}
		select {
		case <-timer.C:
			t.Fatal("condition not reached before timeout")
		case <-ticker.C:
		}
	}
}

// TestGroupSelectedConcurrent exercises API Set/ForceSet against the dial path
// for every group that stores a fixed proxy name; run with -race.
func TestGroupSelectedConcurrent(t *testing.T) {
	t.Run("selector", func(t *testing.T) {
		a := newURLTestProxyStub("a", true, 10)
		b := newURLTestProxyStub("b", true, 20)
		provider := newGroupTestProvider(t, "selector-provider", a, b)
		group, err := NewSelector(
			GroupCommonOption{Name: "selector", URL: "https://example.com"},
			SelectorOption{DefaultSelected: "a"},
			a,
			[]P.ProxyProvider{provider},
		)
		if err != nil {
			t.Fatal(err)
		}

		start := make(chan struct{})
		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			<-start
			for i := 0; i < selectedRaceIterations; i++ {
				if err := group.Set("a"); err != nil {
					t.Errorf("Set(a): %v", err)
					return
				}
				if err := group.Set("b"); err != nil {
					t.Errorf("Set(b): %v", err)
					return
				}
				group.ForceSet("a")
			}
		}()
		go func() {
			defer wg.Done()
			<-start
			for i := 0; i < selectedRaceIterations; i++ {
				_ = group.Unwrap(nil, false)
				_ = group.Now()
				if i%16 == 0 {
					_, _ = json.Marshal(group)
				}
			}
		}()
		close(start)
		waitForGroupTest(t, &wg, 30*time.Second)
	})

	t.Run("fallback", func(t *testing.T) {
		dead := newURLTestProxyStub("dead", false, 0xffff)
		alive := newURLTestProxyStub("alive", true, 10)
		provider := newGroupTestProvider(t, "fallback-provider", dead, alive)
		group, err := NewFallback(
			GroupCommonOption{Name: "fallback", URL: "https://example.com"},
			FallbackOption{},
			alive,
			[]P.ProxyProvider{provider},
		)
		if err != nil {
			t.Fatal(err)
		}
		group.ForceSet("dead")

		start := make(chan struct{})
		var wg sync.WaitGroup
		wg.Add(3)
		go func() {
			defer wg.Done()
			<-start
			for i := 0; i < selectedRaceIterations; i++ {
				group.ForceSet("dead")
			}
		}()
		for r := 0; r < 2; r++ {
			go func() {
				defer wg.Done()
				<-start
				for i := 0; i < selectedRaceIterations; i++ {
					_ = group.Unwrap(nil, false)
					_ = group.Now()
					if i%16 == 0 {
						_, _ = json.Marshal(group)
					}
				}
			}()
		}
		close(start)
		waitForGroupTest(t, &wg, 30*time.Second)
	})

	t.Run("url-test", func(t *testing.T) {
		a := newURLTestProxyStub("a", true, 10)
		b := newURLTestProxyStub("b", true, 20)
		provider := newGroupTestProvider(t, "url-test-provider", a, b)
		group, err := NewURLTest(
			GroupCommonOption{Name: "url-test", URL: "https://example.com"},
			URLTestOption{},
			a,
			[]P.ProxyProvider{provider},
		)
		if err != nil {
			t.Fatal(err)
		}

		start := make(chan struct{})
		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			<-start
			for i := 0; i < selectedRaceIterations; i++ {
				if i%2 == 0 {
					group.ForceSet("a")
				} else {
					group.ForceSet("b")
				}
			}
		}()
		go func() {
			defer wg.Done()
			<-start
			for i := 0; i < selectedRaceIterations; i++ {
				_ = group.Unwrap(nil, false)
				_ = group.Now()
				if i%16 == 0 {
					_, _ = json.Marshal(group)
				}
			}
		}()
		close(start)
		waitForGroupTest(t, &wg, 30*time.Second)
	})
}

// TestGroupFailedTimesConcurrent pins the corrected GroupBase failure
// accounting fix: healthCheck must not be invoked while failedTestMux is held
// (it resets the counter under the same mutex) and concurrent onDialFailed /
// onDialSuccess / healthCheck must be race-free.
func TestGroupFailedTimesConcurrent(t *testing.T) {
	failErr := errors.New("i/o timeout")

	t.Run("health check does not deadlock", func(t *testing.T) {
		gb := NewGroupBase(GroupBaseOption{Name: "failed-times-deadlock", Type: C.Fallback, MaxFailedTimes: 1})

		// First failure only starts the window; wait until it is accounted.
		gb.onDialFailed(C.Vmess, failErr, func() {})
		waitForCondition(t, 5*time.Second, func() bool {
			gb.failedTestMux.Lock()
			defer gb.failedTestMux.Unlock()
			return gb.failedTimes == 1
		})

		// Second failure reaches maxFailedTimes and runs fn, which is
		// healthCheck() and re-locks failedTestMux to reset the counter.
		done := make(chan struct{})
		gb.onDialFailed(C.Vmess, failErr, func() {
			gb.healthCheck()
			close(done)
		})
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Fatal("healthCheck deadlocked: onDialFailed ran fn while holding failedTestMux")
		}
	})

	t.Run("concurrent accounting", func(t *testing.T) {
		gb := NewGroupBase(GroupBaseOption{Name: "failed-times-concurrent", Type: C.Fallback, MaxFailedTimes: 1})
		const iterations = 300

		var started, finished atomic.Int64
		start := make(chan struct{})
		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			<-start
			for i := 0; i < iterations; i++ {
				gb.onDialFailed(C.Vmess, failErr, func() {
					started.Add(1)
					gb.healthCheck()
					finished.Add(1)
				})
			}
		}()
		go func() {
			defer wg.Done()
			<-start
			for i := 0; i < iterations; i++ {
				gb.onDialSuccess()
				gb.healthCheck()
			}
		}()
		close(start)
		waitForGroupTest(t, &wg, 30*time.Second)

		// Any health check entered from a failure goroutine must complete.
		waitForCondition(t, 5*time.Second, func() bool {
			return started.Load() == finished.Load()
		})
	})
}
