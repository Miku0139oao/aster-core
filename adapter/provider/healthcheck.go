package provider

import (
	"context"
	"maps"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/Miku0139oao/aster-core/adapter"
	"github.com/Miku0139oao/aster-core/common/atomic"
	"github.com/Miku0139oao/aster-core/common/utils"
	C "github.com/Miku0139oao/aster-core/constant"
	"github.com/Miku0139oao/aster-core/constant/features"
	"github.com/Miku0139oao/aster-core/log"

	"github.com/dlclark/regexp2"
	"github.com/metacubex/randv2"
	"golang.org/x/sync/errgroup"
)

const (
	// constrainedDevice marks builds for devices where a burst of proxy and TLS
	// handshakes keeps the CPU busy.
	constrainedDevice = features.WithLowMemory || runtime.GOARCH == "mips" || runtime.GOARCH == "mipsle"

	// maxConcurrentTests bounds the URL tests all health checks run at once.
	maxConcurrentTests            = 64
	maxConcurrentTestsConstrained = 10

	// recentTestWindow is how long a finished test spares background checks
	// from testing the same thing again.
	recentTestWindow = 5 * time.Second

	// maxFirstRoundDelay bounds the random delay of the first periodic round.
	maxFirstRoundDelay = 30 * time.Second
)

// sharedTests runs the URL tests of every health check in the process.
var sharedTests = newURLTestRunner(defaultConcurrentTests())

func defaultConcurrentTests() int {
	if constrainedDevice {
		return maxConcurrentTestsConstrained
	}
	return maxConcurrentTests
}

// urlTestKey identifies tests that have the same outcome. Proxies are compared
// by identity: groups share the proxy object, and its delay state, when they
// list the same proxy.
type urlTestKey struct {
	proxy          C.Proxy
	url            string
	expectedStatus string
	unifiedDelay   bool
}

type urlTestResult struct {
	at       time.Time
	timeout  time.Duration
	timedOut bool
}

// answers reports whether the result is also valid for a caller that allows
// timeout. Running out of a shorter limit says nothing about a longer one.
func (r urlTestResult) answers(timeout time.Duration) bool {
	return !r.timedOut || timeout <= r.timeout
}

type urlTestCall struct {
	cancel  context.CancelFunc
	waiters int           // guarded by urlTestRunner.mu
	done    chan struct{} // closed when result is set
	result  urlTestResult
}

// urlTestRunner limits concurrent URL tests and merges equal ones.
type urlTestRunner struct {
	slots chan struct{}

	mu       sync.Mutex
	calls    map[urlTestKey]*urlTestCall
	finished map[urlTestKey]urlTestResult
	sweeping bool
}

func newURLTestRunner(limit int) *urlTestRunner {
	return &urlTestRunner{
		slots:    make(chan struct{}, limit),
		calls:    make(map[urlTestKey]*urlTestCall),
		finished: make(map[urlTestKey]urlTestResult),
	}
}

// test runs a URL test and waits for it. It joins an equal test that is waiting
// or running, and does nothing when an equal test finished less than maxAge
// ago. It returns early when ctx ends; the test itself goes on as long as
// another caller waits for it.
func (r *urlTestRunner) test(ctx context.Context, proxy C.Proxy, url string, expectedStatus utils.IntRanges[uint16], timeout time.Duration, maxAge time.Duration) {
	key := urlTestKey{
		proxy:          proxy,
		url:            url,
		expectedStatus: expectedStatus.String(),
		unifiedDelay:   adapter.UnifiedDelay.Load(),
	}
	for ctx.Err() == nil {
		r.mu.Lock()
		call := r.calls[key]
		if call == nil {
			if last, ok := r.finished[key]; ok && time.Since(last.at) < maxAge && last.answers(timeout) {
				r.mu.Unlock()
				return
			}
			call = r.startLocked(key, expectedStatus, timeout)
		}
		call.waiters++
		r.mu.Unlock()

		select {
		case <-call.done:
			if call.result.answers(timeout) {
				return
			}
		case <-ctx.Done():
			r.leave(key, call)
			return
		}
	}
}

func (r *urlTestRunner) startLocked(key urlTestKey, expectedStatus utils.IntRanges[uint16], timeout time.Duration) *urlTestCall {
	// Not derived from the caller's context: closing the provider that asked
	// first must not fail the test for the others.
	ctx, cancel := context.WithCancel(context.Background())
	call := &urlTestCall{cancel: cancel, done: make(chan struct{})}
	r.calls[key] = call
	go r.run(ctx, key, call, expectedStatus, timeout)
	return call
}

