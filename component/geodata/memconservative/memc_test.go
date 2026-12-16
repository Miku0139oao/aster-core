package memconservative

import (
	"os"
	"path/filepath"
	"runtime/debug"
	"testing"

	"github.com/Miku0139oao/aster-core/component/geodata/router"
	C "github.com/Miku0139oao/aster-core/constant"

	"google.golang.org/protobuf/proto"
)

// TestLoaderDoesNotForceGCPerListLoad pins P2-6: loading GeoIP/GeoSite lists
// (including cache hits) must not trigger runtime.GC(); batch boundaries in
// the executor/updater perform GC once after all lists are loaded.
func TestLoaderDoesNotForceGCPerListLoad(t *testing.T) {
	oldHome := C.Path.HomeDir()
	home := t.TempDir()
	C.SetHomeDir(home)
	t.Cleanup(func() { C.SetHomeDir(oldHome) })

	geoipBytes, err := proto.Marshal(testGeoIPList())
	if err != nil {
		t.Fatalf("marshal GeoIPList: %v", err)
	}
	if err := os.WriteFile(filepath.Join(home, C.GeoipName), geoipBytes, 0o644); err != nil {
		t.Fatalf("write GeoIP.dat: %v", err)
	}
	siteList := &router.GeoSiteList{Entry: []*router.GeoSite{{
		CountryCode: "GOOGLE",
		Domain: []*router.Domain{
			{Type: router.Domain_Domain, Value: "google.com"},
		},
	}}}
	siteBytes, err := proto.Marshal(siteList)
	if err != nil {
		t.Fatalf("marshal GeoSiteList: %v", err)
	}
	if err := os.WriteFile(filepath.Join(home, C.GeositeName), siteBytes, 0o644); err != nil {
		t.Fatalf("write GeoSite.dat: %v", err)
	}

	// Disable automatic GC so the only GCs during the measurement would be an
	// explicit runtime.GC() inside the loader.
	previousGCPercent := debug.SetGCPercent(-1)
	defer debug.SetGCPercent(previousGCPercent)

	loader := newMemConservativeLoader()
	if _, err := loader.LoadIPByPath(C.GeoipName, "CN"); err != nil {
		t.Fatalf("warm LoadIPByPath: %v", err)
	}
	if _, err := loader.LoadSiteByPath(C.GeositeName, "GOOGLE"); err != nil {
		t.Fatalf("warm LoadSiteByPath: %v", err)
	}

	var before, after debug.GCStats
	debug.ReadGCStats(&before)
	for i := 0; i < 20; i++ {
		if _, err := loader.LoadIPByPath(C.GeoipName, "CN"); err != nil {
			t.Fatalf("LoadIPByPath: %v", err)
		}
		if _, err := loader.LoadSiteByPath(C.GeositeName, "GOOGLE"); err != nil {
			t.Fatalf("LoadSiteByPath: %v", err)
		}
	}
	debug.ReadGCStats(&after)
	if after.NumGC != before.NumGC {
		t.Fatalf("geodata cache-hit loads triggered %d GCs, want 0", after.NumGC-before.NumGC)
	}
}
