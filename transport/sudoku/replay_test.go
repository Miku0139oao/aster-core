package sudoku

import (
	"fmt"
	"testing"
	"time"
)

func TestHandshakeReplayTTLCoversClockSkew(t *testing.T) {
	skew := kipHandshakeSkew
	if earlyKIPHandshakeTTL > skew {
		skew = earlyKIPHandshakeTTL
	}
	if handshakeReplayTTL < 2*skew {
		t.Fatalf("handshakeReplayTTL = %v, want >= 2*skew (%v)", handshakeReplayTTL, 2*skew)
	}
}

func TestReplayProtectorBoundsUserSets(t *testing.T) {
	p := &handshakeReplayProtector{}
	now := time.Now()
	total := handshakeReplayMaxUsers + 256
	for i := 0; i < total; i++ {
		var nonce [kipHelloNonceSize]byte
		nonce[0] = byte(i)
		nonce[1] = byte(i >> 8)
		if !p.allow(fmt.Sprintf("user-%d", i), nonce, now) {
			t.Fatalf("fresh nonce rejected for user %d", i)
		}
	}
	p.mu.Lock()
	n := len(p.users)
	p.mu.Unlock()
	if n > handshakeReplayMaxUsers {
		t.Fatalf("replay user sets = %d, want <= %d", n, handshakeReplayMaxUsers)
	}
}

func TestEarlyHandshakeReplayKeyedByServerIdentity(t *testing.T) {
	const key = "early-replay-identity-key"
	tables, err := NewTablesWithCustomPatterns(ClientAEADSeed(key), "prefer_ascii", "", nil)
	if err != nil {
		t.Fatalf("build tables: %v", err)
	}
	clientCfg := EarlyCodecConfig{
		PSK:                ClientAEADSeed(key),
		AEAD:               "chacha20-poly1305",
		EnablePureDownlink: true,
	}
	serverCfg := EarlyCodecConfig{
		PSK:                ServerAEADSeed(key),
		AEAD:               "chacha20-poly1305",
		EnablePureDownlink: true,
	}
	table := tables[0]
	p := &handshakeReplayProtector{}

	var lastPayload []byte
	for i := 0; i < 16; i++ {
		userHash := [kipHelloUserHashSize]byte{byte(i), 0xaa}
		hs, err := NewHTTPMaskClientEarlyHandshake(clientCfg, table, table.Hint(), true, userHash, KIPFeatAll)
		if err != nil {
			t.Fatalf("client early handshake %d: %v", i, err)
		}
		if _, err := ProcessEarlyClientPayload(serverCfg, tables, hs.RequestPayload, p.allow); err != nil {
			t.Fatalf("process early payload %d: %v", i, err)
		}
		lastPayload = hs.RequestPayload
	}

	p.mu.Lock()
	n := len(p.users)
	p.mu.Unlock()
	if n != 1 {
		t.Fatalf("replay user sets = %d, want 1 (keyed by server identity, not client UserHash)", n)
	}

	if _, err := ProcessEarlyClientPayload(serverCfg, tables, lastPayload, p.allow); err == nil {
		t.Fatal("replayed early handshake payload was accepted")
	}
}