func (r *urlTestRunner) run(ctx context.Context, key urlTestKey, call *urlTestCall, expectedStatus utils.IntRanges[uint16], timeout time.Duration) {
	defer call.cancel()

	select {
	case r.slots <- struct{}{}:
		defer func() { <-r.slots }()
	case <-ctx.Done():
	}
	if ctx.Err() != nil { // nobody waits for the result any more
		return
	}

	// Start the clock only now, waiting for a slot is not the proxy's fault.
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	_, err := key.proxy.URLTest(ctx, key.url, expectedStatus)
	call.result = urlTestResult{at: time.Now(), timeout: timeout, timedOut: err != nil && ctx.Err() != nil}

	r.mu.Lock()
	if r.calls[key] == call { // false when everyone left and the test was cancelled
		delete(r.calls, key)
		r.finished[key] = call.result
		r.scheduleSweepLocked()
	}
	r.mu.Unlock()
	close(call.done)
}

// leave gives up waiting for call and cancels it when nobody else waits.
func (r *urlTestRunner) leave(key urlTestKey, call *urlTestCall) {
	r.mu.Lock()
	defer r.mu.Unlock()
	call.waiters--
	if call.waiters > 0 {
		return
	}
	if r.calls[key] == call {
		delete(r.calls, key)
	}
	call.cancel()
}

// scheduleSweepLocked makes sure finished results, which keep their proxy
// reachable, are dropped soon after they expire.
func (r *urlTestRunner) scheduleSweepLocked() {
	if !r.sweeping {
		r.sweeping = true
		time.AfterFunc(recentTestWindow, r.sweep)
	}
}

func (r *urlTestRunner) sweep() {
	r.mu.Lock()
	defer r.mu.Unlock()
	for key, result := range r.finished {
		if time.Since(result.at) >= recentTestWindow {
			delete(r.finished, key)
		}
	}
	r.sweeping = false
	if len(r.finished) != 0 {
		r.scheduleSweepLocked()
	}
}

type HealthCheckOption struct {
	URL      string
	Interval uint
}

type extraOption struct {
	expectedStatus utils.IntRanges[uint16]
	filters        map[string]struct{}
}

// selector returns the predicate for the names of the proxies to test. Without
// filters it accepts all of them.
func (o *extraOption) selector() func(name string) bool {
	if len(o.filters) == 0 {
		return func(string) bool { return true }
	}
	filters := slices.Collect(maps.Keys(o.filters))
	filterReg := regexp2.MustCompile(strings.Join(filters, "|"), regexp2.None)
	return func(name string) bool {
		match, _ := filterReg.MatchString(name)
		return match
	}
}

// widens reports whether o can select proxies that previous does not.
func (o *extraOption) widens(previous *extraOption) bool {
	if len(previous.filters) == 0 {
		return false
	}
	if len(o.filters) == 0 {
		return true
	}
	for filter := range o.filters {
		if _, ok := previous.filters[filter]; !ok {
			return true
		}
	}
	return false
}

// healthCheckTasks is what the groups of one configuration ask a provider to
// check in addition to its own URL.
type healthCheckTasks struct {
	extra    map[string]*extraOption
	interval time.Duration
}

// healthCheckTask is one URL to test. Proxies selected by covered, when set,
// already have a result and are left out.
type healthCheckTask struct {
	url     string
	option  *extraOption
	covered *extraOption
}

type HealthCheck struct {
	ctx            context.Context
	ctxCancel      context.CancelFunc
	url            string
	ownInterval    time.Duration // set by the provider itself, wins over the groups
	lazy           bool
	expectedStatus utils.IntRanges[uint16]
	lastTouch      atomic.TypedValue[time.Time]
	timeout        time.Duration
	tests          *urlTestRunner

	mu          sync.Mutex
	proxies     []C.Proxy
	extra       map[string]*extraOption // in effect; replaced as a whole, never modified
	interval    time.Duration           // in effect
	pending     healthCheckTasks        // registered by the configuration parsed last
	applied     bool                    // extra and interval were taken from pending before
	started     bool
	stopProcess context.CancelFunc // ends the periodic checks, nil when there are none
}

// process runs the periodic checks until ctx ends.
func (hc *HealthCheck) process(ctx context.Context, interval time.Duration) {
	ticker := time.NewTicker(interval + firstRoundDelay(interval))
	defer ticker.Stop()
	for first := true; ; first = false {
		select {
		case <-ticker.C:
		case <-ctx.Done():
		}
		if ctx.Err() != nil {
			return
		}
		if first {
			ticker.Reset(interval)
		}
		if hc.lazy && time.Since(hc.lastTouch.Load()) >= interval {
			log.Debugln("Skip once health check because we are lazy")
			continue
		}
		hc.checkInBackground()
	}
}

// firstRoundDelay spreads the periodic rounds of health checks that start
// together, for example all groups of a configuration.
func firstRoundDelay(interval time.Duration) time.Duration {
	return randv2.N(min(interval/10, maxFirstRoundDelay) + 1)
}

