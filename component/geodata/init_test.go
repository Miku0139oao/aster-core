package geodata

import (
	"bytes"
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"

	"github.com/Miku0139oao/aster-core/component/geodata/router"
	C "github.com/Miku0139oao/aster-core/constant"

	"google.golang.org/protobuf/encoding/protowire"
)

const optInitLoaderName = "init-verify-test"

var optValidGeoDataBody = []byte("VALID-GEODATA\n")

// optEmptyMMDBBase64 is a minimal valid MaxMind DB (one empty node, no records)
// generated offline; it is only used to exercise verification.
const optEmptyMMDBBase64 = "AAABAAABAAAAAAAAAAAAAAAAAAAAAKvN701heE1pbmQuY29t6VtiaW5hcnlfZm9ybWF0X21ham9yX3ZlcnNpb26hAltiaW5hcnlfZm9ybWF0X21pbm9yX3ZlcnNpb26gS2J1aWxkX2Vwb2NoBAJlU/EATWRhdGFiYXNlX3R5cGVKc2luZy1nZW9pcEtkZXNjcmlwdGlvbuFCZW5XYXN0ZXItY29yZSB0ZXN0IGZpeHR1cmVKaXBfdmVyc2lvbqEESWxhbmd1YWdlcwEEQmVuSm5vZGVfY291bnTBAUtyZWNvcmRfc2l6ZaEY"

func optEmptyMMDBBody() []byte {
	b, err := base64.StdEncoding.DecodeString(optEmptyMMDBBase64)
	if err != nil {
		panic(err)
	}
	return b
}

// optVerifyLoader accepts geodata files that start with optValidGeoDataBody and
// rejects anything else, emulating a real loader's verification.
type optVerifyLoader struct{}

func optReadInitAsset(filename string) ([]byte, error) {
	data, err := os.ReadFile(C.Path.GetAssetLocation(filename))
	if err != nil {
		return nil, err
	}
	if !bytes.HasPrefix(data, optValidGeoDataBody) {
		return nil, errors.New("invalid geodata file")
	}
	return data, nil
}

func (optVerifyLoader) LoadSiteByPath(filename, list string) ([]*router.Domain, error) {
	if !strings.EqualFold(list, "CN") {
		return nil, fmt.Errorf("list %s not found", list)
	}
	if _, err := optReadInitAsset(filename); err != nil {
		return nil, err
	}
	return []*router.Domain{}, nil
}

func (optVerifyLoader) LoadSiteByBytes([]byte, string) ([]*router.Domain, error) {
	return nil, errors.New("unsupported")
}

func (optVerifyLoader) LoadIPByPath(filename, country string) ([]*router.CIDR, error) {
	if !strings.EqualFold(country, "CN") {
		return nil, fmt.Errorf("country %s not found", country)
	}
	if _, err := optReadInitAsset(filename); err != nil {
		return nil, err
	}
	return []*router.CIDR{}, nil
}

func (optVerifyLoader) LoadIPByBytes([]byte, string) ([]*router.CIDR, error) {
	return nil, errors.New("unsupported")
}

func optSetInitFlags(geoSite bool, geoIP int, asn bool) {
	initGeoSiteMutex.Lock()
	initGeoSite = geoSite
	initGeoSiteMutex.Unlock()
	initGeoIPMutex.Lock()
	initGeoIP = geoIP
	initGeoIPMutex.Unlock()
	initASNMutex.Lock()
	initASN = asn
	initASNMutex.Unlock()
}

