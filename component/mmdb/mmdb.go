package mmdb

import (
	"fmt"
	"os"
	"path/filepath"
	"sync"

	C "github.com/Miku0139oao/aster-core/constant"
	"github.com/Miku0139oao/aster-core/log"

	"github.com/oschwald/maxminddb-golang"
)

type databaseType = uint8

const (
	typeMaxmind databaseType = iota
	typeSing
	typeMetaV0
)

// ipMu and asnMu guard the live readers. Lookups hold the read lock for the
// whole lookup so an update can never munmap or swap the reader underneath
// them; updates take the write lock to close the old reader, replace the file
// on disk and install a freshly opened reader.
var (
	ipMu     sync.RWMutex
	ipReader *maxminddb.Reader
	ipType   databaseType
	ipLoaded bool

	asnMu     sync.RWMutex
	asnReader *maxminddb.Reader
	asnLoaded bool
)

func classifyIPDatabase(reader *maxminddb.Reader) databaseType {
	switch reader.Metadata.DatabaseType {
	case "sing-geoip":
		return typeSing
	case "Meta-geoip0":
		return typeMetaV0
	default:
		return typeMaxmind
	}
}

func LoadFromBytes(buffer []byte) {
	mmdb, err := maxminddb.FromBytes(buffer)
	if err != nil {
		log.Fatalln("Can't load mmdb: %s", err.Error())
	}
	ipMu.Lock()
	old := ipReader
	ipReader = mmdb
	ipType = classifyIPDatabase(mmdb)
	ipLoaded = true
	ipMu.Unlock()
	if old != nil {
		_ = old.Close()
	}
}

func Verify(path string) bool {
	instance, err := maxminddb.Open(path)
	if err == nil {
		instance.Close()
	}
	return err == nil
}

// ensureIPLoaded lazily opens the configured MMDB the first time a lookup
// needs it. It reports failure instead of terminating the process so a
// misrouted lookup (for example during a geodata mode switch) degrades to a
// rule miss.
func ensureIPLoaded() error {
	ipMu.RLock()
	loaded := ipLoaded
	ipMu.RUnlock()
	if loaded {
		return nil
	}

	ipMu.Lock()
	defer ipMu.Unlock()
	if ipLoaded {
		return nil
	}
	mmdbPath := C.Path.MMDB()
	log.Infoln("Load MMDB file: %s", mmdbPath)
	mmdb, err := maxminddb.Open(mmdbPath)
	if err != nil {
		log.Warnln("Can't load MMDB: %s", err.Error())
		return fmt.Errorf("can't load MMDB: %w", err)
	}
	ipReader = mmdb
	ipType = classifyIPDatabase(mmdb)
	ipLoaded = true
	return nil
}

// IPInstance returns a handle for querying the live IP database. LookupCode
// resolves the current reader under the package lock; no reader is captured
// here, so a concurrent update cannot close it before the lookup runs.
func IPInstance() IPReader {
	return IPReader{}
}

func ensureASNLoaded() error {
	asnMu.RLock()
	loaded := asnLoaded
	asnMu.RUnlock()
	if loaded {
		return nil
	}

	asnMu.Lock()
	defer asnMu.Unlock()
	if asnLoaded {
		return nil
	}
	asnPath := C.Path.ASN()
	log.Infoln("Load ASN file: %s", asnPath)
	asn, err := maxminddb.Open(asnPath)
	if err != nil {
		log.Warnln("Can't load ASN: %s", err.Error())
		return fmt.Errorf("can't load ASN: %w", err)
	}
	asnReader = asn
	asnLoaded = true
	return nil
}

// ASNInstance returns a handle for querying the live ASN database. LookupASN
// resolves the current reader under the package lock.
func ASNInstance() ASNReader {
	return ASNReader{}
}

// ReloadIP reopens the configured MMDB and swaps it in while no lookup is in
// flight. On failure the previous reader keeps serving.
func ReloadIP() {
	path := C.Path.MMDB()
	ipMu.Lock()
	defer ipMu.Unlock()
	opened, err := maxminddb.Open(path)
	if err != nil {
		log.Errorln("Can't reload MMDB: %s", err.Error())
		return
	}
	old := ipReader
	ipReader = opened
	ipType = classifyIPDatabase(opened)
	ipLoaded = true
	if old != nil {
		_ = old.Close()
	}
}

// ReloadASN reopens the configured ASN database and swaps it in while no
// lookup is in flight. On failure the previous reader keeps serving.
func ReloadASN() {
	path := C.Path.ASN()
	asnMu.Lock()
	defer asnMu.Unlock()
	opened, err := maxminddb.Open(path)
	if err != nil {
		log.Errorln("Can't reload ASN: %s", err.Error())
		return
	}
	old := asnReader
	asnReader = opened
	asnLoaded = true
	if old != nil {
		_ = old.Close()
	}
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

// ReplaceIP validates data as a MaxMind DB, stages it next to path, then under
// the write lock closes the old reader, renames the staged file over path,
// opens it and swaps the live IP reader. On any failure before the rename the
// old reader and file are untouched; if the rename itself fails the old file is
// reopened so lookups keep being served.
func ReplaceIP(path string, data []byte) error {
	if err := validateMMDB(data); err != nil {
		return fmt.Errorf("invalid MMDB database file: %s", err)
	}
	if path == "" {
		return fmt.Errorf("can't save MMDB database file: empty path")
	}
	tmp, err := writeTempDatabase(path, data)
	if err != nil {
		return fmt.Errorf("can't save MMDB database file: %w", err)
	}

	ipMu.Lock()
	defer ipMu.Unlock()
	if ipReader != nil {
		_ = ipReader.Close()
		ipReader = nil
		ipLoaded = false
		ipType = typeMaxmind
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		// The old file is still at path; reopen it so lookups keep working.
		if restored, rerr := maxminddb.Open(path); rerr == nil {
			ipReader = restored
			ipType = classifyIPDatabase(restored)
			ipLoaded = true
		} else {
			log.Errorln("Can't restore MMDB after failed replace: %s", rerr.Error())
		}
		return fmt.Errorf("can't save MMDB database file: %w", err)
	}
	opened, err := maxminddb.Open(path)
	if err != nil {
		return fmt.Errorf("can't load MMDB database file: %w", err)
	}
	ipReader = opened
	ipType = classifyIPDatabase(opened)
	ipLoaded = true
	return nil
}

// ReplaceASN is the ASN counterpart of ReplaceIP.
func ReplaceASN(path string, data []byte) error {
	if err := validateMMDB(data); err != nil {
		return fmt.Errorf("invalid ASN database file: %s", err)
	}
	if path == "" {
		return fmt.Errorf("can't save ASN database file: empty path")
	}
	tmp, err := writeTempDatabase(path, data)
	if err != nil {
		return fmt.Errorf("can't save ASN database file: %w", err)
	}

	asnMu.Lock()
	defer asnMu.Unlock()
	if asnReader != nil {
		_ = asnReader.Close()
		asnReader = nil
		asnLoaded = false
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		if restored, rerr := maxminddb.Open(path); rerr == nil {
			asnReader = restored
			asnLoaded = true
		} else {
			log.Errorln("Can't restore ASN after failed replace: %s", rerr.Error())
		}
		return fmt.Errorf("can't save ASN database file: %w", err)
	}
	opened, err := maxminddb.Open(path)
	if err != nil {
		return fmt.Errorf("can't load ASN database file: %w", err)
	}
	asnReader = opened
	asnLoaded = true
	return nil
}
