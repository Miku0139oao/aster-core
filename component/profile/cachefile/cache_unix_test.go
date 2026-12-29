//go:build !windows

package cachefile

import (
	"os"
	"path/filepath"
	"testing"

	C "github.com/Miku0139oao/aster-core/constant"
)

func openCacheInHome(t *testing.T, home string) {
	t.Helper()
	oldHome, oldCache := C.Path.HomeDir(), defaultCache
	C.SetHomeDir(home)
	t.Cleanup(func() {
		C.SetHomeDir(oldHome)
		defaultCache = oldCache
	})

	initCache()
	if defaultCache.DB == nil {
		t.Fatal("cache file was not opened")
	}
	if err := defaultCache.Close(); err != nil {
		t.Fatalf("close cache file: %v", err)
	}
}

func cachePermissions(t *testing.T, path string) os.FileMode {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat cache file: %v", err)
	}
	return info.Mode().Perm()
}

func TestCacheFileIsPrivate(t *testing.T) {
	t.Run("new", func(t *testing.T) {
		home := t.TempDir()
		openCacheInHome(t, home)
		if got := cachePermissions(t, filepath.Join(home, "cache.db")); got != 0o600 {
			t.Fatalf("new cache file mode = %o, want 600", got)
		}
	})

	t.Run("replaced", func(t *testing.T) {
		home := t.TempDir()
		path := filepath.Join(home, "cache.db")
		// An invalid cache file is removed and created again.
		if err := os.WriteFile(path, []byte("this is not a database"), 0o644); err != nil {
			t.Fatal(err)
		}
		openCacheInHome(t, home)
		if got := cachePermissions(t, path); got != 0o600 {
			t.Fatalf("recreated cache file mode = %o, want 600", got)
		}
	})

	t.Run("existing", func(t *testing.T) {
		home := t.TempDir()
		path := filepath.Join(home, "cache.db")
		openCacheInHome(t, home)
		if err := os.Chmod(path, 0o644); err != nil {
			t.Fatal(err)
		}
		openCacheInHome(t, home)
		if got := cachePermissions(t, path); got != 0o644 {
			t.Fatalf("existing cache file mode = %o, want 644", got)
		}
	})
}
