package trafficcontrol

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Miku0139oao/aster-core/log"

	"github.com/klauspost/compress/zstd"
	"github.com/metacubex/bbolt"
)

const (
	storeSchemaVersion = uint64(1)
	compressedMagic    = "TCZ1"
	rawMagic           = "TCR1"
	compressionFloor   = 256
	maxDecodedBlob     = 32 << 20
)

var (
	metaBucket     = []byte("meta")
	policiesBucket = []byte("policies")
	reportsBucket  = []byte("reports")
	schemaKey      = []byte("schema")
	checkpointKey  = []byte("checkpoint")
	crcTable       = crc32.MakeTable(crc32.Castagnoli)
	ErrStoreLimit  = errors.New("traffic-control store size limit exceeded")
	ErrStoreClosed = errors.New("traffic-control store is closed")
)

type Store struct {
	mu           sync.Mutex
	path         string
	maxSize      int64
	db           *bbolt.DB
	encoder      *zstd.Encoder
	decoder      *zstd.Decoder
	uncompressed atomic.Int64
	// size caches the committed file size so Status/MaxStoreSize checks never
	// stat the store while Save/Compact owns s.mu.
	size      atomic.Int64
	saveCount uint64
	// policyRaw/reportRaw track each persisted key's uncompressed JSON length
	// and the live key set, avoiding full-bucket scans on every Save.
	policyRaw map[string]int64
	reportRaw map[string]int64
	// backupMu serializes periodic and explicit backup file operations without
	// holding s.mu during the full-DB copy/fsync.
	backupMu sync.Mutex
	backupWG sync.WaitGroup
}

type persistedPolicy struct {
	ID          string             `json:"id"`
	Identity    string             `json:"identity"`
	Generation  uint64             `json:"generation"`
	Counters    Counters           `json:"counters"`
	Buckets     map[int64]Counters `json:"buckets,omitempty"`
	OverQuota   bool               `json:"over_quota"`
	LastUpdated int64              `json:"last_updated"`
	LastReset   int64              `json:"last_reset"`
	LastSeen    int64              `json:"last_seen"`
}

type persistedReport struct {
	Key     string             `json:"key"`
	Updated int64              `json:"updated"`
	Hourly  map[int64]Counters `json:"hourly,omitempty"`
	Daily   map[int64]Counters `json:"daily,omitempty"`
	Monthly map[int64]Counters `json:"monthly,omitempty"`
	Rolled  map[int64]bool     `json:"rolled,omitempty"`
}

func rejectSymlinkAncestors(path string) error {
	for current := filepath.Dir(filepath.Clean(path)); ; current = filepath.Dir(current) {
		info, err := os.Lstat(current)
		if err == nil {
			if info.Mode()&os.ModeSymlink != 0 {
				return fmt.Errorf("traffic-control store ancestor %q is a symlink", current)
			}
			if !info.IsDir() {
				return fmt.Errorf("traffic-control store ancestor %q is not a directory", current)
			}
		} else if !errors.Is(err, os.ErrNotExist) {
			return err
		}
		parent := filepath.Dir(current)
		if parent == current {
			return nil
		}
	}
}

