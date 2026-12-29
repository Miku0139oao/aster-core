package updater

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"errors"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	C "github.com/Miku0139oao/aster-core/constant"

	"github.com/stretchr/testify/require"
)

// uiTree maps slash separated file names to their content.
type uiTree map[string]string

var (
	oldUITree = uiTree{"index.html": "old index", "assets/app.js": "old app", "old-only.js": "old file"}
	newUITree = uiTree{"index.html": "new index", "assets/app.js": "new app", "new-only.js": "new file"}
)

// setupUITest uses a temporary home directory and returns it.
func setupUITest(t *testing.T) string {
	t.Helper()
	home := t.TempDir()
	previousHome := C.Path.HomeDir()
	previousDownloadLimit, previousExtractLimit, previousRename := uiDownloadLimit, uiExtractLimit, renameUIEntry
	C.SetHomeDir(home)
	t.Cleanup(func() {
		C.SetHomeDir(previousHome)
		uiDownloadLimit, uiExtractLimit, renameUIEntry = previousDownloadLimit, previousExtractLimit, previousRename
	})
	return home
}

func writeUITree(t *testing.T, dir string, tree uiTree) {
	t.Helper()
	require.NoError(t, os.MkdirAll(dir, 0o755))
	for name, content := range tree {
		path := filepath.Join(dir, filepath.FromSlash(name))
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
		require.NoError(t, os.WriteFile(path, []byte(content), 0o644))
	}
}

// requireUITree also fails for leftovers of the update, including empty ones.
func requireUITree(t *testing.T, dir string, want uiTree) {
	t.Helper()
	got := uiTree{}
	require.NoError(t, filepath.WalkDir(dir, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		require.False(t, strings.HasPrefix(entry.Name(), ".aster-ui-"), "leftover %s", path)
		if entry.IsDir() {
			return nil
		}
		name, err := filepath.Rel(dir, path)
		if err != nil {
			return err
		}
		content, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		got[filepath.ToSlash(name)] = string(content)
		return nil
	}))
	require.Equal(t, want, got)
}

func buildUIZip(t *testing.T, prefix string, tree uiTree) []byte {
	t.Helper()
	var buf bytes.Buffer
	writer := zip.NewWriter(&buf)
	for name, content := range tree {
		entry, err := writer.Create(prefix + name)
		require.NoError(t, err)
		_, err = entry.Write([]byte(content))
		require.NoError(t, err)
	}
	require.NoError(t, writer.Close())
	return buf.Bytes()
}

func buildUITarGzip(t *testing.T, prefix string, tree uiTree) []byte {
	t.Helper()
	var buf bytes.Buffer
	gzipWriter := gzip.NewWriter(&buf)
	writer := tar.NewWriter(gzipWriter)
	for name, content := range tree {
		require.NoError(t, writer.WriteHeader(&tar.Header{
			Typeflag: tar.TypeReg,
			Name:     prefix + name,
			Mode:     0o644,
			Size:     int64(len(content)),
		}))
		_, err := writer.Write([]byte(content))
		require.NoError(t, err)
	}
	require.NoError(t, writer.Close())
	require.NoError(t, gzipWriter.Close())
	return buf.Bytes()
}

type uiTestServer struct {
	*httptest.Server
	requests atomic.Int32
}

func newUITestServer(t *testing.T, handler http.HandlerFunc) *uiTestServer {
	t.Helper()
	server := &uiTestServer{}
	server.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		server.requests.Add(1)
		handler(w, r)
	}))
	t.Cleanup(server.Close)
	return server
}

func serveUIArchive(archive []byte) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write(archive)
	}
}

