//go:build !windows

package updater

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"

	"github.com/stretchr/testify/require"
)

func linkExecutableFixture(t *testing.T, currentPath string) (link string) {
	t.Helper()
	link = filepath.Join(t.TempDir(), "aster-core")
	require.NoError(t, os.Symlink(currentPath, link))
	return link
}

func requireSymlink(t *testing.T, link, target string) {
	t.Helper()
	got, err := os.Readlink(link)
	require.NoError(t, err)
	require.Equal(t, target, got)
}

func TestReplaceExecutableKeepsSymlink(t *testing.T) {
	newPath, currentPath, backupPath := newExecutableFixture(t)
	link := linkExecutableFixture(t, currentPath)
	stubExecutableHooks(t, acceptExecutable)

	require.NoError(t, replaceExecutable(newPath, link, backupPath, 0o755))
	requireSymlink(t, link, currentPath)
	requireUpdaterFile(t, currentPath, "new")
	requireUpdaterFile(t, backupPath, "old")
}

func TestReplaceExecutableModeIgnoresUmask(t *testing.T) {
	newPath, currentPath, backupPath := newExecutableFixture(t)
	require.NoError(t, os.Chmod(currentPath, 0o755))
	previous := syscall.Umask(0o077)
	t.Cleanup(func() { syscall.Umask(previous) })
	stubExecutableHooks(t, acceptExecutable)

	require.NoError(t, replaceExecutable(newPath, currentPath, backupPath, 0o755))
	info, err := os.Stat(currentPath)
	require.NoError(t, err)
	require.Equal(t, os.FileMode(0o755), info.Mode())
	info, err = os.Stat(backupPath)
	require.NoError(t, err)
	require.Equal(t, os.FileMode(0o755), info.Mode())
}

// Without write permission for the owner the file still has to be flushed.
func TestReplaceExecutableReadOnlyMode(t *testing.T) {
	newPath, currentPath, backupPath := newExecutableFixture(t)
	stubExecutableHooks(t, acceptExecutable)

	require.NoError(t, replaceExecutable(newPath, currentPath, backupPath, 0o555))
	info, err := os.Stat(currentPath)
	require.NoError(t, err)
	require.Equal(t, os.FileMode(0o555), info.Mode())
	requireUpdaterFile(t, currentPath, "new")
}

func TestBackupExecutableNeedsNoAdditionalSpace(t *testing.T) {
	_, currentPath, backupPath := newExecutableFixture(t)
	require.NoError(t, os.Mkdir(filepath.Dir(backupPath), 0o755))
	require.NoError(t, backupExecutable(currentPath, backupPath))

	current, err := os.Stat(currentPath)
	require.NoError(t, err)
	backup, err := os.Stat(backupPath)
	require.NoError(t, err)
	require.True(t, os.SameFile(current, backup))
}

// The update has to be unpacked next to the real file, because the link may be
// on another file system.
func TestUpdateThroughSymlink(t *testing.T) {
	const version = "alpha-main-1234567"
	_, currentPath, backupPath := newExecutableFixture(t)
	link := linkExecutableFixture(t, currentPath)
	server := newReleaseServer(t, version, []byte("new"))
	currentDir, err := filepath.EvalSymlinks(filepath.Dir(currentPath))
	require.NoError(t, err)
	var checkedDir string
	stubExecutableHooks(t, func(path string) error {
		checkedDir = filepath.Dir(path)
		return nil
	})

	updater := &CoreUpdater{}
	require.NoError(t, updater.update(link, server.URL+"/", server.URL+"/version.txt", false, false))
	require.Equal(t, currentDir, filepath.Dir(checkedDir))
	requireSymlink(t, link, currentPath)
	requireUpdaterFile(t, currentPath, "new")
	requireUpdaterFile(t, backupPath, "old")
	require.NoDirExists(t, filepath.Join(filepath.Dir(link), "aster-backup"))
	require.NoDirExists(t, filepath.Join(filepath.Dir(link), "aster-update"))
}
