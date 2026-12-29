package updater

import (
	"archive/zip"
	"bytes"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"testing"

	C "github.com/Miku0139oao/aster-core/constant"
)

func TestReplaceUISwapsStagedDirectory(t *testing.T) {
	root := t.TempDir()
	target := filepath.Join(root, "ui")
	if err := os.MkdirAll(target, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(target, "old.txt"), []byte("old"), 0o644); err != nil {
		t.Fatal(err)
	}

	src := filepath.Join(root, "stage")
	if err := os.MkdirAll(filepath.Join(src, "assets"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(src, "index.html"), []byte("new"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(src, "assets", "app.js"), []byte("js"), 0o644); err != nil {
		t.Fatal(err)
	}

	u := &UIUpdater{externalUIPath: target}
	if err := u.replaceUI(src); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(target, "old.txt")); !os.IsNotExist(err) {
		t.Fatalf("old UI file survived replacement: %v", err)
	}
	if data, err := os.ReadFile(filepath.Join(target, "index.html")); err != nil || string(data) != "new" {
		t.Fatalf("new index.html = %q, %v", data, err)
	}
	if data, err := os.ReadFile(filepath.Join(target, "assets", "app.js")); err != nil || string(data) != "js" {
		t.Fatalf("new assets/app.js = %q, %v", data, err)
	}
}

func TestReplaceUIKeepsExistingUIWhenStagingFails(t *testing.T) {
	testCases := []struct {
		name  string
		setup func(t *testing.T, root string) string
	}{
		{
			name: "missing source",
			setup: func(t *testing.T, root string) string {
				return filepath.Join(root, "missing")
			},
		},
		{
			name: "empty source",
			setup: func(t *testing.T, root string) string {
				src := filepath.Join(root, "empty")
				if err := os.MkdirAll(src, 0o755); err != nil {
					t.Fatal(err)
				}
				return src
			},
		},
		{
			name: "source with only empty directory",
			setup: func(t *testing.T, root string) string {
				src := filepath.Join(root, "empty-root")
				if err := os.MkdirAll(filepath.Join(src, "ui"), 0o755); err != nil {
					t.Fatal(err)
				}
				return src
			},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			target := filepath.Join(root, "ui")
			if err := os.MkdirAll(target, 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(target, "old.txt"), []byte("old"), 0o644); err != nil {
				t.Fatal(err)
			}

			u := &UIUpdater{externalUIPath: target}
			if err := u.replaceUI(tc.setup(t, root)); err == nil {
				t.Fatal("replaceUI succeeded without any UI files")
			}
			if data, err := os.ReadFile(filepath.Join(target, "old.txt")); err != nil || string(data) != "old" {
				t.Fatalf("existing UI was modified after failed replacement: %q, %v", data, err)
			}
		})
	}
}

func uiTestArchive(t *testing.T) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	w, err := zw.Create("dist/index.html")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.Write([]byte("index")); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// Concurrent Reconfigure (config reload path) and DownloadUI (dashboard path)
// must not race on the updater fields or download into the same temporary
// directory at the same time.
func TestUIUpdaterReconfigureAndDownloadAreSerialized(t *testing.T) {
	oldHome := C.Path.HomeDir()
	home := t.TempDir()
	C.SetHomeDir(home)
	t.Cleanup(func() { C.SetHomeDir(oldHome) })

	archive := uiTestArchive(t)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(archive)
	}))
	t.Cleanup(server.Close)

	u := &UIUpdater{}
	u.Reconfigure("", server.URL, "")

	start := make(chan struct{})
	var wg sync.WaitGroup
	errs := make(chan error, 64)
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			for j := 0; j < 3; j++ {
				if err := u.DownloadUI(); err != nil {
					errs <- err
				}
			}
		}()
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		<-start
		for j := 0; j < 20; j++ {
			if j%2 == 0 {
				u.Reconfigure("", server.URL, "")
			} else {
				u.Reconfigure("ui-alt", server.URL, "")
			}
			u.AutoDownloadUI()
		}
	}()
	close(start)
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("concurrent UI download failed: %v", err)
	}

	found := false
	for _, dir := range []string{filepath.Join(home, "ui"), filepath.Join(home, "ui-alt")} {
		if _, err := os.Stat(filepath.Join(dir, "index.html")); err == nil {
			found = true
		}
	}
	if !found {
		t.Fatal("UI archive was not installed into any configured target directory")
	}
}
