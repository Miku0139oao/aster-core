package executor

import (
	"sync/atomic"

	"github.com/Miku0139oao/aster-core/component/updater"
	"github.com/Miku0139oao/aster-core/config"
)

// geoUpdaterEnabled is set once by the main program.
var geoUpdaterEnabled atomic.Bool

// Replaced in tests, so that they never schedule a real download.
var (
	configureGeoUpdater = updater.ConfigureGeoUpdater
	stopGeoUpdater      = updater.StopGeoUpdater
)

// EnableGeoUpdater lets every applied configuration start, adjust or stop the
// periodic geo database update. The main program calls it before the first
// configuration is applied. Programs that embed the core and never call it keep
// updating on request only.
func EnableGeoUpdater() {
	geoUpdaterEnabled.Store(true)
}

// updateGeoUpdater makes the periodic geo database update follow general.
func updateGeoUpdater(general *config.General) {
	if geoUpdaterEnabled.Load() {
		configureGeoUpdater(general.GeoAutoUpdate, general.GeoUpdateInterval)
	}
}