func OpenStore(path string, maxSize int64) (*Store, error) {
	path = filepath.Clean(path)
	if err := rejectSymlinkAncestors(path); err != nil {
		return nil, err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, err
	}
	if err := rejectSymlinkAncestors(path); err != nil {
		return nil, err
	}
	directoryInfo, err := os.Lstat(filepath.Dir(path))
	if err != nil {
		return nil, err
	}
	if directoryInfo.Mode()&os.ModeSymlink != 0 || !directoryInfo.IsDir() {
		return nil, errors.New("traffic-control store parent must be a regular directory")
	}
	if err := os.Chmod(filepath.Dir(path), 0o700); err != nil {
		return nil, err
	}
	// Compact renames the primary away before moving the compacted copy into
	// place. Recover a side copy when a crash left the primary missing so a
	// surviving backup is never silently replaced by a brand-new empty store.
	if err := recoverMissingStore(path); err != nil {
		return nil, err
	}
	if info, statErr := os.Lstat(path); statErr == nil {
		if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
			return nil, errors.New("traffic-control store must be a regular file")
		}
		if maxSize > 0 && info.Size() > maxSize {
			return nil, ErrStoreLimit
		}
	} else if !errors.Is(statErr, os.ErrNotExist) {
		return nil, statErr
	}
	encoder, err := zstd.NewWriter(nil, zstd.WithEncoderLevel(zstd.SpeedFastest), zstd.WithEncoderConcurrency(1))
	if err != nil {
		return nil, err
	}
	decoder, err := zstd.NewReader(nil, zstd.WithDecoderConcurrency(1), zstd.WithDecoderMaxMemory(maxDecodedBlob))
	if err != nil {
		encoder.Close()
		return nil, err
	}
	db, err := openBoltWithRecovery(path)
	if err != nil {
		encoder.Close()
		decoder.Close()
		return nil, err
	}
	if err := os.Chmod(path, 0o600); err != nil {
		_ = db.Close()
		encoder.Close()
		decoder.Close()
		return nil, err
	}
	store := &Store{path: path, maxSize: maxSize, db: db, encoder: encoder, decoder: decoder}
	if err := store.initialize(); err != nil {
		_ = store.Close()
		return nil, err
	}
	store.size.Store(statStoreFile(path))
	return store, nil
}

func (s *Store) initialize() error {
	s.policyRaw = make(map[string]int64)
	s.reportRaw = make(map[string]int64)
	return s.db.Update(func(tx *bbolt.Tx) error {
		meta, err := tx.CreateBucketIfNotExists(metaBucket)
		if err != nil {
			return err
		}
		if _, err = tx.CreateBucketIfNotExists(policiesBucket); err != nil {
			return err
		}
		if _, err = tx.CreateBucketIfNotExists(reportsBucket); err != nil {
			return err
		}
		schema := meta.Get(schemaKey)
		if schema == nil {
			if err := meta.Put(schemaKey, uint64Bytes(storeSchemaVersion)); err != nil {
				return err
			}
		} else if len(schema) != 8 || binary.BigEndian.Uint64(schema) != storeSchemaVersion {
			return fmt.Errorf("unsupported traffic-control store schema")
		}
		var total int64
		if err := indexBucket(tx.Bucket(policiesBucket), s.policyRaw, &total); err != nil {
			return err
		}
		if err := indexBucket(tx.Bucket(reportsBucket), s.reportRaw, &total); err != nil {
			return err
		}
		s.uncompressed.Store(total)
		return nil
	})
}

func indexBucket(bucket *bbolt.Bucket, index map[string]int64, total *int64) error {
	cursor := bucket.Cursor()
	for key, value := cursor.First(); key != nil; key, value = cursor.Next() {
		rawLen := blobRawLength(value)
		index[string(key)] = rawLen
		*total += rawLen
	}
	return nil
}

func blobRawLength(value []byte) int64 {
	if len(value) >= 12 {
		return int64(binary.BigEndian.Uint32(value[4:8]))
	}
	return int64(len(value))
}

