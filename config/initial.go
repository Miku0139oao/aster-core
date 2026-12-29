package config

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"

	C "github.com/Miku0139oao/aster-core/constant"
	"github.com/Miku0139oao/aster-core/log"
)

const (
	// The configuration directory and file hold credentials, so new ones are
	// only accessible to their owner. Existing ones keep their permissions.
	newHomeDirMode    os.FileMode = 0o700
	newConfigFileMode os.FileMode = 0o600

	initialConfigName    = "config.yaml"
	initialConfigContent = `mixed-port: 7890`
)

// Init prepare necessary files
func Init(dir string) error {
	if err := EnsureHomeDir(dir); err != nil {
		return err
	}

	// initial config.yaml
	path := C.Path.Config()
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		return nil
	}
	if absolutePath(path) == absolutePath(filepath.Join(dir, initialConfigName)) {
		log.Infoln("Can't find config, create a initial config file")
	} else {
		// A path chosen by the user is more likely mistyped than new.
		log.Warnln("Can't find config %s, create a initial config file", absolutePath(path))
	}
	return createInitialConfig(path)
}

// EnsureHomeDir creates the configuration directory when it does not exist. A
// configuration check needs only this part of Init: geo databases may have to be
// downloaded into the directory, but no configuration file may be created.
func EnsureHomeDir(dir string) error {
	if _, err := os.Stat(dir); os.IsNotExist(err) {
		if err := os.MkdirAll(dir, newHomeDirMode); err != nil {
			return fmt.Errorf("can't create config directory %s: %w", dir, err)
		}
	}
	return nil
}

func absolutePath(path string) string {
	if abs, err := filepath.Abs(path); err == nil {
		return abs
	}
	return filepath.Clean(path)
}

func createInitialConfig(path string) error {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, newConfigFileMode)
	if errors.Is(err, os.ErrExist) {
		if _, statErr := os.Stat(path); statErr == nil {
			// Someone else created the file in the meantime, leave it alone.
			return nil
		}
		// A symbolic link to a missing file: create the file it points to.
		f, err = os.OpenFile(path, os.O_CREATE|os.O_WRONLY, newConfigFileMode)
	}
	if err != nil {
		return fmt.Errorf("can't create file %s: %w", path, err)
	}
	return fillInitialConfig(f, path)
}

// fillInitialConfig writes the initial configuration to f, the file just created
// at path, and closes it. The file is removed again when that fails, otherwise
// the next start would take the incomplete file for the user's configuration.
func fillInitialConfig(f io.WriteCloser, path string) error {
	_, err := f.Write([]byte(initialConfigContent))
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err == nil {
		return nil
	}

	created := path
	if resolved, resolveErr := filepath.EvalSymlinks(path); resolveErr == nil {
		created = resolved // keep a symbolic link that was there before
	}
	if removeErr := os.Remove(created); removeErr != nil {
		return fmt.Errorf("can't write file %s: %w (removing it failed too: %v)", path, err, removeErr)
	}
	return fmt.Errorf("can't write file %s: %w", path, err)
}
