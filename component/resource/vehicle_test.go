package resource

import (
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Miku0139oao/aster-core/common/utils"
	"github.com/Miku0139oao/aster-core/constant/features"
)

func TestReadWithLimitRejectsInsteadOfTruncating(t *testing.T) {
	buf, err := readWithLimit(strings.NewReader("123456"), 5)
	if !errors.Is(err, ErrResourceTooLarge) {
		t.Fatalf("error = %v, want ErrResourceTooLarge", err)
	}
	if buf != nil {
		t.Fatalf("oversized read returned truncated data %q", buf)
	}
}

func TestReadWithLimitAcceptsExactBoundaryAndUnlimited(t *testing.T) {
	for _, test := range []struct {
		name  string
		limit int64
	}{
		{name: "exact", limit: 6},
		{name: "unlimited", limit: 0},
	} {
		t.Run(test.name, func(t *testing.T) {
			buf, err := readWithLimit(strings.NewReader("123456"), test.limit)
			if err != nil {
				t.Fatal(err)
			}
			if string(buf) != "123456" {
				t.Fatalf("data = %q", buf)
			}
		})
	}
}

// newCompressedServer serves content with gzip encoding, so that the transferred
// body is much smaller than what the vehicle has to hold.
func newCompressedServer(t *testing.T, content []byte) *httptest.Server {
	t.Helper()
	var compressed bytes.Buffer
	writer := gzip.NewWriter(&compressed)
	if _, err := writer.Write(content); err != nil {
		t.Fatal(err)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Encoding", "gzip")
		_, _ = w.Write(compressed.Bytes())
	}))
	t.Cleanup(server.Close)
	return server
}

func newTestHTTPVehicle(t *testing.T, url string, sizeLimit int64) *HTTPVehicle {
	t.Helper()
	return NewHTTPVehicle(url, filepath.Join(t.TempDir(), "provider"), "", nil, DefaultHttpTimeout, sizeLimit)
}

func requireTooLarge(t *testing.T, vehicle *HTTPVehicle, limit string) {
	t.Helper()
	buf, _, err := vehicle.Read(context.Background(), utils.HashType{})
	if !errors.Is(err, ErrResourceTooLarge) {
		t.Fatalf("error = %v, want ErrResourceTooLarge", err)
	}
	if buf != nil {
		t.Fatalf("oversized download returned %d bytes", len(buf))
	}
	for _, want := range []string{limit, "size-limit"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q does not mention %q", err, want)
		}
	}
}

func TestHTTPVehicleDefaultSizeLimit(t *testing.T) {
	want := int64(64 << 20)
	if features.WithLowMemory {
		want = 16 << 20
	}
	if DefaultSizeLimit != want {
		t.Fatalf("DefaultSizeLimit = %d, want %d", DefaultSizeLimit, want)
	}

	content := make([]byte, 64<<10)
	server := newCompressedServer(t, content)

	vehicle := newTestHTTPVehicle(t, server.URL, 0)
	if vehicle.sizeLimit != DefaultSizeLimit {
		t.Fatalf("size limit = %d, want the default %d", vehicle.sizeLimit, DefaultSizeLimit)
	}
	buf, hash, err := vehicle.Read(context.Background(), utils.HashType{})
	if err != nil {
		t.Fatalf("download below the default limit failed: %v", err)
	}
	if !bytes.Equal(buf, content) || !hash.Equal(utils.MakeHash(content)) {
		t.Fatalf("downloaded %d bytes that differ from the %d bytes served", len(buf), len(content))
	}

	// The limit applies to the decompressed size. Lower it instead of serving more
	// than the real default.
	vehicle.sizeLimit = 1024
	requireTooLarge(t, vehicle, "1024")
}

