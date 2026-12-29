package geodata

import (
	"context"
	"crypto/md5"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"syscall"
	"time"

	"github.com/Miku0139oao/aster-core/common/utils"
	mihomoHttp "github.com/Miku0139oao/aster-core/component/http"
	"github.com/Miku0139oao/aster-core/component/profile/cachefile"
	"github.com/Miku0139oao/aster-core/component/resource"
	C "github.com/Miku0139oao/aster-core/constant"
	"github.com/Miku0139oao/aster-core/log"

	"github.com/metacubex/http"
	"google.golang.org/protobuf/encoding/protowire"
)

const (
	// MaxDownloadSize is the largest geo database accepted from a server. The
	// size is counted after decompression.
	MaxDownloadSize int64 = 128 << 20

	downloadTimeout = 90 * time.Second

	// updateLoaderName is the loader that verifies updates. It decodes only the
	// requested list, whatever loader the configuration selects.
	updateLoaderName = "memconservative"

	// recordTag starts every entry of a GeoIPList or GeoSiteList: field 1,
	// length-delimited.
	recordTag = 0x0A
)

// ErrDownloadTooLarge is returned when a geo database exceeds the size limit.
var ErrDownloadTooLarge = errors.New("geo database exceeds the download size limit")

var (
	errNotModified    = errors.New("not modified")
	errInvalidRecords = errors.New("incomplete or malformed geodata records")

	// Tests replace these.
	downloadSizeLimit = MaxDownloadSize
	renameFile        = os.Rename
)

// UpdateGeoSiteFile downloads the configured GeoSite database and reports
// whether the file was replaced. Unchanged content only refreshes the file
// time, and any failure keeps the old file. The caller clears the matcher cache
// after a change.
func UpdateGeoSiteFile() (changed bool, err error) {
	return updateDataFile(GeoSiteUrl(), C.Path.GeoSite(), func(loader Loader, asset string) error {
		_, err := loader.LoadSiteByPath(asset, "CN")
		return err
	})
}

// UpdateGeoIPFile is the GeoIP.dat counterpart of UpdateGeoSiteFile.
func UpdateGeoIPFile() (changed bool, err error) {
	return updateDataFile(GeoIpUrl(), C.Path.GeoIP(), func(loader Loader, asset string) error {
		_, err := loader.LoadIPByPath(asset, "CN")
		return err
	})
}

func updateDataFile(url string, path string, load func(loader Loader, asset string) error) (changed bool, err error) {
	oldHash := FileHash(path)
	knownETag := ""
	if resource.ETag() && oldHash.IsValid() {
		if saved := cachefile.Cache().GetETagWithHash(url); oldHash.Equal(saved.Hash) {
			knownETag = saved.ETag
		}
	}

	staged, err := stageDownload(url, path, knownETag)
	if errors.Is(err, errNotModified) {
		MarkFileUpdated(path)
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("download failed: %w", err)
	}
	// Nothing is left to remove once the staged file was renamed.
	defer func() { _ = os.Remove(staged.path) }()

	if oldHash.Equal(staged.hash) {
		MarkFileUpdated(path)
	} else {
		if err := verifyDataFile(staged.path, load); err != nil {
			return false, fmt.Errorf("invalid database file: %w", err)
		}
		if err := installFile(staged.path, path); err != nil {
			return false, fmt.Errorf("can't save database file: %w", err)
		}
		changed = true
	}

	if resource.ETag() {
		cachefile.Cache().SetETagWithHash(url, cachefile.EtagWithHash{
			Hash: staged.hash,
			ETag: staged.etag,
			Time: time.Now(),
		})
	}
	return changed, nil
}

// verifyDataFile checks the record structure before anything is decoded: the
// loader falls back to reading the whole file when it meets a broken record.
func verifyDataFile(path string, load func(loader Loader, asset string) error) error {
	if err := verifyRecordBoundaries(path); err != nil {
		return err
	}
	loader, err := GetGeoDataLoader(updateLoaderName)
	if err != nil {
		return err
	}
	// Loaders resolve asset names against the home directory, which is where
	// the staged file is.
	return load(loader, filepath.Base(path))
}