func setupOptInitTest(t *testing.T) {
	t.Helper()
	oldHome := C.Path.HomeDir()
	oldMode := GeodataMode()
	oldLoader := LoaderName()
	oldGeoIPUrl, oldGeoSiteUrl, oldMmdbUrl, oldASNUrl := GeoIpUrl(), GeoSiteUrl(), MmdbUrl(), ASNUrl()
	oldGeoipName, oldGeositeName, oldASNName := C.GeoipName, C.GeositeName, C.ASNName
	oldGeoIPAsset, oldGeoSiteAsset := geoIPAssetName.Load(), geoSiteAssetName.Load()

	RegisterGeoDataLoaderImplementationCreator(optInitLoaderName, func() LoaderImplementation {
		return optVerifyLoader{}
	})
	SetLoader(optInitLoaderName)
	ClearGeoSiteCache()
	ClearGeoIPCache()
	optSetInitFlags(false, 0, false)
	C.SetHomeDir(t.TempDir())

	t.Cleanup(func() {
		optSetInitFlags(false, 0, false)
		ClearGeoSiteCache()
		ClearGeoIPCache()
		SetLoader(oldLoader)
		SetGeodataMode(oldMode)
		C.SetHomeDir(oldHome)
		SetGeoIpUrl(oldGeoIPUrl)
		SetGeoSiteUrl(oldGeoSiteUrl)
		SetMmdbUrl(oldMmdbUrl)
		SetASNUrl(oldASNUrl)
		C.GeoipName, C.GeositeName, C.ASNName = oldGeoipName, oldGeositeName, oldASNName
		geoIPAssetName.Store(oldGeoIPAsset)
		geoSiteAssetName.Store(oldGeoSiteAsset)
	})
}

type optInitResponse struct {
	status int
	body   []byte
}

type optInitServer struct {
	*httptest.Server
	mu        sync.Mutex
	responses []optInitResponse
	requests  int
}

func newOptInitServer(t *testing.T, responses ...optInitResponse) *optInitServer {
	t.Helper()
	s := &optInitServer{responses: responses}
	s.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		resp := s.responses[len(s.responses)-1]
		if s.requests < len(s.responses) {
			resp = s.responses[s.requests]
		}
		s.requests++
		s.mu.Unlock()
		w.WriteHeader(resp.status)
		_, _ = w.Write(resp.body)
	}))
	t.Cleanup(s.Close)
	return s
}

func (s *optInitServer) requestCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.requests
}

type optInitTarget struct {
	name        string
	geodataMode bool
	setURL      func(string)
	init        func() error
	path        func() string
	validBody   func() []byte
	flagSet     func() bool
}

func optInitTargets() []optInitTarget {
	dataBody := func() []byte { return optValidGeoDataBody }
	return []optInitTarget{
		{
			name:        "geosite",
			geodataMode: true,
			setURL:      SetGeoSiteUrl,
			init:        InitGeoSite,
			path:        C.Path.GeoSite,
			validBody:   dataBody,
			flagSet:     func() bool { return initGeoSite },
		},
		{
			name:        "geoip-dat",
			geodataMode: true,
			setURL:      SetGeoIpUrl,
			init:        InitGeoIP,
			path:        func() string { return C.Path.GeoIP() },
			validBody:   dataBody,
			flagSet:     func() bool { return initGeoIP == 1 },
		},
		{
			name:        "geoip-mmdb",
			geodataMode: false,
			setURL:      SetMmdbUrl,
			init:        InitGeoIP,
			path:        func() string { return C.Path.MMDB() },
			validBody:   optEmptyMMDBBody,
			flagSet:     func() bool { return initGeoIP == 2 },
		},
		{
			name:        "asn",
			geodataMode: true,
			setURL:      SetASNUrl,
			init:        InitASN,
			path:        func() string { return C.Path.ASN() },
			validBody:   optEmptyMMDBBody,
			flagSet:     func() bool { return initASN },
		},
	}
}

func setupOptInitTarget(t *testing.T, target optInitTarget) {
	t.Helper()
	setupOptInitTest(t)
	SetGeodataMode(target.geodataMode)
}

