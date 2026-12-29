package resource

import (
	"context"
	"errors"
	"io"
	"io/fs"
	"os"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Miku0139oao/aster-core/common/utils"
	"github.com/Miku0139oao/aster-core/component/slowdown"
	P "github.com/Miku0139oao/aster-core/constant/provider"
	"github.com/Miku0139oao/aster-core/log"

	"github.com/metacubex/fswatch"
	"github.com/metacubex/randv2"
	"github.com/samber/lo"
)

const (
	// minRetryDelay is the shortest wait before a failed update is retried,
	// unless the update interval itself is shorter.
	minRetryDelay = 10 * time.Second
	// maxForceUpdateDelay bounds the random wait before an outdated resource is
	// refreshed, so that all of them do not start downloading at the same time.
	maxForceUpdateDelay = 10 * time.Second
	// intervalJitter is the largest relative change applied to one interval.
	intervalJitter = 0.05
)

// randomFloat64 returns a number in [0, 1) and spreads background updates.
// Tests replace it to get a fixed schedule.
var randomFloat64 = randv2.Float64

type (
	Parser[V any] func([]byte) (V, error)
	BundleFile    func() (fs.File, error)
)

type Fetcher[V any] struct {
	ctx             context.Context
	ctxCancel       context.CancelFunc
	resourceType    string
	name            string
	vehicle         P.Vehicle
	bundleFile      BundleFile
	updatedAt       time.Time
	hash            utils.HashType
	parser          Parser[V]
	interval        time.Duration
	onUpdate        func(V)
	watcher         *fswatch.Watcher
	loadBufMutex    sync.Mutex
	backoff         slowdown.Backoff
	closed          atomic.Bool
	started         atomic.Bool
	closeOnce       sync.Once
	lastError       atomic.Pointer[fetchError]
	prefetchFailure atomic.Pointer[prefetchFailure]
}

// pullStart tells the background refresh what the initial load achieved.
type pullStart int

const (
	// pullScheduled waits for the rest of the current interval.
	pullScheduled pullStart = iota
	// pullOutdated refreshes soon, because the loaded copy is older than the
	// interval.
	pullOutdated
	// pullRetry waits for the backoff, because the download just failed.
	pullRetry
)

func (f *Fetcher[V]) Name() string {
	return f.name
}

func (f *Fetcher[V]) Vehicle() P.Vehicle {
	return f.vehicle
}

func (f *Fetcher[V]) VehicleType() P.VehicleType {
	return f.vehicle.Type()
}

func (f *Fetcher[V]) UpdatedAt() time.Time {
	f.loadBufMutex.Lock()
	updatedAt := f.updatedAt
	f.loadBufMutex.Unlock()
	return updatedAt
}

func (f *Fetcher[V]) setUpdatedAt(value time.Time) {
	f.loadBufMutex.Lock()
	f.updatedAt = value
	f.loadBufMutex.Unlock()
}

func (f *Fetcher[V]) currentHash() utils.HashType {
	f.loadBufMutex.Lock()
	hash := f.hash
	f.loadBufMutex.Unlock()
	return hash
}

func (f *Fetcher[V]) Initial() (V, error) {
	prefetchFailure := f.prefetchFailure.Swap(nil)

	// local file exists, use it first
	contents, modTime, err := f.loadLocalFile()
	if err == nil {
		return f.finishInitial(contents, nil, f.pullStartFrom(modTime))
	}
	// a file vehicle reports the same error through update below
	if f.vehicle.Type() != P.File && !errors.Is(err, fs.ErrNotExist) && !f.canceledByClose(err) {
		log.Warnln("[Provider] %s read local file error: %s", f.Name(), err.Error())
	}

	// parse local file error, fallback to bundle file
	if f.bundleFile != nil {
		contents, modTime, err = f.loadBundleFile()
		if err == nil {
			log.Infoln("[Provider] %s extract successful from bundle file", f.Name())
			return f.finishInitial(contents, nil, f.pullStartFrom(modTime))
		}
		if !f.canceledByClose(err) {
			log.Warnln("[Provider] %s read bundle file error: %s", f.Name(), err.Error())
		}
	}

	// the same download has just failed, leave the next attempt to the background
	if prefetchFailure != nil {
		f.backoff.AddAttempt() // add a failed attempt to backoff
		log.Warnln("[Provider] %s is not loaded yet, will retry in the background: %s", f.Name(), prefetchFailure.err.Error())
		return f.finishInitial(lo.Empty[V](), prefetchFailure.err, pullRetry)
	}

	// parse local file error, fallback to remote
	contents, _, err = f.update()

	// start the pull loop even if f.update() failed
	return f.finishInitial(contents, err, pullScheduled)
}