func (hc *HealthCheck) setProxies(proxies []C.Proxy) {
	hc.mu.Lock()
	hc.proxies = proxies
	hc.mu.Unlock()
}

// registerHealthCheckTask records what a group needs. It takes effect when the
// health check starts or, once it is running, with commitPendingTasks.
func (hc *HealthCheck) registerHealthCheckTask(url string, expectedStatus utils.IntRanges[uint16], filter string, interval uint) {
	url = strings.TrimSpace(url)
	if len(url) == 0 || url == hc.url {
		log.Debugln("ignore invalid health check url: %s", url)
		return
	}

	hc.mu.Lock()
	defer hc.mu.Unlock()

	// the first group with an interval decides for a provider without one
	if hc.pending.interval == 0 {
		hc.pending.interval = time.Duration(interval) * time.Second
	}

	// prioritize the use of previously registered configurations
	if option, ok := hc.pending.extra[url]; ok {
		splitAndAddFiltersToExtra(filter, option)
		log.Debugln("health check url: %s exists", url)
		return
	}

	if hc.pending.extra == nil {
		hc.pending.extra = make(map[string]*extraOption)
	}
	option := &extraOption{filters: map[string]struct{}{}, expectedStatus: expectedStatus}
	splitAndAddFiltersToExtra(filter, option)
	hc.pending.extra[url] = option
}

func splitAndAddFiltersToExtra(filter string, option *extraOption) {
	filter = strings.TrimSpace(filter)
	if len(filter) != 0 {
		for _, regex := range strings.Split(filter, "`") {
			regex = strings.TrimSpace(regex)
			if len(regex) != 0 {
				option.filters[regex] = struct{}{}
			}
		}
	}
}

func (hc *HealthCheck) auto() bool {
	hc.mu.Lock()
	defer hc.mu.Unlock()
	return hc.interval != 0
}

// start launches the periodic checks when an interval is set. The provider calls
// it from Initial; calls after the first one have no effect.
func (hc *HealthCheck) start() {
	hc.mu.Lock()
	defer hc.mu.Unlock()
	if hc.started {
		return
	}
	hc.started = true
	if !hc.applied {
		hc.applyPendingLocked()
	}
	hc.restartLocked(true)
}

// restartLocked replaces the periodic checks with ones for the current
// interval. The first periodic round is a full interval away, so checkNow asks
// for a check right away.
func (hc *HealthCheck) restartLocked(checkNow bool) {
	if hc.stopProcess != nil {
		hc.stopProcess()
		hc.stopProcess = nil
	}
	if hc.interval == 0 {
		return
	}
	ctx, cancel := context.WithCancel(hc.ctx)
	hc.stopProcess = cancel
	go hc.process(ctx, hc.interval)
	if checkNow {
		go hc.checkInBackground()
	}
}

// checkInBackground runs a check that nobody asked for explicitly, for example
// after the proxy list changed. check is the variant for explicit requests.
func (hc *HealthCheck) checkInBackground() {
	proxies, tasks, interval := hc.snapshot()
	hc.runTasks(proxies, tasks, backgroundMaxAge(interval))
}

// backgroundMaxAge returns the age up to which a background check accepts a
// finished test. It stays below the interval, so that a round is never skipped
// because of the previous one.
func backgroundMaxAge(interval time.Duration) time.Duration {
	if interval == 0 {
		return recentTestWindow
	}
	return min(recentTestWindow, interval/2)
}

// discardPendingTasks forgets the tasks registered since the last commit. It is
// called when a parsed configuration reuses a provider, before the groups of
// that configuration register their tasks again.
func (hc *HealthCheck) discardPendingTasks() {
	hc.mu.Lock()
	hc.pending = healthCheckTasks{}
	hc.mu.Unlock()
}

// applyPendingLocked puts the registered tasks into effect. It copies them,
// because later registrations may still modify pending.
func (hc *HealthCheck) applyPendingLocked() {
	extra := make(map[string]*extraOption, len(hc.pending.extra))
	for url, option := range hc.pending.extra {
		extra[url] = &extraOption{expectedStatus: option.expectedStatus, filters: maps.Clone(option.filters)}
	}
	hc.extra = extra
	hc.interval = hc.ownInterval
	if hc.interval == 0 {
		hc.interval = hc.pending.interval
	}
	hc.applied = true
}

// commitPendingTasks replaces the running tasks and the interval taken from the
// groups with the ones registered since the last commit. Committing the same
// tasks again has no effect.
func (hc *HealthCheck) commitPendingTasks() {
	hc.mu.Lock()
	defer hc.mu.Unlock()

	previousExtra, previousInterval := hc.extra, hc.interval
	hc.applyPendingLocked()
	if !hc.started {
		return // start takes it from here
	}

	if hc.interval != previousInterval {
		checkNow := previousInterval == 0 // nothing was tested until now
		hc.restartLocked(checkNow)
		if checkNow {
			return
		}
	}
	// Groups cannot choose by delay until the proxies they added were tested.
	// Without an interval a new provider would not be tested either.
	if added := addedTasks(previousExtra, hc.extra); hc.interval != 0 && len(added) != 0 {
		go hc.runTasks(hc.proxies, added, backgroundMaxAge(hc.interval))
	}
}