func (s *Store) Load() (map[string]*policyState, map[string]*reportSeries, int64, error) {
	states := make(map[string]*policyState)
	reports := make(map[string]*reportSeries)
	var checkpoint int64
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.db == nil {
		return nil, nil, 0, ErrStoreClosed
	}
	err := s.db.View(func(tx *bbolt.Tx) error {
		meta := tx.Bucket(metaBucket)
		if value := meta.Get(checkpointKey); len(value) == 8 {
			checkpoint = int64(binary.BigEndian.Uint64(value))
		}
		if err := tx.Bucket(policiesBucket).ForEach(func(key, value []byte) error {
			var persisted persistedPolicy
			if err := s.decodeJSON(value, &persisted); err != nil {
				return fmt.Errorf("decode policy %q: %w", key, err)
			}
			if persisted.Buckets == nil {
				persisted.Buckets = make(map[int64]Counters)
			}
			state := &policyState{ID: persisted.ID, Identity: persisted.Identity, Generation: persisted.Generation, Counters: persisted.Counters, Buckets: persisted.Buckets, LastUpdated: persisted.LastUpdated, LastReset: persisted.LastReset, LastSeen: persisted.LastSeen}
			state.OverQuota.Store(persisted.OverQuota)
			states[persisted.ID] = state
			return nil
		}); err != nil {
			return err
		}
		return tx.Bucket(reportsBucket).ForEach(func(key, value []byte) error {
			var persisted persistedReport
			if err := s.decodeJSON(value, &persisted); err != nil {
				return fmt.Errorf("decode report %q: %w", key, err)
			}
			if persisted.Hourly == nil {
				persisted.Hourly = make(map[int64]Counters)
			}
			if persisted.Daily == nil {
				persisted.Daily = make(map[int64]Counters)
			}
			if persisted.Monthly == nil {
				persisted.Monthly = make(map[int64]Counters)
			}
			if persisted.Rolled == nil {
				persisted.Rolled = make(map[int64]bool)
			}
			reports[persisted.Key] = &reportSeries{Key: persisted.Key, Updated: persisted.Updated, Hourly: persisted.Hourly, Daily: persisted.Daily, Monthly: persisted.Monthly, Rolled: persisted.Rolled}
			return nil
		})
	})
	return states, reports, checkpoint, err
}

type dirtyPolicy struct {
	id     string
	state  *policyState
	seq    uint64
	data   []byte
	rawLen int64
}

type dirtyReport struct {
	key    string
	series *reportSeries
	seq    uint64
	data   []byte
	rawLen int64
}

