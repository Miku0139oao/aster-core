package resource

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/Miku0139oao/aster-core/common/utils"
	mihomoHttp "github.com/Miku0139oao/aster-core/component/http"
	"github.com/Miku0139oao/aster-core/component/profile/cachefile"
	"github.com/Miku0139oao/aster-core/constant/features"
	P "github.com/Miku0139oao/aster-core/constant/provider"
	"github.com/Miku0139oao/aster-core/log"

	"github.com/metacubex/http"
)

const (
	DefaultHttpTimeout = time.Second * 20

	standardSizeLimit  int64 = 64 << 20
	lowMemorySizeLimit int64 = 16 << 20

	// Provider files hold node credentials, so new ones are private to the user
	// running the core. Existing files and directories keep their permissions.
	fileMode os.FileMode = 0o600
	dirMode  os.FileMode = 0o700
)

// DefaultSizeLimit bounds the decompressed size in bytes of an HTTP resource that
// does not set its own limit. It is smaller in low memory builds.
var DefaultSizeLimit = defaultSizeLimit()

func defaultSizeLimit() int64 {
	if features.WithLowMemory {
		return lowMemorySizeLimit
	}
	return standardSizeLimit
}

var ErrResourceTooLarge = errors.New("resource exceeds size limit")

// Replaced in tests to simulate a failing file system.
var (
	syncFile   = (*os.File).Sync
	renameFile = os.Rename
)

var etag atomic.Bool

func ETag() bool {
	return etag.Load()
}

func SetETag(b bool) {
	etag.Store(b)
}

// safeWrite stores buf at path through a synced temporary file in the same
// directory, so that a failed write or a power loss leaves the previous content
// instead of a truncated file. A symbolic link at path is kept and its target is
// replaced. Where the target cannot be replaced, for example because it is a
// single-file bind mount, it is written in place.
func safeWrite(path string, buf []byte) error {
	dir := filepath.Dir(path)

	if _, err := os.Stat(dir); os.IsNotExist(err) {
		if err := os.MkdirAll(dir, dirMode); err != nil {
			return err
		}
	}

	target := path
	if info, err := os.Lstat(path); err == nil && info.Mode()&os.ModeSymlink != 0 {
		target, err = filepath.EvalSymlinks(path)
		if err != nil {
			// Usually the target does not exist yet: writing through the link
			// creates it, and there is no previous content to protect.
			return os.WriteFile(path, buf, fileMode)
		}
	}

	existing, err := os.Stat(target)
	exists := err == nil
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	if exists && !existing.Mode().IsRegular() {
		// A device or a pipe must be written to, not replaced by a regular file.
		return os.WriteFile(target, buf, fileMode)
	}

	tmp := filepath.Join(filepath.Dir(target), ".aster-"+rand.Text()+".tmp")
	file, err := os.OpenFile(tmp, os.O_CREATE|os.O_EXCL|os.O_WRONLY, fileMode)
	if err != nil {
		if errors.Is(err, fs.ErrPermission) || errors.Is(err, syscall.EROFS) {
			// The target can be writable even though its directory is not.
			return writeInPlace(target, buf, err)
		}
		return err
	}
	if err = writeAndClose(file, buf); err != nil {
		_ = os.Remove(tmp)
		return err
	}

	if exists {
		err = os.Chmod(tmp, existing.Mode().Perm())
	}
	if err == nil {
		err = renameFile(tmp, target)
	}
	if err != nil {
		// Remove the temporary file first, its space may be needed.
		_ = os.Remove(tmp)
		return writeInPlace(target, buf, err)
	}
	return nil
}

// writeAndClose writes buf to file, flushes it to the disk and always closes it.
func writeAndClose(file *os.File, buf []byte) error {
	_, err := file.Write(buf)
	if err == nil {
		err = syncFile(file)
	}
	if closeErr := file.Close(); err == nil {
		err = closeErr
	}
	return err
}

// writeInPlace overwrites path without a temporary file. cause is the reason why
// it could not be replaced.
func writeInPlace(path string, buf []byte, cause error) error {
	if err := os.WriteFile(path, buf, fileMode); err != nil {
		return fmt.Errorf("%w (replacing the file failed: %w)", err, cause)
	}
	log.Warnln("[Provider] %s was written in place because it cannot be replaced: %s", path, cause.Error())
	return nil
}

type FileVehicle struct {
	path string
}

