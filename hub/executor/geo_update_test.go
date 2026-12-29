package executor

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func stubGeoUpdater(t *testing.T) (updated chan struct{}, lastUpdate func(time.Time)) {
	t.Helper()
	previousUpdate := geoUpdateDatabases
	previousLastUpdate := geoLastUpdateTimeFunc
	t.Cleanup(func() {
		geoUpdateDatabases = previousUpdate
		geoLastUpdateTimeFunc = previousLastUpdate
	})

	updated = make(chan struct{}, 1)
	geoUpdateDatabases = func() error {
		select {
		case updated <- struct{}{}:
		default:
		}
		return nil
	}

	var current time.Time
	geoLastUpdateTimeFunc = func() (time.Time, error) {
		return current, nil
	}
	lastUpdate = func(now time.Time) {
		current = now
	}
	return updated, lastUpdate
}

// stopGeoUpdater disables g and waits for the update loop goroutine to exit so
// the stubbed geo functions are not restored while the loop still reads them.
func stopGeoUpdater(t *testing.T, g *geoUpdater) {
	t.Helper()
	t.Cleanup(func() {
		g.mutex.Lock()
		done := g.done
		g.mutex.Unlock()
		g.Reconfigure(false, 0)
		if done != nil {
			select {
			case <-done:
			case <-time.After(5 * time.Second):
				t.Fatal("geo update loop did not exit")
			}
		}
	})
}

func TestGeoUpdaterReconfigureLifecycle(t *testing.T) {
	_, setLastUpdate := stubGeoUpdater(t)
	setLastUpdate(time.Now())

	g := &geoUpdater{}
	t.Cleanup(func() { g.Reconfigure(false, 0) })

	g.Reconfigure(true, 24)
	g.mutex.Lock()
	stop1, done1, interval1 := g.stop, g.done, g.interval
	g.mutex.Unlock()
	require.NotNil(t, stop1)
	require.Equal(t, 24, interval1)

	// Re-applying the same settings must keep the running loop.
	g.Reconfigure(true, 24)
	g.mutex.Lock()
	require.Equal(t, stop1, g.stop, "unchanged settings must not restart the geo updater")
	require.Equal(t, done1, g.done)
	g.mutex.Unlock()

	// Changing the interval replaces the loop and stops the previous one.
	g.Reconfigure(true, 12)
	g.mutex.Lock()
	stop2, done2 := g.stop, g.done
	g.mutex.Unlock()
	require.NotEqual(t, stop1, stop2)
	select {
	case <-stop1:
	default:
		t.Fatal("previous geo update loop stop channel was not closed")
	}
	select {
	case <-done1:
	case <-time.After(5 * time.Second):
		t.Fatal("previous geo update loop did not exit")
	}

	// Disabling stops the current loop.
	g.Reconfigure(false, 0)
	select {
	case <-stop2:
	default:
		t.Fatal("geo update loop stop channel was not closed on disable")
	}
	select {
	case <-done2:
	case <-time.After(5 * time.Second):
		t.Fatal("geo update loop did not exit on disable")
	}
	g.mutex.Lock()
	require.Nil(t, g.stop)
	require.Nil(t, g.done)
	g.mutex.Unlock()
}

func TestGeoUpdaterUpdatesWhenDatabaseIsStale(t *testing.T) {
	updated, setLastUpdate := stubGeoUpdater(t)
	setLastUpdate(time.Now().Add(-48 * time.Hour))

	g := &geoUpdater{}
	stopGeoUpdater(t, g)
	g.Reconfigure(true, 24)

	select {
	case <-updated:
	case <-time.After(5 * time.Second):
		t.Fatal("stale geo database was not updated on start")
	}
}

func TestGeoUpdaterSkipsFreshDatabase(t *testing.T) {
	updated, setLastUpdate := stubGeoUpdater(t)
	setLastUpdate(time.Now())

	g := &geoUpdater{}
	stopGeoUpdater(t, g)
	g.Reconfigure(true, 24)

	select {
	case <-updated:
		t.Fatal("fresh geo database must not be updated immediately")
	case <-time.After(100 * time.Millisecond):
	}
}
