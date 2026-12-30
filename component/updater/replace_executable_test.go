package updater

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

// stubExecutableHooks keeps tests from running the installed file or codesign.
func stubExecutableHooks(t *testing.T, check func(path string) error) {
	t.Helper()
	previousCheck, previousSign := checkExecutable, signExecutable
	checkExecutable = check
	signExecutable = func(string) {}
	t.Cleanup(func() { checkExecutable, signExecutable = previousCheck, previousSign })
}

func acceptExecutable(string) error { return nil }

func stubExecutableRename(t *testing.T, rename func(src, dst string) error) {
	t.Helper()
	previous := renameExecutable
	renameExecutable = rename
	t.Cleanup(func() { renameExecutable = previous })
}

// newExecutableFixture creates an installed executable with the content "old"
// and an unpacked update with the content "new".
func newExecutableFixture(t *testing.T) (newPath, currentPath, backupPath string) {
	t.Helper()
	dir := t.TempDir()
	newPath = filepath.Join(dir, "aster-update", "aster-core-new")
	currentPath = filepath.Join(dir, "aster-core")
	backupPath = filepath.Join(dir, "aster-backup", "aster-core")
	require.NoError(t, os.Mkdir(filepath.Dir(newPath), 0o755))
	require.NoError(t, os.WriteFile(newPath, []byte("new"), 0o600))
	require.NoError(t, os.WriteFile(currentPath, []byte("old"), 0o755))
	return newPath, currentPath, backupPath
}

func requireUpdaterFile(t *testing.T, path, want string) {
	t.Helper()
	content, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, want, string(content))
}

func TestReplaceExecutable(t *testing.T) {
	newPath, currentPath, backupPath := newExecutableFixture(t)
	var checked string
	stubExecutableHooks(t, func(path string) error {
		requireUpdaterFile(t, currentPath, "old") // nothing is replaced before the check
		checked = path
		return nil
	})

	require.NoError(t, replaceExecutable(newPath, currentPath, backupPath, 0o755))
	require.Equal(t, newPath, checked)
	requireUpdaterFile(t, currentPath, "new")
	requireUpdaterFile(t, backupPath, "old")
	require.NoFileExists(t, newPath)

	// The next update replaces the backup of the previous one.
	require.NoError(t, os.WriteFile(newPath, []byte("newer"), 0o600))
	stubExecutableHooks(t, acceptExecutable)
	require.NoError(t, replaceExecutable(newPath, currentPath, backupPath, 0o755))
	requireUpdaterFile(t, currentPath, "newer")
	requireUpdaterFile(t, backupPath, "new")
}

// Both ways to replace the file are plain file operations, so each platform can
// test both of them.
func TestReplaceExecutableStrategies(t *testing.T) {
	for name, replace := range map[string]func(newPath, currentPath, backupPath string) error{
		"one rename":  replaceByOneRename,
		"two renames": replaceByTwoRenames,
	} {
		t.Run(name, func(t *testing.T) {
			newPath, currentPath, backupPath := newExecutableFixture(t)
			require.NoError(t, os.Mkdir(filepath.Dir(backupPath), 0o755))
			require.NoError(t, replace(newPath, currentPath, backupPath))
			requireUpdaterFile(t, currentPath, "new")
			requireUpdaterFile(t, backupPath, "old")
			require.NoFileExists(t, newPath)
		})
	}
}

func TestReplaceExecutableCopiesBackupWithoutHardLinks(t *testing.T) {
	newPath, currentPath, backupPath := newExecutableFixture(t)
	previous := linkExecutable
	linkExecutable = func(string, string) error { return errors.New("hard links are not supported") }
	t.Cleanup(func() { linkExecutable = previous })

	require.NoError(t, os.Mkdir(filepath.Dir(backupPath), 0o755))
	require.NoError(t, os.WriteFile(backupPath, []byte("much older backup"), 0o755))
	require.NoError(t, replaceByOneRename(newPath, currentPath, backupPath))
	requireUpdaterFile(t, currentPath, "new")
	requireUpdaterFile(t, backupPath, "old")
}

func TestReplaceExecutableRestoresOnFailure(t *testing.T) {
	errCheck := errors.New("cannot run")
	errInstall := errors.New("cannot install")
	errRestore := errors.New("cannot restore")

	t.Run("check fails", func(t *testing.T) {
		newPath, currentPath, backupPath := newExecutableFixture(t)
		stubExecutableHooks(t, func(string) error { return errCheck })
		stubExecutableRename(t, func(src, dst string) error {
			t.Errorf("unexpected rename from %s to %s", src, dst)
			return os.Rename(src, dst)
		})
		require.ErrorIs(t, replaceExecutable(newPath, currentPath, backupPath, 0o755), errCheck)
		requireUpdaterFile(t, currentPath, "old")
		require.NoFileExists(t, backupPath)
	})

	strategies := map[string]func(newPath, currentPath, backupPath string) error{
		"platform default": func(newPath, currentPath, backupPath string) error {
			return replaceExecutable(newPath, currentPath, backupPath, 0o755)
		},
		"one rename":  replaceByOneRename,
		"two renames": replaceByTwoRenames,
	}
	for name, replace := range strategies {
		t.Run("install fails with "+name, func(t *testing.T) {
			newPath, currentPath, backupPath := newExecutableFixture(t)
			require.NoError(t, os.Mkdir(filepath.Dir(backupPath), 0o755))
			stubExecutableHooks(t, acceptExecutable)
			stubExecutableRename(t, func(src, dst string) error {
				if src == newPath {
					return errInstall
				}
				return os.Rename(src, dst)
			})
			require.ErrorIs(t, replace(newPath, currentPath, backupPath), errInstall)
			requireUpdaterFile(t, currentPath, "old")
		})
	}

	t.Run("restore fails", func(t *testing.T) {
		newPath, currentPath, backupPath := newExecutableFixture(t)
		require.NoError(t, os.Mkdir(filepath.Dir(backupPath), 0o755))
		stubExecutableRename(t, func(src, dst string) error {
			switch src {
			case newPath:
				return errInstall
			case backupPath:
				return errRestore
			}
			return os.Rename(src, dst)
		})
		err := replaceByTwoRenames(newPath, currentPath, backupPath)
		require.ErrorIs(t, err, errInstall)
		require.ErrorIs(t, err, errRestore)
		require.ErrorContains(t, err, backupPath) // tells where the old file is
		requireUpdaterFile(t, backupPath, "old")
	})
}

func TestReplaceExecutableMissingCurrent(t *testing.T) {
	newPath, currentPath, backupPath := newExecutableFixture(t)
	require.NoError(t, os.Remove(currentPath))
	stubExecutableHooks(t, acceptExecutable)
	require.ErrorIs(t, replaceExecutable(newPath, currentPath, backupPath, 0o755), os.ErrNotExist)
	require.NoFileExists(t, currentPath)
}

// The system refuses to start this file, so no program runs here.
func TestRunExecutableVersionRejectsBrokenFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "aster-core-broken")
	require.NoError(t, os.WriteFile(path, []byte("truncated"), 0o755))
	require.ErrorContains(t, runExecutableVersion(path), "aster-core-broken")
}