func (f *FileVehicle) Type() P.VehicleType {
	return P.File
}

func (f *FileVehicle) Path() string {
	return f.path
}

func (f *FileVehicle) Url() string {
	return "file://" + f.path
}

func (f *FileVehicle) Read(ctx context.Context, oldHash utils.HashType) (buf []byte, hash utils.HashType, err error) {
	buf, err = os.ReadFile(f.path)
	if err != nil {
		return
	}
	hash = utils.MakeHash(buf)
	return
}

func (f *FileVehicle) Proxy() string {
	return ""
}

func (f *FileVehicle) Write(buf []byte) error {
	return safeWrite(f.path, buf)
}

func NewFileVehicle(path string) *FileVehicle {
	return &FileVehicle{path: path}
}

type HTTPVehicle struct {
	url       string
	path      string
	proxy     string
	header    http.Header
	timeout   time.Duration
	sizeLimit int64
	inRead    func(response *http.Response)
	provider  P.ProxyProvider
}

func (h *HTTPVehicle) Url() string {
	return h.url
}

func (h *HTTPVehicle) Type() P.VehicleType {
	return P.HTTP
}

func (h *HTTPVehicle) Path() string {
	return h.path
}

func (h *HTTPVehicle) Proxy() string {
	return h.proxy
}

func (h *HTTPVehicle) Write(buf []byte) error {
	return safeWrite(h.path, buf)
}

func (h *HTTPVehicle) SetInRead(fn func(response *http.Response)) {
	h.inRead = fn
}

func (h *HTTPVehicle) Read(ctx context.Context, oldHash utils.HashType) (buf []byte, hash utils.HashType, err error) {
	ctx, cancel := context.WithTimeout(ctx, h.timeout)
	defer cancel()
	header := h.header
	setIfNoneMatch := false
	if etag.Load() && oldHash.IsValid() {
		etagWithHash := cachefile.Cache().GetETagWithHash(h.url)
		if oldHash.Equal(etagWithHash.Hash) && etagWithHash.ETag != "" {
			if header == nil {
				header = http.Header{}
			} else {
				header = header.Clone()
			}
			header.Set("If-None-Match", etagWithHash.ETag)
			setIfNoneMatch = true
		}
	}
	resp, err := mihomoHttp.HttpRequest(ctx, h.url, http.MethodGet, header, nil, mihomoHttp.WithSpecialProxy(h.proxy))
	if err != nil {
		return
	}
	defer resp.Body.Close()

	if h.inRead != nil {
		h.inRead(resp)
	}

	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		if setIfNoneMatch && resp.StatusCode == http.StatusNotModified {
			return nil, oldHash, nil
		}
		err = errors.New(resp.Status)
		return
	}
	buf, err = readWithLimit(resp.Body, h.sizeLimit)
	if err != nil {
		return
	}
	hash = utils.MakeHash(buf)
	if etag.Load() {
		cachefile.Cache().SetETagWithHash(h.url, cachefile.EtagWithHash{
			Hash: hash,
			ETag: resp.Header.Get("ETag"),
			Time: time.Now(),
		})
	}
	return
}

// readWithLimit reads everything from reader and fails with ErrResourceTooLarge
// when that is more than limit bytes. A limit of 0 means no limit.
func readWithLimit(reader io.Reader, limit int64) ([]byte, error) {
	if limit <= 0 || limit == int64(^uint64(0)>>1) {
		return io.ReadAll(reader)
	}
	limited := &io.LimitedReader{R: reader, N: limit + 1}
	buf, err := io.ReadAll(limited)
	if err != nil {
		return nil, err
	}
	if int64(len(buf)) > limit {
		return nil, fmt.Errorf("%w of %d bytes, raise size-limit to allow it", ErrResourceTooLarge, limit)
	}
	return buf, nil
}

// NewHTTPVehicle returns a vehicle that downloads url and stores it at path. A
// sizeLimit of 0 selects DefaultSizeLimit.
func NewHTTPVehicle(url string, path string, proxy string, header http.Header, timeout time.Duration, sizeLimit int64) *HTTPVehicle {
	if sizeLimit == 0 {
		sizeLimit = DefaultSizeLimit
	}
	return &HTTPVehicle{
		url:       url,
		path:      path,
		proxy:     proxy,
		header:    header,
		timeout:   timeout,
		sizeLimit: sizeLimit,
	}
}