// verifyRecordBoundaries checks that path consists of complete records and ends
// exactly after the last one. It reads tags and lengths only.
func verifyRecordBoundaries(path string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return err
	}
	size := info.Size()
	if size == 0 {
		return errors.New("no data")
	}

	var header [11]byte // tag and the longest varint
	for offset := int64(0); offset < size; {
		n, err := f.ReadAt(header[:], offset)
		if err != nil && !errors.Is(err, io.EOF) {
			return err
		}
		if n == 0 || header[0] != recordTag {
			return errInvalidRecords
		}
		length, width := protowire.ConsumeVarint(header[1:n])
		if width < 0 {
			return errInvalidRecords
		}
		offset += int64(1 + width)
		if length > uint64(size-offset) {
			return errInvalidRecords
		}
		offset += int64(length)
	}
	return nil
}

// stagedDownload is a finished download that is not installed yet.
type stagedDownload struct {
	path string
	hash utils.HashType
	etag string
}

// stageDownload streams url into a temporary file next to path and hashes it on
// the way. Non-2xx responses are rejected before their body is read. With a
// knownETag the server may answer that nothing changed, which is reported as
// errNotModified. The caller removes the staged file; nothing is left behind
// after an error.
func stageDownload(url string, path string, knownETag string) (staged stagedDownload, err error) {
	if path == "" {
		return staged, errors.New("the home directory is not readable")
	}

	ctx, cancel := context.WithTimeout(context.Background(), downloadTimeout)
	defer cancel()
	header := http.Header{}
	if knownETag != "" {
		header.Set("If-None-Match", knownETag)
	}
	resp, err := mihomoHttp.HttpRequest(ctx, url, http.MethodGet, header, nil)
	if err != nil {
		return staged, mihomoHttp.RedactURLError(err)
	}
	defer resp.Body.Close()
	if knownETag != "" && resp.StatusCode == http.StatusNotModified {
		return staged, errNotModified
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return staged, fmt.Errorf("unexpected status: %s", resp.Status)
	}

	f, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+".download-*")
	if err != nil {
		return staged, err
	}
	defer func() {
		if err != nil {
			_ = f.Close()
			_ = os.Remove(f.Name())
		}
	}()
	digest := md5.New() // the hash behind utils.HashType
	written, err := io.Copy(io.MultiWriter(f, digest), io.LimitReader(resp.Body, downloadSizeLimit+1))
	if err != nil {
		return staged, err
	}
	if written > downloadSizeLimit {
		return staged, fmt.Errorf("%w of %d bytes", ErrDownloadTooLarge, downloadSizeLimit)
	}
	if err = f.Close(); err != nil {
		return staged, err
	}
	if err = os.Chmod(f.Name(), 0o644); err != nil {
		return staged, err
	}
	if err = staged.hash.UnmarshalBinary(digest.Sum(nil)); err != nil {
		return staged, err
	}
	staged.path = f.Name()
	staged.etag = resp.Header.Get("ETag")
	return staged, nil
}

// installFile puts the staged file in the place of path. A symbolic link is
// kept and its target replaced. A target that can't be renamed over, because it
// is a mount point or on another file system, is rewritten in place.
func installFile(staged string, path string) error {
	target := path
	if resolved, err := filepath.EvalSymlinks(path); err == nil {
		target = resolved
	}
	err := renameFile(staged, target)
	if errors.Is(err, syscall.EBUSY) || errors.Is(err, syscall.EXDEV) {
		return rewriteFile(staged, target)
	}
	return err
}

func rewriteFile(source string, target string) error {
	in, err := os.Open(source)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(target, os.O_WRONLY|os.O_TRUNC, 0)
	if err != nil {
		return err
	}
	if _, err = io.Copy(out, in); err != nil {
		_ = out.Close()
		return err
	}
	return out.Close()
}

// FileHash returns the hash of the content of path without loading the file
// into memory. The result is not valid when the file is missing or unreadable.
func FileHash(path string) (hash utils.HashType) {
	f, err := os.Open(path)
	if err != nil {
		if !os.IsNotExist(err) {
			log.Warnln("[GEO] can't read %s: %s", path, err)
		}
		return
	}
	defer f.Close()
	digest := md5.New()
	if _, err = io.Copy(digest, f); err != nil {
		log.Warnln("[GEO] can't read %s: %s", path, err)
		return
	}
	if err = hash.UnmarshalBinary(digest.Sum(nil)); err != nil {
		log.Warnln("[GEO] can't hash %s: %s", path, err)
	}
	return
}

// MarkFileUpdated sets the time of path to now, which records that its content
// was just confirmed to be current.
func MarkFileUpdated(path string) {
	now := time.Now()
	if err := os.Chtimes(path, now, now); err != nil {
		log.Warnln("[GEO] can't update the time of %s: %s", path, err)
	}
}
