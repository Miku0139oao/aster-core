package updater

import (
	"context"
	"errors"
	"fmt"
	"os"
	"runtime"
	"sync"
	"time"

	"github.com/Miku0139oao/aster-core/common/atomic"
	"github.com/Miku0139oao/aster-core/component/geodata"
	_ "github.com/Miku0139oao/aster-core/component/geodata/memconservative"
	"github.com/Miku0139oao/aster-core/component/mmdb"
	"github.com/Miku0139oao/aster-core/component/resource"
	C "github.com/Miku0139oao/aster-core/constant"
	"github.com/Miku0139oao/aster-core/constant/features"
	"github.com/Miku0139oao/aster-core/log"

	"github.com/oschwald/maxminddb-golang"
	"golang.org/x/sync/errgroup"
)

var (
	autoUpdate     bool
	updateInterval int

	updatingGeo atomic.Bool
)

func GeoAutoUpdate() bool {
	return autoUpdate
}

func GeoUpdateInterval() int {
	return updateInterval
}

func SetGeoAutoUpdate(newAutoUpdate bool) {
	autoUpdate = newAutoUpdate
}

func SetGeoUpdateInterval(newGeoUpdateInterval int) {
	updateInterval = newGeoUpdateInterval
}

func UpdateMMDB() (err error) {
	vehicle := resource.NewHTTPVehicle(geodata.MmdbUrl(), C.Path.MMDB(), "", nil, defaultHttpTimeout, geodata.MaxDownloadSize)
	oldHash := geodata.FileHash(vehicle.Path())
	data, hash, err := vehicle.Read(context.Background(), oldHash)
	if err != nil {
		return fmt.Errorf("can't download MMDB database file: %w", err)
	}
	if oldHash.Equal(hash) { // same hash, only remember that it is current
		geodata.MarkFileUpdated(vehicle.Path())
		return nil
	}
	if len(data) == 0 {
		return fmt.Errorf("can't download MMDB database file: no data")
	}

	instance, err := maxminddb.FromBytes(data)
	if err != nil {
		return fmt.Errorf("invalid MMDB database file: %s", err)
	}
	_ = instance.Close()

	// ReplaceIP stages the file, closes the live mmap reader under the write
	// lock, renames the new file into place and swaps in a fresh reader. On
	// failure the old reader and file keep serving.
	return mmdb.ReplaceIP(vehicle.Path(), data)
}

func UpdateASN() (err error) {
	vehicle := resource.NewHTTPVehicle(geodata.ASNUrl(), C.Path.ASN(), "", nil, defaultHttpTimeout, geodata.MaxDownloadSize)
	oldHash := geodata.FileHash(vehicle.Path())
	data, hash, err := vehicle.Read(context.Background(), oldHash)
	if err != nil {
		return fmt.Errorf("can't download ASN database file: %w", err)
	}
	if oldHash.Equal(hash) { // same hash, only remember that it is current
		geodata.MarkFileUpdated(vehicle.Path())
		return nil
	}
	if len(data) == 0 {
		return fmt.Errorf("can't download ASN database file: no data")
	}

	instance, err := maxminddb.FromBytes(data)
	if err != nil {
		return fmt.Errorf("invalid ASN database file: %s", err)
	}
	_ = instance.Close()

	// See UpdateMMDB: ReplaceASN swaps the live reader and file without ever
	// closing a reader lookups may be holding.
	return mmdb.ReplaceASN(vehicle.Path(), data)
}

func UpdateGeoIp() (err error) {
	changed, err := geodata.UpdateGeoIPFile()
	if err != nil {
		return fmt.Errorf("can't update GeoIP database file: %w", err)
	}
	if changed {
		geodata.ClearGeoIPCache()
	}
	return nil
}

func UpdateGeoSite() (err error) {
	changed, err := geodata.UpdateGeoSiteFile()
	if err != nil {
		return fmt.Errorf("can't update GeoSite database file: %w", err)
	}
	if changed {
		geodata.ClearGeoSiteCache()
	}
	return nil
}

// geoDatabase is one database file and the function that updates it.
type geoDatabase struct {
	path   string
	update func() error
}

