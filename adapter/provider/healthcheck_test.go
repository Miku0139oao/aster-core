package provider

import (
	"context"
	"fmt"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Miku0139oao/aster-core/adapter"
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

const (
	providerTestURL = "https://provider.example/generate_204"
	groupTestURL    = "https://group.example/generate_204"
	otherTestURL    = "https://other.example/generate_204"
)

// recordingHealthCheckProxy records its URL tests. run, when set, decides how
// long a test takes and whether it fails.
type recordingHealthCheckProxy struct {
	*blockingHealthCheckProxy
	run func(ctx context.Context) error

	mu     sync.Mutex
	urls   []string
	failed int
}

func (p *recordingHealthCheckProxy) URLTest(ctx context.Context, url string, _ utils.IntRanges[uint16]) (uint16, error) {
	p.mu.Lock()
	p.urls = append(p.urls, url)
	p.mu.Unlock()
	if p.run == nil {
		return 1, nil
	}
	if err := p.run(ctx); err != nil {
		p.mu.Lock()
		p.failed++
		p.mu.Unlock()
		return 0, err
	}
	return 1, nil
}

func (p *recordingHealthCheckProxy) failures() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.failed
}

func newRecordingHealthCheckProxy(name string, run func(ctx context.Context) error) *recordingHealthCheckProxy {
	return &recordingHealthCheckProxy{blockingHealthCheckProxy: newBlockingHealthCheckProxy(name), run: run}
}

// succeedAfter is a URL test that needs d to succeed.
func succeedAfter(d time.Duration) func(ctx context.Context) error {
	return func(ctx context.Context) error {
		select {
		case <-time.After(d):
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

// expectTested waits until the bubble is idle and compares the URLs proxy was
// tested with since the last call. want has to be sorted.
func expectTested(t *testing.T, proxy *recordingHealthCheckProxy, want ...string) {
	t.Helper()
	synctest.Wait()
	proxy.mu.Lock()
	got := proxy.urls
	proxy.urls = nil
	proxy.mu.Unlock()
	slices.Sort(got)
	if !slices.Equal(got, want) {
		t.Fatalf("%s was tested with %q, want %q", proxy.Name(), got, want)
	}
}

// newIsolatedHealthCheck returns a health check that shares tests only with the
// users of runner. It has to be called inside a synctest bubble.
func newIsolatedHealthCheck(t *testing.T, runner *urlTestRunner, url string, interval uint, proxies ...C.Proxy) *HealthCheck {
	t.Helper()
	hc := NewHealthCheck(proxies, url, 0, interval, false, nil)
	hc.tests = runner
	t.Cleanup(hc.close)
	return hc
}

func TestBackgroundChecksAreMerged(t *testing.T) {
	t.Run("equal tests", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			runner := newURLTestRunner(maxConcurrentTests)
			proxy := newRecordingHealthCheckProxy("shared", succeedAfter(2*time.Second))
			first := newIsolatedHealthCheck(t, runner, providerTestURL, 300, proxy)
			second := newIsolatedHealthCheck(t, runner, providerTestURL, 300, proxy)

			go first.checkInBackground()
			synctest.Wait()
			secondDone := make(chan struct{})
			go func() {
				defer close(secondDone)
				second.checkInBackground()
			}()
			synctest.Wait()

			// The health check that started the test goes away, the other one
			// still gets the result.
			first.close()
			<-secondDone
			expectTested(t, proxy, providerTestURL)
			if got := proxy.failures(); got != 0 {
				t.Fatalf("closing the first health check failed %d tests", got)
			}

			second.checkInBackground()
			expectTested(t, proxy) // the last result is recent

			time.Sleep(recentTestWindow)
			second.checkInBackground()
			expectTested(t, proxy, providerTestURL)

			// Finished results must not keep proxies alive.
			time.Sleep(2 * recentTestWindow)
			synctest.Wait()
			runner.mu.Lock()
			defer runner.mu.Unlock()
			if len(runner.calls) != 0 || len(runner.finished) != 0 {
				t.Fatalf("runner still holds %d running and %d finished tests", len(runner.calls), len(runner.finished))
			}
		})
	})

	t.Run("different tests", func(t *testing.T) {
		unifiedDelay := adapter.UnifiedDelay.Load()
		t.Cleanup(func() { adapter.UnifiedDelay.Store(unifiedDelay) })

		synctest.Test(t, func(t *testing.T) {
			runner := newURLTestRunner(maxConcurrentTests)
			proxy := newRecordingHealthCheckProxy("shared", succeedAfter(time.Second))
			noContent, err := utils.NewUnsignedRanges[uint16]("204")
			if err != nil {
				t.Fatal(err)
			}
			anyStatus := newIsolatedHealthCheck(t, runner, providerTestURL, 300, proxy)
			oneStatus := newIsolatedHealthCheck(t, runner, providerTestURL, 300, proxy)
			oneStatus.expectedStatus = noContent
			otherURL := newIsolatedHealthCheck(t, runner, otherTestURL, 300, proxy)

			var wg sync.WaitGroup
			for _, hc := range []*HealthCheck{anyStatus, oneStatus, otherURL} {
				wg.Add(1)
				go func() {
					defer wg.Done()
					hc.checkInBackground()
				}()
			}
			wg.Wait()
			expectTested(t, proxy, otherTestURL, providerTestURL, providerTestURL)

			adapter.UnifiedDelay.Store(!unifiedDelay)
			anyStatus.checkInBackground()
			expectTested(t, proxy, providerTestURL)
		})
	})

	t.Run("test nobody waits for", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			runner := newURLTestRunner(maxConcurrentTests)
			proxy := newRecordingHealthCheckProxy("abandoned", succeedAfter(4*time.Second))
			closed := newIsolatedHealthCheck(t, runner, providerTestURL, 300, proxy)
			other := newIsolatedHealthCheck(t, runner, providerTestURL, 300, proxy)

			go closed.checkInBackground()
			synctest.Wait()
			closed.close()
			expectTested(t, proxy, providerTestURL)
			if got := proxy.failures(); got != 1 {
				t.Fatalf("%d tests were cancelled, want 1", got)
			}

			// A cancelled test is not a recent result.
			other.checkInBackground()
			expectTested(t, proxy, providerTestURL)
			if got := proxy.failures(); got != 1 {
				t.Fatalf("%d tests failed, want 1", got)
			}
		})
	})

	t.Run("shorter timeout", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			runner := newURLTestRunner(maxConcurrentTests)
			proxy := newRecordingHealthCheckProxy("slow", succeedAfter(3*time.Second))
			impatient := newIsolatedHealthCheck(t, runner, providerTestURL, 300, proxy)
			impatient.timeout = time.Second
			patient := newIsolatedHealthCheck(t, runner, providerTestURL, 300, proxy)

			go impatient.checkInBackground()
			synctest.Wait()
			patient.checkInBackground()
			expectTested(t, proxy, providerTestURL, providerTestURL)
			if got := proxy.failures(); got != 1 {
				t.Fatalf("%d tests failed, want only the one with the shorter timeout", got)
			}
		})
	})
}

