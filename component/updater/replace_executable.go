package updater

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/Miku0139oao/aster-core/log"
)

const (
	// executableCheckTimeout is generous because slow routers may need many
	// seconds to load the executable from flash.
	executableCheckTimeout = 30 * time.Second
	// maxCheckOutput bounds how much output of a failed check is reported.
	maxCheckOutput = 512
)

// Replaced in tests, which must not run external programs.
var (
	renameExecutable = os.Rename
	linkExecutable   = os.Link
	checkExecutable  = runExecutableVersion
	signExecutable   = codesignExecutable
)

// replaceExecutable installs newPath as currentPath and keeps the old file as
// backupPath. All three have to be on the same file system. The new file is
// flushed to disk and started once before anything is touched, and currentPath
// still holds the old file when an error is returned. A symbolic link at
// currentPath is kept; the file it points to is replaced.
func replaceExecutable(newPath, currentPath, backupPath string, mode os.FileMode) error {
	currentPath, err := filepath.EvalSymlinks(currentPath)
	if err != nil {
		return fmt.Errorf("resolve current executable: %w", err)
	}
	if err = prepareExecutable(newPath, mode); err != nil {
		return fmt.Errorf("prepare new executable: %w", err)
	}
	if err = checkExecutable(newPath); err != nil {
		return fmt.Errorf("check new executable: %w", err)
	}
	if err = os.MkdirAll(filepath.Dir(backupPath), 0o755); err != nil {
		return fmt.Errorf("create backup directory: %w", err)
	}

	log.Infoln("updater: replacing %s, keeping the old file as %s", currentPath, backupPath)
	if runtime.GOOS == "windows" {
		return replaceByTwoRenames(newPath, currentPath, backupPath)
	}
	return replaceByOneRename(newPath, currentPath, backupPath)
}

// prepareExecutable signs path if needed, gives it exactly the requested mode
// and flushes it to disk.
func prepareExecutable(path string, mode os.FileMode) (err error) {
	// Signing and flushing need write access, which the final mode may not grant.
	if err = os.Chmod(path, 0o700); err != nil {
		return err
	}
	signExecutable(path)

	file, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		return err
	}
	defer func() {
		if closeErr := file.Close(); closeErr != nil && err == nil {
			err = closeErr
		}
	}()
	// The mode given when the file was created has been reduced by the umask.
	if err = os.Chmod(path, mode); err != nil {
		return err
	}
	return file.Sync()
}

func codesignExecutable(path string) {
	if runtime.GOOS != "darwin" {
		return
	}
	if err := exec.Command("/usr/bin/codesign", "--sign", "-", path).Run(); err != nil {
		log.Warnln("codesign failed: %v", err)
	}
}

// runExecutableVersion makes sure that path can run on this machine. Printing
// the version does not read or write any configuration.
func runExecutableVersion(path string) error {
	ctx, cancel := context.WithTimeout(context.Background(), executableCheckTimeout)
	defer cancel()

	cmd := exec.CommandContext(ctx, path, "-v")
	cmd.WaitDelay = time.Second
	output, err := cmd.CombinedOutput()
	if err == nil {
		return nil
	}
	name := filepath.Base(path)
	if ctx.Err() != nil {
		return fmt.Errorf("%s -v did not finish within %s", name, executableCheckTimeout)
	}
	message := strings.TrimSpace(string(output))
	if message == "" {
		return fmt.Errorf("run %s -v: %w", name, err)
	}
	if len(message) > maxCheckOutput {
		message = message[:maxCheckOutput]
	}
	return fmt.Errorf("run %s -v: %w: %s", name, err, message)
}

// replaceByOneRename renames newPath over currentPath in a single step, so there
// is no moment without a complete executable. Unix systems allow this while the
// old file is running.
func replaceByOneRename(newPath, currentPath, backupPath string) error {
	if err := backupExecutable(currentPath, backupPath); err != nil {
		return fmt.Errorf("back up current executable: %w", err)
	}
	if err := renameExecutable(newPath, currentPath); err != nil {
		return fmt.Errorf("install new executable: %w", err)
	}
	return nil
}

// replaceByTwoRenames moves the current executable away first, because Windows
// allows renaming a running executable but not replacing it. The old file is
// moved back when the new one cannot be installed.
func replaceByTwoRenames(newPath, currentPath, backupPath string) error {
	if err := renameExecutable(currentPath, backupPath); err != nil {
		return fmt.Errorf("back up current executable: %w", err)
	}
	err := renameExecutable(newPath, currentPath)
	if err == nil {
		return nil
	}
	err = fmt.Errorf("install new executable: %w", err)
	if restoreErr := renameExecutable(backupPath, currentPath); restoreErr != nil {
		return errors.Join(err, fmt.Errorf("restore old executable from %s: %w", backupPath, restoreErr))
	}
	return err
}

// backupExecutable prefers a hard link, which needs no additional space, and
// copies the file where links are not supported.
func backupExecutable(currentPath, backupPath string) error {
	if err := os.Remove(backupPath); err != nil && !os.IsNotExist(err) {
		return err
	}
	linkErr := linkExecutable(currentPath, backupPath)
	if linkErr == nil {
		return nil
	}
	log.Debugln("updater: hard link failed, copying the executable: %v", linkErr)
	return copyExecutable(currentPath, backupPath)
}

// copyExecutable copies src to dst, which must not exist. An incomplete dst is
// removed.
func copyExecutable(src, dst string) (err error) {
	source, err := os.Open(src)
	if err != nil {
		return err
	}
	defer source.Close()
	info, err := source.Stat()
	if err != nil {
		return err
	}

	target, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o700)
	if err != nil {
		return err
	}
	defer func() {
		if closeErr := target.Close(); closeErr != nil && err == nil {
			err = closeErr
		}
		if err != nil {
			err = errors.Join(err, os.Remove(dst))
		}
	}()
	if _, err = io.Copy(target, source); err != nil {
		return err
	}
	if err = os.Chmod(dst, info.Mode()); err != nil {
		return err
	}
	return target.Sync()
}
