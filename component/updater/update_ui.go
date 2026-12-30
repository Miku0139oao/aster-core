package updater

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"strings"
	"sync"

	C "github.com/Miku0139oao/aster-core/constant"
	"github.com/Miku0139oao/aster-core/log"
)

const (
	maxUIDownloadSize  = 64 * 1024 * 1024
	maxUIExtractedSize = 256 * 1024 * 1024
	maxUIEntries       = 20000
)

// Names reserved inside the UI directory while an update replaces its content.
const (
	// uiBackupDirName holds the old content until the new one is in place.
	uiBackupDirName = ".aster-ui-old"
	// uiBackupMarkerName is created inside the backup once it holds all of the
	// old content. From then on, everything next to the backup is new.
	uiBackupMarkerName = ".aster-ui-complete"
	// uiScratchDirName holds data that is never needed again and may be deleted
	// at any time: unfinished copies and the old content after a success.
	uiScratchDirName = ".aster-ui-tmp"
)

var (
	errUITooLarge       = errors.New("extracted files exceed the size limit")
	errUITooManyEntries = errors.New("archive has too many entries")
)

// uiMutex serializes UI updates process-wide: every update uses the same
// temporary directory and may replace the same UI directory, even when different
// UIUpdater instances are configured.
var uiMutex sync.Mutex

// Replaced in tests.
var (
	uiDownloadLimit int64 = maxUIDownloadSize
	uiExtractLimit        = extractBudget{entries: maxUIEntries, bytes: maxUIExtractedSize}
	renameUIEntry         = os.Rename
)

type UIUpdater struct {
	mutex  sync.Mutex // protects config
	config uiUpdaterConfig
}

// uiUpdaterConfig holds the download settings of a UIUpdater.
type uiUpdaterConfig struct {
	externalUIURL  string
	externalUIPath string
	autoDownloadUI bool
}

type compressionType int

const (
	typeUnknown compressionType = iota
	typeZip
	typeTarGzip
)

func (t compressionType) String() string {
	switch t {
	case typeZip:
		return "zip"
	case typeTarGzip:
		return "tar.gz"
	default:
		return "unknown"
	}
}

// DefaultUiUpdater is the process-wide UI updater. Configuration reloads must
// call Reconfigure instead of replacing this pointer so HTTP handlers reading
// it stay race-free.
var DefaultUiUpdater = &UIUpdater{}

func resolveUIUpdaterConfig(externalUI, externalUIURL, externalUIName string) uiUpdaterConfig {
	cfg := uiUpdaterConfig{}
	// checkout externalUI exist
	if externalUI != "" {
		cfg.autoDownloadUI = true
		cfg.externalUIPath = C.Path.Resolve(externalUI)
	} else {
		// default externalUI path
		cfg.externalUIPath = path.Join(C.Path.HomeDir(), "ui")
	}

	// checkout UIpath/name exist
	if externalUIName != "" {
		cfg.autoDownloadUI = true
		cfg.externalUIPath = path.Join(cfg.externalUIPath, externalUIName)
	}

	if externalUIURL != "" {
		cfg.externalUIURL = externalUIURL
	}

	if cfg.autoDownloadUI {
		if err := cfg.checkPath(); err != nil {
			log.Errorln("External UI updates are disabled: %s", err)
			cfg.autoDownloadUI = false
		}
	}
	return cfg
}

func NewUiUpdater(externalUI, externalUIURL, externalUIName string) *UIUpdater {
	return &UIUpdater{config: resolveUIUpdaterConfig(externalUI, externalUIURL, externalUIName)}
}

// Reconfigure replaces the download settings in place under the instance lock.
// Configuration reloads use it instead of replacing DefaultUiUpdater so HTTP
// handlers calling DownloadUI cannot race with the pointer swap.
func (u *UIUpdater) Reconfigure(externalUI, externalUIURL, externalUIName string) {
	config := resolveUIUpdaterConfig(externalUI, externalUIURL, externalUIName)
	u.mutex.Lock()
	defer u.mutex.Unlock()
	u.config = config
}

// snapshot returns the current download settings. The instance lock is not held
// during the download itself, so a configuration reload never waits for one;
// uiMutex still serializes the downloads themselves.
func (u *UIUpdater) snapshot() uiUpdaterConfig {
	u.mutex.Lock()
	defer u.mutex.Unlock()
	return u.config
}

// checkPath refuses a target directory that holds the configuration, because an
// update replaces everything inside the target directory.
func (c uiUpdaterConfig) checkPath() error {
	if C.Path.ContainsCoreFiles(c.externalUIPath) {
		return fmt.Errorf("UI directory %q contains the configuration directory, use a directory of its own, for example `external-ui: ui`", c.externalUIPath)
	}
	return nil
}

