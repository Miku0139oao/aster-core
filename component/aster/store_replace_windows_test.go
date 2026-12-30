package aster

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"golang.org/x/sys/windows"
)

// holdStoreFile opens path the way a scanner does, without sharing delete
// access, and returns a function that closes it.
func holdStoreFile(t *testing.T, path string) func() {
	t.Helper()
	name, err := windows.UTF16PtrFromString(path)
	require.NoError(t, err)
	handle, err := windows.CreateFile(name, windows.GENERIC_READ, windows.FILE_SHARE_READ, nil, windows.OPEN_EXISTING, windows.FILE_ATTRIBUTE_NORMAL, 0)
	require.NoError(t, err)
	open := true
	release := func() {
		if open {
			open = false
			_ = windows.CloseHandle(handle)
		}
	}
	t.Cleanup(release)
	return release
}

func newStoreReplaceFiles(t *testing.T) (source, target string) {
	t.Helper()
	dir := t.TempDir()
	source, target = filepath.Join(dir, "state.json.tmp"), filepath.Join(dir, "state.json")
	require.NoError(t, os.WriteFile(source, []byte("new"), 0o600))
	require.NoError(t, os.WriteFile(target, []byte("old"), 0o600))
	return source, target
}

func TestReplaceStoreFileWaitsForBusyFile(t *testing.T) {
	for _, held := range []string{"source", "target"} {
		t.Run(held, func(t *testing.T) {
			source, target := newStoreReplaceFiles(t)
			path := source
			if held == "target" {
				path = target
			}
			release := holdStoreFile(t, path)

			attempts := 0
			require.NoError(t, retryStoreReplace(storeReplaceTimeout, func() error {
				attempts++
				err := windows.Rename(source, target)
				if attempts == 1 {
					require.Error(t, err)
					release()
				}
				return err
			}))
			require.Greater(t, attempts, 1)
			data, err := os.ReadFile(target)
			require.NoError(t, err)
			require.Equal(t, "new", string(data))
		})
	}
}

func TestReplaceStoreFileStopsAtTimeout(t *testing.T) {
	source, target := newStoreReplaceFiles(t)
	holdStoreFile(t, target)

	attempts := 0
	err := retryStoreReplace(500*time.Millisecond, func() error {
		attempts++
		return windows.Rename(source, target)
	})
	require.Error(t, err)
	require.True(t, isStoreFileBusy(err))
	require.Greater(t, attempts, 1)
	data, err := os.ReadFile(target)
	require.NoError(t, err)
	require.Equal(t, "old", string(data))
}

func TestReplaceStoreFileDoesNotRetryOtherErrors(t *testing.T) {
	dir := t.TempDir()
	attempts := 0
	err := retryStoreReplace(storeReplaceTimeout, func() error {
		attempts++
		return windows.Rename(filepath.Join(dir, "missing"), filepath.Join(dir, "state.json"))
	})
	require.ErrorIs(t, err, os.ErrNotExist)
	require.Equal(t, 1, attempts)
}