// addedTasks returns the part of next that previous does not cover.
func addedTasks(previous, next map[string]*extraOption) []healthCheckTask {
	var added []healthCheckTask
	for url, option := range next {
		task := healthCheckTask{url: url, option: option}
		if old, ok := previous[url]; ok && old.expectedStatus.String() == option.expectedStatus.String() {
			if !option.widens(old) {
				continue
			}
			task.covered = old
		}
		added = append(added, task)
	}
	return added
}

func (hc *HealthCheck) touch() {
	hc.lastTouch.Store(time.Now())
}

// check tests every proxy again, no matter how recent its last result is: the
// caller is a user, or a group whose proxy just failed. It may join tests that
// are still running.
func (hc *HealthCheck) check() {
	proxies, tasks, _ := hc.snapshot()
	hc.runTasks(proxies, tasks, 0)
}

// snapshot returns the current proxies, everything to test them with and the
// interval. The results stay valid while a concurrent setProxies or
// commitPendingTasks replaces them.
func (hc *HealthCheck) snapshot() (proxies []C.Proxy, tasks []healthCheckTask, interval time.Duration) {
	hc.mu.Lock()
	defer hc.mu.Unlock()
	tasks = make([]healthCheckTask, 0, len(hc.extra)+1)
	tasks = append(tasks, healthCheckTask{url: hc.url, option: &extraOption{expectedStatus: hc.expectedStatus}})
	for url, option := range hc.extra {
		tasks = append(tasks, healthCheckTask{url: url, option: option})
	}
	return hc.proxies, tasks, hc.interval
}

// runTasks tests proxies and waits for the results. Tests that finished less
// than maxAge ago are not repeated.
func (hc *HealthCheck) runTasks(proxies []C.Proxy, tasks []healthCheckTask, maxAge time.Duration) {
	if len(proxies) == 0 {
		return
	}

	id := utils.NewUUIDV4().String()
	log.Debugln("Start New Health Checking {%s}", id)
	b := new(errgroup.Group)
	// More goroutines than slots would only wait.
	b.SetLimit(cap(hc.tests.slots))
	for _, task := range tasks {
		hc.execute(b, task, id, proxies, maxAge)
	}
	_ = b.Wait()
	log.Debugln("Finish A Health Checking {%s}", id)
}

func (hc *HealthCheck) execute(b *errgroup.Group, task healthCheckTask, uid string, proxies []C.Proxy, maxAge time.Duration) {
	url := strings.TrimSpace(task.url)
	if len(url) == 0 {
		log.Debugln("Health Check has been skipped due to testUrl is empty, {%s}", uid)
		return
	}

	selected := task.option.selector()
	covered := func(string) bool { return false }
	if task.covered != nil {
		covered = task.covered.selector()
	}

	for _, proxy := range proxies {
		if hc.ctx.Err() != nil {
			return
		}
		// skip proxies that do not require health check
		if name := proxy.Name(); !selected(name) || covered(name) {
			continue
		}

		b.Go(func() error {
			log.Debugln("Health Checking, proxy: %s, url: %s, id: {%s}", proxy.Name(), url, uid)
			hc.tests.test(hc.ctx, proxy, url, task.option.expectedStatus, hc.timeout, maxAge)
			log.Debugln("Health Checked, proxy: %s, url: %s, alive: %t, delay: %d ms uid: {%s}", proxy.Name(), url, proxy.AliveForTestUrl(url), proxy.LastDelayForTestUrl(url), uid)
			return nil
		})
	}
}

func (hc *HealthCheck) close() {
	hc.ctxCancel()
}

func NewHealthCheck(proxies []C.Proxy, url string, timeout uint, interval uint, lazy bool, expectedStatus utils.IntRanges[uint16]) *HealthCheck {
	if url == "" {
		expectedStatus = nil
		interval = 0
	}
	if timeout == 0 {
		timeout = 5000
	}
	ctx, cancel := context.WithCancel(context.Background())

	return &HealthCheck{
		ctx:            ctx,
		ctxCancel:      cancel,
		proxies:        proxies,
		url:            url,
		timeout:        time.Duration(timeout) * time.Millisecond,
		extra:          map[string]*extraOption{},
		interval:       time.Duration(interval) * time.Second,
		ownInterval:    time.Duration(interval) * time.Second,
		lazy:           lazy,
		expectedStatus: expectedStatus,
		tests:          sharedTests,
	}
}
