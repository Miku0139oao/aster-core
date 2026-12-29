package updater

import (
	"errors"
	"math"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
)

var errScriptedUpdate = errors.New("network is down")

// scriptedDatabase is a database file whose updates only change the file time.
// They fail as long as an error is set.
type scriptedDatabase struct {
	path     string
	duration time.Duration // of one update

	mu      sync.Mutex
	err     error
	started []time.Time
}

func newScriptedDatabase(t *testing.T, dir string, name string, updatedAt time.Time) *scriptedDatabase {
	t.Helper()
	d := &scriptedDatabase{path: filepath.Join(dir, name)}
	require.NoError(t, os.WriteFile(d.path, []byte(name), 0o644))
	require.NoError(t, os.Chtimes(d.path, updatedAt, updatedAt))
	return d
}

func (d *scriptedDatabase) setError(err error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.err = err
}

func (d *scriptedDatabase) update() error {
	d.mu.Lock()
	d.started = append(d.started, time.Now())
	d.mu.Unlock()

	time.Sleep(d.duration)

	d.mu.Lock()
	err := d.err
	d.mu.Unlock()
	if err != nil {
		return err
	}
	now := time.Now()
	return os.Chtimes(d.path, now, now)
}

// startedAfter returns when the updates started, counted from start.
func (d *scriptedDatabase) startedAfter(start time.Time) []time.Duration {
	d.mu.Lock()
	defer d.mu.Unlock()
	offsets := make([]time.Duration, 0, len(d.started))
	for _, started := range d.started {
		offsets = append(offsets, started.Sub(start))
	}
	return offsets
}

func scriptedDatabases(databases ...*scriptedDatabase) func() []geoDatabase {
	return func() []geoDatabase {
		list := make([]geoDatabase, 0, len(databases))
		for _, d := range databases {
			list = append(list, geoDatabase{path: d.path, update: d.update})
		}
		return list
	}
}

func geoMinutes(values ...int) []time.Duration {
	durations := make([]time.Duration, 0, len(values))
	for _, value := range values {
		durations = append(durations, time.Duration(value)*time.Minute)
	}
	return durations
}

func TestGeoUpdaterRetries(t *testing.T) {
	dir := t.TempDir()
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		database := newScriptedDatabase(t, dir, "geoip", start.Add(-48*time.Hour))
		database.setError(errScriptedUpdate)
		u := &geoUpdater{databases: scriptedDatabases(database)}
		defer u.configure(false, 0)

		// The delay doubles from one minute and stops growing at one hour.
		u.configure(true, 24)
		synctest.Sleep(123 * time.Minute)
		want := geoMinutes(0, 1, 3, 7, 15, 31, 63, 123)
		require.Equal(t, want, database.startedAfter(start))

		database.setError(nil)
		synctest.Sleep(time.Hour)
		want = append(want, 183*time.Minute)
		require.Equal(t, want, database.startedAfter(start))

		// After a success the whole interval passes, and the next failure
		// starts with the shortest delay again.
		database.setError(errScriptedUpdate)
		synctest.Sleep(24*time.Hour - time.Second)
		require.Equal(t, want, database.startedAfter(start))
		synctest.Sleep(time.Second + time.Minute)
		want = append(want, 183*time.Minute+24*time.Hour, 184*time.Minute+24*time.Hour)
		require.Equal(t, want, database.startedAfter(start))
	})
}

func TestGeoUpdaterStartsWithMissingFile(t *testing.T) {
	dir := t.TempDir()
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		database := newScriptedDatabase(t, dir, "geoip", start)
		require.NoError(t, os.Remove(database.path))
		u := &geoUpdater{databases: scriptedDatabases(database)}
		defer u.configure(false, 0)

		// The scripted update fails until the file exists.
		u.configure(true, 24)
		synctest.Sleep(time.Second)
		require.Equal(t, geoMinutes(0), database.startedAfter(start))
		require.NoError(t, os.WriteFile(database.path, nil, 0o644))
		synctest.Sleep(time.Hour)
		require.Equal(t, geoMinutes(0, 1), database.startedAfter(start))
	})
}

