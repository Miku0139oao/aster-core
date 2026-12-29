package outbound

import (
	"context"
	"errors"
	"net"
	"net/netip"
	"strings"
	"testing"

	"github.com/Miku0139oao/aster-core/component/ech"
)

// tuicFailDialer fails every dial so the test can observe which stage the
// TUIC dial reaches.
type tuicFailDialer struct{}

func (tuicFailDialer) DialContext(context.Context, string, string) (net.Conn, error) {
	return nil, errors.New("unexpected TCP dial")
}

func (tuicFailDialer) ListenPacket(context.Context, string, string, netip.AddrPort) (net.PacketConn, error) {
	return nil, errors.New("unexpected UDP dial")
}

func newTestTuic(t *testing.T) *Tuic {
	t.Helper()
	tu, err := NewTuic(TuicOption{
		BasicOption: BasicOption{DialerForAPI: tuicFailDialer{}},
		Name:        "test",
		Server:      "127.0.0.1",
		Port:        443,
		UUID:        "b831381d-6324-4d53-ad4f-8cda48b3081c",
		Password:    "password",
	})
	if err != nil {
		t.Fatalf("NewTuic: %v", err)
	}
	t.Cleanup(func() { _ = tu.Close() })
	return tu
}

// TestTuicDialAppliesECHConfig covers the dial path: ech-opts was parsed and
// stored but never handed to the TLS config passed to the QUIC dial.
func TestTuicDialAppliesECHConfig(t *testing.T) {
	tu := newTestTuic(t)

	called := false
	tu.echConfig = &ech.Config{GetEncryptedClientHelloConfigList: func(context.Context, string) ([]byte, error) {
		called = true
		return nil, errors.New("no ech config")
	}}

	_, err := tu.dial(context.Background())
	if err == nil {
		t.Fatal("dial succeeded, want the ECH config error")
	}
	if !called {
		t.Fatalf("dial error = %v; echConfig.ClientHandle was never invoked", err)
	}
	if !strings.Contains(err.Error(), "resolve ECH config error") {
		t.Fatalf("dial error = %v, want it to contain resolve ECH config error", err)
	}
}

// TestTuicDialDoesNotMutateSharedTLSConfig verifies the ECH config list is set
// on a per-dial clone, since the pool dials concurrently with the shared config.
func TestTuicDialDoesNotMutateSharedTLSConfig(t *testing.T) {
	tu := newTestTuic(t)

	tu.echConfig = &ech.Config{GetEncryptedClientHelloConfigList: func(context.Context, string) ([]byte, error) {
		return []byte{1, 2, 3}, nil
	}}

	_, err := tu.dial(context.Background())
	if err == nil || !strings.Contains(err.Error(), "unexpected UDP dial") {
		t.Fatalf("dial error = %v, want the underlying dial error", err)
	}
	if tu.tlsConfig.EncryptedClientHelloConfigList != nil {
		t.Fatal("dial mutated the shared TLS config")
	}
}
