package geodata

import (
	"fmt"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/Miku0139oao/aster-core/common/singleflight"
	"github.com/Miku0139oao/aster-core/component/geodata/router"
	C "github.com/Miku0139oao/aster-core/constant"
	"github.com/Miku0139oao/aster-core/log"
)

// atomicString stores a string for readers on the matching hot path that run
// concurrently with configuration updates.
type atomicString struct {
	v atomic.Value
}

func newAtomicString(s string) *atomicString {
	a := &atomicString{}
	a.Store(s)
	return a
}

func (a *atomicString) Load() string {
	if v, ok := a.v.Load().(string); ok {
		return v
	}
	return ""
}

func (a *atomicString) Store(s string) {
	a.v.Store(s)
}

var (
	geoMode        atomic.Bool
	geoLoaderName  = newAtomicString("memconservative")
	geoSiteMatcher = newAtomicString("succinct")

	// geoSiteAssetName and geoIPAssetName are the resolved basenames recorded
	// by InitGeoSite/InitGeoIP. Deriving them from the mutable C.GeositeName /
	// C.GeoipName at load time can pick up another database's filename after a
	// mode switch (for example an MMDB basename left behind by Path.MMDB).
	geoSiteAssetName = newAtomicString("")
	geoIPAssetName   = newAtomicString("")

	geoSiteGeneration atomic.Uint64
	geoIPGeneration   atomic.Uint64
)

func GeodataMode() bool {
	return geoMode.Load()
}

func LoaderName() string {
	return geoLoaderName.Load()
}

func SiteMatcherName() string {
	return geoSiteMatcher.Load()
}

// Settings is the geodata backend configuration derived from one General
// config. Committed runtime behavior reads the package getters (GeodataMode,
// LoaderName, SiteMatcherName, URL getters); configuration parsing passes the
// candidate Settings explicitly to Init*/Load* calls so a config reload never
// publishes uncommitted geodata settings to live rules.
type Settings struct {
	Mode        bool
	Loader      string
	SiteMatcher string
	GeoIPURL    string
	GeoSiteURL  string
	MMDBURL     string
	ASNURL      string
}

// NewSettings builds a Settings value applying the same normalization that
// SetLoader and SetSiteMatcher apply to the live globals.
func NewSettings(mode bool, loader, siteMatcher, geoIPURL, geoSiteURL, mmdbURL, asnURL string) Settings {
	return Settings{
		Mode:        mode,
		Loader:      loader,
		SiteMatcher: siteMatcher,
		GeoIPURL:    geoIPURL,
		GeoSiteURL:  geoSiteURL,
		MMDBURL:     mmdbURL,
		ASNURL:      asnURL,
	}.normalize()
}

func (s Settings) normalize() Settings {
	if s.Loader == "memc" {
		s.Loader = "memconservative"
	}
	switch s.SiteMatcher {
	case "mph", "hybrid":
		s.SiteMatcher = "mph"
	default:
		s.SiteMatcher = "succinct"
	}
	return s
}

// LoaderName returns the normalized geodata loader name for these settings.
func (s Settings) LoaderName() string {
	s = s.normalize()
	return s.Loader
}

// SiteMatcherName returns the normalized site matcher name for these settings.
func (s Settings) SiteMatcherName() string {
	s = s.normalize()
	return s.SiteMatcher
}

// CurrentSettings returns the committed geodata settings.
func CurrentSettings() Settings {
	return Settings{
		Mode:        GeodataMode(),
		Loader:      LoaderName(),
		SiteMatcher: SiteMatcherName(),
		GeoIPURL:    GeoIpUrl(),
		GeoSiteURL:  GeoSiteUrl(),
		MMDBURL:     MmdbUrl(),
		ASNURL:      ASNUrl(),
	}
}

// Key returns a stable identifier for the normalized settings. Reusable rule
// providers key on it so a provider parsed with one geodata backend is not
// reused after the backend configuration changes.
func (s Settings) Key() string {
	s = s.normalize()
	return fmt.Sprintf("%t|%s|%s|%s|%s|%s|%s", s.Mode, s.Loader, s.SiteMatcher, s.GeoIPURL, s.GeoSiteURL, s.MMDBURL, s.ASNURL)
}

