package common

import (
	"errors"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"

	"github.com/Miku0139oao/aster-core/component/geodata"
	"github.com/Miku0139oao/aster-core/component/geodata/router"
	C "github.com/Miku0139oao/aster-core/constant"
)

// countingGeoLoader serves the same GeoSite list under every name and counts how
// often it is decoded.
type countingGeoLoader struct {
	siteLoads atomic.Int32
}

func (l *countingGeoLoader) LoadSiteByPath(string, string) ([]*router.Domain, error) {
	l.siteLoads.Add(1)
	return []*router.Domain{{Type: router.Domain_Domain, Value: "example.com"}}, nil
}

func (l *countingGeoLoader) LoadSiteByBytes([]byte, string) ([]*router.Domain, error) {
	return nil, errors.New("unsupported")
}

func (l *countingGeoLoader) LoadIPByPath(string, string) ([]*router.CIDR, error) {
	return nil, errors.New("unsupported")
}

func (l *countingGeoLoader) LoadIPByBytes([]byte, string) ([]*router.CIDR, error) {
	return nil, errors.New("unsupported")
}

func useCountingGeoLoader(t *testing.T) *countingGeoLoader {
	t.Helper()
	dir := t.TempDir()
	// The loader ignores the content, but the rule wants the file to exist.
	if err := os.WriteFile(filepath.Join(dir, "GeoSite.dat"), []byte("test"), 0o644); err != nil {
		t.Fatal(err)
	}
	oldHome, oldLoader, oldName := C.Path.HomeDir(), geodata.LoaderName(), C.GeositeName
	t.Cleanup(func() {
		C.SetHomeDir(oldHome)
		C.GeositeName = oldName
		geodata.SetLoader(oldLoader)
		geodata.ClearGeoSiteCache()
	})
	C.SetHomeDir(dir)
	loader := &countingGeoLoader{}
	geodata.RegisterGeoDataLoaderImplementationCreator("counting", func() geodata.LoaderImplementation { return loader })
	geodata.SetLoader("counting")
	geodata.ClearGeoSiteCache()
	return loader
}

// Creating a rule loads its list. The first connection must not load it again,
// even when the shared cache was released in between.
func TestNewGEOSITEKeepsItsMatcher(t *testing.T) {
	loader := useCountingGeoLoader(t)
	r, err := NewGEOSITE("cn", "DIRECT")
	if err != nil {
		t.Fatal(err)
	}
	loaded := loader.siteLoads.Load()

	geodata.RetainGeoMatchers(geodata.BeginMatcherGeneration())
	if !r.MatchDomain("www.example.com") || r.MatchDomain("example.net") {
		t.Fatal("the rule does not match its list")
	}
	if size := r.GetRecodeSize(); size != 1 {
		t.Fatalf("GetRecodeSize() = %d, want 1", size)
	}
	if got := loader.siteLoads.Load(); got != loaded {
		t.Fatalf("the list was decoded %d more times after the rule was created", got-loaded)
	}

	// Another rule for the same list has to load it, so the cache was released.
	if _, err := NewGEOSITE("cn", "DIRECT"); err != nil {
		t.Fatal(err)
	}
	if got := loader.siteLoads.Load(); got != loaded+1 {
		t.Fatalf("the list was decoded %d more times for a new rule, want 1", got-loaded)
	}
}

// A GEOSITE rule caches its resolved matcher; re-resolving it per evaluation did
// strings.Split, parseAttrs and a singleflight mutex per rule per connection.
func TestGeoSiteMatcherIsCached(t *testing.T) {
	r, err := NewGEOSITE("cn", "DIRECT")
	if err != nil {
		t.Skipf("geosite data unavailable: %v", err)
	}

	first, err := r.cachedDomainMatcher()
	if err != nil {
		t.Fatalf("cachedDomainMatcher: %v", err)
	}
	again, err := r.cachedDomainMatcher()
	if err != nil {
		t.Fatalf("cachedDomainMatcher: %v", err)
	}
	if first != again {
		t.Fatal("matcher was re-resolved without a data generation change")
	}
}

// A downloaded geodata update replaces the data, so the cached matcher must be
// dropped rather than pinning the old database for the rest of the process.
func TestGeoSiteMatcherIsInvalidatedOnDataUpdate(t *testing.T) {
	r, err := NewGEOSITE("cn", "DIRECT")
	if err != nil {
		t.Skipf("geosite data unavailable: %v", err)
	}
	first, err := r.cachedDomainMatcher()
	if err != nil {
		t.Fatalf("cachedDomainMatcher: %v", err)
	}

	before := geodata.GeoSiteGeneration()
	geodata.ClearGeoSiteCache()
	if after := geodata.GeoSiteGeneration(); after == before {
		t.Fatalf("ClearGeoSiteCache did not bump the generation (still %d)", before)
	}

	reloaded, err := r.cachedDomainMatcher()
	if err != nil {
		t.Fatalf("cachedDomainMatcher after clear: %v", err)
	}
	if reloaded == first {
		t.Fatal("matcher was not re-resolved after the geosite data was cleared")
	}
}

func TestGeoIPGenerationBumpsOnClear(t *testing.T) {
	before := geodata.GeoIPGeneration()
	geodata.ClearGeoIPCache()
	if geodata.GeoIPGeneration() == before {
		t.Fatal("ClearGeoIPCache did not bump the generation")
	}
}