// loadLocalFile loads the copy at the vehicle's path. The parse slot is taken
// before the file is read, so waiting resources do not hold their raw content in
// memory. It is released on return, before Initial tries another source.
func (f *Fetcher[V]) loadLocalFile() (contents V, modTime time.Time, err error) {
	stat, err := os.Stat(f.vehicle.Path())
	if err != nil {
		return
	}
	release, err := parseSlots.acquire(f.ctx)
	if err != nil {
		return
	}
	defer release()
	buf, err := os.ReadFile(f.vehicle.Path())
	if err != nil {
		return
	}
	modTime = stat.ModTime()
	contents, _, err = f.loadBuf(buf, utils.MakeHash(buf), false)
	f.setUpdatedAt(modTime) // reset updatedAt to file's modTime
	return
}

// loadBundleFile loads the bundled copy and stores it at the vehicle's path. It
// uses the parse slot in the same way as loadLocalFile.
func (f *Fetcher[V]) loadBundleFile() (contents V, modTime time.Time, err error) {
	release, err := parseSlots.acquire(f.ctx)
	if err != nil {
		return
	}
	defer release()
	file, err := f.bundleFile()
	if err != nil {
		return
	}
	defer file.Close()
	buf, err := io.ReadAll(file)
	if err != nil {
		return
	}
	if stat, sErr := file.Stat(); sErr == nil {
		modTime = stat.ModTime()
	}
	contents, _, err = f.loadBuf(buf, utils.MakeHash(buf), true)
	f.setUpdatedAt(modTime) // reset updatedAt to file's modTime
	return
}

// finishInitial records the outcome of the initial load and starts the
// automatic refresh. The outcome is recorded first, because the refresh stores
// its own results as soon as it runs.
func (f *Fetcher[V]) finishInitial(contents V, loadErr error, start pullStart) (V, error) {
	f.recordResult(loadErr)
	if err := f.startPullLoop(start); err != nil {
		f.recordResult(err)
		return lo.Empty[V](), err
	}
	if loadErr != nil {
		return lo.Empty[V](), loadErr
	}
	return contents, nil
}

func (f *Fetcher[V]) Update() (V, bool, error) {
	contents, same, err := f.update()
	f.recordResult(err)
	return contents, same, err
}

func (f *Fetcher[V]) update() (V, bool, error) {
	if f.closed.Load() {
		return lo.Empty[V](), false, context.Canceled
	}
	if f.vehicle.Type() == P.HTTP {
		buf, hash, err := f.download(f.currentHash())
		if err != nil {
			f.backoff.AddAttempt() // add a failed attempt to backoff
			return lo.Empty[V](), false, err
		}
		release, err := parseSlots.acquire(f.ctx)
		if err != nil {
			return lo.Empty[V](), false, err
		}
		defer release()
		return f.loadBuf(buf, hash, true)
	}

	// nothing to download, so the parse slot also covers reading the content
	release, err := parseSlots.acquire(f.ctx)
	if err != nil {
		return lo.Empty[V](), false, err
	}
	defer release()
	buf, hash, err := f.vehicle.Read(f.ctx, f.currentHash())
	if err != nil {
		f.backoff.AddAttempt() // add a failed attempt to backoff
		return lo.Empty[V](), false, err
	}
	return f.loadBuf(buf, hash, f.vehicle.Type() != P.File)
}