// AutoDownloadUI downloads the UI when its directory is empty. It may take as
// long as the download and is safe to call from any goroutine; updates of all
// updaters run one after another.
func (u *UIUpdater) AutoDownloadUI() {
	uiMutex.Lock()
	defer uiMutex.Unlock()
	config := u.snapshot()
	if !config.autoDownloadUI {
		return
	}

	if err := config.checkPath(); err != nil {
		log.Errorln("External UI is not updated: %s", err)
		return
	}
	// An interrupted update leaves files behind that must not count as a UI.
	if err := recoverUI(config.externalUIPath); err != nil {
		log.Errorln("Error restoring the previous UI: %s", err)
		return
	}
	names, err := uiEntries(config.externalUIPath)
	if err != nil && !os.IsNotExist(err) {
		log.Errorln("Error reading the UI directory: %s", err)
		return
	}
	if len(names) > 0 {
		log.Infoln("UI already exists, skip downloading")
		return
	}
	log.Infoln("External UI downloading ...")
	if err = config.downloadUI(); err != nil {
		log.Errorln("Error downloading UI: %s", err)
	}
}

func (u *UIUpdater) DownloadUI() error {
	uiMutex.Lock()
	defer uiMutex.Unlock()
	return u.snapshot().downloadUI()
}

func detectFileType(data []byte) compressionType {
	if len(data) < 4 {
		return typeUnknown
	}

	// Zip: 0x50 0x4B 0x03 0x04
	if data[0] == 0x50 && data[1] == 0x4B && data[2] == 0x03 && data[3] == 0x04 {
		return typeZip
	}

	// GZip: 0x1F 0x8B
	if data[0] == 0x1F && data[1] == 0x8B {
		return typeTarGzip
	}

	return typeUnknown
}

// downloadUI requires uiMutex. The existing UI is kept unless the new one could
// be put in place completely.
func (c uiUpdaterConfig) downloadUI() error {
	if err := c.checkPath(); err != nil {
		return err
	}
	if err := recoverUI(c.externalUIPath); err != nil {
		return fmt.Errorf("restore previous UI: %w", err)
	}

	data, err := downloadForBytes(c.externalUIURL, uiDownloadLimit)
	if err != nil {
		return fmt.Errorf("can't download file: %w", err)
	}

	tmpDir := C.Path.Resolve("downloadUI.tmp")
	defer os.RemoveAll(tmpDir)

	os.RemoveAll(tmpDir) // cleanup tmp dir before extract
	log.Debugln("extractedFolder: %s", tmpDir)
	budget := uiExtractLimit
	err = extract(data, tmpDir, &budget)
	if err != nil {
		return fmt.Errorf("can't extract compressed file: %w", err)
	}

	err = c.prepareUIPath()
	if err != nil {
		return fmt.Errorf("prepare UI path failed: %w", err)
	}

	log.Debugln("moveFolder from %s to %s", tmpDir, c.externalUIPath)
	err = swapUI(tmpDir, c.externalUIPath) // move files from tmp to target
	if err != nil {
		return fmt.Errorf("move UI folder failed: %w", err)
	}
	return nil
}

func (c uiUpdaterConfig) prepareUIPath() error {
	if _, err := os.Stat(c.externalUIPath); os.IsNotExist(err) {
		log.Infoln("dir %s does not exist, creating", c.externalUIPath)
		return os.MkdirAll(c.externalUIPath, os.ModePerm)
	}
	return nil
}

// extractBudget is what an archive may still use. All entries share it.
type extractBudget struct {
	entries int
	bytes   int64
}

func (b *extractBudget) addEntry() error {
	if b.entries <= 0 {
		return errUITooManyEntries
	}
	b.entries--
	return nil
}

// copyFrom copies src to dst. It counts the bytes that are really produced,
// because the sizes declared in an archive cannot be trusted.
func (b *extractBudget) copyFrom(dst io.Writer, src io.Reader) error {
	n, err := io.Copy(dst, io.LimitReader(src, b.bytes+1))
	if err != nil {
		return err
	}
	if n > b.bytes {
		return errUITooLarge
	}
	b.bytes -= n
	return nil
}

func (b *extractBudget) writeFile(fpath string, src io.Reader, mode os.FileMode) (err error) {
	if err = os.MkdirAll(filepath.Dir(fpath), os.ModePerm); err != nil {
		return err
	}
	outFile, err := os.OpenFile(fpath, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, mode)
	if err != nil {
		return err
	}
	defer func() {
		if closeErr := outFile.Close(); closeErr != nil && err == nil {
			err = closeErr
		}
	}()
	return b.copyFrom(outFile, src)
}