func TestForcedCheckIsNotSkipped(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		runner := newURLTestRunner(maxConcurrentTests)
		proxy := newRecordingHealthCheckProxy("proxy", succeedAfter(time.Second))
		hc := newIsolatedHealthCheck(t, runner, providerTestURL, 300, proxy)

		hc.checkInBackground()
		expectTested(t, proxy, providerTestURL)
		hc.check()
		expectTested(t, proxy, providerTestURL)
		hc.checkInBackground()
		expectTested(t, proxy)

		// Two explicit requests at the same time share one test.
		go hc.check()
		synctest.Wait()
		hc.check()
		expectTested(t, proxy, providerTestURL)
	})
}

func TestQueueingDoesNotConsumeTimeout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		runner := newURLTestRunner(1)
		holding := newRecordingHealthCheckProxy("holding", succeedAfter(4*time.Second))
		queued := newRecordingHealthCheckProxy("queued", succeedAfter(4*time.Second))
		abandoned := newRecordingHealthCheckProxy("abandoned", nil)
		holder := newIsolatedHealthCheck(t, runner, providerTestURL, 300, holding)
		waiter := newIsolatedHealthCheck(t, runner, providerTestURL, 300, queued)
		closed := newIsolatedHealthCheck(t, runner, providerTestURL, 300, abandoned)

		start := time.Now()
		go holder.check()
		synctest.Wait()

		closedDone := make(chan struct{})
		go func() {
			defer close(closedDone)
			closed.check()
		}()
		synctest.Wait()
		closed.close()
		<-closedDone
		if elapsed := time.Since(start); elapsed != 0 {
			t.Fatalf("closing a health check in the queue took %v", elapsed)
		}

		waiter.check()
		if elapsed, want := time.Since(start), 8*time.Second; elapsed != want {
			t.Fatalf("both tests took %v, want %v", elapsed, want)
		}
		expectTested(t, holding, providerTestURL)
		expectTested(t, queued, providerTestURL)
		expectTested(t, abandoned)
		if got := queued.failures(); got != 0 {
			t.Fatal("the test timed out because it had to wait for a slot")
		}
	})
}

