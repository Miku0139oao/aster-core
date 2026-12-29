package outbound

import (
	"bytes"
	"context"
	"encoding/base64"
	"io"
	"net"
	"strings"
	"testing"
	"time"

	C "github.com/Miku0139oao/aster-core/constant"
)

func testRealityPublicKey() string {
	return base64.RawURLEncoding.EncodeToString(bytes.Repeat([]byte{1}, 32))
}

// newRealityWSPipe returns a dialer backed by an in-memory pipe whose peer
// drains reads, so a plain TLS handshake can only fail at the dial deadline.
func newRealityWSPipe(t *testing.T) C.Dialer {
	t.Helper()
	clientConn, serverConn := net.Pipe()
	t.Cleanup(func() {
		_ = clientConn.Close()
		_ = serverConn.Close()
	})
	go func() {
		_, _ = io.Copy(io.Discard, serverConn)
		_ = serverConn.Close()
	}()
	return dialerFunc(func(context.Context, string, string) (net.Conn, error) {
		return clientConn, nil
	})
}

// assertRealityWSUsesReality dials a WebSocket outbound carrying REALITY
// options but no client-fingerprint. REALITY requires uTLS, so the dial must
// return the REALITY error rather than silently falling back to a plain TLS
// WebSocket handshake.
func assertRealityWSUsesReality(t *testing.T, dial func(context.Context, *C.Metadata) (C.Conn, error)) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()

	_, err := dial(ctx, &C.Metadata{NetWork: C.TCP, Host: "example.com", DstPort: 443})
	if err == nil {
		t.Fatal("dial succeeded, want the REALITY client-fingerprint error")
	}
	if !strings.Contains(err.Error(), "REALITY is based on uTLS") {
		t.Fatalf("dial error = %v, want the REALITY uTLS error (plain TLS handshake was used?)", err)
	}
}

func TestVlessRealityOverWebsocketUsesReality(t *testing.T) {
	v, err := NewVless(VlessOption{
		BasicOption: BasicOption{DialerForAPI: newRealityWSPipe(t)},
		Name:        "test",
		Server:      "127.0.0.1",
		Port:        443,
		UUID:        "b831381d-6324-4d53-ad4f-8cda48b3081c",
		Network:     "ws",
		TLS:         true,
		ServerName:  "www.example.com",
		RealityOpts: RealityOptions{PublicKey: testRealityPublicKey()},
	})
	if err != nil {
		t.Fatalf("NewVless: %v", err)
	}
	defer v.Close()

	assertRealityWSUsesReality(t, v.DialContext)
}

func TestVmessRealityOverWebsocketUsesReality(t *testing.T) {
	v, err := NewVmess(VmessOption{
		BasicOption: BasicOption{DialerForAPI: newRealityWSPipe(t)},
		Name:        "test",
		Server:      "127.0.0.1",
		Port:        443,
		UUID:        "b831381d-6324-4d53-ad4f-8cda48b3081c",
		AlterID:     0,
		Cipher:      "auto",
		Network:     "ws",
		TLS:         true,
		ServerName:  "www.example.com",
		RealityOpts: RealityOptions{PublicKey: testRealityPublicKey()},
	})
	if err != nil {
		t.Fatalf("NewVmess: %v", err)
	}
	defer v.Close()

	assertRealityWSUsesReality(t, v.DialContext)
}

func TestTrojanRealityOverWebsocketUsesReality(t *testing.T) {
	v, err := NewTrojan(TrojanOption{
		BasicOption: BasicOption{DialerForAPI: newRealityWSPipe(t)},
		Name:        "test",
		Server:      "127.0.0.1",
		Port:        443,
		Password:    "password",
		Network:     "ws",
		SNI:         "www.example.com",
		RealityOpts: RealityOptions{PublicKey: testRealityPublicKey()},
	})
	if err != nil {
		t.Fatalf("NewTrojan: %v", err)
	}
	defer v.Close()

	assertRealityWSUsesReality(t, v.DialContext)
}