func unzip(data []byte, dest string, budget *extractBudget) error {
	r, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		return err
	}

	// check whether or not only exists singleRoot dir

	for _, f := range r.File {
		if err = budget.addEntry(); err != nil {
			return err
		}
		fpath := filepath.Join(dest, f.Name)

		if !inDest(fpath, dest) {
			return fmt.Errorf("invalid file path: %s", fpath)
		}
		info := f.FileInfo()
		if info.IsDir() {
			if err = os.MkdirAll(fpath, os.ModePerm); err != nil {
				return err
			}
			continue
		}
		if info.Mode()&os.ModeSymlink != 0 {
			continue // disallow symlink
		}
		rc, err := f.Open()
		if err != nil {
			return err
		}
		err = budget.writeFile(fpath, rc, f.Mode().Perm())
		rc.Close()
		if err != nil {
			return err
		}
	}
	return nil
}

func untgz(data []byte, dest string, budget *extractBudget) error {
	gzr, err := gzip.NewReader(bytes.NewReader(data))
	if err != nil {
		return err
	}
	defer gzr.Close()

	tr := tar.NewReader(gzr)

	for {
		header, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return err
		}
		if err = budget.addEntry(); err != nil {
			return err
		}

		fpath := filepath.Join(dest, header.Name)

		if !inDest(fpath, dest) {
			return fmt.Errorf("invalid file path: %s", fpath)
		}

		switch header.Typeflag {
		case tar.TypeDir:
			if err = os.MkdirAll(fpath, os.FileMode(header.Mode)); err != nil {
				return err
			}
		case tar.TypeReg:
			if err = budget.writeFile(fpath, tr, os.FileMode(header.Mode).Perm()); err != nil {
				return err
			}
		default:
			// Skipped entries still have to be decompressed, so they count too.
			if err = budget.copyFrom(io.Discard, tr); err != nil {
				return err
			}
		}
	}
	return nil
}

func extract(data []byte, dest string, budget *extractBudget) error {
	if err := os.MkdirAll(dest, os.ModePerm); err != nil {
		return err
	}
	fileType := detectFileType(data)
	log.Debugln("compression Type: %s", fileType)
	switch fileType {
	case typeZip:
		return unzip(data, dest, budget)
	case typeTarGzip:
		return untgz(data, dest, budget)
	default:
		return fmt.Errorf("unknown or unsupported file type")
	}
}

func cleanTarPath(path string) string {
	// remove prefix ./ or ../
	path = strings.TrimPrefix(path, "./")
	path = strings.TrimPrefix(path, "../")

	// normalize path
	path = filepath.Clean(path)

	// transfer delimiters to system std
	path = filepath.FromSlash(path)

	// remove prefix path delimiters
	path = strings.TrimPrefix(path, string(os.PathSeparator))

	return path
}

// uiEntries lists the names in dir without the ones reserved for updates.
func uiEntries(dir string) ([]string, error) {
	dirEntryList, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	names := make([]string, 0, len(dirEntryList))
	for _, dirEntry := range dirEntryList {
		switch name := dirEntry.Name(); name {
		case uiBackupDirName, uiBackupMarkerName, uiScratchDirName:
		default:
			names = append(names, name)
		}
	}
	return names, nil
}

// archiveRoot returns the directory with the actual content. Repository archives
// wrap everything in a single top-level directory.
func archiveRoot(dir string) (string, error) {
	dirEntryList, err := os.ReadDir(dir)
	if err != nil {
		return "", err
	}
	if len(dirEntryList) == 1 && dirEntryList[0].IsDir() {
		dir = filepath.Join(dir, dirEntryList[0].Name())
		log.Debugln("match the singleRoot: %s", dir)
	}
	return dir, nil
}

// swapUI replaces the content of uiDir with the content of newDir, or leaves it
// as it was when an error is returned. uiDir itself is never renamed or removed:
// it may be a mount point, a symbolic link, or inside a read-only directory.
func swapUI(newDir, uiDir string) (err error) {
	newDir, err = archiveRoot(newDir)
	if err != nil {
		return err
	}
	newNames, err := uiEntries(newDir)
	if err != nil {
		return err
	}
	if len(newNames) == 0 {
		return errors.New("archive contains no files")
	}
	oldNames, err := uiEntries(uiDir)
	if err != nil {
		return err
	}

	backupDir := filepath.Join(uiDir, uiBackupDirName)
	scratchDir := filepath.Join(uiDir, uiScratchDirName)
	if err = os.Mkdir(backupDir, 0o755); err != nil {
		return err
	}
	defer func() {
		if err == nil {
			return
		}
		if restoreErr := restoreUI(uiDir); restoreErr != nil {
			err = errors.Join(err, fmt.Errorf("restore previous UI: %w", restoreErr))
		}
	}()

	for _, name := range oldNames {
		if err = moveUIEntry(filepath.Join(uiDir, name), filepath.Join(backupDir, name), scratchDir); err != nil {
			return fmt.Errorf("set aside old files: %w", err)
		}
	}
	if err = os.WriteFile(filepath.Join(backupDir, uiBackupMarkerName), nil, 0o600); err != nil {
		return err
	}
	for _, name := range newNames {
		if err = moveUIEntry(filepath.Join(newDir, name), filepath.Join(uiDir, name), scratchDir); err != nil {
			return fmt.Errorf("move new files: %w", err)
		}
	}

	// This rename completes the update. Deleting the backup in place could be
	// interrupted, and the rest of it would then be restored over the new UI.
	if err = renameUIEntry(backupDir, scratchDir); err != nil {
		return fmt.Errorf("discard old files: %w", err)
	}
	if removeErr := os.RemoveAll(scratchDir); removeErr != nil {
		log.Warnln("remove old UI files: %s", removeErr)
	}
	return nil
}

