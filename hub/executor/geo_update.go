package executor

import (
	"os"
	"sync"
	"time"

	"github.com/Miku0139oao/aster-core/component/updater"
	C "github.com/Miku0139oao/aster-core/constant"
	"github.com/Miku0139oao/aster-core/log"
)

// geoUpdateDatabases performs one geo database update pass. It is a variable
// so tests can exercise the scheduler without network access.
var geoUpdateDatabases = updater.UpdateGeoDatabases

// geoLastUpdateTimeFunc reports the modification time of the newest geo
// database file; it is a variable for the same reason as geoUpdateDatabases.
var geoLastUpdateTimeFunc = geoLastUpdateTime

// geoUpdater owns the geo database auto-update goroutine so that a
// configuration reload can enable, disable or reconfigure it without leaking
// goroutines or leaving a stale interval running.
type geoUpdater struct {
	mutex    sync.Mutex
	stop     chan struct{}
	done     chan struct{}
	interval int
}

var defaultGeoUpdater geoUpdater

// Reconfigure reconciles the running auto-update loop with the requested
// settings. An unchanged enabled/interval pair keeps the existing loop.
func (g *geoUpdater) Reconfigure(enable bool, interval int) {
	g.mutex.Lock()
	defer g.mutex.Unlock()
	if !enable {
		g.stopLocked()
		return
	}
	if interval <= 0 {
		log.Errorln("[GEO] Invalid update interval: %d", interval)
		g.stopLocked()
		return
	}
	if g.stop != nil && g.interval == interval {
		return
	}
	g.stopLocked()
	stop := make(chan struct{})
	done := make(chan struct{})
	g.stop = stop
	g.done = done
	g.interval = interval
	go func() {
		defer close(done)
		runGeoUpdateLoop(interval, stop)
	}()
}

func (g *geoUpdater) stopLocked() chan struct{} {
	if g.stop == nil {
		return nil
	}
	done := g.done
	close(g.stop)
	g.stop = nil
	g.done = nil
	return done
}

func runGeoUpdateLoop(interval int, stop <-chan struct{}) {
	period := time.Duration(interval) * time.Hour
	ticker := time.NewTicker(period)
	defer ticker.Stop()

	lastUpdate, err := geoLastUpdateTimeFunc()
	if err != nil {
		// No geo database file exists yet; treat it as never updated and try
		// an immediate update, then keep retrying on every tick.
		log.Errorln("[GEO] Get GEO database update time error: %s", err.Error())
	} else {
		log.Infoln("[GEO] last update time %s", lastUpdate)
	}

	select {
	case <-stop:
		return
	default:
	}

	if lastUpdate.Add(period).Before(time.Now()) {
		log.Infoln("[GEO] Database has not been updated for %v, update now", period)
		if err := geoUpdateDatabases(); err != nil {
			log.Errorln("[GEO] Failed to update GEO database: %s", err.Error())
		}
	}

	for {
		select {
		case <-stop:
			return
		case <-ticker.C:
			select {
			case <-stop:
				return
			default:
			}
			log.Infoln("[GEO] updating database every %d hours", interval)
			if err := geoUpdateDatabases(); err != nil {
				log.Errorln("[GEO] Failed to update GEO database: %s", err.Error())
			}
		}
	}
}

func geoLastUpdateTime() (time.Time, error) {
	filesToCheck := []string{
		C.Path.GeoIP(),
		C.Path.MMDB(),
		C.Path.ASN(),
		C.Path.GeoSite(),
	}

	var err error
	for _, file := range filesToCheck {
		var fileInfo os.FileInfo
		fileInfo, err = os.Stat(file)
		if err == nil {
			return fileInfo.ModTime(), nil
		}
	}
	return time.Time{}, err
}
