package resource

import (
	"context"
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
	"github.com/samber/lo"
)

type (
	Parser[V any] func([]byte) (V, error)
	BundleFile    func() (fs.File, error)
)

type Fetcher[V any] struct {
	ctx          context.Context
	ctxCancel    context.CancelFunc
	resourceType string
	name         string
	vehicle      P.Vehicle
	bundleFile   BundleFile
	updatedAt    time.Time
	hash         utils.HashType
	parser       Parser[V]
	interval     time.Duration
	onUpdate     func(V)
	watcher      *fswatch.Watcher
	loadBufMutex sync.Mutex
	backoff      slowdown.Backoff
	closed       atomic.Bool
	started      atomic.Bool
	closeOnce    sync.Once
}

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

func (f *Fetcher[V]) Initial() (V, error) {
	if stat, fErr := os.Stat(f.vehicle.Path()); fErr == nil {
		// local file exists, use it first
		buf, err := os.ReadFile(f.vehicle.Path())
		if err == nil {
			modTime := stat.ModTime()
			contents, _, loadErr := f.loadBuf(buf, utils.MakeHash(buf), false)
			f.setUpdatedAt(modTime) // reset updatedAt to file's modTime
			if loadErr == nil {
				if err = f.startPullLoop(time.Since(modTime) > f.interval); err != nil {
					return lo.Empty[V](), err
				}
				return contents, nil
			}
		}
	}

	// parse local file error, fallback to bundle file
	if f.bundleFile != nil {
		// bundle file exists, use it first
		if file, fErr := f.bundleFile(); fErr == nil {
			defer file.Close()
			buf, err := io.ReadAll(file)
			if err == nil {
				var modTime time.Time
				if stat, sErr := file.Stat(); sErr == nil {
					modTime = stat.ModTime()
				}
				var contents V
				contents, _, err = f.loadBuf(buf, utils.MakeHash(buf), true)
				f.setUpdatedAt(modTime) // reset updatedAt to file's modTime
				if err == nil {
					log.Infoln("[Provider] %s extract successful from bundle file", f.Name())
					if err = f.startPullLoop(time.Since(modTime) > f.interval); err != nil {
						return lo.Empty[V](), err
					}
					return contents, nil
				}
			}
			log.Warnln("[Provider] %s read bundle file error: %s", f.Name(), err.Error())
		} else {
			log.Warnln("[Provider] %s read bundle file error: %s", f.Name(), fErr.Error())
		}
	}

	// parse local file error, fallback to remote
	contents, _, updateErr := f.Update()

	// start the pull loop even if f.Update() failed
	err := f.startPullLoop(false)
	if err != nil {
		return lo.Empty[V](), err
	}

	if updateErr != nil {
		return lo.Empty[V](), updateErr
	}

	return contents, nil
}

func (f *Fetcher[V]) Update() (V, bool, error) {
	if f.closed.Load() {
		return lo.Empty[V](), false, context.Canceled
	}
	f.loadBufMutex.Lock()
	previousHash := f.hash
	f.loadBufMutex.Unlock()
	buf, hash, err := f.vehicle.Read(f.ctx, previousHash)
	if err != nil {
		f.backoff.AddAttempt() // add a failed attempt to backoff
		return lo.Empty[V](), false, err
	}
	return f.loadBuf(buf, hash, f.vehicle.Type() != P.File)
}

func (f *Fetcher[V]) SideUpdate(buf []byte) (V, bool, error) {
	return f.loadBuf(buf, utils.MakeHash(buf), true)
}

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

func (f *Fetcher[V]) pullLoop(forceUpdate bool) {
	initialInterval := f.interval - time.Since(f.UpdatedAt())
	if initialInterval > f.interval {
		initialInterval = f.interval
	}

	if forceUpdate {
		log.Warnln("[Provider] %s not updated for a long time, force refresh", f.Name())
		f.updateWithLog()
	}
	if attempt := f.backoff.Attempt(); attempt > 0 { // f.Update() was failed, decrease the interval from backoff to achieve fast retry
		if duration := f.backoff.ForAttempt(attempt); duration < initialInterval {
			initialInterval = duration
		}
	}

	timer := time.NewTimer(initialInterval)
	defer timer.Stop()
	for {
		select {
		case <-timer.C:
			f.updateWithLog()
			interval := f.interval
			if attempt := f.backoff.Attempt(); attempt > 0 { // f.Update() was failed, decrease the interval from backoff to achieve fast retry
				if duration := f.backoff.ForAttempt(attempt); duration < interval {
					interval = duration
				}
			}
			timer.Reset(interval)
		case <-f.ctx.Done():
			return
		}
	}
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

func (f *Fetcher[V]) startPullLoop(forceUpdate bool) (err error) {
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
		go f.pullLoop(forceUpdate)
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
		log.Errorln("[Provider] %s pull error: %s", f.Name(), err.Error())
		return
	}

	if same {
		log.Debugln("[Provider] %s's content doesn't change", f.Name())
		return
	}

	log.Infoln("[Provider] %s's content update", f.Name())
	return
}

func NewFetcher[V any](name string, interval time.Duration, vehicle P.Vehicle, bundleFile BundleFile, parser Parser[V], onUpdate func(V)) *Fetcher[V] {
	ctx, cancel := context.WithCancel(context.Background())
	minBackoff := 10 * time.Second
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
			Jitter: false,
			Min:    minBackoff,
			Max:    interval,
		},
	}
}
