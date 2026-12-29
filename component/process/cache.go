package process

import (
	"sync"
	"sync/atomic"
	"time"
)

const (
	pidCacheTTL = 5 * time.Second
	pidCacheMax = 512
)

type pidVal struct {
	name  string
	start uint64 // process creation time identifying the process instance; 0 means unknown
	exp   int64
}

var (
	pidMu     sync.RWMutex
	pidCache  = make(map[uint32]pidVal, 64)
	lastSweep int64
)

// lookupPidPath returns the cached path only when the entry was stored for the
// same process instance (start). A PID reused by another process within the
// TTL has a different start time, so it is treated as a miss and the stale
// entry is dropped. Entries with an unknown identity are never served.
func lookupPidPath(pid uint32, start uint64) (string, bool) {
	if start == 0 {
		return "", false
	}
	now := time.Now().UnixNano()
	maybeSweepExpired(now)

	pidMu.RLock()
	v, ok := pidCache[pid]
	pidMu.RUnlock()
	if !ok {
		return "", false
	}
	if v.start != start {
		pidMu.Lock()
		if cur, exists := pidCache[pid]; exists && cur.start != start {
			delete(pidCache, pid)
		}
		pidMu.Unlock()
		return "", false
	}
	if v.exp > now {
		return v.name, true
	}

	pidMu.Lock()
	cur, exists := pidCache[pid]
	if !exists {
		pidMu.Unlock()
		return "", false
	}
	if cur.exp <= now {
		delete(pidCache, pid)
		pidMu.Unlock()
		return "", false
	}
	if cur.start != start {
		pidMu.Unlock()
		return "", false
	}
	name := cur.name
	pidMu.Unlock()
	return name, true
}

// storePidPath caches name for pid under the given process identity. Entries
// without an identity are not cached because they cannot be revalidated.
func storePidPath(pid uint32, name string, start uint64) {
	if start == 0 {
		return
	}
	now := time.Now().UnixNano()
	v := pidVal{name: name, start: start, exp: now + int64(pidCacheTTL)}
	maybeSweepExpired(now)
	pidMu.Lock()
	if len(pidCache) >= pidCacheMax {
		for id, e := range pidCache {
			if e.exp <= now {
				delete(pidCache, id)
			}
		}
		if len(pidCache) >= pidCacheMax {
			n := 0
			for id := range pidCache {
				if id == pid {
					continue
				}
				delete(pidCache, id)
				n++
				if n >= pidCacheMax/2 {
					break
				}
			}
		}
	}
	pidCache[pid] = v
	pidMu.Unlock()
}

func maybeSweepExpired(now int64) {
	last := atomic.LoadInt64(&lastSweep)
	if now-last < int64(pidCacheTTL) {
		return
	}
	if !atomic.CompareAndSwapInt64(&lastSweep, last, now) {
		return
	}
	pidMu.Lock()
	for id, e := range pidCache {
		if e.exp <= now {
			delete(pidCache, id)
		}
	}
	pidMu.Unlock()
}

func resetCachesForTest() {
	pidMu.Lock()
	pidCache = make(map[uint32]pidVal, 64)
	atomic.StoreInt64(&lastSweep, 0)
	pidMu.Unlock()
}
