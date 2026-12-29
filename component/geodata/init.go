package geodata

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/Miku0139oao/aster-core/common/atomic"
	mihomoHttp "github.com/Miku0139oao/aster-core/component/http"
	"github.com/Miku0139oao/aster-core/component/mmdb"
	C "github.com/Miku0139oao/aster-core/constant"
	"github.com/Miku0139oao/aster-core/log"

	"github.com/metacubex/http"
)

var (
	initGeoSite bool
	initGeoIP   int
	initASN     bool

	initGeoSiteMutex sync.Mutex
	initGeoIPMutex   sync.Mutex
	initASNMutex     sync.Mutex

	geoIpEnable   atomic.Bool
	geoSiteEnable atomic.Bool
	asnEnable     atomic.Bool

	geoIpUrl   = newAtomicString("")
	mmdbUrl    = newAtomicString("")
	geoSiteUrl = newAtomicString("")
	asnUrl     = newAtomicString("")
)

func GeoIpUrl() string {
	return geoIpUrl.Load()
}

func SetGeoIpUrl(url string) {
	geoIpUrl.Store(url)
}

func MmdbUrl() string {
	return mmdbUrl.Load()
}

func SetMmdbUrl(url string) {
	mmdbUrl.Store(url)
}

func GeoSiteUrl() string {
	return geoSiteUrl.Load()
}

func SetGeoSiteUrl(url string) {
	geoSiteUrl.Store(url)
}

func ASNUrl() string {
	return asnUrl.Load()
}

func SetASNUrl(url string) {
	asnUrl.Store(url)
}

// verifyPath decodes the list through the same loader the matcher uses. It
// reads path directly rather than through the cached matcher singletons, so a
// bad replacement cannot hide behind a previously cached matcher, and it can
// validate a staged temporary file before it is renamed into place.
func verifyPath(loaderName, name, path string) error {
	geoLoader, err := GetGeoDataLoader(loaderName)
	if err != nil {
		return err
	}
	// Loaders resolve asset names against the home directory; geodata files
	// live directly in it.
	asset := filepath.Base(path)
	switch name {
	case C.GeositeName:
		_, err = geoLoader.LoadSiteByPath(asset, "CN")
	case C.GeoipName:
		_, err = geoLoader.LoadIPByPath(asset, "CN")
	default:
		return fmt.Errorf("not support name")
	}
	return err
}

func verifyMaxmind(path string) error {
	if !mmdb.Verify(path) {
		return fmt.Errorf("invalid maxmind database file: %s", path)
	}
	return nil
}

// downloadToPath downloads url into a temporary file next to path, validates it
// with verify and renames it over path only once it is valid. Non-2xx responses
// are rejected before their body is read; a failed download or validation never
// replaces an existing file.
func downloadToPath(url string, path string, verify func(string) error) (err error) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Second*90)
	defer cancel()
	resp, err := mihomoHttp.HttpRequest(ctx, url, http.MethodGet, nil, nil)
	if err != nil {
		return
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return fmt.Errorf("unexpected status: %s", resp.Status)
	}

	f, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+".download-*")
	if err != nil {
		return err
	}
	tmp := f.Name()
	renamed := false
	defer func() {
		if !renamed {
			_ = f.Close()
			_ = os.Remove(tmp)
		}
	}()
	if _, err = io.Copy(f, resp.Body); err != nil {
		return err
	}
	if err = f.Close(); err != nil {
		return err
	}
	if err = os.Chmod(tmp, 0o644); err != nil {
		return err
	}
	if verify != nil {
		if err = verify(tmp); err != nil {
			return err
		}
	}
	if err = os.Rename(tmp, path); err != nil {
		return err
	}
	renamed = true
	return nil
}

func InitGeoSite() error {
	return CurrentSettings().InitGeoSite()
}

// InitGeoSite ensures the GeoSite database exists and is valid for these
// settings (downloading when missing or invalid), using the settings' loader
// and URL instead of the committed globals.
func (s Settings) InitGeoSite() error {
	s = s.normalize()
	geoSiteEnable.Store(true)
	initGeoSiteMutex.Lock()
	defer initGeoSiteMutex.Unlock()
	// Resolve the loader before touching the database: an unknown loader name
	// is a configuration error, not an invalid data file to replace.
	if _, err := GetGeoDataLoader(s.Loader); err != nil {
		return err
	}
	path := C.Path.GeoSite()
	if _, err := os.Stat(path); os.IsNotExist(err) {
		log.Infoln("Can't find GeoSite.dat, start download")
		if err := downloadToPath(s.GeoSiteURL, path, func(tmp string) error {
			return verifyPath(s.Loader, C.GeositeName, tmp)
		}); err != nil {
			return fmt.Errorf("can't download GeoSite.dat: %s", err.Error())
		}
		log.Infoln("Download GeoSite.dat finish")
		initGeoSite = false
	}
	if !initGeoSite {
		if err := verifyPath(s.Loader, C.GeositeName, path); err != nil {
			// downloadToPath verifies into a temporary file and renames it
			// over path only on success, so the existing file survives a
			// failed download or verification.
			log.Warnln("GeoSite.dat invalid, start download: %s", err)
			if err := downloadToPath(s.GeoSiteURL, path, func(tmp string) error {
				return verifyPath(s.Loader, C.GeositeName, tmp)
			}); err != nil {
				return fmt.Errorf("can't download GeoSite.dat: %s", err.Error())
			}
			if err := verifyPath(s.Loader, C.GeositeName, path); err != nil {
				return fmt.Errorf("invalid GeoSite.dat: %s", err.Error())
			}
		}
		initGeoSite = true
	}
	geoSiteAssetName.Store(filepath.Base(path))
	return nil
}

