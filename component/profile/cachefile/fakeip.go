package cachefile

import (
	"bytes"
	"net/netip"

	"github.com/Miku0139oao/aster-core/log"

	"github.com/metacubex/bbolt"
)

type FakeIpStore struct {
	*CacheFile
	bucketName []byte
}

func (c *CacheFile) FakeIpStore() *FakeIpStore {
	return &FakeIpStore{c, bucketFakeip}
}

func (c *CacheFile) FakeIpStore6() *FakeIpStore {
	return &FakeIpStore{c, bucketFakeip6}
}

func (c *FakeIpStore) GetByHost(host string) (ip netip.Addr, exist bool) {
	if c.DB == nil {
		return
	}
	c.DB.View(func(t *bbolt.Tx) error {
		if bucket := t.Bucket(c.bucketName); bucket != nil {
			if v := bucket.Get([]byte(host)); v != nil {
				ip, exist = netip.AddrFromSlice(v)
			}
		}
		return nil
	})
	return
}

// FakeIPOpKind identifies one mutation applied to the persistent fake-IP
// bucket. Ops are applied in order inside a single bbolt update transaction by
// ApplyBatch, which preserves the semantics of the individual Put/Delete
// methods while coalescing many mapping writes into one commit.
type FakeIPOpKind uint8

const (
	FakeIPPutHost FakeIPOpKind = iota + 1
	FakeIPPutIP
	FakeIPPutPair
	FakeIPDelIP
)

// FakeIPOp is one fake-IP mapping mutation. Host is the hostname for PutHost
// and PutPair, the mapped hostname for PutIP, and unused for DelIP.
type FakeIPOp struct {
	Kind FakeIPOpKind
	Host string
	IP   netip.Addr
}

func putHostBucket(bucket *bbolt.Bucket, host string, ip netip.Addr) error {
	return bucket.Put([]byte(host), ip.AsSlice())
}

func putIPBucket(bucket *bbolt.Bucket, ip netip.Addr, host string) error {
	return bucket.Put(ip.AsSlice(), []byte(host))
}

func putPairBucket(bucket *bbolt.Bucket, host string, ip netip.Addr) error {
	hostBytes := []byte(host)
	ipBytes := ip.AsSlice()
	if oldHost := bucket.Get(ipBytes); len(oldHost) > 0 && !bytes.Equal(oldHost, hostBytes) {
		if current := bucket.Get(oldHost); bytes.Equal(current, ipBytes) {
			if err := bucket.Delete(oldHost); err != nil {
				return err
			}
		}
	}
	if err := bucket.Put(ipBytes, hostBytes); err != nil {
		return err
	}
	return bucket.Put(hostBytes, ipBytes)
}

func delByIPBucket(bucket *bbolt.Bucket, ip netip.Addr) error {
	addr := ip.AsSlice()
	host := bucket.Get(addr)
	err := bucket.Delete(addr)
	if len(host) > 0 {
		// A stale reverse entry may outlive a host->IP remap; only
		// delete the forward key when it still points at this address.
		if current := bucket.Get(host); bytes.Equal(current, addr) {
			if err = bucket.Delete(host); err != nil {
				return err
			}
		}
	}
	return err
}

// validFakeIPOp reports whether op has the keys bbolt requires. A single
// invalid op used to make bucket.Put return ErrKeyRequired and roll back the
// whole coalesced batch, losing unrelated mappings queued in the same flush.
func validFakeIPOp(op FakeIPOp) bool {
	if !op.IP.IsValid() {
		return false
	}
	switch op.Kind {
	case FakeIPPutHost, FakeIPPutIP, FakeIPPutPair:
		return op.Host != ""
	case FakeIPDelIP:
		return true
	default:
		return false
	}
}

