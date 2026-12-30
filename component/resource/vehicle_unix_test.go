//go:build !windows

package resource

import (
	"io"
	"os"
	"path/filepath"
	"testing"
)

func requirePerm(t *testing.T, path string, want os.FileMode) {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if got := info.Mode().Perm(); got != want {
		t.Fatalf("permissions of %s = %o, want %o", filepath.Base(path), got, want)
	}
}

func TestVehicleCreatesPrivateFile(t *testing.T) {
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
			parent := filepath.Join(t.TempDir(), "nested")
			dir := filepath.Join(parent, "providers")
			path := filepath.Join(dir, "provider")
			if err := test.write(path, []byte("first")); err != nil {
				t.Fatal(err)
			}
			requirePerm(t, parent, 0o700)
			requirePerm(t, dir, 0o700)
			requirePerm(t, path, 0o600)

			// Existing files and directories keep what the user chose, including
			// bits the umask would remove from a new file.
			if err := os.Chmod(dir, 0o755); err != nil {
				t.Fatal(err)
			}
			for _, perm := range []os.FileMode{0o644, 0o666} {
				if err := os.Chmod(path, perm); err != nil {
					t.Fatal(err)
				}
				if err := test.write(path, []byte("second")); err != nil {
					t.Fatal(err)
				}
				requireFileContent(t, path, "second")
				requirePerm(t, path, perm)
			}
			requirePerm(t, dir, 0o755)
		})
	}
}

func requireSymlink(t *testing.T, path string, want string) {
	t.Helper()
	got, err := os.Readlink(path)
	if err != nil {
		t.Fatalf("the link was replaced: %v", err)
	}
	if got != want {
		t.Fatalf("link target = %q, want %q", got, want)
	}
}

func TestSafeWriteKeepsSymlink(t *testing.T) {
	root := t.TempDir()
	linkDir := filepath.Join(root, "links")
	targetDir := filepath.Join(root, "targets")
	for _, dir := range []string{linkDir, targetDir} {
		if err := os.Mkdir(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	target := filepath.Join(targetDir, "provider")
	writeTestFile(t, target, "previous content")
	if err := os.Chmod(target, 0o640); err != nil {
		t.Fatal(err)
	}

	link := filepath.Join(linkDir, "provider")
	relative := filepath.Join("..", "targets", "provider")
	if err := os.Symlink(relative, link); err != nil {
		t.Fatal(err)
	}
	if err := safeWrite(link, []byte("new")); err != nil {
		t.Fatal(err)
	}
	requireSymlink(t, link, relative)
	requireFileContent(t, target, "new")
	requirePerm(t, target, 0o640)

	// A link to a file that does not exist yet creates that file.
	missing := filepath.Join(targetDir, "second")
	dangling := filepath.Join(linkDir, "second")
	if err := os.Symlink(missing, dangling); err != nil {
		t.Fatal(err)
	}
	if err := safeWrite(dangling, []byte("created")); err != nil {
		t.Fatal(err)
	}
	requireSymlink(t, dangling, missing)
	requireFileContent(t, missing, "created")
	requirePerm(t, missing, 0o600)

	requireDirEntries(t, linkDir, "provider", "second")
	requireDirEntries(t, targetDir, "provider", "second")
}

func TestSafeWriteDoesNotTruncateOpenFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "provider")
	writeTestFile(t, path, "previous content")
	reader, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()

	if err := safeWrite(path, []byte("new")); err != nil {
		t.Fatal(err)
	}
	got, err := io.ReadAll(reader)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "previous content" {
		t.Fatalf("a reader of the previous version got %q", got)
	}
	requireFileContent(t, path, "new")
}

func TestSafeWriteInReadOnlyDirectory(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("directory permissions do not apply to root")
	}
	dir := t.TempDir()
	path := filepath.Join(dir, "provider")
	writeTestFile(t, path, "previous content")
	if err := os.Chmod(dir, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })

	if err := safeWrite(path, []byte("new")); err != nil {
		t.Fatal(err)
	}
	requireFileContent(t, path, "new")
	requireDirEntries(t, dir, "provider")
}