// geoUsage tells which databases the running configuration needs.
type geoUsage struct {
	geoIP       bool
	geodataMode bool // GeoIP uses GeoIP.dat instead of the MMDB
	asn         bool
	geoSite     bool
}

func (u geoUsage) databases() []geoDatabase {
	var databases []geoDatabase
	if u.geoIP {
		// Images ship both files, but only the one of the current mode is used.
		if u.geodataMode {
			databases = append(databases, geoDatabase{path: C.Path.GeoIP(), update: UpdateGeoIp})
		} else {
			databases = append(databases, geoDatabase{path: C.Path.MMDB(), update: UpdateMMDB})
		}
	}
	if u.asn {
		databases = append(databases, geoDatabase{path: C.Path.ASN(), update: UpdateASN})
	}
	if u.geoSite {
		databases = append(databases, geoDatabase{path: C.Path.GeoSite(), update: UpdateGeoSite})
	}
	return databases
}

func geoDatabasesInUse() []geoDatabase {
	return geoUsage{
		geoIP:       geodata.GeoIpEnable(),
		geodataMode: geodata.GeodataMode(),
		asn:         geodata.ASNEnable(),
		geoSite:     geodata.GeoSiteEnable(),
	}.databases()
}

// geoUpdateHistory remembers when databases were updated, so that a retry after
// a partial failure downloads only the ones that are still missing.
type geoUpdateHistory struct {
	updatedAt sync.Map // path to time.Time
}

func (h *geoUpdateHistory) record(path string) {
	h.updatedAt.Store(path, time.Now())
}

func (h *geoUpdateHistory) updatedWithin(path string, maxAge time.Duration) bool {
	updatedAt, ok := h.updatedAt.Load(path)
	return ok && time.Since(updatedAt.(time.Time)) < maxAge
}

// runGeoUpdates runs every update, even after one failed, and returns the first
// error. With low memory they run one after another, so their peaks don't add
// up.
func runGeoUpdates(lowMemory bool, updates []func() error) error {
	b := errgroup.Group{}
	if lowMemory {
		b.SetLimit(1)
	}
	for _, update := range updates {
		b.Go(update)
	}
	return b.Wait()
}

var ErrGetDatabaseUpdateSkip = errors.New("GEO database is updating, skip")

// updateGeoDatabases updates the databases that history does not list as
// updated within maxAge. Only one update runs at a time.
func updateGeoDatabases(databases []geoDatabase, history *geoUpdateHistory, maxAge time.Duration) error {
	log.Infoln("[GEO] Start updating GEO database")

	if !updatingGeo.CompareAndSwap(false, true) {
		return ErrGetDatabaseUpdateSkip
	}
	defer updatingGeo.Store(false)

	log.Infoln("[GEO] Updating GEO database")
	defer runtime.GC()

	var updates []func() error
	for _, database := range databases {
		if history.updatedWithin(database.path, maxAge) {
			continue
		}
		updates = append(updates, func() error {
			if err := database.update(); err != nil {
				return err
			}
			history.record(database.path)
			return nil
		})
	}

	if err := runGeoUpdates(features.WithLowMemory, updates); err != nil {
		log.Errorln("[GEO] update GEO database error: %s", err.Error())
		return err
	}
	return nil
}

// UpdateGeoDatabases updates every database in use now.
func UpdateGeoDatabases() error {
	return updateGeoDatabases(geoDatabasesInUse(), new(geoUpdateHistory), 0)
}

// getUpdateTime returns when the database that was updated the longest ago was
// written. It is the zero time when one of them is missing.
func getUpdateTime(databases []geoDatabase) time.Time {
	var oldest time.Time
	for i, database := range databases {
		fileInfo, err := os.Stat(database.path)
		if err != nil {
			return time.Time{}
		}
		if modTime := fileInfo.ModTime(); i == 0 || modTime.Before(oldest) {
			oldest = modTime
		}
	}
	return oldest
}

// RegisterGeoUpdater starts the periodic update with the interval that was set
// by SetGeoUpdateInterval. It is kept for programs that embed this package; the
// core itself uses ConfigureGeoUpdater.
func RegisterGeoUpdater() {
	ConfigureGeoUpdater(true, updateInterval)
}