// ApplyBatch applies all valid ops in one bbolt update transaction. It returns
// nil without touching the DB when the cache file is unavailable or no op is
// valid.
func (c *FakeIpStore) ApplyBatch(ops []FakeIPOp) error {
	if c == nil || c.DB == nil || len(ops) == 0 {
		return nil
	}
	hasValid := false
	for _, op := range ops {
		if validFakeIPOp(op) {
			hasValid = true
			break
		}
	}
	if !hasValid {
		return nil
	}
	err := c.DB.Update(func(t *bbolt.Tx) error {
		bucket, err := t.CreateBucketIfNotExists(c.bucketName)
		if err != nil {
			return err
		}
		for _, op := range ops {
			if !validFakeIPOp(op) {
				log.Debugln("[CacheFile] skip invalid fake-ip cache op kind=%d host=%q ip=%v", op.Kind, op.Host, op.IP)
				continue
			}
			switch op.Kind {
			case FakeIPPutHost:
				err = putHostBucket(bucket, op.Host, op.IP)
			case FakeIPPutIP:
				err = putIPBucket(bucket, op.IP, op.Host)
			case FakeIPPutPair:
				err = putPairBucket(bucket, op.Host, op.IP)
			case FakeIPDelIP:
				err = delByIPBucket(bucket, op.IP)
			}
			if err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		log.Warnln("[CacheFile] write cache batch to %s failed: %s", c.DB.Path(), err.Error())
	}
	return err
}

func (c *FakeIpStore) PutByHost(host string, ip netip.Addr) {
	if c.DB == nil {
		return
	}
	_ = c.ApplyBatch([]FakeIPOp{{Kind: FakeIPPutHost, Host: host, IP: ip}})
}

// PutPair records a host<->IP mapping in a single bbolt transaction. Pool
// allocation previously issued DelByIP, PutByIP and PutByHost as separate
// write transactions, each committing (and fsyncing) independently while the
// pool mutex was held; one transaction removes those repeated commits and
// releases any prior host bound to the recycled IP only when its forward
// mapping still points at that IP.
func (c *FakeIpStore) PutPair(host string, ip netip.Addr) {
	if c.DB == nil {
		return
	}
	_ = c.ApplyBatch([]FakeIPOp{{Kind: FakeIPPutPair, Host: host, IP: ip}})
}

func (c *FakeIpStore) GetByIP(ip netip.Addr) (host string, exist bool) {
	if c.DB == nil {
		return
	}
	c.DB.View(func(t *bbolt.Tx) error {
		if bucket := t.Bucket(c.bucketName); bucket != nil {
			if v := bucket.Get(ip.AsSlice()); v != nil {
				host, exist = string(v), true
			}
		}
		return nil
	})
	return
}

func (c *FakeIpStore) PutByIP(ip netip.Addr, host string) {
	if c.DB == nil {
		return
	}
	_ = c.ApplyBatch([]FakeIPOp{{Kind: FakeIPPutIP, Host: host, IP: ip}})
}

func (c *FakeIpStore) DelByIP(ip netip.Addr) {
	if c.DB == nil {
		return
	}
	_ = c.ApplyBatch([]FakeIPOp{{Kind: FakeIPDelIP, IP: ip}})
}

func (c *FakeIpStore) FlushFakeIP() error {
	if c.DB == nil {
		return nil
	}
	err := c.DB.Update(func(t *bbolt.Tx) error {
		bucket := t.Bucket(c.bucketName)
		if bucket == nil {
			return nil
		}
		return t.DeleteBucket(c.bucketName)
	})
	return err
}

// PurgeOutOfRange deletes persisted host<->IP pairs whose address lies outside
// the [first, last) interval used for allocations. Keys listed in reservedKeys
// (the allocation state sentinels) are left untouched. It is a no-op when the
// cache file is not open.
func (c *FakeIpStore) PurgeOutOfRange(first, last netip.Addr, reservedKeys ...string) error {
	if c.DB == nil {
		return nil
	}
	inWindow := func(ip netip.Addr) bool {
		return ip.IsValid() && !ip.Less(first) && ip.Less(last)
	}
	isReserved := func(key []byte) bool {
		for _, reserved := range reservedKeys {
			if string(key) == reserved {
				return true
			}
		}
		return false
	}
	// Scan read-only first so a clean bucket (the common startup case) does
	// not commit an empty write transaction and trigger an fsync.
	var stale [][]byte
	err := c.DB.View(func(t *bbolt.Tx) error {
		bucket := t.Bucket(c.bucketName)
		if bucket == nil {
			return nil
		}
		cursor := bucket.Cursor()
		for k, v := cursor.First(); k != nil; k, v = cursor.Next() {
			if isReserved(k) {
				continue
			}
			// Hostnames of exactly 4 or 16 bytes parse as IP addresses, so
			// direction cannot be inferred from key length. An in-window key
			// is a reverse (IP -> host) entry; an entry whose value is an
			// in-window IP is a forward (host -> IP) entry and stays even when
			// its hostname bytes happen to parse as an IP.
			if ip, ok := netip.AddrFromSlice(k); ok && inWindow(ip) {
				continue
			}
			if ip, ok := netip.AddrFromSlice(v); ok && inWindow(ip) {
				continue
			}
			stale = append(stale, append([]byte(nil), k...))
		}
		return nil
	})
	if err == nil && len(stale) > 0 {
		err = c.DB.Update(func(t *bbolt.Tx) error {
			bucket := t.Bucket(c.bucketName)
			if bucket == nil {
				return nil
			}
			for _, key := range stale {
				if err := bucket.Delete(key); err != nil {
					return err
				}
			}
			return nil
		})
	}
	if err != nil {
		log.Warnln("[CacheFile] purge fake-ip cache from %s failed: %s", c.DB.Path(), err.Error())
	}
	return err
}
