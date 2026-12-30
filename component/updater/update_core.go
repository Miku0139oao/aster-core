package updater

import (
	"archive/zip"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Miku0139oao/aster-core/component/ca"
	mihomoHttp "github.com/Miku0139oao/aster-core/component/http"
	C "github.com/Miku0139oao/aster-core/constant"
	"github.com/Miku0139oao/aster-core/constant/features"
	"github.com/Miku0139oao/aster-core/log"

	"github.com/metacubex/http"
	"golang.org/x/mod/semver"
)

const (
	baseReleaseURL    = "https://github.com/Miku0139oao/aster-core/releases/latest/download/"
	versionReleaseURL = "https://github.com/Miku0139oao/aster-core/releases/latest/download/version.txt"

	baseAlphaURL    = "https://github.com/Miku0139oao/aster-core/releases/download/Prerelease-main/"
	versionAlphaURL = "https://github.com/Miku0139oao/aster-core/releases/download/Prerelease-main/version.txt"

	// MaxPackageFileSize is a maximum package file length in bytes. The largest
	// package whose size is limited by this constant currently has the size of
	// approximately 34 MiB.
	MaxPackageFileSize  = 64 * 1024 * 1024
	maxMetadataFileSize = 1024 * 1024
)

const (
	// updateDirName starts the name of the temporary directory of an update. A
	// random number follows it; earlier versions used the name on its own.
	updateDirName = "aster-update"

	// interruptedUpdateAge is far longer than an update can take, so that a
	// directory of that age does not belong to one that is still running.
	interruptedUpdateAge = time.Hour
)

const (
	ReleaseChannel = "release"
	AlphaChannel   = "alpha"
)

// CoreUpdater is the Aster Core updater.
// modify from https://github.com/AdguardTeam/AdGuardHome/blob/595484e0b3fb4c457f9bb727a6b94faa78a66c5f/internal/updater/updater.go
type CoreUpdater struct {
	mu sync.Mutex
}

var DefaultCoreUpdater = CoreUpdater{}

func (u *CoreUpdater) CoreBaseName() string {
	if C.ReleaseAsset != "" {
		return C.ReleaseAsset
	}
	return coreBaseName(runtime.GOOS, runtime.GOARCH, features.GOARM, features.GOMIPS, features.GOAMD64)
}

// coreBaseName returns the release asset that matches a build for the given
// target.
func coreBaseName(goos, goarch, goarm, gomips, goamd64 string) string {
	switch goarch {
	case "arm":
		return fmt.Sprintf("aster-core-%s-%sv%s", goos, goarch, goarm)
	case "arm64":
		if goos == "android" {
			return fmt.Sprintf("aster-core-%s-%s-v8", goos, goarch)
		}
		return fmt.Sprintf("aster-core-%s-%s", goos, goarch)
	case "mips", "mipsle":
		return fmt.Sprintf("aster-core-%s-%s-%s", goos, goarch, gomips)
	case "amd64":
		if goos == "android" {
			// Android has a single amd64 asset without a microarchitecture level.
			return fmt.Sprintf("aster-core-%s-%s", goos, goarch)
		}
		return fmt.Sprintf("aster-core-%s-%s-%s", goos, goarch, goamd64)
	default:
		return fmt.Sprintf("aster-core-%s-%s", goos, goarch)
	}
}

// useReleaseChannel reports whether an update comes from the latest stable
// release instead of the rolling prerelease. Without an explicit channel, every
// version starting with "alpha", such as alpha-main-<commit> or
// alpha-openwrt-<date>, stays on the prerelease.
func useReleaseChannel(channel, currentVersion string) bool {
	switch strings.ToLower(channel) {
	case ReleaseChannel:
		return true
	case AlphaChannel:
		return false
	default: // auto
		return !strings.HasPrefix(currentVersion, "alpha")
	}
}

func (u *CoreUpdater) Update(currentExePath string, channel string, force bool) (err error) {
	u.mu.Lock()
	defer u.mu.Unlock()

	if useReleaseChannel(channel, C.Version) {
		return u.update(currentExePath, baseReleaseURL, versionReleaseURL, true, force)
	}
	return u.update(currentExePath, baseAlphaURL, versionAlphaURL, false, force)
}