func TestHTTPVehicleExplicitSizeLimit(t *testing.T) {
	content := make([]byte, 4096)
	server := newCompressedServer(t, content)

	buf, _, err := newTestHTTPVehicle(t, server.URL, int64(len(content))).Read(context.Background(), utils.HashType{})
	if err != nil {
		t.Fatalf("download of exactly the limit failed: %v", err)
	}
	if !bytes.Equal(buf, content) {
		t.Fatalf("downloaded %d bytes that differ from the %d bytes served", len(buf), len(content))
	}

	requireTooLarge(t, newTestHTTPVehicle(t, server.URL, 4095), "4095")

	larger := DefaultSizeLimit * 2
	if vehicle := newTestHTTPVehicle(t, server.URL, larger); vehicle.sizeLimit != larger {
		t.Fatalf("size limit = %d, want the explicit %d", vehicle.sizeLimit, larger)
	}
}

func setForTest[T any](t *testing.T, target *T, value T) {
	t.Helper()
	original := *target
	*target = value
	t.Cleanup(func() { *target = original })
}

func writeTestFile(t *testing.T, path string, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func requireFileContent(t *testing.T, path string, want string) {
	t.Helper()
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != want {
		t.Fatalf("content of %s = %q, want %q", filepath.Base(path), got, want)
	}
}

// requireDirEntries checks that dir holds exactly the named entries, which must be
// in lexical order. It catches leftover temporary files.
func requireDirEntries(t *testing.T, dir string, want ...string) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, entry := range entries {
		got = append(got, entry.Name())
	}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("directory entries = %q, want %q", got, want)
	}
}

func TestSafeWriteKeepsOldFile(t *testing.T) {
	errDiskFull := errors.New("disk full")
	setForTest(t, &syncFile, func(*os.File) error { return errDiskFull })

	dir := t.TempDir()
	path := filepath.Join(dir, "provider")
	writeTestFile(t, path, "previous content")
	if err := safeWrite(path, []byte("new")); !errors.Is(err, errDiskFull) {
		t.Fatalf("error = %v, want the write failure", err)
	}
	requireFileContent(t, path, "previous content")
	requireDirEntries(t, dir, "provider")

	if err := safeWrite(filepath.Join(dir, "missing"), []byte("new")); !errors.Is(err, errDiskFull) {
		t.Fatalf("error = %v, want the write failure", err)
	}
	requireDirEntries(t, dir, "provider")
}

func TestSafeWriteReplacesContent(t *testing.T) {
	for _, test := range []struct {
		name  string
		write func(path string, buf []byte) error
	}{
		{name: "file", write: func(path string, buf []byte) error {
			return NewFileVehicle(path).Write(buf)
		}},
		{name: "http", write: func(path string, buf []byte) error {
			return NewHTTPVehicle("http://127.0.0.1", path, "", nil, DefaultHttpTimeout, 0).Write(buf)
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			dir := filepath.Join(t.TempDir(), "nested", "providers")
			path := filepath.Join(dir, "provider")
			for _, content := range []string{"a longer first version", "second", ""} {
				if err := test.write(path, []byte(content)); err != nil {
					t.Fatal(err)
				}
				requireFileContent(t, path, content)
				requireDirEntries(t, dir, "provider")
			}
		})
	}
}

func TestSafeWriteFallsBackWhenRenameFails(t *testing.T) {
	errBusy := errors.New("device or resource busy")
	setForTest(t, &renameFile, func(string, string) error { return errBusy })

	dir := t.TempDir()
	path := filepath.Join(dir, "provider")
	writeTestFile(t, path, "previous content")
	if err := safeWrite(path, []byte("new")); err != nil {
		t.Fatal(err)
	}
	requireFileContent(t, path, "new")
	requireDirEntries(t, dir, "provider")
}

func TestSafeWriteRejectsDirectory(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "provider")
	if err := os.Mkdir(path, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := safeWrite(path, []byte("new")); err == nil {
		t.Fatal("writing over a directory succeeded")
	}
	requireDirEntries(t, dir, "provider")
	requireDirEntries(t, path)
}