// Save persists only entries whose dirtySeq changed since the previous save.
// Every checkpoint used to JSON+zstd encode and rewrite every policy and report
// series (including full multi-week histories), growing CPU and flash I/O with
// total accumulated history. Removed entries are deleted from the buckets
// directly instead of deleting and recreating the buckets.
func (s *Store) Save(states map[string]*policyState, reports map[string]*reportSeries, checkpoint int64) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.db == nil {
		return ErrStoreClosed
	}

	stateKeys := make(map[string]struct{}, len(states))
	var dirtyPolicies []dirtyPolicy
	for id, state := range states {
		stateKeys[id] = struct{}{}
		state.mu.Lock()
		seq := state.dirtySeq
		if seq == 0 {
			state.mu.Unlock()
			continue
		}
		flushPolicyBucketCache(state)
		persisted := persistedPolicy{ID: state.ID, Identity: state.Identity, Generation: state.Generation, Counters: state.Counters, Buckets: cloneCountersMap(state.Buckets), OverQuota: state.OverQuota.Load(), LastUpdated: state.LastUpdated, LastReset: state.LastReset, LastSeen: state.LastSeen}
		state.mu.Unlock()
		encoded, rawLen, err := s.encodeJSON(persisted)
		if err != nil {
			return err
		}
		dirtyPolicies = append(dirtyPolicies, dirtyPolicy{id: id, state: state, seq: seq, data: encoded, rawLen: int64(rawLen)})
	}

	reportKeys := make(map[string]struct{}, len(reports))
	var dirtyReports []dirtyReport
	for key, series := range reports {
		reportKeys[key] = struct{}{}
		series.mu.Lock()
		seq := series.dirtySeq
		if seq == 0 {
			series.mu.Unlock()
			continue
		}
		persisted := persistedReport{Key: series.Key, Updated: series.Updated, Hourly: cloneCountersMap(series.Hourly), Daily: cloneCountersMap(series.Daily), Monthly: cloneCountersMap(series.Monthly), Rolled: cloneBoolMap(series.Rolled)}
		series.mu.Unlock()
		encoded, rawLen, err := s.encodeJSON(persisted)
		if err != nil {
			return err
		}
		dirtyReports = append(dirtyReports, dirtyReport{key: key, series: series, seq: seq, data: encoded, rawLen: int64(rawLen)})
	}

	// The persisted key index replaces full-bucket cursor scans: only keys
	// removed from states/reports are deleted, and uncompressed bytes are
	// updated from encoded raw lengths instead of re-summing every blob.
	var removePolicies, removeReports []string
	for key := range s.policyRaw {
		if _, keep := stateKeys[key]; !keep {
			removePolicies = append(removePolicies, key)
		}
	}
	for key := range s.reportRaw {
		if _, keep := reportKeys[key]; !keep {
			removeReports = append(removeReports, key)
		}
	}

	err := s.db.Update(func(tx *bbolt.Tx) error {
		policyBucket, err := tx.CreateBucketIfNotExists(policiesBucket)
		if err != nil {
			return err
		}
		for _, key := range removePolicies {
			if err := policyBucket.Delete([]byte(key)); err != nil {
				return err
			}
		}
		for _, item := range dirtyPolicies {
			if err := policyBucket.Put([]byte(item.id), item.data); err != nil {
				return err
			}
		}
		reportBucket, err := tx.CreateBucketIfNotExists(reportsBucket)
		if err != nil {
			return err
		}
		for _, key := range removeReports {
			if err := reportBucket.Delete([]byte(key)); err != nil {
				return err
			}
		}
		for _, item := range dirtyReports {
			if err := reportBucket.Put([]byte(item.key), item.data); err != nil {
				return err
			}
		}
		return tx.Bucket(metaBucket).Put(checkpointKey, uint64Bytes(uint64(checkpoint)))
	})
	if err != nil {
		return err
	}
	total := s.uncompressed.Load()
	for _, key := range removePolicies {
		total -= s.policyRaw[key]
		delete(s.policyRaw, key)
	}
	for _, item := range dirtyPolicies {
		if old, ok := s.policyRaw[item.id]; ok {
			total -= old
		}
		s.policyRaw[item.id] = item.rawLen
		total += item.rawLen
	}
	for _, key := range removeReports {
		total -= s.reportRaw[key]
		delete(s.reportRaw, key)
	}
	for _, item := range dirtyReports {
		if old, ok := s.reportRaw[item.key]; ok {
			total -= old
		}
		s.reportRaw[item.key] = item.rawLen
		total += item.rawLen
	}
	for _, item := range dirtyPolicies {
		item.state.mu.Lock()
		if item.state.dirtySeq == item.seq {
			item.state.dirtySeq = 0
		}
		item.state.mu.Unlock()
	}
	for _, item := range dirtyReports {
		item.series.mu.Lock()
		if item.series.dirtySeq == item.seq {
			item.series.dirtySeq = 0
		}
		item.series.mu.Unlock()
	}
	s.uncompressed.Store(total)
	size := statStoreFile(s.path)
	s.size.Store(size)
	s.saveCount++
	if s.maxSize > 0 && size > s.maxSize {
		return fmt.Errorf("%w: %d bytes exceeds %d", ErrStoreLimit, size, s.maxSize)
	}
	if s.saveCount == 1 || s.saveCount%12 == 0 {
		s.scheduleBackupLocked()
	}
	return nil
}

func replaceBucket(tx *bbolt.Tx, name []byte, fill func(*bbolt.Bucket) error) error {
	if err := tx.DeleteBucket(name); err != nil && !errors.Is(err, bbolt.ErrBucketNotFound) {
		return err
	}
	bucket, err := tx.CreateBucket(name)
	if err != nil {
		return err
	}
	return fill(bucket)
}