// recoverUI cleans up after an update that was interrupted, for example by a
// power loss. It does nothing when there is no such update.
func recoverUI(uiDir string) error {
	if err := os.RemoveAll(filepath.Join(uiDir, uiScratchDirName)); err != nil {
		return err
	}
	if _, err := os.Lstat(filepath.Join(uiDir, uiBackupDirName)); err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	log.Warnln("the last UI update was interrupted, restoring the previous files")
	return restoreUI(uiDir)
}

// restoreUI moves the content of the backup directory back into uiDir. Entries
// that cannot be moved stay in the backup for the next attempt.
func restoreUI(uiDir string) error {
	backupDir := filepath.Join(uiDir, uiBackupDirName)
	scratchDir := filepath.Join(uiDir, uiScratchDirName)

	marker := filepath.Join(backupDir, uiBackupMarkerName)
	if _, err := os.Lstat(marker); err == nil {
		newNames, err := uiEntries(uiDir)
		if err != nil {
			return err
		}
		for _, name := range newNames {
			if err = os.RemoveAll(filepath.Join(uiDir, name)); err != nil {
				return err
			}
		}
		// Old files return to uiDir below, so it no longer holds only new ones.
		if err = os.Remove(marker); err != nil {
			return err
		}
	} else if !os.IsNotExist(err) {
		return err
	}

	oldNames, err := uiEntries(backupDir)
	if err != nil {
		return err
	}
	var errs []error
	for _, name := range oldNames {
		target := filepath.Join(uiDir, name)
		// Without the marker, an entry that exists in both places was copied to
		// the backup completely but not yet removed completely.
		if err = os.RemoveAll(target); err == nil {
			err = moveUIEntry(filepath.Join(backupDir, name), target, scratchDir)
		}
		if err != nil {
			errs = append(errs, err)
		}
	}
	if len(errs) > 0 {
		return errors.Join(errs...)
	}
	return os.Remove(backupDir)
}

// moveUIEntry moves a file or directory. A rename is not always possible: the
// temporary directory may be on another file system, and overlayfs refuses to
// rename directories that come from an image layer. The fallback copies to
// scratchDir first, so dst never holds an incomplete copy.
func moveUIEntry(src, dst, scratchDir string) error {
	err := renameUIEntry(src, dst)
	if err == nil || !isCrossDevice(err) {
		return err
	}
	if err = os.RemoveAll(scratchDir); err != nil {
		return err
	}
	if err = copyAll(src, scratchDir); err == nil {
		err = renameUIEntry(scratchDir, dst)
	}
	if err != nil {
		return errors.Join(err, os.RemoveAll(scratchDir))
	}
	return os.RemoveAll(src)
}

// copyAll copy the src path and any children it contains to dst
// modify from [os.CopyFS]
func copyAll(src, dst string) error {
	return filepath.Walk(src, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		fpath, err := filepath.Rel(src, path)
		if err != nil {
			return err
		}
		newPath := filepath.Join(dst, fpath)

		switch info.Mode().Type() {
		case os.ModeDir:
			return os.MkdirAll(newPath, info.Mode().Perm())
		case os.ModeSymlink:
			target, err := os.Readlink(path)
			if err != nil {
				return err
			}
			return os.Symlink(target, newPath)
		case 0:
			r, err := os.Open(path)
			if err != nil {
				return err
			}
			defer r.Close()
			w, err := os.OpenFile(newPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, info.Mode().Perm())
			if err != nil {
				return err
			}

			if _, err := io.Copy(w, r); err != nil {
				w.Close()
				return &os.PathError{Op: "Copy", Path: newPath, Err: err}
			}
			return w.Close()
		default:
			return &os.PathError{Op: "CopyFS", Path: path, Err: os.ErrInvalid}
		}
	})
}

func inDest(fpath, dest string) bool {
	if rel, err := filepath.Rel(dest, fpath); err == nil {
		if filepath.IsLocal(rel) {
			return true
		}
	}
	return false
}
