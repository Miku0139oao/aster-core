package geodata

import (
	"testing"

	"github.com/Miku0139oao/aster-core/component/geodata/router"
)

func setupFakeGeoData(t *testing.T) *fakeGeoLoader {
	t.Helper()
	domains := syntheticCNDomains()
	cidrs := []*router.CIDR{{Ip: []byte{1, 2, 3, 0}, Prefix: 24}}
	f := &fakeGeoLoader{
		lists: map[string][]*router.Domain{"kept": domains, "removed": domains, "other": domains},
		cidrs: map[string][]*router.CIDR{"kept": cidrs, "removed": cidrs, "other": cidrs},
	}
	setupFakeGeoSite(t, f)
	ClearGeoIPCache()
	t.Cleanup(ClearGeoIPCache)
	return f
}

func TestRetainGeoMatchers(t *testing.T) {
	kinds := []struct {
		name  string
		load  func(name string) error
		loads func(f *fakeGeoLoader, name string) int
	}{
		{
			name: "geosite",
			load: func(name string) error {
				_, err := LoadGeoSiteMatcher(name)
				return err
			},
			loads: (*fakeGeoLoader).ncalls,
		},
		{
			name: "geoip",
			load: func(name string) error {
				_, err := LoadGeoIPMatcher(name)
				return err
			},
			loads: (*fakeGeoLoader).nIPCalls,
		},
	}
	for _, kind := range kinds {
		t.Run(kind.name, func(t *testing.T) {
			f := setupFakeGeoData(t)
			load := func(names ...string) {
				t.Helper()
				for _, name := range names {
					if err := kind.load(name); err != nil {
						t.Fatal(err)
					}
				}
			}
			assertLoads := func(name string, want int) {
				t.Helper()
				if got := kind.loads(f, name); got != want {
					t.Fatalf("%q was loaded from the file %d times, want %d", name, got, want)
				}
			}

			first := BeginMatcherGeneration()
			load("kept", "removed")
			RetainGeoMatchers(first)
			load("kept", "removed")
			assertLoads("kept", 1)
			assertLoads("removed", 1)

			// This configuration fails to parse, so nothing is released: the
			// first one is still running.
			BeginMatcherGeneration()
			load("other")
			load("kept", "removed")
			assertLoads("kept", 1)
			assertLoads("removed", 1)

			// A cached matcher counts as used, too.
			second := BeginMatcherGeneration()
			if second <= first {
				t.Fatalf("generation %d does not follow %d", second, first)
			}
			load("!kept")
			RetainGeoMatchers(second)
			load("kept")
			assertLoads("kept", 1)
			load("removed", "other")
			assertLoads("removed", 2)
			assertLoads("other", 2)
		})
	}
}

// A provider update can load a list while a configuration is being applied.
func TestRetainGeoMatchersKeepsLoadInFlight(t *testing.T) {
	hold := make(chan struct{})
	entered := make(chan struct{})
	f := &fakeGeoLoader{
		lists:        map[string][]*router.Domain{"cn": syntheticCNDomains()},
		holdFirst:    hold,
		enteredFirst: entered,
	}
	setupFakeGeoSite(t, f)

	type result struct {
		matcher router.DomainMatcher
		err     error
	}
	loaded := make(chan result, 1)
	go func() {
		m, err := LoadGeoSiteMatcher("cn")
		loaded <- result{m, err}
	}()
	<-entered
	RetainGeoMatchers(BeginMatcherGeneration())
	close(hold)

	first := <-loaded
	if first.err != nil {
		t.Fatal(first.err)
	}
	again, err := LoadGeoSiteMatcher("cn")
	if err != nil {
		t.Fatal(err)
	}
	if again != first.matcher {
		t.Fatal("the matcher that was being loaded did not reach the cache")
	}
	if f.ncalls("cn") != 1 {
		t.Fatalf("decoded %d times, want 1", f.ncalls("cn"))
	}
}