func (s *Store) encodeJSON(value any) ([]byte, int, error) {
	raw, err := json.Marshal(value)
	if err != nil {
		return nil, 0, err
	}
	header := make([]byte, 12)
	binary.BigEndian.PutUint32(header[4:8], uint32(len(raw)))
	binary.BigEndian.PutUint32(header[8:12], crc32.Checksum(raw, crcTable))
	if len(raw) < compressionFloor {
		copy(header[:4], rawMagic)
		return append(header, raw...), len(raw), nil
	}
	copy(header[:4], compressedMagic)
	return append(header, s.encoder.EncodeAll(raw, nil)...), len(raw), nil
}

func (s *Store) decodeJSON(value []byte, target any) error {
	if len(value) < 12 {
		return io.ErrUnexpectedEOF
	}
	length := binary.BigEndian.Uint32(value[4:8])
	if length > maxDecodedBlob {
		return errors.New("traffic-control blob exceeds decode limit")
	}
	var raw []byte
	var err error
	switch string(value[:4]) {
	case rawMagic:
		raw = append([]byte(nil), value[12:]...)
	case compressedMagic:
		raw, err = s.decoder.DecodeAll(value[12:], make([]byte, 0, int(length)))
	default:
		return errors.New("unknown traffic-control blob codec")
	}
	if err != nil {
		return err
	}
	if len(raw) != int(length) {
		return errors.New("traffic-control blob length mismatch")
	}
	if crc32.Checksum(raw, crcTable) != binary.BigEndian.Uint32(value[8:12]) {
		return errors.New("traffic-control blob checksum mismatch")
	}
	return json.Unmarshal(raw, target)
}

func (s *Store) Backup(path string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.db == nil {
		return ErrStoreClosed
	}
	return s.backupDB(s.db, path)
}

// scheduleBackupLocked launches the periodic full-store backup on a snapshot
// of the committed database. It runs outside s.mu and the manager lock so a
// checkpoint/portal status read is not delayed by the full copy and sync.
func (s *Store) scheduleBackupLocked() {
	db := s.db
	if db == nil {
		return
	}
	path := s.path + ".bak"
	s.backupWG.Add(1)
	go func() {
		defer s.backupWG.Done()
		if err := s.backupDB(db, path); err != nil {
			log.Warnln("traffic-control store backup failed: %s", err)
		}
	}()
}

func (s *Store) backupDB(db *bbolt.DB, path string) error {
	s.backupMu.Lock()
	defer s.backupMu.Unlock()
	tmp := path + ".tmp"
	_ = os.Remove(tmp)
	file, err := os.OpenFile(tmp, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	err = db.View(func(tx *bbolt.Tx) error { _, copyErr := tx.WriteTo(file); return copyErr })
	if err == nil {
		err = file.Sync()
	}
	closeErr := file.Close()
	if err == nil {
		err = closeErr
	}
	if err != nil {
		_ = os.Remove(tmp)
		return err
	}
	previous := path + ".old"
	_ = os.Remove(previous)
	if renameErr := os.Rename(path, previous); renameErr != nil && !errors.Is(renameErr, os.ErrNotExist) {
		_ = os.Remove(tmp)
		return renameErr
	}
	if renameErr := os.Rename(tmp, path); renameErr != nil {
		_ = os.Rename(previous, path)
		return renameErr
	}
	_ = os.Remove(previous)
	return nil
}

func (s *Store) Compact() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.db == nil {
		return ErrStoreClosed
	}
	// Periodic backups use the current db on a snapshot read transaction;
	// wait for them before closing/reopening the database below.
	s.backupWG.Wait()
	tmp := s.path + ".compact"
	_ = os.Remove(tmp)
	destination, err := bbolt.Open(tmp, 0o600, &bbolt.Options{Timeout: time.Second, NoStatistics: true})
	if err != nil {
		return err
	}
	err = bbolt.Compact(destination, s.db, 4<<20)
	if err == nil {
		// Make the compacted file durable before it is renamed over the primary.
		err = destination.Sync()
	}
	closeDestinationErr := destination.Close()
	if err == nil {
		err = closeDestinationErr
	}
	if err != nil {
		_ = os.Remove(tmp)
		return err
	}
	if err = s.db.Close(); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	s.db = nil
	// Keep the previous primary until the compacted copy has been reopened and
	// verified; OpenStore can also restore it if power is lost between renames.
	previous := s.path + ".precompact"
	_ = os.Remove(previous)
	if err = os.Rename(s.path, previous); err != nil {
		reopenErr := s.reopenLocked()
		return errors.Join(err, reopenErr)
	}
	syncDir(s.path)
	if err = os.Rename(tmp, s.path); err != nil {
		restoreErr := os.Rename(previous, s.path)
		reopenErr := s.reopenLocked()
		return errors.Join(err, restoreErr, reopenErr)
	}
	syncDir(s.path)
	if err = s.reopenLocked(); err != nil {
		// The compacted copy failed to open: put the previous primary back and
		// reopen it, retrying once in case bbolt.Open only lost a lock race.
		failed := s.path + ".failedcompact"
		_ = os.Remove(failed)
		moveFailedErr := os.Rename(s.path, failed)
		restoreErr := os.Rename(previous, s.path)
		if restoreErr == nil {
			syncDir(s.path)
		}
		reopenErr := s.reopenLocked()
		if reopenErr != nil {
			reopenErr = s.reopenLocked()
		}
		return errors.Join(err, moveFailedErr, restoreErr, reopenErr)
	}
	_ = os.Remove(previous)
	s.size.Store(statStoreFile(s.path))
	return nil
}