func (u *CoreUpdater) update(currentExePath, baseURL, versionURL string, isRelease, force bool) (err error) {
	info, err := os.Stat(currentExePath)
	if err != nil {
		return fmt.Errorf("check currentExePath %q: %w", currentExePath, err)
	}
	// Work next to the real file: a rename cannot cross file systems, and a
	// symbolic link may point to another one.
	currentExePath, err = filepath.EvalSymlinks(currentExePath)
	if err != nil {
		return fmt.Errorf("resolve currentExePath: %w", err)
	}

	latestVersion, err := u.getLatestVersion(versionURL)
	if err != nil {
		return fmt.Errorf("get latest version: %w", err)
	}
	log.Infoln("current version %s, latest version %s", C.Version, latestVersion)

	if isRelease {
		if err = validateReleaseUpdate(C.Version, latestVersion, force); err != nil {
			return fmt.Errorf("update error: %w", err)
		}
	}

	if latestVersion == C.Version && !force {
		// don't change this output, some downstream dependencies on the upgrader's output fields
		return fmt.Errorf("update error: already using latest version %s", C.Version)
	}

	defer func() {
		if err != nil {
			log.Errorln("updater: failed: %v", err)
		} else {
			log.Infoln("updater: finished")
		}
	}()

	// ---- prepare ----
	packageName := u.CoreBaseName() + "-" + latestVersion
	if runtime.GOOS == "windows" {
		packageName = packageName + ".zip"
	} else {
		packageName = packageName + ".gz"
	}
	packageURL := baseURL + packageName
	log.Infoln("updater: updating using url: %s", packageURL)
	expectedChecksum, err := u.getPackageChecksum(baseURL+"checksums.txt", packageName)
	if err != nil {
		return fmt.Errorf("get package checksum: %w", err)
	}

	workDir := filepath.Dir(currentExePath)
	backupDir := filepath.Join(workDir, "aster-backup")
	u.cleanInterrupted(workDir)
	// Use a unique directory per run so a leftover directory from a crashed
	// update can never block subsequent attempts.
	updateDir, err := os.MkdirTemp(workDir, updateDirName+"-")
	if err != nil {
		return fmt.Errorf("prepare update dir: %w", err)
	}
	defer u.clean(updateDir)
	packagePath := filepath.Join(updateDir, packageName)
	backupExePath := filepath.Join(backupDir, filepath.Base(currentExePath))

	err = u.download(packagePath, packageURL)
	if err != nil {
		return fmt.Errorf("downloading: %w", err)
	}
	if err = verifyPackageChecksum(packagePath, expectedChecksum); err != nil {
		return fmt.Errorf("verify package checksum: %w", err)
	}

	updateExePath, err := u.unpack(updateDir, packagePath, info.Mode())
	if err != nil {
		return fmt.Errorf("unpacking: %w", err)
	}
	// Free the space before the backup may need it.
	if removeErr := os.Remove(packagePath); removeErr != nil {
		log.Warnln("updater: remove package: %v", removeErr)
	}

	err = replaceExecutable(updateExePath, currentExePath, backupExePath, info.Mode())
	if err != nil {
		return fmt.Errorf("replacing: %w", err)
	}

	return nil
}

func (u *CoreUpdater) getLatestVersion(versionURL string) (version string, err error) {
	body, err := u.getMetadata(versionURL)
	if err != nil {
		return "", err
	}
	version = strings.TrimRight(string(body), "\r\n")
	if version == "" || strings.TrimSpace(version) != version || strings.ContainsAny(version, `/\\`) || strings.Contains(version, "..") {
		return "", fmt.Errorf("invalid release version %q", version)
	}
	return version, nil
}

func validateReleaseUpdate(currentVersion, latestVersion string, force bool) error {
	latestSemver := latestVersion
	if !strings.HasPrefix(latestSemver, "v") {
		latestSemver = "v" + latestSemver
	}
	if !semver.IsValid(latestSemver) || semver.Canonical(latestSemver) != latestSemver || semver.Prerelease(latestSemver) != "" {
		return fmt.Errorf("invalid stable release version %q", latestVersion)
	}

	currentSemver := currentVersion
	if !strings.HasPrefix(currentSemver, "v") {
		currentSemver = "v" + currentSemver
	}
	if !semver.IsValid(currentSemver) || force {
		return nil
	}
	if semver.Compare(latestSemver, currentSemver) < 0 {
		return fmt.Errorf("refusing to downgrade from %s to %s without force", currentVersion, latestVersion)
	}
	return nil
}

func (u *CoreUpdater) getPackageChecksum(checksumURL, packageName string) ([sha256.Size]byte, error) {
	body, err := u.getMetadata(checksumURL)
	if err != nil {
		return [sha256.Size]byte{}, err
	}
	return parsePackageChecksum(body, packageName)
}

func (u *CoreUpdater) getMetadata(metadataURL string) (body []byte, err error) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Second*5)
	defer cancel()
	resp, err := mihomoHttp.HttpRequest(ctx, metadataURL, http.MethodGet, nil, nil, mihomoHttp.WithCAOption(ca.Option{ZeroTrust: true}))
	if err != nil {
		return nil, err
	}
	defer func() {
		closeErr := resp.Body.Close()
		if closeErr != nil && err == nil {
			err = closeErr
		}
	}()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("unexpected HTTP status %s", resp.Status)
	}
	body, err = io.ReadAll(io.LimitReader(resp.Body, maxMetadataFileSize+1))
	if err != nil {
		return nil, err
	}
	if len(body) > maxMetadataFileSize {
		return nil, fmt.Errorf("metadata exceeds %d bytes", maxMetadataFileSize)
	}
	return body, nil
}