func TestDownloadUIReplacesContent(t *testing.T) {
	for name, archive := range map[string][]byte{
		"zip":                       buildUIZip(t, "", newUITree),
		"zip with single root":      buildUIZip(t, "dashboard-gh-pages/", newUITree),
		"tar.gz":                    buildUITarGzip(t, "", newUITree),
		"tar.gz with single root":   buildUITarGzip(t, "dashboard-gh-pages/", newUITree),
		"zip with a reserved entry": buildUIZip(t, "", uiTree{"index.html": "new index", "assets/app.js": "new app", "new-only.js": "new file", uiBackupDirName + "/index.html": "unwanted"}),
	} {
		t.Run(name, func(t *testing.T) {
			home := setupUITest(t)
			uiDir := filepath.Join(home, "ui")
			writeUITree(t, uiDir, oldUITree)
			before, err := os.Stat(uiDir)
			require.NoError(t, err)
			server := newUITestServer(t, serveUIArchive(archive))

			require.NoError(t, NewUiUpdater("ui", server.URL, "").DownloadUI())
			requireUITree(t, uiDir, newUITree)
			after, err := os.Stat(uiDir)
			require.NoError(t, err)
			require.True(t, os.SameFile(before, after), "the UI directory may be a mount point and must stay")
			require.NoDirExists(t, filepath.Join(home, "downloadUI.tmp"))
		})
	}
}

func TestDownloadUIKeepsConfigDir(t *testing.T) {
	home := setupUITest(t)
	configFile := filepath.Join(home, "config.yaml")
	require.NoError(t, os.WriteFile(configFile, []byte("secret: test"), 0o600))

	otherDir := t.TempDir()
	otherConfigFile := filepath.Join(otherDir, "custom.yaml")
	require.NoError(t, os.WriteFile(otherConfigFile, []byte("secret: other"), 0o600))
	previousConfig := C.Path.Config()
	C.SetConfig(otherConfigFile)
	t.Cleanup(func() { C.SetConfig(previousConfig) })

	server := newUITestServer(t, serveUIArchive(buildUIZip(t, "", newUITree)))
	for name, externalUI := range map[string]string{
		"relative home directory": ".",
		"absolute home directory": home,
		"parent of home":          filepath.Dir(home),
		"config file directory":   otherDir,
	} {
		t.Run(name, func(t *testing.T) {
			updater := NewUiUpdater(externalUI, server.URL, "")
			updater.AutoDownloadUI()
			require.ErrorContains(t, updater.DownloadUI(), "external-ui: ui")
			requireUpdaterFile(t, configFile, "secret: test")
			requireUpdaterFile(t, otherConfigFile, "secret: other")
			require.Zero(t, server.requests.Load())
		})
	}

	t.Run("empty directory is not filled", func(t *testing.T) {
		require.NoError(t, os.Remove(otherConfigFile))
		NewUiUpdater(otherDir, server.URL, "").AutoDownloadUI()
		require.Zero(t, server.requests.Load())
	})

	t.Run("subdirectory", func(t *testing.T) {
		require.NoError(t, NewUiUpdater(".", server.URL, "dashboard").DownloadUI())
		requireUITree(t, filepath.Join(home, "dashboard"), newUITree)
		requireUpdaterFile(t, configFile, "secret: test")
	})
}

func TestDownloadUIRestoresOnFailure(t *testing.T) {
	errRename := errors.New("cannot rename")
	archive := buildUIZip(t, "", newUITree)
	tests := []struct {
		name       string
		handler    http.HandlerFunc
		failRename func(src, dst string) bool
	}{
		{
			name: "error status",
			handler: func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(http.StatusNotFound)
				_, _ = w.Write(archive)
			},
		},
		{name: "broken archive", handler: serveUIArchive(archive[:len(archive)/2])},
		{name: "not an archive", handler: serveUIArchive([]byte("<html>sign in</html>"))},
		{name: "archive without files", handler: serveUIArchive(buildUITarGzip(t, "", nil))},
		{
			name:    "old file cannot be moved",
			handler: serveUIArchive(archive),
			failRename: func(src, dst string) bool {
				return filepath.Base(src) == "index.html" && filepath.Base(filepath.Dir(dst)) == uiBackupDirName
			},
		},
		{
			name:    "new file cannot be moved",
			handler: serveUIArchive(archive),
			failRename: func(src, _ string) bool {
				return filepath.Base(src) == "new-only.js"
			},
		},
		{
			name:    "old files cannot be discarded",
			handler: serveUIArchive(archive),
			failRename: func(_, dst string) bool {
				return filepath.Base(dst) == uiScratchDirName
			},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			home := setupUITest(t)
			uiDir := filepath.Join(home, "ui")
			writeUITree(t, uiDir, oldUITree)
			server := newUITestServer(t, test.handler)
			if test.failRename != nil {
				renameUIEntry = func(src, dst string) error {
					if test.failRename(src, dst) {
						return errRename
					}
					return os.Rename(src, dst)
				}
			}

			err := NewUiUpdater("ui", server.URL, "").DownloadUI()
			require.Error(t, err)
			if test.failRename != nil {
				require.ErrorIs(t, err, errRename)
			}
			requireUITree(t, uiDir, oldUITree)
			require.NoDirExists(t, filepath.Join(home, "downloadUI.tmp"))
		})
	}
}

