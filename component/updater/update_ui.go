package updater

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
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

type UIUpdater struct {
	externalUIURL  string
	externalUIPath string
	autoDownloadUI bool

	mutex sync.Mutex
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

// downloadUIMutex serializes UI downloads process-wide: every download uses the
// same temporary directory (C.Path.Resolve("downloadUI.tmp")) and may replace
// the same UI directory even when different UIUpdater instances are configured.
var downloadUIMutex sync.Mutex

type uiUpdaterConfig struct {
	externalUIURL  string
	externalUIPath string
	autoDownloadUI bool
}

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
	return cfg
}

func NewUiUpdater(externalUI, externalUIURL, externalUIName string) *UIUpdater {
	cfg := resolveUIUpdaterConfig(externalUI, externalUIURL, externalUIName)
	return &UIUpdater{
		externalUIURL:  cfg.externalUIURL,
		externalUIPath: cfg.externalUIPath,
		autoDownloadUI: cfg.autoDownloadUI,
	}
}

// Reconfigure replaces the download settings in place under the instance lock.
// Configuration reloads use it instead of replacing DefaultUiUpdater so HTTP
// handlers calling DownloadUI cannot race with the pointer swap, and the shared
// download serialization keeps covering the same instance.
func (u *UIUpdater) Reconfigure(externalUI, externalUIURL, externalUIName string) {
	cfg := resolveUIUpdaterConfig(externalUI, externalUIURL, externalUIName)
	u.mutex.Lock()
	u.externalUIURL = cfg.externalUIURL
	u.externalUIPath = cfg.externalUIPath
	u.autoDownloadUI = cfg.autoDownloadUI
	u.mutex.Unlock()
}

// snapshot returns the current download settings. The instance lock is not held
// during the download itself so a configuration reload can reconfigure the
// updater while a download is in flight; downloadUIMutex still serializes the
// downloads themselves.
func (u *UIUpdater) snapshot() (externalUIURL, externalUIPath string, autoDownloadUI bool) {
	u.mutex.Lock()
	defer u.mutex.Unlock()
	return u.externalUIURL, u.externalUIPath, u.autoDownloadUI
}

func (u *UIUpdater) AutoDownloadUI() {
	downloadUIMutex.Lock()
	defer downloadUIMutex.Unlock()
	externalUIURL, externalUIPath, autoDownloadUI := u.snapshot()
	if !autoDownloadUI {
		return
	}
	dirEntries, _ := os.ReadDir(externalUIPath)
	if len(dirEntries) > 0 {
		log.Infoln("UI already exists, skip downloading")
		return
	}
	log.Infoln("External UI downloading ...")
	if err := downloadUISnapshot(externalUIURL, externalUIPath); err != nil {
		log.Errorln("Error downloading UI: %s", err)
	}
}