func parsePackageChecksum(body []byte, packageName string) ([sha256.Size]byte, error) {
	for _, line := range strings.Split(string(body), "\n") {
		fields := strings.Fields(line)
		if len(fields) != 2 {
			continue
		}
		name := strings.TrimPrefix(strings.TrimPrefix(fields[1], "*"), "./")
		if name != packageName {
			continue
		}
		decoded, err := hex.DecodeString(fields[0])
		if err != nil || len(decoded) != sha256.Size {
			return [sha256.Size]byte{}, fmt.Errorf("invalid SHA-256 checksum for %s", packageName)
		}
		var checksum [sha256.Size]byte
		copy(checksum[:], decoded)
		return checksum, nil
	}
	return [sha256.Size]byte{}, fmt.Errorf("checksum for %s not found", packageName)
}

func verifyPackageChecksum(path string, expected [sha256.Size]byte) error {
	file, err := os.Open(path)
	if err != nil {
		return err
	}
	defer file.Close()
	hash := sha256.New()
	if _, err := io.Copy(hash, file); err != nil {
		return err
	}
	actual := hash.Sum(nil)
	if !equalBytes(actual, expected[:]) {
		return fmt.Errorf("SHA-256 mismatch for %s", filepath.Base(path))
	}
	return nil
}

func equalBytes(first, second []byte) bool {
	if len(first) != len(second) {
		return false
	}
	var different byte
	for i := range first {
		different |= first[i] ^ second[i]
	}
	return different == 0
}

// download package file and save it to disk
func (u *CoreUpdater) download(packagePath, packageURL string) (err error) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Second*90)
	defer cancel()
	resp, err := mihomoHttp.HttpRequest(ctx, packageURL, http.MethodGet, nil, nil, mihomoHttp.WithCAOption(ca.Option{ZeroTrust: true}))
	if err != nil {
		return fmt.Errorf("http request failed: %w", err)
	}

	defer func() {
		closeErr := resp.Body.Close()
		if closeErr != nil && err == nil {
			err = closeErr
		}
	}()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("unexpected HTTP status %s", resp.Status)
	}
	if resp.ContentLength > MaxPackageFileSize {
		return fmt.Errorf("package exceeds %d bytes", MaxPackageFileSize)
	}

	log.Debugln("updater: saving package to file %s", packagePath)
	// Create the output file
	wc, err := os.OpenFile(packagePath, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o755)
	if err != nil {
		return fmt.Errorf("os.OpenFile(%s): %w", packagePath, err)
	}

	defer func() {
		closeErr := wc.Close()
		if closeErr != nil && err == nil {
			err = closeErr
		}
	}()

	log.Debugln("updater: reading http body")
	// This use of io.Copy is now safe, because we limited body's Reader.
	n, err := io.Copy(wc, io.LimitReader(resp.Body, MaxPackageFileSize+1))
	if err != nil {
		return fmt.Errorf("io.Copy(): %w", err)
	}
	if n > MaxPackageFileSize {
		return fmt.Errorf("attempted to read more than %d bytes", MaxPackageFileSize)
	}
	log.Debugln("updater: downloaded package to file %s", packagePath)

	return nil
}

// unpack extracts the executable from the downloaded archive and returns its path.
func (u *CoreUpdater) unpack(updateDir, packagePath string, fileMode os.FileMode) (outputName string, err error) {
	log.Infoln("updater: unpacking package")
	if strings.HasSuffix(packagePath, ".zip") {
		outputName, err = u.zipFileUnpack(packagePath, updateDir, fileMode)
		if err != nil {
			return "", fmt.Errorf(".zip unpack failed: %w", err)
		}

	} else if strings.HasSuffix(packagePath, ".gz") {
		outputName, err = u.gzFileUnpack(packagePath, updateDir, fileMode)
		if err != nil {
			return "", fmt.Errorf(".gz unpack failed: %w", err)
		}

	} else {
		return "", fmt.Errorf("unknown package extension")
	}

	return outputName, nil
}

// clean removes the temporary directory itself and all it's contents.
func (u *CoreUpdater) clean(updateDir string) {
	_ = os.RemoveAll(updateDir)
}

