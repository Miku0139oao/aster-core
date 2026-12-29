package mmdb

import (
	"fmt"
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

// mapMu serializes mapping and unmapping database files. On Windows the reader
// library looks up the handle of a mapping by its address, and it releases the
// address first. A file mapped at that moment can take over the address, which
// leaves the handle of the old file open and the file in use until exit.
var mapMu sync.Mutex

func openDatabase(path string) (*maxminddb.Reader, error) {
	mapMu.Lock()
	defer mapMu.Unlock()
	return openDatabaseFile(path)
}

// closeDatabase closes reader, which may be nil.
func closeDatabase(reader *maxminddb.Reader) {
	if reader == nil {
		return
	}
	mapMu.Lock()
	defer mapMu.Unlock()
	_ = reader.Close()
}

// setIPReader installs reader as the live IP database and returns the previous
// one for the caller to close. A nil reader means that no database is loaded.
// The caller holds ipMu.
func setIPReader(reader *maxminddb.Reader) *maxminddb.Reader {
	old := ipReader
	ipReader = reader
	ipLoaded = reader != nil
	ipType = typeMaxmind
	if reader != nil {
		ipType = classifyIPDatabase(reader)
	}
	return old
}

// setASNReader is the ASN counterpart of setIPReader. The caller holds asnMu.
func setASNReader(reader *maxminddb.Reader) *maxminddb.Reader {
	old := asnReader
	asnReader = reader
	asnLoaded = reader != nil
	return old
}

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
	old := setIPReader(mmdb)
	ipMu.Unlock()
	closeDatabase(old)
}

func Verify(path string) bool {
	instance, err := openDatabase(path)
	if err == nil {
		closeDatabase(instance)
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
	mmdb, err := openDatabase(mmdbPath)
	if err != nil {
		log.Warnln("Can't load MMDB: %s", err.Error())
		return fmt.Errorf("can't load MMDB: %w", err)
	}
	setIPReader(mmdb)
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
	asn, err := openDatabase(asnPath)
	if err != nil {
		log.Warnln("Can't load ASN: %s", err.Error())
		return fmt.Errorf("can't load ASN: %w", err)
	}
	setASNReader(asn)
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
	opened, err := openDatabase(path)
	if err != nil {
		log.Errorln("Can't reload MMDB: %s", err.Error())
		return
	}
	closeDatabase(setIPReader(opened))
}

// ReloadASN reopens the configured ASN database and swaps it in while no
// lookup is in flight. On failure the previous reader keeps serving.
func ReloadASN() {
	path := C.Path.ASN()
	asnMu.Lock()
	defer asnMu.Unlock()
	opened, err := openDatabase(path)
	if err != nil {
		log.Errorln("Can't reload ASN: %s", err.Error())
		return
	}
	closeDatabase(setASNReader(opened))
}
