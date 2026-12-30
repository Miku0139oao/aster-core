package updater

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Miku0139oao/aster-core/component/geodata"
	"github.com/Miku0139oao/aster-core/component/geodata/router"
	"github.com/Miku0139oao/aster-core/component/profile/cachefile"
	"github.com/Miku0139oao/aster-core/component/resource"
	C "github.com/Miku0139oao/aster-core/constant"

	"github.com/metacubex/bbolt"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
)

// geoFileTarget is one kind of database the updater handles.
type geoFileTarget struct {
	name   string
	file   string
	setURL func(string)
	update func() error
}

// geoDataTarget is a geoFileTarget whose content is a list of records.
type geoDataTarget struct {
	geoFileTarget
	content    func(t *testing.T, codes ...string) []byte
	generation func() uint64
}

var geoDataTargets = []geoDataTarget{
	{
		geoFileTarget: geoFileTarget{name: "geosite", file: "GeoSite.dat", setURL: geodata.SetGeoSiteUrl, update: UpdateGeoSite},
		content:       geoSiteContent,
		generation:    geodata.GeoSiteGeneration,
	},
	{
		geoFileTarget: geoFileTarget{name: "geoip", file: "GeoIP.dat", setURL: geodata.SetGeoIpUrl, update: UpdateGeoIp},
		content:       geoIPContent,
		generation:    geodata.GeoIPGeneration,
	},
}

// geoFileTargets returns every kind of database the updater handles.
func geoFileTargets() []geoFileTarget {
	targets := []geoFileTarget{
		{name: "mmdb", file: "geoip.metadb", setURL: geodata.SetMmdbUrl, update: UpdateMMDB},
		{name: "asn", file: "ASN.mmdb", setURL: geodata.SetASNUrl, update: UpdateASN},
	}
	for _, target := range geoDataTargets {
		targets = append(targets, target.geoFileTarget)
	}
	return targets
}

func geoSiteContent(t *testing.T, codes ...string) []byte {
	t.Helper()
	list := &router.GeoSiteList{}
	for _, code := range codes {
		list.Entry = append(list.Entry, &router.GeoSite{
			CountryCode: code,
			Domain: []*router.Domain{
				{Type: router.Domain_Domain, Value: strings.ToLower(code) + ".example.com"},
			},
		})
	}
	data, err := proto.Marshal(list)
	require.NoError(t, err)
	return data
}

func geoIPContent(t *testing.T, codes ...string) []byte {
	t.Helper()
	list := &router.GeoIPList{}
	for i, code := range codes {
		list.Entry = append(list.Entry, &router.GeoIP{
			CountryCode: code,
			Cidr:        []*router.CIDR{{Ip: []byte{10, byte(i), 0, 0}, Prefix: 16}},
		})
	}
	data, err := proto.Marshal(list)
	require.NoError(t, err)
	return data
}

// setupGeoHome makes an empty directory the home directory and restores every
// global the updates read or change.
func setupGeoHome(t *testing.T) string {
	t.Helper()
	home := t.TempDir()
	oldHome := C.Path.HomeDir()
	oldGeoIPURL, oldGeoSiteURL := geodata.GeoIpUrl(), geodata.GeoSiteUrl()
	oldMMDBURL, oldASNURL := geodata.MmdbUrl(), geodata.ASNUrl()
	oldGeoIPName, oldGeoSiteName, oldASNName := C.GeoipName, C.GeositeName, C.ASNName
	C.SetHomeDir(home)
	t.Cleanup(func() {
		C.SetHomeDir(oldHome)
		geodata.SetGeoIpUrl(oldGeoIPURL)
		geodata.SetGeoSiteUrl(oldGeoSiteURL)
		geodata.SetMmdbUrl(oldMMDBURL)
		geodata.SetASNUrl(oldASNURL)
		C.GeoipName, C.GeositeName, C.ASNName = oldGeoIPName, oldGeoSiteName, oldASNName
	})
	return home
}

// serveGeoFile answers every request with the given status and body.
func serveGeoFile(t *testing.T, status int, body []byte) string {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(status)
		_, _ = w.Write(body)
	}))
	t.Cleanup(server.Close)
	return server.URL + "/database"
}