// download reads the vehicle while holding a download slot. The timeout of the
// vehicle starts after the slot was obtained.
func (f *Fetcher[V]) download(previousHash utils.HashType) ([]byte, utils.HashType, error) {
	release, err := downloadSlots.acquire(f.ctx)
	if err != nil {
		return nil, utils.HashType{}, err
	}
	defer release()
	return f.vehicle.Read(f.ctx, previousHash)
}

func (f *Fetcher[V]) SideUpdate(buf []byte) (V, bool, error) {
	contents, same, err := f.sideUpdate(buf)
	f.recordResult(err)
	return contents, same, err
}

func (f *Fetcher[V]) sideUpdate(buf []byte) (V, bool, error) {
	release, err := parseSlots.acquire(f.ctx)
	if err != nil {
		return lo.Empty[V](), false, err
	}
	defer release()
	return f.loadBuf(buf, utils.MakeHash(buf), true)
}

// loadBuf parses and publishes buf. The caller must hold a parse slot.
func (f *Fetcher[V]) loadBuf(buf []byte, hash utils.HashType, updateFile bool) (V, bool, error) {
	f.loadBufMutex.Lock()
	defer f.loadBufMutex.Unlock()
	if f.closed.Load() {
		return lo.Empty[V](), false, context.Canceled
	}

	now := time.Now()
	if f.hash.Equal(hash) {
		if updateFile {
			_ = os.Chtimes(f.vehicle.Path(), now, now)
		}
		f.updatedAt = now
		f.backoff.Reset() // no error, reset backoff
		return lo.Empty[V](), true, nil
	}

	if buf == nil { // f.hash has been changed between f.vehicle.Read but should not happen (cause by concurrent)
		return lo.Empty[V](), true, nil
	}

	contents, err := f.parser(buf)
	if err != nil {
		f.backoff.AddAttempt() // add a failed attempt to backoff
		return lo.Empty[V](), false, err
	}
	f.backoff.Reset() // no error, reset backoff

	if updateFile {
		if err = f.vehicle.Write(buf); err != nil {
			return lo.Empty[V](), false, err
		}
	}
	f.updatedAt = now
	f.hash = hash

	if f.onUpdate != nil {
		f.onUpdate(contents)
	}

	return contents, false, nil
}

func (f *Fetcher[V]) Close() error {
	var closeErr error
	f.closeOnce.Do(func() {
		f.closed.Store(true)
		f.ctxCancel()
		// Wait for a parser/write/callback transaction that already passed the
		// closed check. After this fence, no onUpdate callback can be emitted.
		f.loadBufMutex.Lock()
		watcher := f.watcher
		f.loadBufMutex.Unlock()
		if watcher != nil {
			closeErr = watcher.Close()
		}
	})
	return closeErr
}

func (f *Fetcher[V]) pullLoop(start pullStart) {
	var interval time.Duration
	switch start {
	case pullOutdated:
		if !f.wait(forceUpdateDelay()) {
			return
		}
		log.Warnln("[Provider] %s not updated for a long time, force refresh", f.Name())
		f.updateWithLog()
		interval = f.nextInterval()
	case pullRetry:
		interval = f.nextInterval()
	default:
		interval = f.remainingInterval()
	}

	for f.wait(interval) {
		f.updateWithLog()
		interval = f.nextInterval()
	}
}

// retryOnce makes up for a failed prefetch when no update interval is set. The
// wait has the same range as the first backoff step of a regular pull loop.
func (f *Fetcher[V]) retryOnce() {
	if f.wait(minRetryDelay + forceUpdateDelay()) {
		f.updateWithLog()
	}
}

// wait blocks for the given time and reports false if the fetcher was closed
// before it passed.
func (f *Fetcher[V]) wait(duration time.Duration) bool {
	timer := time.NewTimer(duration)
	defer timer.Stop()
	select {
	case <-timer.C:
		return true
	case <-f.ctx.Done():
		return false
	}
}