func (u *UIUpdater) DownloadUI() error {
	downloadUIMutex.Lock()
	defer downloadUIMutex.Unlock()
	externalUIURL, externalUIPath, _ := u.snapshot()
	return downloadUISnapshot(externalUIURL, externalUIPath)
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

func downloadUISnapshot(externalUIURL, externalUIPath string) error {
	data, err := downloadForBytes(externalUIURL)
	if err != nil {
		return fmt.Errorf("can't download file: %w", err)
	}

	tmpDir := C.Path.Resolve("downloadUI.tmp")
	defer os.RemoveAll(tmpDir)

	os.RemoveAll(tmpDir) // cleanup tmp dir before extract
	log.Debugln("extractedFolder: %s", tmpDir)
	err = extract(data, tmpDir)
	if err != nil {
		return fmt.Errorf("can't extract compressed file: %w", err)
	}

	if err = replaceUIAt(tmpDir, externalUIPath); err != nil {
		return err
	}
	return nil
}

// replaceUI stages the extracted UI next to the target directory and swaps it
// into place, so the existing UI stays intact if staging the new files fails.
func (u *UIUpdater) replaceUI(srcDir string) error {
	_, target, _ := u.snapshot()
	return replaceUIAt(srcDir, target)
}

func replaceUIAt(srcDir, target string) error {
	parent := filepath.Dir(target)
	if err := os.MkdirAll(parent, os.ModePerm); err != nil {
		return fmt.Errorf("prepare UI path failed: %w", err)
	}

	stagingDir, err := os.MkdirTemp(parent, ".aster-ui-*")
	if err != nil {
		return fmt.Errorf("prepare UI path failed: %w", err)
	}
	defer os.RemoveAll(stagingDir)

	log.Debugln("moveFolder from %s to %s", srcDir, stagingDir)
	if err = moveDir(srcDir, stagingDir); err != nil {
		return fmt.Errorf("move UI folder failed: %w", err)
	}
	dirEntries, err := os.ReadDir(stagingDir)
	if err != nil {
		return fmt.Errorf("move UI folder failed: %w", err)
	}
	if len(dirEntries) == 0 {
		return fmt.Errorf("move UI folder failed: no UI files found in archive")
	}

	log.Debugln("cleanupFolder: %s", target)
	backupDir := stagingDir + ".old"
	hasOld := false
	if _, err = os.Stat(target); err == nil {
		hasOld = true
		if err = os.Rename(target, backupDir); err != nil {
			return fmt.Errorf("cleanup exist file error: %w", err)
		}
	}
	if err = os.Rename(stagingDir, target); err != nil {
		if hasOld {
			_ = os.Rename(backupDir, target)
		}
		return fmt.Errorf("move UI folder failed: %w", err)
	}
	if hasOld {
		_ = os.RemoveAll(backupDir)
	}
	return nil
}

func unzip(data []byte, dest string) error {
	r, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		return err
	}

	// check whether or not only exists singleRoot dir

	for _, f := range r.File {
		fpath := filepath.Join(dest, f.Name)

		if !inDest(fpath, dest) {
			return fmt.Errorf("invalid file path: %s", fpath)
		}
		info := f.FileInfo()
		if info.IsDir() {
			os.MkdirAll(fpath, os.ModePerm)
			continue
		}
		if info.Mode()&os.ModeSymlink != 0 {
			continue // disallow symlink
		}
		if err = os.MkdirAll(filepath.Dir(fpath), os.ModePerm); err != nil {
			return err
		}
		outFile, err := os.OpenFile(fpath, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, f.Mode().Perm())
		if err != nil {
			return err
		}
		rc, err := f.Open()
		if err != nil {
			return err
		}
		_, err = io.Copy(outFile, rc)
		outFile.Close()
		rc.Close()
		if err != nil {
			return err
		}
	}
	return nil
}

func untgz(data []byte, dest string) error {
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
			if err = os.MkdirAll(filepath.Dir(fpath), os.ModePerm); err != nil {
				return err
			}
			outFile, err := os.OpenFile(fpath, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, os.FileMode(header.Mode).Perm())
			if err != nil {
				return err
			}
			if _, err := io.Copy(outFile, tr); err != nil {
				outFile.Close()
				return err
			}
			outFile.Close()
		}
	}
	return nil
}

func extract(data []byte, dest string) error {
	fileType := detectFileType(data)
	log.Debugln("compression Type: %s", fileType)
	switch fileType {
	case typeZip:
		return unzip(data, dest)
	case typeTarGzip:
		return untgz(data, dest)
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

func moveDir(src string, dst string) error {
	dirEntryList, err := os.ReadDir(src)
	if err != nil {
		return err
	}

	if len(dirEntryList) == 1 && dirEntryList[0].IsDir() {
		src = filepath.Join(src, dirEntryList[0].Name())
		log.Debugln("match the singleRoot: %s", src)
		dirEntryList, err = os.ReadDir(src)
		if err != nil {
			return err
		}
	}

	for _, dirEntry := range dirEntryList {
		srcPath := filepath.Join(src, dirEntry.Name())
		dstPath := filepath.Join(dst, dirEntry.Name())
		err = os.Rename(srcPath, dstPath)
		if err != nil {
			// Fallback for a cross-device rename.
			if isCrossDevice(err) {
				err = copyAll(srcPath, dstPath)
				if err == nil {
					_ = os.RemoveAll(srcPath)
				}
			}
		}
		if err != nil {
			return err
		}
	}
	return nil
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