// writeOldGeoFile writes a file that was last updated two days ago.
func writeOldGeoFile(t *testing.T, path string, content []byte) time.Time {
	t.Helper()
	require.NoError(t, os.WriteFile(path, content, 0o644))
	old := time.Now().Add(-48 * time.Hour).Truncate(time.Second)
	require.NoError(t, os.Chtimes(path, old, old))
	return old
}

func requireGeoFileTime(t *testing.T, path string, want time.Time) {
	t.Helper()
	info, err := os.Stat(path)
	require.NoError(t, err)
	require.WithinDuration(t, want, info.ModTime(), time.Minute)
}

func requireGeoFileContent(t *testing.T, path string, want []byte) {
	t.Helper()
	got, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, want, got)
}

func requireGeoDirEntries(t *testing.T, dir string, want ...string) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	names := make([]string, 0, len(entries))
	for _, entry := range entries {
		names = append(names, entry.Name())
	}
	require.ElementsMatch(t, want, names)
}

func TestGeoUpdateInstallsNewContent(t *testing.T) {
	for _, target := range geoDataTargets {
		t.Run(target.name, func(t *testing.T) {
			home := setupGeoHome(t)
			path := filepath.Join(home, target.file)
			writeOldGeoFile(t, path, target.content(t, "CN"))
			content := target.content(t, "PRIVATE", "CN", "US")
			target.setURL(serveGeoFile(t, http.StatusOK, content))
			generation := target.generation()

			require.NoError(t, target.update())
			requireGeoFileContent(t, path, content)
			requireGeoFileTime(t, path, time.Now())
			requireGeoDirEntries(t, home, target.file)
			require.NotEqual(t, generation, target.generation(), "cached matchers were kept")
			if runtime.GOOS != "windows" {
				info, err := os.Stat(path)
				require.NoError(t, err)
				require.Equal(t, os.FileMode(0o644), info.Mode().Perm())
			}
		})
	}
}

// Databases hold nothing private and other programs may read them, so a file
// that did not exist before is not limited to the user running the core.
func TestGeoUpdateCreatesReadableFile(t *testing.T) {
	for _, target := range geoDataTargets {
		t.Run(target.name, func(t *testing.T) {
			home := setupGeoHome(t)
			path := filepath.Join(home, target.file)
			content := target.content(t, "CN")
			target.setURL(serveGeoFile(t, http.StatusOK, content))

			require.NoError(t, target.update())
			requireGeoFileContent(t, path, content)
			requireGeoDirEntries(t, home, target.file)
			if runtime.GOOS != "windows" {
				info, err := os.Stat(path)
				require.NoError(t, err)
				require.Equal(t, os.FileMode(0o644), info.Mode().Perm())
			}
		})
	}
}

// GeoIP.dat alone is larger than the default limit for other resources in low
// memory builds, so that limit must not apply to databases.
func TestGeoUpdateIgnoresDefaultSizeLimit(t *testing.T) {
	oldLimit := resource.DefaultSizeLimit
	resource.DefaultSizeLimit = 1
	t.Cleanup(func() { resource.DefaultSizeLimit = oldLimit })

	for _, target := range geoFileTargets() {
		t.Run(target.name, func(t *testing.T) {
			home := setupGeoHome(t)
			path := filepath.Join(home, target.file)
			content := []byte("content above the default limit")
			writeOldGeoFile(t, path, content)
			target.setURL(serveGeoFile(t, http.StatusOK, content))

			require.NoError(t, target.update())
			requireGeoFileContent(t, path, content)
			requireGeoFileTime(t, path, time.Now())
		})
	}
}