func TestConcurrentTestsAreBounded(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const (
			limit        = 4
			healthChecks = 3
			proxiesEach  = 10
		)
		runner := newURLTestRunner(limit)
		var running, peak atomic.Int64
		run := func(ctx context.Context) error {
			now := running.Add(1)
			defer running.Add(-1)
			for seen := peak.Load(); now > seen && !peak.CompareAndSwap(seen, now); seen = peak.Load() {
			}
			return succeedAfter(time.Second)(ctx)
		}

		var all []*recordingHealthCheckProxy
		var wg sync.WaitGroup
		for i := range healthChecks {
			var proxies []C.Proxy
			for j := range proxiesEach {
				proxy := newRecordingHealthCheckProxy(fmt.Sprintf("proxy-%d-%d", i, j), run)
				all = append(all, proxy)
				proxies = append(proxies, proxy)
			}
			hc := newIsolatedHealthCheck(t, runner, providerTestURL, 300, proxies...)
			wg.Add(1)
			go func() {
				defer wg.Done()
				hc.checkInBackground()
			}()
		}
		wg.Wait()

		if got := peak.Load(); got != limit {
			t.Fatalf("%d tests ran at once, want %d", got, limit)
		}
		for _, proxy := range all {
			expectTested(t, proxy, providerTestURL)
		}
	})
}