func InitGeoIP() error {
	return CurrentSettings().InitGeoIP()
}

// InitGeoIP ensures the GeoIP database selected by the settings' mode exists
// and is valid (downloading when missing or invalid), using the settings'
// loader and URLs instead of the committed globals.
func (s Settings) InitGeoIP() error {
	s = s.normalize()
	geoIpEnable.Store(true)
	initGeoIPMutex.Lock()
	defer initGeoIPMutex.Unlock()
	if s.Mode {
		if _, err := GetGeoDataLoader(s.Loader); err != nil {
			return err
		}
		path := C.Path.GeoIP()
		if _, err := os.Stat(path); os.IsNotExist(err) {
			log.Infoln("Can't find GeoIP.dat, start download")
			if err := downloadToPath(s.GeoIPURL, path, func(tmp string) error {
				return verifyPath(s.Loader, C.GeoipName, tmp)
			}); err != nil {
				return fmt.Errorf("can't download GeoIP.dat: %s", err.Error())
			}
			log.Infoln("Download GeoIP.dat finish")
			initGeoIP = 0
		}

		if initGeoIP != 1 {
			if err := verifyPath(s.Loader, C.GeoipName, path); err != nil {
				// See InitGeoSite: the verified rename keeps the old file on
				// any download or verification failure.
				log.Warnln("GeoIP.dat invalid, start download: %s", err)
				if err := downloadToPath(s.GeoIPURL, path, func(tmp string) error {
					return verifyPath(s.Loader, C.GeoipName, tmp)
				}); err != nil {
					return fmt.Errorf("can't download GeoIP.dat: %s", err.Error())
				}
				if err := verifyPath(s.Loader, C.GeoipName, path); err != nil {
					return fmt.Errorf("invalid GeoIP.dat: %s", err.Error())
				}
			}
			initGeoIP = 1
		}
		geoIPAssetName.Store(filepath.Base(path))
		return nil
	}

	path := C.Path.MMDB()
	if _, err := os.Stat(path); os.IsNotExist(err) {
		log.Infoln("Can't find MMDB, start download")
		if err := downloadToPath(s.MMDBURL, path, verifyMaxmind); err != nil {
			return fmt.Errorf("can't download MMDB: %s", err.Error())
		}
		initGeoIP = 0
	}

	if initGeoIP != 2 {
		if err := verifyMaxmind(path); err != nil {
			log.Warnln("MMDB invalid, start download")
			if err := downloadToPath(s.MMDBURL, path, verifyMaxmind); err != nil {
				return fmt.Errorf("can't download MMDB: %s", err.Error())
			}
			if err := verifyMaxmind(path); err != nil {
				return fmt.Errorf("invalid MMDB: %s", err.Error())
			}
		}
		initGeoIP = 2
	}
	return nil
}

func InitASN() error {
	return CurrentSettings().InitASN()
}

// InitASN ensures the ASN database exists and is valid for these settings
// (downloading when missing or invalid), using the settings' URL instead of the
// committed globals.
func (s Settings) InitASN() error {
	s = s.normalize()
	asnEnable.Store(true)
	initASNMutex.Lock()
	defer initASNMutex.Unlock()
	path := C.Path.ASN()
	if _, err := os.Stat(path); os.IsNotExist(err) {
		log.Infoln("Can't find ASN.mmdb, start download")
		if err := downloadToPath(s.ASNURL, path, verifyMaxmind); err != nil {
			return fmt.Errorf("can't download ASN.mmdb: %s", err.Error())
		}
		log.Infoln("Download ASN.mmdb finish")
		initASN = false
	}
	if !initASN {
		if err := verifyMaxmind(path); err != nil {
			log.Warnln("ASN invalid, start download")
			if err := downloadToPath(s.ASNURL, path, verifyMaxmind); err != nil {
				return fmt.Errorf("can't download ASN: %s", err.Error())
			}
			if err := verifyMaxmind(path); err != nil {
				return fmt.Errorf("invalid ASN: %s", err.Error())
			}
		}
		initASN = true
	}
	return nil
}

func GeoIpEnable() bool {
	return geoIpEnable.Load()
}

func GeoSiteEnable() bool {
	return geoSiteEnable.Load()
}

func ASNEnable() bool {
	return asnEnable.Load()
}