func TestDownloadUIRestoresInterruptedUpdate(t *testing.T) {
	tests := []struct {
		name         string
		current      uiTree
		backup       uiTree
		complete     bool // all old files had been set aside
		scratch      uiTree
		want         uiTree
		wantRequests int32
	}{
		{
			name:    "while old files were set aside",
			current: uiTree{"index.html": "old index", "old-only.js": "old file"},
			backup:  uiTree{"assets/app.js": "old app"},
			want:    oldUITree,
		},
		{
			name:    "while an old directory was removed after copying it",
			current: uiTree{"index.html": "old index", "old-only.js": "old file", "assets/rest.js": "rest"},
			backup:  uiTree{"assets/app.js": "old app"},
			want:    oldUITree,
		},
		{
			name:     "while new files were moved in",
			current:  uiTree{"index.html": "new index", "new-only.js": "new file"},
			backup:   oldUITree,
			complete: true,
			want:     oldUITree,
		},
		{
			name:         "during the first download",
			current:      uiTree{"new-only.js": "new file"},
			backup:       uiTree{},
			complete:     true,
			want:         newUITree,
			wantRequests: 1,
		},
		{
			name:    "while old files were deleted",
			current: newUITree,
			scratch: uiTree{"index.html": "old index"},
			want:    newUITree,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			uiDir := filepath.Join(setupUITest(t), "ui")
			writeUITree(t, uiDir, test.current)
			if test.backup != nil {
				backupDir := filepath.Join(uiDir, uiBackupDirName)
				writeUITree(t, backupDir, test.backup)
				if test.complete {
					require.NoError(t, os.WriteFile(filepath.Join(backupDir, uiBackupMarkerName), nil, 0o600))
				}
			}
			if test.scratch != nil {
				writeUITree(t, filepath.Join(uiDir, uiScratchDirName), test.scratch)
			}
			server := newUITestServer(t, serveUIArchive(buildUIZip(t, "", newUITree)))

			NewUiUpdater("ui", server.URL, "").AutoDownloadUI()
			requireUITree(t, uiDir, test.want)
			require.Equal(t, test.wantRequests, server.requests.Load())
		})
	}
}

// Renames fail like they do between file systems, except for finished copies.
func TestDownloadUIAcrossFileSystems(t *testing.T) {
	uiDir := filepath.Join(setupUITest(t), "ui")
	writeUITree(t, uiDir, oldUITree)
	crossDeviceErrno := syscall.EXDEV
	if runtime.GOOS == "windows" {
		crossDeviceErrno = 17 // ERROR_NOT_SAME_DEVICE
	}
	renameUIEntry = func(src, dst string) error {
		if filepath.Base(src) == uiScratchDirName || filepath.Base(dst) == uiScratchDirName {
			return os.Rename(src, dst)
		}
		return &os.LinkError{Op: "rename", Old: src, New: dst, Err: crossDeviceErrno}
	}
	server := newUITestServer(t, serveUIArchive(buildUIZip(t, "", newUITree)))

	require.NoError(t, NewUiUpdater("ui", server.URL, "").DownloadUI())
	requireUITree(t, uiDir, newUITree)
}