func TestGeoUpdateKeepsOldFileOnFailure(t *testing.T) {
	for _, target := range geoDataTargets {
		complete := target.content(t, "CN", "US")
		responses := []struct {
			name   string
			status int
			body   []byte
		}{
			{"server error", http.StatusServiceUnavailable, complete},
			{"not found", http.StatusNotFound, []byte("not found")},
			{"error page", http.StatusOK, []byte("<html><body>error page</body></html>")},
			{"empty", http.StatusOK, nil},
			// CN itself is complete, only the last record is not.
			{"incomplete", http.StatusOK, complete[:len(complete)-1]},
			{"without CN", http.StatusOK, target.content(t, "US")},
		}
		for _, response := range responses {
			t.Run(target.name+"/"+response.name, func(t *testing.T) {
				home := setupGeoHome(t)
				path := filepath.Join(home, target.file)
				content := target.content(t, "CN")
				updatedAt := writeOldGeoFile(t, path, content)
				target.setURL(serveGeoFile(t, response.status, response.body))
				generation := target.generation()

				require.Error(t, target.update())
				requireGeoFileContent(t, path, content)
				requireGeoFileTime(t, path, updatedAt)
				requireGeoDirEntries(t, home, target.file)
				require.Equal(t, generation, target.generation(), "cached matchers were dropped")
			})
		}
	}
}

func TestGeoUpdateSameContentTouchesFile(t *testing.T) {
	for _, target := range geoFileTargets() {
		t.Run(target.name, func(t *testing.T) {
			home := setupGeoHome(t)
			path := filepath.Join(home, target.file)
			content := []byte("content that was verified before")
			writeOldGeoFile(t, path, content)
			target.setURL(serveGeoFile(t, http.StatusOK, content))
			siteGeneration, ipGeneration := geodata.GeoSiteGeneration(), geodata.GeoIPGeneration()

			require.NoError(t, target.update())
			requireGeoFileContent(t, path, content)
			requireGeoFileTime(t, path, time.Now())
			requireGeoDirEntries(t, home, target.file)
			require.Equal(t, siteGeneration, geodata.GeoSiteGeneration())
			require.Equal(t, ipGeneration, geodata.GeoIPGeneration())
		})
	}
}

func TestGeoUpdateKeepsSymlink(t *testing.T) {
	for _, target := range geoDataTargets {
		t.Run(target.name, func(t *testing.T) {
			home := setupGeoHome(t)
			shared := t.TempDir()
			sharedPath := filepath.Join(shared, "shared.dat")
			writeOldGeoFile(t, sharedPath, target.content(t, "CN"))
			link := filepath.Join(home, target.file)
			if err := os.Symlink(sharedPath, link); err != nil {
				t.Skipf("symbolic links are not available: %v", err)
			}
			content := target.content(t, "CN", "US")
			target.setURL(serveGeoFile(t, http.StatusOK, content))

			require.NoError(t, target.update())
			info, err := os.Lstat(link)
			require.NoError(t, err)
			require.NotZero(t, info.Mode()&os.ModeSymlink, "the link was replaced")
			requireGeoFileContent(t, sharedPath, content)
			requireGeoDirEntries(t, home, target.file)
			requireGeoDirEntries(t, shared, "shared.dat")
		})
	}
}

// setupETagCache enables ETags and gives the cache its own database.
func setupETagCache(t *testing.T) {
	t.Helper()
	cache := cachefile.Cache()
	if cache.DB != nil {
		// Opened in the current home directory, which can't be removed while
		// the file is in use.
		require.NoError(t, cache.DB.Close())
	}
	db, err := bbolt.Open(filepath.Join(t.TempDir(), "etag.db"), 0o600, nil)
	require.NoError(t, err)
	cache.DB = db
	oldETag := resource.ETag()
	resource.SetETag(true)
	t.Cleanup(func() {
		resource.SetETag(oldETag)
		cache.DB = nil // the cache ignores all calls without a database
		_ = db.Close()
	})
}