func TestInitUnknownLoaderKeepsExistingDatabase(t *testing.T) {
	for _, target := range optInitTargets() {
		if target.name != "geosite" && target.name != "geoip-dat" {
			continue // only the loader-backed geodata targets validate the loader name
		}
		t.Run(target.name, func(t *testing.T) {
			setupOptInitTarget(t, target)
			path := target.path()
			valid := target.validBody()
			if err := os.WriteFile(path, valid, 0o644); err != nil {
				t.Fatal(err)
			}
			srv := newOptInitServer(t, optInitResponse{status: http.StatusOK, body: valid})
			target.setURL(srv.URL + "/db")
			SetLoader("no-such-geodata-loader")

			if err := target.init(); err == nil {
				t.Fatal("Init succeeded with an unknown geodata loader")
			}
			got, err := os.ReadFile(path)
			if err != nil {
				t.Fatalf("unknown loader removed existing file: %v", err)
			}
			if !bytes.Equal(got, valid) {
				t.Fatalf("unknown loader changed existing file: %q", got)
			}
			if srv.requestCount() != 0 {
				t.Fatalf("unknown loader triggered %d downloads, want 0", srv.requestCount())
			}
		})
	}
}

func TestInitUsesResolvedAssetNameAfterDownload(t *testing.T) {
	t.Run("geosite", func(t *testing.T) {
		target := optInitTargets()[0]
		setupOptInitTarget(t, target)
		// Simulate a stale name left by another database selection.
		C.GeositeName = "stale-geosite.dat"
		srv := newOptInitServer(t, optInitResponse{status: http.StatusOK, body: target.validBody()})
		target.setURL(srv.URL + "/db")
		if err := target.init(); err != nil {
			t.Fatalf("InitGeoSite: %v", err)
		}
		if _, err := LoadGeoSiteMatcher("CN"); err != nil {
			t.Fatalf("LoadGeoSiteMatcher after download: %v", err)
		}
	})
	t.Run("geoip-dat", func(t *testing.T) {
		target := optInitTargets()[1]
		setupOptInitTarget(t, target)
		// Path.MMDB leaves C.GeoipName pointing at the MMDB basename.
		C.GeoipName = "geoip.metadb"
		srv := newOptInitServer(t, optInitResponse{status: http.StatusOK, body: target.validBody()})
		target.setURL(srv.URL + "/db")
		if err := target.init(); err != nil {
			t.Fatalf("InitGeoIP: %v", err)
		}
		if _, err := LoadGeoIPMatcher("CN"); err != nil {
			t.Fatalf("LoadGeoIPMatcher after download: %v", err)
		}
	})
}

func TestInitRejectsNon2xxAndInvalidDownloads(t *testing.T) {
	errBody := []byte("<html><body>error page</body></html>")
	cases := []struct {
		name   string
		status int
		body   func(t *testing.T, target optInitTarget) []byte
	}{
		{
			name:   "503 html body",
			status: http.StatusServiceUnavailable,
			body:   func(*testing.T, optInitTarget) []byte { return errBody },
		},
		{
			name:   "503 valid body still rejected",
			status: http.StatusServiceUnavailable,
			body:   func(t *testing.T, target optInitTarget) []byte { return target.validBody() },
		},
		{
			name:   "200 invalid body",
			status: http.StatusOK,
			body:   func(*testing.T, optInitTarget) []byte { return errBody },
		},
	}
	for _, target := range optInitTargets() {
		for _, c := range cases {
			t.Run(target.name+"/"+c.name, func(t *testing.T) {
				setupOptInitTarget(t, target)
				body := c.body(t, target)
				if body == nil {
					t.Fatal("nil fixture body")
				}
				path := target.path()
				srv := newOptInitServer(t, optInitResponse{status: c.status, body: body})
				target.setURL(srv.URL + "/db")

				if err := target.init(); err == nil {
					t.Fatalf("Init returned nil for %s response", http.StatusText(c.status))
				}
				if _, err := os.Stat(path); !os.IsNotExist(err) {
					t.Fatalf("download left a file at %s (err=%v)", path, err)
				}
				if target.flagSet() {
					t.Fatal("init flag was set after a failed download")
				}
				if srv.requestCount() != 1 {
					t.Fatalf("request count = %d, want 1", srv.requestCount())
				}
			})
		}
	}
}