func TestDownloadUISizeLimit(t *testing.T) {
	zipArchive := buildUIZip(t, "", newUITree)
	tarArchive := buildUITarGzip(t, "", newUITree)
	var extractedSize int64
	for _, content := range newUITree {
		extractedSize += int64(len(content))
	}

	var compressed bytes.Buffer
	writer := gzip.NewWriter(&compressed)
	_, err := writer.Write(make([]byte, 1<<20))
	require.NoError(t, err)
	require.NoError(t, writer.Close())

	tests := []struct {
		name          string
		handler       http.HandlerFunc
		downloadLimit int64
		extractLimit  extractBudget
		wantErr       error
	}{
		{name: "defaults", handler: serveUIArchive(zipArchive)},
		{name: "download at the limit", handler: serveUIArchive(zipArchive), downloadLimit: int64(len(zipArchive))},
		{name: "download above the limit", handler: serveUIArchive(zipArchive), downloadLimit: int64(len(zipArchive)) - 1, wantErr: errDownloadTooLarge},
		{
			name: "download without a length",
			handler: func(w http.ResponseWriter, _ *http.Request) {
				_, _ = w.Write(zipArchive[:1])
				_ = http.NewResponseController(w).Flush()
				_, _ = w.Write(zipArchive[1:])
			},
			downloadLimit: int64(len(zipArchive)) - 1,
			wantErr:       errDownloadTooLarge,
		},
		{
			name: "compressed response",
			handler: func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Encoding", "gzip")
				_, _ = w.Write(compressed.Bytes())
			},
			downloadLimit: 64 << 10,
			wantErr:       errDownloadTooLarge,
		},
		{name: "zip at the size limit", handler: serveUIArchive(zipArchive), extractLimit: extractBudget{entries: 100, bytes: extractedSize}},
		{name: "zip above the size limit", handler: serveUIArchive(zipArchive), extractLimit: extractBudget{entries: 100, bytes: extractedSize - 1}, wantErr: errUITooLarge},
		{name: "tar.gz at the size limit", handler: serveUIArchive(tarArchive), extractLimit: extractBudget{entries: 100, bytes: extractedSize}},
		{name: "tar.gz above the size limit", handler: serveUIArchive(tarArchive), extractLimit: extractBudget{entries: 100, bytes: extractedSize - 1}, wantErr: errUITooLarge},
		{name: "zip at the entry limit", handler: serveUIArchive(zipArchive), extractLimit: extractBudget{entries: len(newUITree), bytes: 1 << 20}},
		{name: "zip above the entry limit", handler: serveUIArchive(zipArchive), extractLimit: extractBudget{entries: len(newUITree) - 1, bytes: 1 << 20}, wantErr: errUITooManyEntries},
		{name: "tar.gz at the entry limit", handler: serveUIArchive(tarArchive), extractLimit: extractBudget{entries: len(newUITree), bytes: 1 << 20}},
		{name: "tar.gz above the entry limit", handler: serveUIArchive(tarArchive), extractLimit: extractBudget{entries: len(newUITree) - 1, bytes: 1 << 20}, wantErr: errUITooManyEntries},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			uiDir := filepath.Join(setupUITest(t), "ui")
			writeUITree(t, uiDir, oldUITree)
			if test.downloadLimit != 0 {
				uiDownloadLimit = test.downloadLimit
			}
			if test.extractLimit != (extractBudget{}) {
				uiExtractLimit = test.extractLimit
			}
			server := newUITestServer(t, test.handler)

			err := NewUiUpdater("ui", server.URL, "").DownloadUI()
			if test.wantErr != nil {
				require.ErrorIs(t, err, test.wantErr)
				requireUITree(t, uiDir, oldUITree)
				return
			}
			require.NoError(t, err)
			requireUITree(t, uiDir, newUITree)
		})
	}
}

func TestDownloadUIErrorHidesURL(t *testing.T) {
	setupUITest(t)
	server := newUITestServer(t, serveUIArchive(nil))
	url := server.URL + "/private-path?token=private-token"
	server.Close()

	err := NewUiUpdater("ui", url, "").DownloadUI()
	require.Error(t, err)
	require.NotContains(t, err.Error(), "private")
}

