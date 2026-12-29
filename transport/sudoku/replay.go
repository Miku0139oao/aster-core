package sudoku

import (
	"sync"
	"time"
)

// handshakeReplayTTL must outlive the full timestamp acceptance window of a hello.
// A hello is accepted while |now - ts| <= skew, so a hello from a clock S seconds
// ahead stays valid for 2*skew after it was first seen; a shorter TTL would forget
// the nonce while the same hello is still timestamp-valid.
var handshakeReplayTTL = 2*max(kipHandshakeSkew, earlyKIPHandshakeTTL) + 15*time.Second

const (
	// handshakeReplayMaxUsers bounds the per-identity replay sets. Identities are
	// derived from server key material, so this only guards against many distinct
	// server keys sharing one process.
	handshakeReplayMaxUsers = 1024
)

type nonceSet struct {
	mu         sync.Mutex
	m          map[[kipHelloNonceSize]byte]time.Time
	maxEntries int
	lastPrune  time.Time
}

func newNonceSet(maxEntries int) *nonceSet {
	if maxEntries <= 0 {
		maxEntries = 4096
	}
	return &nonceSet{
		m:          make(map[[kipHelloNonceSize]byte]time.Time),
		maxEntries: maxEntries,
	}
}

func (s *nonceSet) allow(nonce [kipHelloNonceSize]byte, now time.Time, ttl time.Duration) bool {
	s.mu.Lock()
	defer s.mu.Unlock()

	if ttl <= 0 {
		ttl = handshakeReplayTTL
	}

	if now.Sub(s.lastPrune) > ttl/2 || len(s.m) > s.maxEntries {
		for k, exp := range s.m {
			if !now.Before(exp) {
				delete(s.m, k)
			}
		}
		s.lastPrune = now
		for len(s.m) > s.maxEntries {
			for k := range s.m {
				delete(s.m, k)
				break
			}
		}
	}

	if exp, ok := s.m[nonce]; ok && now.Before(exp) {
		return false
	}
	s.m[nonce] = now.Add(ttl)
	return true
}

type replayUserSet struct {
	set      *nonceSet
	lastSeen time.Time
}

type handshakeReplayProtector struct {
	mu    sync.Mutex
	users map[string]*replayUserSet
}

func (p *handshakeReplayProtector) allow(userHash string, nonce [kipHelloNonceSize]byte, now time.Time) bool {
	if userHash == "" {
		userHash = "_"
	}
	p.mu.Lock()
	if p.users == nil {
		p.users = make(map[string]*replayUserSet)
	}
	entry := p.users[userHash]
	if entry == nil {
		if len(p.users) >= handshakeReplayMaxUsers {
			p.pruneLocked(now)
		}
		if len(p.users) >= handshakeReplayMaxUsers {
			p.evictOldestLocked()
		}
		entry = &replayUserSet{set: newNonceSet(4096)}
		p.users[userHash] = entry
	}
	entry.lastSeen = now
	set := entry.set
	p.mu.Unlock()
	return set.allow(nonce, now, handshakeReplayTTL)
}

// pruneLocked drops sets that have been idle long enough for all their nonces to expire.
func (p *handshakeReplayProtector) pruneLocked(now time.Time) {
	cutoff := now.Add(-2 * handshakeReplayTTL)
	for key, entry := range p.users {
		if entry.lastSeen.Before(cutoff) {
			delete(p.users, key)
		}
	}
}

func (p *handshakeReplayProtector) evictOldestLocked() {
	var (
		oldestKey string
		oldest    time.Time
		found     bool
	)
	for key, entry := range p.users {
		if !found || entry.lastSeen.Before(oldest) {
			oldestKey, oldest, found = key, entry.lastSeen, true
		}
	}
	if found {
		delete(p.users, oldestKey)
	}
}

// replayIdentityKey derives the replay set identity from server-side key material.
// The client-supplied hello UserHash is unauthenticated for this purpose and must
// not be used as a map key: one peer could otherwise create unlimited replay sets.
func replayIdentityKey(seed string) string {
	return KIPUserHashHexFromKey(seed)
}

var globalHandshakeReplay = &handshakeReplayProtector{}