func TestInitVerifiesRetriedDownload(t *testing.T) {
	for _, target := range optInitTargets() {
		t.Run(target.name, func(t *testing.T) {
			setupOptInitTarget(t, target)
			valid := target.validBody()
			if valid == nil {
				t.Fatal("nil fixture body")
			}
			path := target.path()
			if path == "" {
				t.Fatal("empty geodata path")
			}
			// Pre-create a corrupt file so Init retries the download. The first
			// download returns an error page; the second returns a valid fixture
			// that must be verified before success. A failed download must keep
			// the existing file in place.
			if err := os.WriteFile(path, []byte("corrupt old file"), 0o644); err != nil {
				t.Fatal(err)
			}
			srv := newOptInitServer(t,
				optInitResponse{status: http.StatusOK, body: []byte("<html>error page</html>")},
				optInitResponse{status: http.StatusOK, body: valid},
			)
			target.setURL(srv.URL + "/db")

			if err := target.init(); err == nil {
				t.Fatal("Init accepted an invalid retried download")
			}
			got, err := os.ReadFile(path)
			if err != nil {
				t.Fatalf("failed download removed existing file at %s: %v", path, err)
			}
			if string(got) != "corrupt old file" {
				t.Fatalf("existing file changed after failed download: %q", got)
			}
			if target.flagSet() {
				t.Fatal("init flag was set after invalid retried download")
			}

			if err := target.init(); err != nil {
				t.Fatalf("Init retry with valid fixture: %v", err)
			}
			got, err = os.ReadFile(path)
			if err != nil {
				t.Fatalf("read installed file: %v", err)
			}
			if !bytes.Equal(got, valid) {
				t.Fatal("installed file does not match the verified download")
			}
			if !target.flagSet() {
				t.Fatal("init flag is not set after verified download")
			}
			if srv.requestCount() != 2 {
				t.Fatalf("request count = %d, want 2", srv.requestCount())
			}
			// A subsequent call is a no-op once initialized.
			if err := target.init(); err != nil {
				t.Fatalf("repeated Init: %v", err)
			}
			if srv.requestCount() != 2 {
				t.Fatalf("repeated Init issued a request: count = %d", srv.requestCount())
			}
		})
	}
}

func setDownloadSizeLimit(t *testing.T, limit int64) {
	t.Helper()
	old := downloadSizeLimit
	downloadSizeLimit = limit
	t.Cleanup(func() { downloadSizeLimit = old })
}

func requireGeoHomeEntries(t *testing.T, want ...string) {
	t.Helper()
	entries, err := os.ReadDir(C.Path.HomeDir())
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, entry := range entries {
		names = append(names, entry.Name())
	}
	if strings.Join(names, " ") != strings.Join(want, " ") {
		t.Fatalf("home directory contains %q, want %q", names, want)
	}
}

func TestInitDownloadSizeLimit(t *testing.T) {
	for _, target := range optInitTargets() {
		t.Run(target.name, func(t *testing.T) {
			setupOptInitTarget(t, target)
			valid := target.validBody()
			path := target.path()
			srv := newOptInitServer(t, optInitResponse{status: http.StatusOK, body: valid})
			target.setURL(srv.URL + "/db")

			setDownloadSizeLimit(t, int64(len(valid))-1)
			if err := target.init(); err == nil {
				t.Fatal("Init accepted a download above the size limit")
			}
			requireGeoHomeEntries(t)

			setDownloadSizeLimit(t, int64(len(valid)))
			if err := target.init(); err != nil {
				t.Fatalf("Init rejected a download at the size limit: %v", err)
			}
			requireGeoHomeEntries(t, filepath.Base(path))
		})
	}
}