func TestGeoUpdaterRetriesOnlyFailedDatabases(t *testing.T) {
	dir := t.TempDir()
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		old := start.Add(-48 * time.Hour)
		working := newScriptedDatabase(t, dir, "geosite", old)
		broken := newScriptedDatabase(t, dir, "asn", old)
		broken.setError(errScriptedUpdate)
		u := &geoUpdater{databases: scriptedDatabases(working, broken)}
		defer u.configure(false, 0)

		u.configure(true, 24)
		synctest.Sleep(3 * time.Minute)
		require.Equal(t, geoMinutes(0), working.startedAfter(start))
		require.Equal(t, geoMinutes(0, 1, 3), broken.startedAfter(start))

		// A database that keeps failing does not hold back the others.
		synctest.Sleep(25 * time.Hour)
		require.Len(t, working.startedAfter(start), 2)
		require.GreaterOrEqual(t, working.startedAfter(start)[1], 24*time.Hour)
	})
}

func TestGeoUpdaterFollowsConfig(t *testing.T) {
	dir := t.TempDir()
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		database := newScriptedDatabase(t, dir, "geoip", start)
		previous := defaultGeoUpdater.databases
		defaultGeoUpdater.databases = scriptedDatabases(database)
		defer func() {
			StopGeoUpdater()
			synctest.Wait()
			defaultGeoUpdater.databases = previous
		}()
		var want []time.Duration
		requireUpdates := func(hours ...int) {
			t.Helper()
			for _, hour := range hours {
				want = append(want, time.Duration(hour)*time.Hour)
			}
			require.Equal(t, want, database.startedAfter(start))
		}

		ConfigureGeoUpdater(true, 24)
		synctest.Sleep(24*time.Hour - time.Second)
		require.Empty(t, database.startedAfter(start))
		synctest.Sleep(time.Second)
		requireUpdates(24)

		// A shorter interval counts from the last update.
		synctest.Sleep(6 * time.Hour)
		ConfigureGeoUpdater(true, 12)
		synctest.Sleep(6*time.Hour - time.Second)
		requireUpdates()
		synctest.Sleep(time.Second)
		requireUpdates(36)

		ConfigureGeoUpdater(false, 12)
		synctest.Sleep(100 * time.Hour)
		requireUpdates()

		// The file became too old while the updater was disabled.
		ConfigureGeoUpdater(true, 12)
		synctest.Wait()
		requireUpdates(136)

		// An invalid interval stops the updater.
		ConfigureGeoUpdater(true, 0)
		synctest.Sleep(100 * time.Hour)
		requireUpdates()
		ConfigureGeoUpdater(true, 12)
		synctest.Wait()
		requireUpdates(236)

		StopGeoUpdater()
		synctest.Sleep(100 * time.Hour)
		requireUpdates()
	})
}

func TestGeoUpdaterKeepsScheduleOfSameConfig(t *testing.T) {
	dir := t.TempDir()
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		database := newScriptedDatabase(t, dir, "geoip", start.Add(-48*time.Hour))
		database.setError(errScriptedUpdate)
		u := &geoUpdater{databases: scriptedDatabases(database)}
		defer u.configure(false, 0)

		u.configure(true, 24)
		synctest.Sleep(2 * time.Minute)
		require.Equal(t, geoMinutes(0, 1), database.startedAfter(start))

		// A restarted schedule would try again right away.
		u.configure(true, 24)
		synctest.Wait()
		require.Equal(t, geoMinutes(0, 1), database.startedAfter(start))
		synctest.Sleep(time.Minute)
		require.Equal(t, geoMinutes(0, 1, 3), database.startedAfter(start))

		u.configure(true, 12)
		synctest.Wait()
		require.Equal(t, geoMinutes(0, 1, 3, 3), database.startedAfter(start))
	})
}

