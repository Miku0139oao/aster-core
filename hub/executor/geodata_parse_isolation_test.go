package executor

import (
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/Miku0139oao/aster-core/component/geodata"
	"github.com/Miku0139oao/aster-core/component/geodata/router"
	"github.com/Miku0139oao/aster-core/config"
	C "github.com/Miku0139oao/aster-core/constant"
	T "github.com/Miku0139oao/aster-core/tunnel"
)

const parseIsolationLoaderName = "parse-isolation-test"

// blockingGeoLoader blocks its first IP database load so a test can inspect
// the live geodata globals while config.ParseRawConfig is still running.
type blockingGeoLoader struct {
	entered chan struct{}
	release chan struct{}
	once    sync.Once
}

func (l *blockingGeoLoader) LoadSiteByPath(string, string) ([]*router.Domain, error) {
	return []*router.Domain{}, nil
}

func (l *blockingGeoLoader) LoadSiteByBytes([]byte, string) ([]*router.Domain, error) {
	return nil, errors.New("unsupported")
}

func (l *blockingGeoLoader) LoadIPByPath(string, string) ([]*router.CIDR, error) {
	l.once.Do(func() {
		close(l.entered)
		<-l.release
	})
	return []*router.CIDR{}, nil
}

func (l *blockingGeoLoader) LoadIPByBytes([]byte, string) ([]*router.CIDR, error) {
	return nil, errors.New("unsupported")
}

// A candidate config that flips geodata-mode/loader must not publish those
// settings to the live globals while it is being parsed: existing GEOIP and
// GEOSITE rules keep evaluating against the committed backend.
func TestParseRawConfigDoesNotPublishCandidateGeodataSettings(t *testing.T) {
	oldHome := C.Path.HomeDir()
	oldMode := geodata.GeodataMode()
	oldLoader := geodata.LoaderName()
	oldMatcher := geodata.SiteMatcherName()
	oldGeoIPURL, oldGeoSiteURL, oldMMDBURL, oldASNURL := geodata.GeoIpUrl(), geodata.GeoSiteUrl(), geodata.MmdbUrl(), geodata.ASNUrl()

	home := t.TempDir()
	C.SetHomeDir(home)
	// The candidate parses GEOIP in geodata mode; an on-disk GeoIP.dat keeps the
	// test offline.
	if err := os.WriteFile(filepath.Join(home, C.GeoipName), []byte("fixture"), 0o644); err != nil {
		t.Fatal(err)
	}

	loader := &blockingGeoLoader{entered: make(chan struct{}), release: make(chan struct{})}
	geodata.RegisterGeoDataLoaderImplementationCreator(parseIsolationLoaderName, func() geodata.LoaderImplementation {
		return loader
	})
	geodata.SetGeodataMode(false)
	geodata.SetLoader("memconservative")
	geodata.SetSiteMatcher("succinct")
	geodata.ClearGeoIPCache()

	t.Cleanup(func() {
		geodata.ClearGeoIPCache()
		geodata.ClearGeoSiteCache()
		T.UpdateExternalRuleProviderReferences(nil)
		C.SetHomeDir(oldHome)
		geodata.SetGeodataMode(oldMode)
		geodata.SetLoader(oldLoader)
		geodata.SetSiteMatcher(oldMatcher)
		geodata.SetGeoIpUrl(oldGeoIPURL)
		geodata.SetGeoSiteUrl(oldGeoSiteURL)
		geodata.SetMmdbUrl(oldMMDBURL)
		geodata.SetASNUrl(oldASNURL)
	})

	rawCfg, err := config.UnmarshalRawConfig([]byte("geodata-mode: true\ngeodata-loader: " + parseIsolationLoaderName + "\nrules:\n  - GEOIP,cn,DIRECT\n"))
	if err != nil {
		t.Fatal(err)
	}

	type parseResult struct {
		cfg *config.Config
		err error
	}
	done := make(chan parseResult, 1)
	go func() {
		cfg, err := config.ParseRawConfig(rawCfg)
		done <- parseResult{cfg, err}
	}()

	select {
	case <-loader.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("candidate parse did not use the candidate geodata loader")
	}

	if geodata.GeodataMode() {
		close(loader.release)
		t.Fatal("candidate geodata-mode leaked to the live global during parse (committed: false)")
	}
	if got := geodata.LoaderName(); got != "memconservative" {
		close(loader.release)
		t.Fatalf("candidate geodata-loader leaked to the live global during parse: got %q, committed %q", got, "memconservative")
	}
	close(loader.release)

	res := <-done
	if res.err != nil {
		t.Fatalf("ParseRawConfig: %v", res.err)
	}
	if res.cfg == nil || len(res.cfg.Rules) != 1 {
		t.Fatalf("expected one parsed GEOIP rule, got %#v", res.cfg)
	}
	if geodata.GeodataMode() || geodata.LoaderName() != "memconservative" {
		t.Fatal("live geodata settings changed after parsing a candidate config")
	}
}