func TestInitDownloadErrorHidesURL(t *testing.T) {
	srv := httptest.NewServer(http.NotFoundHandler())
	address := srv.Listener.Addr().String()
	srv.Close()

	for name, url := range map[string]string{
		"unreachable": "http://user:hidden-password@" + address + "/hidden-path?token=hidden-token",
		"malformed":   "http://[" + address + "/hidden-path?token=hidden-token",
	} {
		t.Run(name, func(t *testing.T) {
			setupOptInitTest(t)
			SetGeoSiteUrl(url)
			err := InitGeoSite()
			if err == nil {
				t.Fatal("InitGeoSite returned nil without a server")
			}
			if strings.Contains(err.Error(), "hidden") {
				t.Fatalf("error contains private parts of the URL: %v", err)
			}
		})
	}
}

func TestUpdateFileSizeLimit(t *testing.T) {
	setupOptInitTest(t)
	current := []byte("current content")
	path := C.Path.GeoSite()
	if err := os.WriteFile(path, current, 0o644); err != nil {
		t.Fatal(err)
	}
	srv := newOptInitServer(t, optInitResponse{status: http.StatusOK, body: []byte("larger than the current content")})
	SetGeoSiteUrl(srv.URL + "/db")
	setDownloadSizeLimit(t, 20)

	changed, err := UpdateGeoSiteFile()
	if changed || !errors.Is(err, ErrDownloadTooLarge) {
		t.Fatalf("UpdateGeoSiteFile = %v, %v, want %v", changed, err, ErrDownloadTooLarge)
	}
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, current) {
		t.Fatalf("file content = %q, want %q", got, current)
	}
	requireGeoHomeEntries(t, filepath.Base(path))
}

func TestVerifyRecordBoundaries(t *testing.T) {
	record := func(size int) []byte {
		return protowire.AppendBytes([]byte{recordTag}, bytes.Repeat([]byte{0xFF}, size))
	}
	tests := []struct {
		name    string
		content []byte
		valid   bool
	}{
		{"one record", record(5), true},
		{"empty record", record(0), true},
		{"several records", bytes.Join([][]byte{record(1), record(127), record(128), record(70000), record(3)}, nil), true},
		{"no data", nil, false},
		{"text", []byte("<html></html>"), false},
		{"last record is cut", record(300)[:200], false},
		{"length is cut", record(300)[:2], false},
		{"length is missing", append(record(5), recordTag), false},
		{"trailing bytes", append(record(5), 0), false},
		{"wrong field", append(record(5), 0x12, 0x00), false},
		{"length above the file size", append([]byte{recordTag}, protowire.AppendVarint(nil, 1<<63)...), false},
		{"length varint is too long", append([]byte{recordTag}, bytes.Repeat([]byte{0xFF}, 20)...), false},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "records.dat")
			if err := os.WriteFile(path, test.content, 0o644); err != nil {
				t.Fatal(err)
			}
			if err := verifyRecordBoundaries(path); (err == nil) != test.valid {
				t.Fatalf("verifyRecordBoundaries = %v, want valid = %v", err, test.valid)
			}
		})
	}
}

// A database that is mounted as a single file can't be renamed over.
func TestInstallFileRewritesMountedFile(t *testing.T) {
	tests := []struct {
		name      string
		renameErr error
		installed bool
	}{
		{"mount point", syscall.EBUSY, true},
		{"other file system", syscall.EXDEV, true},
		{"not permitted", os.ErrPermission, false},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			oldRename := renameFile
			t.Cleanup(func() { renameFile = oldRename })
			renameFile = func(source, target string) error {
				return &os.LinkError{Op: "rename", Old: source, New: target, Err: test.renameErr}
			}
			dir := t.TempDir()
			staged, path := filepath.Join(dir, "staged"), filepath.Join(dir, "current")
			if err := os.WriteFile(staged, []byte("new"), 0o644); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, []byte("old and longer"), 0o644); err != nil {
				t.Fatal(err)
			}

			err := installFile(staged, path)
			want := "new"
			if !test.installed {
				want = "old and longer"
			}
			if (err == nil) != test.installed {
				t.Fatalf("installFile = %v, want installed = %v", err, test.installed)
			}
			got, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if string(got) != want {
				t.Fatalf("file content = %q, want %q", got, want)
			}
		})
	}
}