func TestGeoUpdateUsesETag(t *testing.T) {
	for _, target := range geoDataTargets {
		t.Run(target.name, func(t *testing.T) {
			home := setupGeoHome(t)
			setupETagCache(t)
			// The cache may have created its default file in home.
			require.NoError(t, os.RemoveAll(C.Path.Cache()))

			const etag = `"v1"`
			content := target.content(t, "CN")
			var full, notModified atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("ETag", etag)
				if r.Header.Get("If-None-Match") == etag {
					notModified.Add(1)
					w.WriteHeader(http.StatusNotModified)
					return
				}
				full.Add(1)
				_, _ = w.Write(content)
			}))
			defer server.Close()
			target.setURL(server.URL + "/database")
			path := filepath.Join(home, target.file)

			require.NoError(t, target.update())
			requireGeoFileContent(t, path, content)
			require.EqualValues(t, 1, full.Load())

			old := time.Now().Add(-48 * time.Hour)
			require.NoError(t, os.Chtimes(path, old, old))
			require.NoError(t, target.update())
			require.EqualValues(t, 1, full.Load())
			require.EqualValues(t, 1, notModified.Load())
			requireGeoFileContent(t, path, content)
			requireGeoFileTime(t, path, time.Now())

			// The saved ETag belongs to other content than the file now has.
			writeOldGeoFile(t, path, target.content(t, "CN", "US"))
			require.NoError(t, target.update())
			require.EqualValues(t, 2, full.Load())
			require.EqualValues(t, 1, notModified.Load())
			requireGeoFileContent(t, path, content)
			requireGeoDirEntries(t, home, target.file)
		})
	}
}

// Images ship GeoIP.dat and the MMDB together, but only one of them is updated.
func TestGeoDatabasesFollowMode(t *testing.T) {
	home := setupGeoHome(t)
	for _, name := range []string{"GeoIP.dat", "geoip.metadb", "ASN.mmdb", "GeoSite.dat"} {
		require.NoError(t, os.WriteFile(filepath.Join(home, name), []byte(name), 0o644))
	}
	tests := []struct {
		name  string
		usage geoUsage
		files []string
	}{
		{"nothing", geoUsage{geodataMode: true}, nil},
		{"geodata mode", geoUsage{geoIP: true, geodataMode: true}, []string{"GeoIP.dat"}},
		{"mmdb mode", geoUsage{geoIP: true}, []string{"geoip.metadb"}},
		{"without GeoIP", geoUsage{asn: true, geoSite: true}, []string{"ASN.mmdb", "GeoSite.dat"}},
		{"all", geoUsage{geoIP: true, asn: true, geoSite: true}, []string{"geoip.metadb", "ASN.mmdb", "GeoSite.dat"}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			// Looking for the files must not change the names, other goroutines
			// read them.
			C.GeoipName, C.ASNName, C.GeositeName = "geoip", "asn", "geosite"
			var files []string
			for _, database := range test.usage.databases() {
				require.NotNil(t, database.update)
				files = append(files, filepath.Base(database.path))
			}
			require.Equal(t, test.files, files)
			require.Equal(t, []string{"geoip", "asn", "geosite"}, []string{C.GeoipName, C.ASNName, C.GeositeName})
		})
	}
}

func TestGetUpdateTimeReturnsOldest(t *testing.T) {
	dir := t.TempDir()
	now := time.Now().Truncate(time.Second)
	var databases []geoDatabase
	for name, age := range map[string]time.Duration{"a": time.Hour, "b": 5 * time.Hour, "c": 2 * time.Hour} {
		path := filepath.Join(dir, name)
		require.NoError(t, os.WriteFile(path, nil, 0o644))
		require.NoError(t, os.Chtimes(path, now, now.Add(-age)))
		databases = append(databases, geoDatabase{path: path})
	}
	require.WithinDuration(t, now.Add(-5*time.Hour), getUpdateTime(databases), 2*time.Second)

	databases = append(databases, geoDatabase{path: filepath.Join(dir, "missing")})
	require.True(t, getUpdateTime(databases).IsZero())
}

func TestRunGeoUpdates(t *testing.T) {
	failure := errors.New("first failure")
	for _, lowMemory := range []bool{false, true} {
		var mu sync.Mutex
		var running, peak, finished int
		update := func(err error) func() error {
			return func() error {
				mu.Lock()
				running++
				peak = max(peak, running)
				mu.Unlock()
				runtime.Gosched()
				mu.Lock()
				running--
				finished++
				mu.Unlock()
				return err
			}
		}
		err := runGeoUpdates(lowMemory, []func() error{update(nil), update(failure), update(nil), update(nil)})
		require.ErrorIs(t, err, failure)
		require.Equal(t, 4, finished, "a failure stopped the other updates")
		if lowMemory {
			require.Equal(t, 1, peak, "updates ran at the same time")
		}
	}
	require.NoError(t, runGeoUpdates(true, nil))
}