// A new schedule neither waits for an update that is still running nor treats
// it as a failure. What follows depends on the outcome of that update.
func TestGeoUpdaterMeetsRunningUpdate(t *testing.T) {
	tests := []struct {
		name string
		err  error
		next time.Duration
	}{
		{"it succeeds", nil, 10*time.Minute + 12*time.Hour},
		{"it fails", errScriptedUpdate, 10*time.Minute + 30*time.Second},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			dir := t.TempDir()
			synctest.Test(t, func(t *testing.T) {
				start := time.Now()
				database := newScriptedDatabase(t, dir, "geoip", start.Add(-48*time.Hour))
				database.duration = 10 * time.Minute
				database.setError(test.err)
				u := &geoUpdater{databases: scriptedDatabases(database)}
				defer func() {
					u.configure(false, 0)
					// Stopping does not wait for a running update, and time in
					// the bubble stands still once this function has returned.
					synctest.Sleep(database.duration)
				}()

				u.configure(true, 24)
				synctest.Sleep(90 * time.Second)
				require.Equal(t, geoMinutes(0), database.startedAfter(start))

				before := time.Now()
				u.configure(true, 12)
				require.Zero(t, time.Since(before), "configure waited for the running update")

				synctest.Sleep(test.next - 90*time.Second - time.Second)
				require.Equal(t, geoMinutes(0), database.startedAfter(start))
				synctest.Sleep(time.Second)
				require.Equal(t, []time.Duration{0, test.next}, database.startedAfter(start))
			})
		})
	}
}

func TestGeoUpdateRunsOnce(t *testing.T) {
	dir := t.TempDir()
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		database := newScriptedDatabase(t, dir, "geoip", start)
		database.duration = time.Minute
		databases := scriptedDatabases(database)()

		const callers = 8
		results := make(chan error, callers)
		for range callers {
			go func() {
				results <- updateGeoDatabases(databases, new(geoUpdateHistory), 0)
			}()
		}
		skipped := 0
		for range callers {
			if err := <-results; err != nil {
				require.ErrorIs(t, err, ErrGetDatabaseUpdateSkip)
				skipped++
			}
		}
		require.Equal(t, callers-1, skipped)
		require.Equal(t, geoMinutes(0), database.startedAfter(start))

		// The next one is not refused.
		require.NoError(t, updateGeoDatabases(databases, new(geoUpdateHistory), 0))
	})
}

func TestGeoUpdateDelay(t *testing.T) {
	dir := t.TempDir()
	const interval = 24 * time.Hour
	synctest.Test(t, func(t *testing.T) {
		now := time.Now()
		fresh := newScriptedDatabase(t, dir, "fresh", now)
		used := newScriptedDatabase(t, dir, "used", now.Add(-6*time.Hour))
		expired := newScriptedDatabase(t, dir, "expired", now.Add(-48*time.Hour))
		future := newScriptedDatabase(t, dir, "future", now.Add(1000*time.Hour))
		missing := &scriptedDatabase{path: filepath.Join(dir, "missing")}

		tests := []struct {
			name      string
			databases []*scriptedDatabase
			want      time.Duration
		}{
			{"nothing in use", nil, interval},
			{"fresh", []*scriptedDatabase{fresh}, interval},
			{"the oldest counts", []*scriptedDatabase{fresh, used}, 18 * time.Hour},
			{"expired", []*scriptedDatabase{fresh, expired, used}, 0},
			{"time in the future", []*scriptedDatabase{future}, interval},
			{"missing", []*scriptedDatabase{fresh, missing}, 0},
		}
		for _, test := range tests {
			require.Equal(t, test.want, geoUpdateDelay(scriptedDatabases(test.databases...)(), interval), test.name)
		}
	})
}

func TestGeoUpdaterAcceptsHugeInterval(t *testing.T) {
	dir := t.TempDir()
	synctest.Test(t, func(t *testing.T) {
		database := newScriptedDatabase(t, dir, "geoip", time.Now())
		u := &geoUpdater{databases: scriptedDatabases(database)}
		defer u.configure(false, 0)

		u.configure(true, math.MaxInt)
		synctest.Sleep(10000 * time.Hour)
		require.Empty(t, database.startedAfter(time.Now()))
	})
}
