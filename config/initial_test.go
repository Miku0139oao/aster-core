package config

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	C "github.com/Miku0139oao/aster-core/constant"
	"github.com/Miku0139oao/aster-core/log"

	"github.com/stretchr/testify/require"
)

func useInitialPaths(t *testing.T, home, configFile string) {
	t.Helper()
	oldHome, oldConfig := C.Path.HomeDir(), C.Path.Config()
	C.SetHomeDir(home)
	C.SetConfig(configFile)
	t.Cleanup(func() {
		C.SetHomeDir(oldHome)
		C.SetConfig(oldConfig)
	})
}

func TestEnsureHomeDirCreatesNoConfig(t *testing.T) {
	home := filepath.Join(t.TempDir(), "parent", "home")
	useInitialPaths(t, home, filepath.Join(home, "config.yaml"))

	require.NoError(t, EnsureHomeDir(home))
	entries, err := os.ReadDir(home)
	require.NoError(t, err)
	require.Empty(t, entries)

	// An existing directory is fine too.
	require.NoError(t, EnsureHomeDir(home))
}

func TestInitCreatesConfigOnce(t *testing.T) {
	home := filepath.Join(t.TempDir(), "home")
	configFile := filepath.Join(home, "config.yaml")
	useInitialPaths(t, home, configFile)

	require.NoError(t, Init(home))
	content, err := os.ReadFile(configFile)
	require.NoError(t, err)
	require.Equal(t, "mixed-port: 7890", string(content))

	require.NoError(t, os.WriteFile(configFile, []byte("mode: direct"), 0o600))
	require.NoError(t, Init(home))
	content, err = os.ReadFile(configFile)
	require.NoError(t, err)
	require.Equal(t, "mode: direct", string(content))
}

func TestInitReportsCreateFailure(t *testing.T) {
	home := t.TempDir()
	configFile := filepath.Join(home, "missing", "config.yaml")
	useInitialPaths(t, home, configFile)

	err := Init(home)
	require.ErrorIs(t, err, os.ErrNotExist)
	require.ErrorContains(t, err, configFile)
	require.NoDirExists(t, filepath.Dir(configFile))
}

// brokenConfigFile fails like a full disk does: in the middle of a write, or
// only when the file is closed.
type brokenConfigFile struct {
	*os.File
	writeErr error
	closeErr error
}

func (f *brokenConfigFile) Write(p []byte) (int, error) {
	if f.writeErr == nil {
		return f.File.Write(p)
	}
	n, err := f.File.Write(p[:len(p)/2])
	if err != nil {
		return n, err
	}
	return n, f.writeErr
}

func (f *brokenConfigFile) Close() error {
	if err := f.File.Close(); err != nil {
		return err
	}
	return f.closeErr
}

func TestInitialConfigWriteFailureRemovesFile(t *testing.T) {
	diskFull := errors.New("disk full")
	for _, tt := range []struct {
		name               string
		writeErr, closeErr error
	}{
		{name: "write", writeErr: diskFull},
		{name: "close", closeErr: diskFull},
	} {
		t.Run(tt.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "config.yaml")
			f, err := os.Create(path)
			require.NoError(t, err)

			err = fillInitialConfig(&brokenConfigFile{File: f, writeErr: tt.writeErr, closeErr: tt.closeErr}, path)
			require.ErrorIs(t, err, diskFull)
			require.ErrorContains(t, err, path)
			require.NoFileExists(t, path)
		})
	}

	t.Run("read-only handle", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "config.yaml")
		require.NoError(t, os.WriteFile(path, nil, 0o600))
		f, err := os.Open(path)
		require.NoError(t, err)

		require.Error(t, fillInitialConfig(f, path))
		require.NoFileExists(t, path)
	})
}

func TestInitFollowsLinkToMissingConfig(t *testing.T) {
	home, data := t.TempDir(), t.TempDir()
	link := filepath.Join(home, "config.yaml")
	target := filepath.Join(data, "real.yaml")
	if err := os.Symlink(target, link); err != nil {
		t.Skipf("symbolic links are not available: %v", err)
	}
	useInitialPaths(t, home, link)

	require.NoError(t, Init(home))
	content, err := os.ReadFile(target)
	require.NoError(t, err)
	require.Equal(t, "mixed-port: 7890", string(content))

	// A failed write removes the created file, not the user's link.
	f, err := os.OpenFile(link, os.O_WRONLY, 0)
	require.NoError(t, err)
	diskFull := errors.New("disk full")
	require.ErrorIs(t, fillInitialConfig(&brokenConfigFile{File: f, writeErr: diskFull}, link), diskFull)
	require.NoFileExists(t, target)
	_, err = os.Lstat(link)
	require.NoError(t, err)
}

func nextInitialConfigEvent(t *testing.T, events <-chan log.Event) log.Event {
	t.Helper()
	timeout := time.After(5 * time.Second)
	for {
		select {
		case event := <-events:
			if strings.Contains(event.Payload, "create a initial config file") {
				return event
			}
		case <-timeout:
			t.Fatal("timed out waiting for the initial config message")
		}
	}
}

func TestInitWarnsAboutChosenConfigPath(t *testing.T) {
	home := t.TempDir()
	events := log.SubscribeLevel(log.INFO)
	t.Cleanup(func() { log.UnSubscribe(events) })

	useInitialPaths(t, home, filepath.Join(home, "config.yaml"))
	require.NoError(t, Init(home))
	require.Equal(t, log.INFO, nextInitialConfigEvent(t, events).LogLevel)

	for _, chosen := range []string{
		filepath.Join(home, "confg.yaml"),
		filepath.Join(t.TempDir(), "config.yaml"),
	} {
		C.SetConfig(chosen)
		require.NoError(t, Init(home))
		event := nextInitialConfigEvent(t, events)
		require.Equal(t, log.WARNING, event.LogLevel)
		require.Contains(t, event.Payload, chosen)
	}
}