// cleanInterrupted removes what interrupted updates left in workDir, which is
// often short of space. Another process using the same directory may be updating
// as well, so recent directories stay.
func (u *CoreUpdater) cleanInterrupted(workDir string) {
	u.clean(filepath.Join(workDir, updateDirName))
	entries, err := os.ReadDir(workDir)
	if err != nil {
		return
	}
	for _, entry := range entries {
		number, found := strings.CutPrefix(entry.Name(), updateDirName+"-")
		if !found || !entry.IsDir() {
			continue
		}
		if _, err = strconv.ParseUint(number, 10, 64); err != nil {
			continue // not a name os.MkdirTemp makes
		}
		if info, err := entry.Info(); err == nil && time.Since(info.ModTime()) > interruptedUpdateAge {
			u.clean(filepath.Join(workDir, entry.Name()))
		}
	}
}

// archiveOutputPath resolves an archive member name to a path inside outDir.
// Member names come from the downloaded archive, so a name such as
// "../../../tmp/evil" would otherwise escape outDir and overwrite an arbitrary
// file. Only the base name is kept, and the result is checked for containment.
func archiveOutputPath(outDir, name string) (string, error) {
	base := filepath.Base(filepath.FromSlash(name))
	switch base {
	case "", ".", "..", string(os.PathSeparator):
		return "", fmt.Errorf("illegal file name in archive: %q", name)
	}
	outputName := filepath.Join(outDir, base)
	parent := filepath.Clean(outDir) + string(os.PathSeparator)
	if !strings.HasPrefix(outputName, parent) {
		return "", fmt.Errorf("illegal file name in archive: %q", name)
	}
	return outputName, nil
}

// Unpack a single .gz file to the specified directory
// Existing files are overwritten
// All files are created inside outDir, subdirectories are not created
// Return the output file name
func (u *CoreUpdater) gzFileUnpack(gzfile, outDir string, fileMode os.FileMode) (outputName string, err error) {
	f, err := os.Open(gzfile)
	if err != nil {
		return "", fmt.Errorf("os.Open(): %w", err)
	}

	defer func() {
		closeErr := f.Close()
		if closeErr != nil && err == nil {
			err = closeErr
		}
	}()

	gzReader, err := gzip.NewReader(f)
	if err != nil {
		return "", fmt.Errorf("gzip.NewReader(): %w", err)
	}

	defer func() {
		closeErr := gzReader.Close()
		if closeErr != nil && err == nil {
			err = closeErr
		}
	}()
	// Get the original file name from the .gz file header
	originalName := gzReader.Header.Name
	if originalName == "" {
		// Fallback: remove the .gz extension from the input file name if the header doesn't provide the original name
		originalName = filepath.Base(gzfile)
		originalName = strings.TrimSuffix(originalName, ".gz")
	}

	outputName, err = archiveOutputPath(outDir, originalName)
	if err != nil {
		return "", err
	}

	// Create the output file
	wc, err := os.OpenFile(outputName, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, fileMode)
	if err != nil {
		return "", fmt.Errorf("os.OpenFile(%s): %w", outputName, err)
	}

	defer func() {
		closeErr := wc.Close()
		if closeErr != nil && err == nil {
			err = closeErr
		}
	}()

	// Copy the contents of the gzReader to the output file
	_, err = io.Copy(wc, gzReader)
	if err != nil {
		return "", fmt.Errorf("io.Copy(): %w", err)
	}

	return outputName, nil
}

// Unpack a single file from .zip file to the specified directory
// Existing files are overwritten
// All files are created inside 'outDir', subdirectories are not created
// Return the output file name
func (u *CoreUpdater) zipFileUnpack(zipfile, outDir string, fileMode os.FileMode) (outputName string, err error) {
	zrc, err := zip.OpenReader(zipfile)
	if err != nil {
		return "", fmt.Errorf("zip.OpenReader(): %w", err)
	}

	defer func() {
		closeErr := zrc.Close()
		if closeErr != nil && err == nil {
			err = closeErr
		}
	}()
	if len(zrc.File) == 0 {
		return "", fmt.Errorf("no files in the zip archive")
	}

	// Assuming the first file in the zip archive is the target file
	zf := zrc.File[0]
	var rc io.ReadCloser
	rc, err = zf.Open()
	if err != nil {
		return "", fmt.Errorf("zip file Open(): %w", err)
	}

	defer func() {
		closeErr := rc.Close()
		if closeErr != nil && err == nil {
			err = closeErr
		}
	}()
	fi := zf.FileInfo()
	if fi.IsDir() {
		return "", fmt.Errorf("the target file is a directory")
	}
	outputName, err = archiveOutputPath(outDir, fi.Name())
	if err != nil {
		return "", err
	}

	var wc io.WriteCloser
	wc, err = os.OpenFile(outputName, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, fileMode)
	if err != nil {
		return "", fmt.Errorf("os.OpenFile(): %w", err)
	}

	defer func() {
		closeErr := wc.Close()
		if closeErr != nil && err == nil {
			err = closeErr
		}
	}()
	_, err = io.Copy(wc, rc)
	if err != nil {
		return "", fmt.Errorf("io.Copy(): %w", err)
	}

	return outputName, nil
}
