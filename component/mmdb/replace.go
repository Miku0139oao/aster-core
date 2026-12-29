package mmdb

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"time"

	"github.com/Miku0139oao/aster-core/log"

	"github.com/oschwald/maxminddb-golang"
)

// retryDelays holds the pauses between the attempts of each step that puts a
// new database file in place. A step is tried once more than it has pauses.
type retryDelays struct {
	rename []time.Duration
	open   []time.Duration
}

// Tests replace these to simulate a file that is in use.
var (
	renameDatabase   = os.Rename
	openDatabaseFile = maxminddb.Open
	replaceDelays    = defaultReplaceDelays(runtime.GOOS)
)

// defaultReplaceDelays returns the delays for an operating system. Windows
// refuses to replace or open a file while another program, such as a virus
// scanner, is using it, which usually takes a few milliseconds. Lookups wait
// during these pauses, so all of them together last one second. Other systems do
// not have this restriction, and a failure there is final.
func defaultReplaceDelays(goos string) retryDelays {
	if goos != "windows" {
		return retryDelays{}
	}
	return retryDelays{
		rename: []time.Duration{
			5 * time.Millisecond,
			10 * time.Millisecond,
			20 * time.Millisecond,
			40 * time.Millisecond,
			75 * time.Millisecond,
			100 * time.Millisecond,
			200 * time.Millisecond,
			300 * time.Millisecond,
		},
		open: []time.Duration{
			5 * time.Millisecond,
			10 * time.Millisecond,
			35 * time.Millisecond,
			50 * time.Millisecond,
			150 * time.Millisecond,
		},
	}
}

// retryFileOperation runs operation until it succeeds or the delays are used
// up, and returns the last error.
func retryFileOperation(delays []time.Duration, operation func() error) error {
	err := operation()
	for _, delay := range delays {
		if err == nil {
			break
		}
		time.Sleep(delay)
		err = operation()
	}
	return err
}

// writeTempDatabase writes data to a temporary file in the same directory as
// path so it can be renamed over path atomically.
func writeTempDatabase(path string, data []byte) (string, error) {
	dir := filepath.Dir(path)
	f, err := os.CreateTemp(dir, "."+filepath.Base(path)+".update-*")
	if err != nil {
		return "", err
	}
	tmp := f.Name()
	ok := false
	defer func() {
		if !ok {
			_ = f.Close()
			_ = os.Remove(tmp)
		}
	}()
	if _, err := f.Write(data); err != nil {
		return "", err
	}
	if err := f.Close(); err != nil {
		return "", err
	}
	if err := os.Chmod(tmp, 0o644); err != nil {
		return "", err
	}
	ok = true
	return tmp, nil
}

func validateMMDB(data []byte) error {
	instance, err := maxminddb.FromBytes(data)
	if err != nil {
		return err
	}
	return instance.Close()
}

// ReplaceIP installs data as the IP database at path and makes lookups use it.
// Lookups keep being served when it fails; see replaceDatabase.
func ReplaceIP(path string, data []byte) error {
	return replaceDatabase("MMDB", path, data, &ipMu, setIPReader)
}

// ReplaceASN is the ASN counterpart of ReplaceIP.
func ReplaceASN(path string, data []byte) error {
	return replaceDatabase("ASN", path, data, &asnMu, setASNReader)
}

// replaceDatabase validates data as a MaxMind DB, stages it next to path and
// swaps it in while holding mu. Until the swap starts, a failure leaves the old
// reader and file untouched. data must not be modified afterwards.
func replaceDatabase(name, path string, data []byte, mu *sync.RWMutex, install func(*maxminddb.Reader) *maxminddb.Reader) error {
	if err := validateMMDB(data); err != nil {
		return fmt.Errorf("invalid %s database file: %s", name, err)
	}
	if path == "" {
		return fmt.Errorf("can't save %s database file: empty path", name)
	}
	tmp, err := writeTempDatabase(path, data)
	if err != nil {
		return fmt.Errorf("can't save %s database file: %w", name, err)
	}

	err = swapDatabase(name, path, tmp, data, mu, install)
	if err != nil {
		// The lock is released, so these pauses do not hold up lookups.
		_ = retryFileOperation(replaceDelays.open, func() error {
			if err := os.Remove(tmp); !errors.Is(err, fs.ErrNotExist) {
				return err
			}
			return nil
		})
	}
	return err
}

// swapDatabase closes the live reader, renames the staged file tmp over path
// and installs a reader for path. If the rename fails, that is the old file.
// If path cannot be opened either, lookups are served from data, so a failure
// never leaves them without a database.
func swapDatabase(name, path, tmp string, data []byte, mu *sync.RWMutex, install func(*maxminddb.Reader) *maxminddb.Reader) error {
	mu.Lock()
	defer mu.Unlock()
	// Windows does not replace a file that is still mapped into memory.
	closeDatabase(install(nil))

	renameErr := retryFileOperation(replaceDelays.rename, func() error {
		return renameDatabase(tmp, path)
	})
	var reader *maxminddb.Reader
	openErr := retryFileOperation(replaceDelays.open, func() (err error) {
		reader, err = openDatabase(path)
		return err
	})
	if openErr != nil {
		log.Errorln("Can't open the %s file, using the downloaded database from memory: %s", name, openErr)
		var err error
		if reader, err = maxminddb.FromBytes(data); err != nil {
			return fmt.Errorf("can't load %s database file: %w", name, err)
		}
	}
	install(reader)

	if renameErr != nil {
		return fmt.Errorf("can't save %s database file: %w", name, renameErr)
	}
	if openErr != nil {
		return fmt.Errorf("can't load %s database file: %w", name, openErr)
	}
	return nil
}