// All updaters use the same temporary directory, so the updates have to be
// serialized across updaters.
func TestAutoDownloadUIRunsOneDownload(t *testing.T) {
	home := setupUITest(t)
	archive := buildUIZip(t, "", newUITree)
	started := make(chan struct{}, 2)
	released := make(chan struct{})
	release := sync.OnceFunc(func() { close(released) })
	server := newUITestServer(t, func(w http.ResponseWriter, _ *http.Request) {
		started <- struct{}{}
		<-released
		_, _ = w.Write(archive)
	})
	t.Cleanup(release) // runs before the server waits for its handlers

	var wg sync.WaitGroup
	for range 2 {
		updater := NewUiUpdater("ui", server.URL, "")
		wg.Go(updater.AutoDownloadUI)
	}
	finished := make(chan struct{})
	go func() {
		wg.Wait()
		close(finished)
	}()

	const timeout = 30 * time.Second
	select {
	case <-started:
	case <-time.After(timeout):
		t.Fatal("no download was started")
	}
	release()
	select {
	case <-finished:
	case <-time.After(timeout):
		t.Fatal("downloads did not finish")
	}
	require.EqualValues(t, 1, server.requests.Load())
	requireUITree(t, filepath.Join(home, "ui"), newUITree)
}

func TestSwapUIKeepsExistingUIWithoutNewFiles(t *testing.T) {
	tests := []struct {
		name  string
		setup func(t *testing.T, newDir string)
	}{
		{name: "missing source", setup: func(*testing.T, string) {}},
		{name: "empty source", setup: func(t *testing.T, newDir string) {
			require.NoError(t, os.MkdirAll(newDir, 0o755))
		}},
		{name: "source with only an empty directory", setup: func(t *testing.T, newDir string) {
			require.NoError(t, os.MkdirAll(filepath.Join(newDir, "ui"), 0o755))
		}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			root := t.TempDir()
			uiDir, newDir := filepath.Join(root, "ui"), filepath.Join(root, "new")
			writeUITree(t, uiDir, oldUITree)
			test.setup(t, newDir)

			require.Error(t, swapUI(newDir, uiDir))
			requireUITree(t, uiDir, oldUITree)
		})
	}
}

func TestReconfigureDisablesUpdatesOfConfigDir(t *testing.T) {
	home := setupUITest(t)
	configFile := filepath.Join(home, "config.yaml")
	require.NoError(t, os.WriteFile(configFile, []byte("secret: test"), 0o600))
	server := newUITestServer(t, serveUIArchive(buildUIZip(t, "", newUITree)))

	updater := NewUiUpdater("ui", server.URL, "")
	updater.Reconfigure(".", server.URL, "")
	updater.AutoDownloadUI()
	require.ErrorContains(t, updater.DownloadUI(), "external-ui: ui")
	requireUpdaterFile(t, configFile, "secret: test")
	require.Zero(t, server.requests.Load())

	updater.Reconfigure("ui", server.URL, "")
	updater.AutoDownloadUI()
	requireUITree(t, filepath.Join(home, "ui"), newUITree)
	requireUpdaterFile(t, configFile, "secret: test")
}

// Concurrent Reconfigure (config reload path) and DownloadUI (dashboard path)
// must not race on the updater settings or download into the same temporary
// directory at the same time.
func TestUIUpdaterReconfigureAndDownloadAreSerialized(t *testing.T) {
	home := setupUITest(t)
	server := newUITestServer(t, serveUIArchive(buildUIZip(t, "dist/", newUITree)))

	updater := &UIUpdater{}
	updater.Reconfigure("", server.URL, "")

	start := make(chan struct{})
	var wg sync.WaitGroup
	errs := make(chan error, 64)
	for range 4 {
		wg.Go(func() {
			<-start
			for range 3 {
				if err := updater.DownloadUI(); err != nil {
					errs <- err
				}
			}
		})
	}
	wg.Go(func() {
		<-start
		for i := range 20 {
			externalUI := ""
			if i%2 != 0 {
				externalUI = "ui-alt"
			}
			updater.Reconfigure(externalUI, server.URL, "")
			updater.AutoDownloadUI()
		}
	})
	close(start)
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Errorf("concurrent UI download failed: %v", err)
	}

	// Automatic updates are only enabled for the second directory.
	requireUITree(t, filepath.Join(home, "ui-alt"), newUITree)
}