func SetGeodataMode(newGeodataMode bool) {
	geoMode.Store(newGeodataMode)
}

func SetLoader(newLoader string) {
	if newLoader == "memc" {
		newLoader = "memconservative"
	}
	geoLoaderName.Store(newLoader)
}

func SetSiteMatcher(newMatcher string) {
	switch newMatcher {
	case "mph", "hybrid":
		geoSiteMatcher.Store("mph")
	default:
		geoSiteMatcher.Store("succinct")
	}
}

func Verify(name string) error {
	switch name {
	case C.GeositeName:
		_, err := LoadGeoSiteMatcher("CN")
		return err
	case C.GeoipName:
		_, err := LoadGeoIPMatcher("CN")
		return err
	default:
		return fmt.Errorf("not support name")
	}
}

// resultCache caches successful results and coalesces concurrent loads of the
// same key. Failures reach only the callers that observed them and are never
// stored, so a later call retries instead of replaying a transient error.
type resultCache[T any] struct {
	mu  sync.Mutex
	m   map[string]T
	gen uint64
	sf  singleflight.Group[T]
}

func newResultCache[T any]() *resultCache[T] {
	return &resultCache[T]{m: make(map[string]T)}
}

func (c *resultCache[T]) get(key string) (T, bool) {
	c.mu.Lock()
	v, ok := c.m[key]
	c.mu.Unlock()
	return v, ok
}

func (c *resultCache[T]) Do(key string, fn func() (T, error)) (T, error) {
	if v, ok := c.get(key); ok {
		return v, nil
	}
	c.mu.Lock()
	gen := c.gen
	c.mu.Unlock()

	v, err, _ := c.sf.Do(key, func() (T, error) {
		if v, ok := c.get(key); ok {
			return v, nil
		}
		v, err := fn()
		if err != nil {
			return v, err
		}
		c.mu.Lock()
		if c.gen == gen {
			c.m[key] = v
		}
		c.mu.Unlock()
		return v, nil
	})
	if err != nil {
		var zero T
		return zero, err
	}
	return v, nil
}

// Reset drops cached results and lets a load already in flight finish without
// repopulating the cache.
func (c *resultCache[T]) Reset() {
	c.mu.Lock()
	c.gen++
	c.m = make(map[string]T)
	c.mu.Unlock()
	c.sf.Reset()
}

var (
	// loadGeoSiteMatcherListSF only coalesces in-flight raw list decodes.
	// StoreResult is false so completed []*router.Domain trees are not kept:
	// matchers already hold the lookup working set. Sequential attribute
	// variants of the same list therefore re-decode (see tests).
	loadGeoSiteMatcherListSF = singleflight.Group[[]*router.Domain]{StoreResult: false}
	geoSiteMatcherCache      = newResultCache[router.DomainMatcher]()
)

func LoadGeoSiteMatcher(countryCode string) (router.DomainMatcher, error) {
	return CurrentSettings().LoadGeoSiteMatcher(countryCode)
}

