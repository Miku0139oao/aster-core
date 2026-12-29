//go:build !windows

package config

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func requirePermissions(t *testing.T, path string, want os.FileMode) {
	t.Helper()
	info, err := os.Stat(path)
	require.NoError(t, err)
	require.Equal(t, want, info.Mode().Perm(), path)
}

func TestInitCreatesPrivateFiles(t *testing.T) {
	t.Run("new", func(t *testing.T) {
		home := filepath.Join(t.TempDir(), "home")
		configFile := filepath.Join(home, "config.yaml")
		useInitialPaths(t, home, configFile)

		require.NoError(t, Init(home))
		requirePermissions(t, home, 0o700)
		requirePermissions(t, configFile, 0o600)
	})

	t.Run("existing", func(t *testing.T) {
		home := filepath.Join(t.TempDir(), "home")
		configFile := filepath.Join(home, "config.yaml")
		useInitialPaths(t, home, configFile)
		// Chmod explicitly, the umask applies to the modes given on creation.
		require.NoError(t, os.Mkdir(home, 0o755))
		require.NoError(t, os.Chmod(home, 0o755))
		require.NoError(t, os.WriteFile(configFile, []byte("mode: direct"), 0o644))
		require.NoError(t, os.Chmod(configFile, 0o644))

		require.NoError(t, Init(home))
		requirePermissions(t, home, 0o755)
		requirePermissions(t, configFile, 0o644)
		content, err := os.ReadFile(configFile)
		require.NoError(t, err)
		require.Equal(t, "mode: direct", string(content))
	})
}