// syncDir flushes a directory entry update (such as a rename) to disk where the
// platform supports syncing directory handles. Failures are ignored because not
// every filesystem allows it.
func syncDir(path string) {
	dir, err := os.Open(filepath.Dir(path))
	if err != nil {
		return
	}
	_ = dir.Sync()
	_ = dir.Close()
}

// Size returns the cached committed store file size updated by Open, Save and
// Compact, so callers never block on or stat the store under its mutex.
func (s *Store) Size() int64 { return s.size.Load() }

func statStoreFile(path string) int64 {
	info, err := os.Stat(path)
	if err != nil {
		return 0
	}
	return info.Size()
}

func (s *Store) reopenLocked() error {
	// bbolt.Open creates a fresh database when the path is missing. Refuse to
	// do that here: reopening must never replace an unexpected missing or empty
	// store with a new empty database.
	info, err := os.Lstat(s.path)
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() || info.Size() == 0 {
		return fmt.Errorf("traffic-control store %q is not a valid database file", s.path)
	}
	db, err := bbolt.Open(s.path, 0o600, &bbolt.Options{Timeout: time.Second, NoStatistics: true})
	if err != nil {
		return err
	}
	s.db = db
	return nil
}

func (s *Store) UncompressedBytes() int64 { return s.uncompressed.Load() }

func (s *Store) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.backupWG.Wait()
	var err error
	if s.db != nil {
		err = s.db.Close()
		s.db = nil
	}
	if s.encoder != nil {
		s.encoder.Close()
	}
	if s.decoder != nil {
		s.decoder.Close()
	}
	return err
}

func cloneCountersMap(source map[int64]Counters) map[int64]Counters {
	result := make(map[int64]Counters, len(source))
	for key, value := range source {
		result[key] = value
	}
	return result
}

func cloneBoolMap(source map[int64]bool) map[int64]bool {
	result := make(map[int64]bool, len(source))
	for key, value := range source {
		result[key] = value
	}
	return result
}

func uint64Bytes(value uint64) []byte {
	result := make([]byte, 8)
	binary.BigEndian.PutUint64(result, value)
	return result
}

func compactBolt(source *bbolt.DB, destination string) error {
	var buffer bytes.Buffer
	if err := source.View(func(tx *bbolt.Tx) error { _, err := tx.WriteTo(&buffer); return err }); err != nil {
		return err
	}
	return os.WriteFile(destination, buffer.Bytes(), 0o600)
}