// nextInterval returns the wait after an update that has just finished.
func (f *Fetcher[V]) nextInterval() time.Duration {
	return f.limitByBackoff(spreadInterval(f.interval))
}

// remainingInterval returns the wait until the loaded copy reaches the update
// interval. It is not positive when nothing was loaded.
func (f *Fetcher[V]) remainingInterval() time.Duration {
	interval := spreadInterval(f.interval)
	return f.limitByBackoff(min(interval-time.Since(f.UpdatedAt()), interval))
}

func (f *Fetcher[V]) limitByBackoff(interval time.Duration) time.Duration {
	if attempt := f.backoff.Attempt(); attempt > 0 { // f.Update() was failed, decrease the interval from backoff to achieve fast retry
		return min(interval, f.backoff.ForAttempt(attempt))
	}
	return interval
}

func forceUpdateDelay() time.Duration {
	return time.Duration(randomFloat64() * float64(maxForceUpdateDelay))
}

// spreadInterval changes interval by up to intervalJitter in either direction,
// so that resources loaded together drift apart.
func spreadInterval(interval time.Duration) time.Duration {
	offset := time.Duration((randomFloat64()*2 - 1) * intervalJitter * float64(interval))
	if spread := interval + offset; spread > 0 {
		return spread
	}
	return interval // the sum overflowed
}

// Started reports whether Initial completed its setup pass. Reused providers
// use this to skip another full read through Initial.
func (f *Fetcher[V]) Started() bool {
	return f.started.Load()
}

// Refreshing reports whether Initial starts a file watcher or timed pull loop
// that will retry/refresh on its own after a failed or stale initial load.
func (f *Fetcher[V]) Refreshing() bool {
	return f.vehicle.Type() == P.File || f.interval > 0
}

// pullStartFrom selects the start mode for a copy last modified at modTime.
func (f *Fetcher[V]) pullStartFrom(modTime time.Time) pullStart {
	if time.Since(modTime) > f.interval {
		return pullOutdated
	}
	return pullScheduled
}

func (f *Fetcher[V]) startPullLoop(start pullStart) (err error) {
	f.loadBufMutex.Lock()
	defer f.loadBufMutex.Unlock()
	if f.closed.Load() {
		return context.Canceled
	}
	// pull contents automatically
	if f.vehicle.Type() == P.File {
		f.watcher, err = fswatch.NewWatcher(fswatch.Options{
			Path:     []string{f.vehicle.Path()},
			Callback: f.updateCallback,
		})
		if err != nil {
			return err
		}
		err = f.watcher.Start()
		if err != nil {
			return err
		}
	} else if f.interval > 0 {
		go f.pullLoop(start)
	} else if start == pullRetry {
		go f.retryOnce()
	}
	f.started.Store(true)
	return
}

func (f *Fetcher[V]) updateCallback(path string) {
	f.updateWithLog()
}

func (f *Fetcher[V]) updateWithLog() {
	_, same, err := f.Update()
	if err != nil {
		if f.canceledByClose(err) {
			return
		}
		log.Errorln("[Provider] %s pull error: %s", f.Name(), err.Error())
		return
	}

	if same {
		log.Debugln("[Provider] %s's content doesn't change", f.Name())
		return
	}

	log.Infoln("[Provider] %s's content update", f.Name())
}

func NewFetcher[V any](name string, interval time.Duration, vehicle P.Vehicle, bundleFile BundleFile, parser Parser[V], onUpdate func(V)) *Fetcher[V] {
	ctx, cancel := context.WithCancel(context.Background())
	minBackoff := minRetryDelay
	if interval < minBackoff {
		minBackoff = interval
	}
	return &Fetcher[V]{
		ctx:        ctx,
		ctxCancel:  cancel,
		name:       name,
		bundleFile: bundleFile,
		vehicle:    vehicle,
		parser:     parser,
		onUpdate:   onUpdate,
		interval:   interval,
		backoff: slowdown.Backoff{
			Factor: 2,
			Jitter: true,
			Min:    minBackoff,
			Max:    interval,
		},
	}
}
