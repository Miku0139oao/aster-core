package hysteria2_realm

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"math/big"
	"net"
	stdhttp "net/http"
	"strings"
	"testing"
	"time"

	"github.com/Miku0139oao/aster-core/adapter/inbound"
	C "github.com/Miku0139oao/aster-core/constant"
	LC "github.com/Miku0139oao/aster-core/listener/config"
	"github.com/Miku0139oao/aster-core/log"

	"github.com/metacubex/http"
	"github.com/metacubex/http/httptest"
	"github.com/stretchr/testify/require"
	"golang.org/x/net/http2"
)

type stubTunnel struct{}

func (stubTunnel) HandleTCPConn(net.Conn, *C.Metadata)      {}
func (stubTunnel) HandleUDPPacket(C.UDPPacket, *C.Metadata) {}
func (stubTunnel) NatTable() C.NatTable                     { return nil }

func selfSignedPEM(t *testing.T) (certPEM, keyPEM string) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	template := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "hysteria2-realm-test"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		BasicConstraintsValid: true,
		DNSNames:              []string{"localhost"},
		IPAddresses:           []net.IP{net.IPv4(127, 0, 0, 1)},
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	require.NoError(t, err)
	keyDER, err := x509.MarshalECPrivateKey(key)
	require.NoError(t, err)
	return string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})),
		string(pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER}))
}

func newTestRealmListener(t *testing.T, alpn []string) *Listener {
	t.Helper()
	certPEM, keyPEM := selfSignedPEM(t)
	l, err := New(LC.Hysteria2RealmServer{
		Enable:           true,
		Listen:           "127.0.0.1:0",
		Token:            "realm-token",
		MaxRealms:        DefaultMaxRealms,
		MaxRealmsPerIP:   DefaultMaxRealmsPerIP,
		RealmNamePattern: DefaultRealmNamePattern,
		Certificate:      certPEM,
		PrivateKey:       keyPEM,
		ALPN:             alpn,
	}, inbound.NewListenConfig(), stubTunnel{})
	require.NoError(t, err)
	t.Cleanup(func() { _ = l.Close() })
	return l
}

func TestSessionTokenIsRedactedFromDebugLogs(t *testing.T) {
	sub := log.Subscribe()
	t.Cleanup(func() { log.UnSubscribe(sub) })

	s := newServer(serverConfig{realmToken: "realm-token"})

	register := httptest.NewRequest(http.MethodPost, "/v1/realm1", strings.NewReader(`{"addresses":["1.2.3.4:443"]}`))
	register.Header.Set("Authorization", "Bearer realm-token")
	rec := httptest.NewRecorder()
	s.handle(rec, register)
	require.Equal(t, http.StatusOK, rec.Code)

	var body struct {
		SessionID string `json:"session_id"`
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &body))
	require.Len(t, body.SessionID, 32)

	heartbeat := httptest.NewRequest(http.MethodPost, "/v1/realm1/heartbeat", strings.NewReader(`{}`))
	heartbeat.Header.Set("Authorization", "Bearer "+body.SessionID)
	rec = httptest.NewRecorder()
	s.handle(rec, heartbeat)
	require.Equal(t, http.StatusOK, rec.Code)

	deregister := httptest.NewRequest(http.MethodDelete, "/v1/realm1", nil)
	deregister.Header.Set("Authorization", "Bearer "+body.SessionID)
	rec = httptest.NewRecorder()
	s.handle(rec, deregister)
	require.Equal(t, http.StatusNoContent, rec.Code)

	var payloads []string
	deadline := time.After(500 * time.Millisecond)
collect:
	for {
		select {
		case ev := <-sub:
			payloads = append(payloads, ev.Payload)
		case <-deadline:
			break collect
		}
	}
	seen := 0
	for _, payload := range payloads {
		require.NotContains(t, payload, body.SessionID, "debug log leaked the session bearer token")
		if strings.Contains(payload, "session=") {
			seen++
		}
	}
	require.NotZero(t, seen, "expected session debug logs to be emitted")
}

func TestListenerAppliesALPNHTTP11(t *testing.T) {
	l := newTestRealmListener(t, []string{"http/1.1"})
	addr := l.AddrList()[0].String()

	conn, err := tls.Dial("tcp", addr, &tls.Config{
		InsecureSkipVerify: true,
		NextProtos:         []string{"http/1.1"},
	})
	require.NoError(t, err)
	defer conn.Close()
	require.Equal(t, "http/1.1", conn.ConnectionState().NegotiatedProtocol)
}

func TestListenerAppliesALPNH2(t *testing.T) {
	l := newTestRealmListener(t, []string{"h2"})
	addr := l.AddrList()[0].String()

	transport := &http2.Transport{
		TLSClientConfig: &tls.Config{
			InsecureSkipVerify: true,
			NextProtos:         []string{"h2"},
		},
	}
	defer transport.CloseIdleConnections()
	client := &stdhttp.Client{Transport: transport, Timeout: 5 * time.Second}
	resp, err := client.Get("https://" + addr + "/v1/realm1/events")
	require.NoError(t, err)
	defer resp.Body.Close()
	require.Equal(t, 2, resp.ProtoMajor, "negotiated protocol should be HTTP/2")
	// GET /v1/{id}/events without a session token is rejected by the handler.
	require.Equal(t, stdhttp.StatusUnauthorized, resp.StatusCode)
}