// storeRecoverySuffixes lists the side copies that may exist next to the
// primary store file, ordered by preference when their timestamps tie:
// .precompact is the previous primary kept by Compact, .compact the newly
// compacted copy, and .bak/.bak.old the periodic backups.
var storeRecoverySuffixes = []string{".precompact", ".compact", ".bak", ".bak.old"}

// recoverMissingStore restores the newest valid side copy when the primary
// store file is absent but a compaction or backup copy survives, for example
// after a crash between the two renames in Compact. A missing primary with no
// side copies is a fresh store and is left for bbolt to initialize. A missing
// primary with only invalid side copies fails closed instead of silently
// starting from an empty database.
func recoverMissingStore(path string) error {
	if _, err := os.Lstat(path); err == nil {
		return nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	type candidate struct {
		path    string
		modTime time.Time
		order   int
	}
	var candidates []candidate
	for order, suffix := range storeRecoverySuffixes {
		candidatePath := path + suffix
		info, err := os.Lstat(candidatePath)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return err
		}
		if !info.Mode().IsRegular() {
			continue
		}
		candidates = append(candidates, candidate{path: candidatePath, modTime: info.ModTime(), order: order})
	}
	if len(candidates) == 0 {
		return nil
	}
	sort.Slice(candidates, func(i, j int) bool {
		if !candidates[i].modTime.Equal(candidates[j].modTime) {
			return candidates[i].modTime.After(candidates[j].modTime)
		}
		return candidates[i].order < candidates[j].order
	})
	var lastErr error
	for _, item := range candidates {
		if err := validateBoltFile(item.path); err != nil {
			lastErr = err
			continue
		}
		if err := copyStoreFile(item.path, path); err != nil {
			return fmt.Errorf("restore traffic-control store from %q: %w", item.path, err)
		}
		return nil
	}
	return fmt.Errorf("traffic-control store %q is missing and no valid side copy could be restored: %w", path, lastErr)
}

// validateBoltFile checks that path can be opened as a bbolt database without
// modifying it.
func validateBoltFile(path string) error {
	db, err := bbolt.Open(path, 0o600, &bbolt.Options{Timeout: time.Second, NoStatistics: true, ReadOnly: true})
	if err != nil {
		return err
	}
	return db.Close()
}

func openBoltWithRecovery(path string) (*bbolt.DB, error) {
	options := &bbolt.Options{Timeout: time.Second, NoStatistics: true}
	db, err := bbolt.Open(path, 0o600, options)
	if err == nil {
		return db, nil
	}
	if !errors.Is(err, bbolt.ErrInvalid) && !errors.Is(err, bbolt.ErrChecksum) && !errors.Is(err, bbolt.ErrVersionMismatch) {
		return nil, err
	}
	backup := path + ".bak"
	if _, statErr := os.Stat(backup); statErr != nil {
		return nil, err
	}
	corrupt := fmt.Sprintf("%s.corrupt-%d", path, time.Now().Unix())
	if renameErr := os.Rename(path, corrupt); renameErr != nil && !errors.Is(renameErr, os.ErrNotExist) {
		return nil, errors.Join(err, renameErr)
	}
	if copyErr := copyStoreFile(backup, path); copyErr != nil {
		return nil, errors.Join(err, copyErr)
	}
	return bbolt.Open(path, 0o600, options)
}

func copyStoreFile(source, destination string) error {
	input, err := os.Open(source)
	if err != nil {
		return err
	}
	defer input.Close()
	tmp := destination + ".recover"
	_ = os.Remove(tmp)
	output, err := os.OpenFile(tmp, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	_, err = io.Copy(output, input)
	if err == nil {
		err = output.Sync()
	}
	closeErr := output.Close()
	if err == nil {
		err = closeErr
	}
	if err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return os.Rename(tmp, destination)
}