func TestCommitPendingTasks(t *testing.T) {
	t.Run("start applies registered tasks", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			proxy := newRecordingHealthCheckProxy("proxy", nil)
			hc := newIsolatedHealthCheck(t, newURLTestRunner(maxConcurrentTests), "", 0, proxy)
			hc.registerHealthCheckTask(groupTestURL, nil, "", 60)
			if hc.auto() {
				t.Fatal("a registered task took effect before the start")
			}

			hc.start()
			expectTested(t, proxy, groupTestURL)
			hc.start()
			hc.commitPendingTasks()
			expectTested(t, proxy)

			// The first round is up to a tenth of the interval late, the
			// following ones are regular.
			time.Sleep(66 * time.Second)
			expectTested(t, proxy, groupTestURL)
			time.Sleep(60 * time.Second)
			expectTested(t, proxy, groupTestURL)
		})
	})

	t.Run("commit before start", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			proxy := newRecordingHealthCheckProxy("proxy", nil)
			hc := newIsolatedHealthCheck(t, newURLTestRunner(maxConcurrentTests), "", 0, proxy)
			hc.registerHealthCheckTask(groupTestURL, nil, "", 60)
			hc.commitPendingTasks()
			expectTested(t, proxy)

			// Another configuration is being parsed when the provider starts.
			hc.discardPendingTasks()
			hc.registerHealthCheckTask(otherTestURL, nil, "", 60)
			hc.start()
			expectTested(t, proxy, groupTestURL)
		})
	})

	t.Run("registered tasks wait for the commit", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			proxy := newRecordingHealthCheckProxy("proxy", nil)
			hc := newIsolatedHealthCheck(t, newURLTestRunner(maxConcurrentTests), "", 0, proxy)
			hc.registerHealthCheckTask(groupTestURL, nil, "", 60)
			hc.start()
			expectTested(t, proxy, groupTestURL)

			// A configuration that fails to parse never commits.
			hc.discardPendingTasks()
			hc.registerHealthCheckTask(otherTestURL, nil, "", 5)
			time.Sleep(66 * time.Second)
			expectTested(t, proxy, groupTestURL)

			// Committing what is running already changes nothing, the rounds
			// included.
			hc.discardPendingTasks()
			hc.registerHealthCheckTask(groupTestURL, nil, "", 60)
			hc.commitPendingTasks()
			expectTested(t, proxy)
			time.Sleep(60 * time.Second)
			expectTested(t, proxy, groupTestURL)
		})
	})

	t.Run("only additions are tested", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			hk := newRecordingHealthCheckProxy("HK", nil)
			jp := newRecordingHealthCheckProxy("JP", nil)
			us := newRecordingHealthCheckProxy("US", nil)
			hc := newIsolatedHealthCheck(t, newURLTestRunner(maxConcurrentTests), "", 0, hk, jp, us)
			hc.registerHealthCheckTask(groupTestURL, nil, "HK", 600)
			hc.start()
			expectTested(t, hk, groupTestURL)
			expectTested(t, jp)
			expectTested(t, us)

			// Long enough for the results not to count as recent.
			time.Sleep(2 * recentTestWindow)
			hc.discardPendingTasks()
			hc.registerHealthCheckTask(groupTestURL, nil, "HK`JP", 600)
			hc.registerHealthCheckTask(otherTestURL, nil, "", 600)
			hc.commitPendingTasks()
			expectTested(t, hk, otherTestURL)
			expectTested(t, jp, groupTestURL, otherTestURL)
			expectTested(t, us, otherTestURL)

			// Removed tasks are gone from every later check.
			time.Sleep(2 * recentTestWindow)
			hc.discardPendingTasks()
			hc.registerHealthCheckTask(groupTestURL, nil, "HK", 600)
			hc.commitPendingTasks()
			expectTested(t, hk)
			hc.check()
			expectTested(t, hk, groupTestURL)
			expectTested(t, jp)
			expectTested(t, us)

			// Another expected status makes the old results meaningless.
			noContent, err := utils.NewUnsignedRanges[uint16]("204")
			if err != nil {
				t.Fatal(err)
			}
			hc.discardPendingTasks()
			hc.registerHealthCheckTask(groupTestURL, noContent, "HK", 600)
			hc.commitPendingTasks()
			expectTested(t, hk, groupTestURL)
		})
	})

	t.Run("interval", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			proxy := newRecordingHealthCheckProxy("proxy", nil)
			hc := newIsolatedHealthCheck(t, newURLTestRunner(maxConcurrentTests), "", 0, proxy)
			commit := func(interval uint) {
				hc.discardPendingTasks()
				hc.registerHealthCheckTask(groupTestURL, nil, "", interval)
				hc.commitPendingTasks()
			}

			hc.start()
			commit(0)
			time.Sleep(time.Hour)
			expectTested(t, proxy)

			// The periodic checks start with a test right away.
			commit(600)
			expectTested(t, proxy, groupTestURL)

			// A shorter interval counts from now on.
			commit(20)
			expectTested(t, proxy)
			time.Sleep(22 * time.Second)
			expectTested(t, proxy, groupTestURL)

			commit(0)
			time.Sleep(time.Hour)
			expectTested(t, proxy)
		})
	})

	t.Run("provider interval wins", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			proxy := newRecordingHealthCheckProxy("proxy", nil)
			hc := newIsolatedHealthCheck(t, newURLTestRunner(maxConcurrentTests), providerTestURL, 600, proxy)
			hc.registerHealthCheckTask(groupTestURL, nil, "", 20)
			hc.start()
			expectTested(t, proxy, groupTestURL, providerTestURL)
			time.Sleep(time.Minute)
			expectTested(t, proxy)

			hc.discardPendingTasks()
			hc.registerHealthCheckTask(groupTestURL, nil, "", 30)
			hc.commitPendingTasks()
			time.Sleep(time.Minute)
			expectTested(t, proxy)
		})
	})
}

func TestPeriodicChecksWithShortInterval(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		proxy := newRecordingHealthCheckProxy("proxy", nil)
		hc := newIsolatedHealthCheck(t, newURLTestRunner(maxConcurrentTests), providerTestURL, 2, proxy)
		hc.start()
		time.Sleep(21 * time.Second)
		synctest.Wait()

		// One test at the start and one for every round: none is skipped because
		// of the round before.
		proxy.mu.Lock()
		defer proxy.mu.Unlock()
		if got, want := len(proxy.urls), 11; got != want {
			t.Fatalf("proxy was tested %d times, want %d", got, want)
		}
	})
}

func TestFirstRoundDelay(t *testing.T) {
	for _, interval := range []time.Duration{time.Second, 5 * time.Minute, 24 * time.Hour} {
		limit := min(interval/10, maxFirstRoundDelay)
		for range 1000 {
			if delay := firstRoundDelay(interval); delay < 0 || delay > limit {
				t.Fatalf("first round of a %v interval is delayed by %v, want at most %v", interval, delay, limit)
			}
		}
	}
}