// LoadGeoSiteMatcher loads the domain matcher using the settings' geodata
// loader and site matcher implementation instead of the committed globals.
func (s Settings) LoadGeoSiteMatcher(countryCode string) (router.DomainMatcher, error) {
	s = s.normalize()
	if countryCode == "" {
		return nil, fmt.Errorf("country code could not be empty")
	}

	not := false
	if countryCode[0] == '!' {
		not = true
		countryCode = countryCode[1:]
		if countryCode == "" {
			return nil, fmt.Errorf("country code could not be empty")
		}
	}
	countryCode = strings.ToLower(countryCode)

	parts := strings.Split(countryCode, "@")
	listName := strings.TrimSpace(parts[0])
	attrVal := parts[1:]
	attrs := parseAttrs(attrVal)

	if listName == "" {
		return nil, fmt.Errorf("empty listname in rule: %s", countryCode)
	}

	matcherName := listName
	if !attrs.IsEmpty() {
		matcherName += "@" + attrs.String()
	}
	matcher, err := geoSiteMatcherCache.Do(matcherName, func() (router.DomainMatcher, error) {
		log.Infoln("Load GeoSite rule: %s", matcherName)
		domains, err, _ := loadGeoSiteMatcherListSF.Do(listName, func() ([]*router.Domain, error) {
			geoLoader, err := GetGeoDataLoader(s.Loader)
			if err != nil {
				return nil, err
			}
			return geoLoader.LoadGeoSite(listName)
		})
		if err != nil {
			// StoreResult is false: doCall already deletes this completed call
			// iff g.m[key] still points at it. Forget here would race a new
			// in-flight decode of the same listName and evict it.
			return nil, err
		}

		if attrs.IsEmpty() {
			if strings.Contains(countryCode, "@") {
				log.Warnln("empty attribute list: %s", countryCode)
			}
		} else {
			filteredDomains := make([]*router.Domain, 0, len(domains))
			hasAttrMatched := false
			for _, domain := range domains {
				if attrs.Match(domain) {
					hasAttrMatched = true
					filteredDomains = append(filteredDomains, domain)
				}
			}
			if !hasAttrMatched {
				log.Warnln("attribute match no rule: geosite: %s", countryCode)
			}
			domains = filteredDomains
		}

		/**
		linear: linear algorithm
		matcher, err := router.NewDomainMatcher(domains)
		mph：minimal perfect hash algorithm
		*/
		if s.SiteMatcher == "mph" {
			return router.NewMphMatcherGroup(domains)
		} else {
			return router.NewSuccinctMatcherGroup(domains)
		}
	})
	if err != nil {
		return nil, err
	}
	if not {
		matcher = router.NewNotDomainMatcherGroup(matcher)
	}

	return matcher, nil
}

var geoIPMatcherCache = newResultCache[router.IPMatcher]()

func LoadGeoIPMatcher(country string) (router.IPMatcher, error) {
	return CurrentSettings().LoadGeoIPMatcher(country)
}

// LoadGeoIPMatcher loads the IP matcher using the settings' geodata loader
// instead of the committed globals.
func (s Settings) LoadGeoIPMatcher(country string) (router.IPMatcher, error) {
	s = s.normalize()
	if len(country) == 0 {
		return nil, fmt.Errorf("country code could not be empty")
	}

	not := false
	if country[0] == '!' {
		not = true
		country = country[1:]
	}
	country = strings.ToLower(country)

	matcher, err := geoIPMatcherCache.Do(country, func() (router.IPMatcher, error) {
		log.Infoln("Load GeoIP rule: %s", country)
		geoLoader, err := GetGeoDataLoader(s.Loader)
		if err != nil {
			return nil, err
		}
		cidrList, err := geoLoader.LoadGeoIP(country)
		if err != nil {
			log.Warnln("Load GeoIP rule: %s", country)
			return nil, err
		}
		return router.NewGeoIPMatcher(cidrList)
	})
	if err != nil {
		return nil, err
	}
	if not {
		matcher = router.NewNotIpMatcherGroup(matcher)
	}
	return matcher, nil
}

func ClearGeoSiteCache() {
	loadGeoSiteMatcherListSF.Reset()
	geoSiteMatcherCache.Reset()
	geoSiteGeneration.Add(1)
}

func ClearGeoIPCache() {
	geoIPMatcherCache.Reset()
	geoIPGeneration.Add(1)
}

// GeoSiteGeneration returns a counter that changes whenever the loaded
// GeoSite data is replaced. Rules cache their resolved matcher and compare
// this value to know when to re-resolve.
func GeoSiteGeneration() uint64 { return geoSiteGeneration.Load() }

// GeoIPGeneration is the GeoIP counterpart of GeoSiteGeneration.
func GeoIPGeneration() uint64 { return geoIPGeneration.Load() }
