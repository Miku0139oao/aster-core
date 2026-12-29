package updater

import (
	"context"
	"errors"
	"math"
	"sync"
	"time"

	"github.com/Miku0139oao/aster-core/component/slowdown"
	"github.com/Miku0139oao/aster-core/log"
)

const (
	geoRetryMinDelay = time.Minute
	geoRetryMaxDelay = time.Hour

	// maxGeoUpdateHours is the longest interval a time.Duration can hold.
	maxGeoUpdateHours = int(math.MaxInt64 / int64(time.Hour))
)

// geoUpdater owns the schedule of the periodic GEO update. At most one schedule
// is active at a time.
type geoUpdater struct {
	databases func() []geoDatabase

	mu     sync.Mutex
	hours  int                // interval of the active schedule, 0 while stopped
	cancel context.CancelFunc // nil while stopped
}

var defaultGeoUpdater = geoUpdater{databases: geoDatabasesInUse}

// ConfigureGeoUpdater makes the background GEO updater follow the given
// settings; interval is in hours. Unchanged settings keep the current schedule,
// changed ones restart it, and a disabled updater or an interval below 1 stops
// it. It never waits for a running update, so callers may hold locks.
func ConfigureGeoUpdater(enabled bool, interval int) {
	defaultGeoUpdater.configure(enabled, interval)
}

// StopGeoUpdater stops the background GEO updater without waiting for a running
// update. ConfigureGeoUpdater can start it again.
func StopGeoUpdater() {
	defaultGeoUpdater.configure(false, 0)
}

func (u *geoUpdater) configure(enabled bool, interval int) {
	hours := 0
	if enabled {
		if interval < 1 {
			log.Errorln("[GEO] Invalid update interval: %d", interval)
		} else {
			hours = min(interval, maxGeoUpdateHours)
		}
	}

	u.mu.Lock()
	defer u.mu.Unlock()
	if hours == u.hours {
		return
	}
	u.hours = hours
	if u.cancel != nil {
		u.cancel()
		u.cancel = nil
	}
	if hours == 0 {
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	u.cancel = cancel
	go u.run(ctx, time.Duration(hours)*time.Hour)
}

// run updates the databases whenever they are due until ctx is cancelled. An
// update that is already running then finishes, but nothing follows it.
func (u *geoUpdater) run(ctx context.Context, interval time.Duration) {
	retry := slowdown.Backoff{Factor: 2, Min: geoRetryMinDelay, Max: min(interval, geoRetryMaxDelay)}
	history := new(geoUpdateHistory)

	delay := geoUpdateDelay(u.databases(), interval)
	log.Infoln("[GEO] updating database every %s, next update in %s", interval, delay.Round(time.Second))
	for waitGeoUpdate(ctx, delay) {
		err := updateGeoDatabases(u.databases(), history, interval)
		if ctx.Err() != nil {
			return
		}
		switch {
		case err == nil:
			retry.Reset()
			delay = interval
		case errors.Is(err, ErrGetDatabaseUpdateSkip):
			// Whether the other update succeeds shows in the file times. Give
			// it a moment, then plan from them.
			if !waitGeoUpdate(ctx, geoRetryMinDelay) {
				return
			}
			delay = geoUpdateDelay(u.databases(), interval)
		default:
			delay = retry.Duration()
			log.Warnln("[GEO] Failed to update GEO database, next attempt in %s", delay)
		}
	}
}

// waitGeoUpdate reports whether delay passed before ctx was cancelled.
func waitGeoUpdate(ctx context.Context, delay time.Duration) bool {
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return ctx.Err() == nil
	}
}

// geoUpdateDelay returns how long the databases stay current; a missing one is
// due now. The result never exceeds interval, so a file time in the future
// can't postpone the update any longer. Without databases in use there is
// nothing to do before the next interval.
func geoUpdateDelay(databases []geoDatabase, interval time.Duration) time.Duration {
	if len(databases) == 0 {
		return interval
	}
	due := getUpdateTime(databases).Add(interval)
	return min(max(time.Until(due), 0), interval)
}
