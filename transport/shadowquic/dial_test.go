package shadowquic

import (
	"context"
	"errors"
	"net"
	"net/netip"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/Miku0139oao/aster-core/component/ca"
	"github.com/Miku0139oao/aster-core/component/dialer"

	"github.com/metacubex/jls-quic-go"
	"github.com/metacubex/jls-tls"
	"github.com/miekg/dns"
)

func TestJLSMonitorAuthEarlyHostnameFallback(t *testing.T) {
	if jlsMonitorAuthEarly("example.com:443", true) {
		t.Fatal("hostname candidates must authenticate before the dialer selects them")
	}
	if jlsMonitorAuthEarly("example.com:443", false) {
		t.Fatal("hostname candidates must authenticate even for non-early dials")
	}
	if !jlsMonitorAuthEarly("127.0.0.1:443", true) {
		t.Fatal("literal addresses should keep early auth monitoring")
	}
	if jlsMonitorAuthEarly("127.0.0.1:443", false) {
		t.Fatal("non-early literal dials should wait for handshake auth")
	}
	if !jlsMonitorAuthEarly("[::1]:443", true) {
		t.Fatal("IPv6 literals should keep early auth monitoring")
	}
}

func TestDialQuicHostnameZeroRTTAuth(t *testing.T) {
	const (
		username = "shadowquic-test-user"
		password = "shadowquic-test-password"
		host     = "shadowquic.test"
	)

	certPEM, keyPEM, _, err := ca.NewRandomTLSKeyPair(ca.KeyPairTypeP256)
	if err != nil {
		t.Fatal(err)
	}
	cert, err := tls.X509KeyPair([]byte(certPEM), []byte(keyPEM))
	if err != nil {
		t.Fatal(err)
	}
	versions := DefaultQUICVersions()

	serverTLS := &tls.Config{
		MinVersion:   tls.VersionTLS13,
		Certificates: []tls.Certificate{cert},
		NextProtos:   []string{"h3"},
		JLSConfig: &tls.JLSConfig{
			Enable: true,
			Users:  []tls.JLSUser{{Username: username, Password: password}},
		},
	}
	listener, err := quic.ListenAddrEarly("127.0.0.1:0", serverTLS, &quic.Config{
		Versions:        versions,
		EnableDatagrams: true,
		Allow0RTT:       true,
		JLSConfig:       &quic.JLSConfig{UpstreamAddr: "127.0.0.1:1"},
	})
	if err != nil {
		t.Fatal(err)
	}
	var (
		acceptedMu sync.Mutex
		accepted   []*quic.Conn
	)
	defer func() {
		_ = listener.Close()
		acceptedMu.Lock()
		for _, conn := range accepted {
			_ = conn.CloseWithError(0, "")
		}
		acceptedMu.Unlock()
	}()
	go func() {
		for {
			conn, err := listener.Accept(context.Background())
			if err != nil {
				return
			}
			acceptedMu.Lock()
			accepted = append(accepted, conn)
			acceptedMu.Unlock()
		}
	}()

	cache := &testSessionCache{putCh: make(chan struct{}, 1)}
	clientTLS := &tls.Config{
		ServerName:         host,
		MinVersion:         tls.VersionTLS13,
		NextProtos:         []string{"h3"},
		ClientSessionCache: cache,
		JLSConfig: &tls.JLSConfig{
			Enable: true,
			User:   tls.JLSUser{Username: username, Password: password},
		},
	}
	clientQUIC := &quic.Config{
		Versions:        versions,
		EnableDatagrams: true,
	}
	_, port, err := net.SplitHostPort(listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	portNum, err := strconv.Atoi(port)
	if err != nil {
		t.Fatal(err)
	}
	addr := net.JoinHostPort(host, strconv.Itoa(portNum))
	opts := []dialer.Option{dialer.WithResolver(testResolver{addr: netip.MustParseAddr("127.0.0.1")})}

	dial := func() (net.PacketConn, *quic.Conn, error) {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		return DialQuic(ctx, addr, opts, testPacketDialer{}, clientTLS, clientQUIC, true)
	}

	pc, conn, err := dial()
	if err != nil {
		t.Fatalf("first dial failed: %v", err)
	}
	select {
	case <-cache.putCh:
	case <-time.After(5 * time.Second):
		_ = conn.CloseWithError(0, "")
		_ = pc.Close()
		t.Fatal("timed out waiting for the session ticket")
	}
	_ = conn.CloseWithError(0, "")
	_ = pc.Close()

	pc2, conn2, err := dial()
	if err != nil {
		t.Fatalf("resumed hostname 0-RTT dial failed: %v", err)
	}
	defer func() {
		_ = conn2.CloseWithError(0, "")
		_ = pc2.Close()
	}()
	if !conn2.ConnectionState().Used0RTT {
		t.Fatal("second dial did not resume with 0-RTT; test did not exercise the resumed handshake")
	}
}

func TestDialQuicZeroRTTStalledHandshakeHonorsContext(t *testing.T) {
	const (
		username = "shadowquic-test-user"
		password = "shadowquic-test-password"
		host     = "shadowquic.test"
	)

	certPEM, keyPEM, _, err := ca.NewRandomTLSKeyPair(ca.KeyPairTypeP256)
	if err != nil {
		t.Fatal(err)
	}
	cert, err := tls.X509KeyPair([]byte(certPEM), []byte(keyPEM))
	if err != nil {
		t.Fatal(err)
	}
	versions := DefaultQUICVersions()
	serverTLS := &tls.Config{
		MinVersion:   tls.VersionTLS13,
		Certificates: []tls.Certificate{cert},
		NextProtos:   []string{"h3"},
		JLSConfig: &tls.JLSConfig{
			Enable: true,
			Users:  []tls.JLSUser{{Username: username, Password: password}},
		},
	}
	listener, err := quic.ListenAddrEarly("127.0.0.1:0", serverTLS, &quic.Config{
		Versions:        versions,
		EnableDatagrams: true,
		Allow0RTT:       true,
		JLSConfig:       &quic.JLSConfig{UpstreamAddr: "127.0.0.1:1"},
	})
	if err != nil {
		t.Fatal(err)
	}
	var (
		acceptedMu sync.Mutex
		accepted   []*quic.Conn
	)
	defer func() {
		_ = listener.Close()
		acceptedMu.Lock()
		for _, conn := range accepted {
			_ = conn.CloseWithError(0, "")
		}
		acceptedMu.Unlock()
	}()
	go func() {
		for {
			conn, err := listener.Accept(context.Background())
			if err != nil {
				return
			}
			acceptedMu.Lock()
			accepted = append(accepted, conn)
			acceptedMu.Unlock()
		}
	}()

	cache := &testSessionCache{putCh: make(chan struct{}, 1)}
	clientTLS := &tls.Config{
		ServerName:         host,
		MinVersion:         tls.VersionTLS13,
		NextProtos:         []string{"h3"},
		ClientSessionCache: cache,
		JLSConfig: &tls.JLSConfig{
			Enable: true,
			User:   tls.JLSUser{Username: username, Password: password},
		},
	}
	clientQUIC := &quic.Config{
		Versions:        versions,
		EnableDatagrams: true,
	}
	opts := []dialer.Option{dialer.WithResolver(testResolver{addr: netip.MustParseAddr("127.0.0.1")})}

	_, port, err := net.SplitHostPort(listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	firstCtx, firstCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer firstCancel()
	pc, conn, err := DialQuic(firstCtx, net.JoinHostPort(host, port), opts, testPacketDialer{}, clientTLS, clientQUIC, true)
	if err != nil {
		t.Fatalf("first dial failed: %v", err)
	}
	select {
	case <-cache.putCh:
	case <-time.After(5 * time.Second):
		_ = conn.CloseWithError(0, "")
		_ = pc.Close()
		t.Fatal("timed out waiting for the session ticket")
	}
	_ = conn.CloseWithError(0, "")
	_ = pc.Close()

	// Dial the same hostname with the cached ticket against an endpoint that
	// never answers: DialEarly returns at 0-RTT restore, so the JLS auth wait
	// must still honor the dial context instead of the QUIC handshake timeout.
	blackhole, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = blackhole.Close() }()
	_, blackholePort, err := net.SplitHostPort(blackhole.LocalAddr().String())
	if err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	start := time.Now()
	pc2, conn2, err := DialQuic(ctx, net.JoinHostPort(host, blackholePort), opts, testPacketDialer{}, clientTLS, clientQUIC, true)
	elapsed := time.Since(start)
	if err == nil {
		_ = conn2.CloseWithError(0, "")
		_ = pc2.Close()
		t.Fatal("expected dial against an unresponsive endpoint to fail")
	}
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected context deadline error, got %v", err)
	}
	if elapsed > 2*time.Second {
		t.Fatalf("dial took %v; dial context was not honored", elapsed)
	}
}

// testPacketDialer mirrors the adapter's UDP socket creation for DialQuic.
type testPacketDialer struct{}

func (testPacketDialer) ListenPacket(ctx context.Context, network, _ string, _ netip.AddrPort) (net.PacketConn, error) {
	var lc net.ListenConfig
	return lc.ListenPacket(ctx, network, "127.0.0.1:0")
}

type testSessionCache struct {
	mu      sync.Mutex
	session *tls.ClientSessionState
	putCh   chan struct{}
}

func (c *testSessionCache) Get(string) (*tls.ClientSessionState, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.session == nil {
		return nil, false
	}
	return c.session, true
}

func (c *testSessionCache) Put(_ string, cs *tls.ClientSessionState) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if cs == nil {
		c.session = nil
		return
	}
	c.session = cs
	select {
	case c.putCh <- struct{}{}:
	default:
	}
}

// testResolver maps every hostname to a single address and is always valid so
// dialer consults it instead of the system resolver.
type testResolver struct {
	addr netip.Addr
}

func (r testResolver) LookupIP(context.Context, string) ([]netip.Addr, error) {
	return []netip.Addr{r.addr}, nil
}

func (r testResolver) LookupIPv4(context.Context, string) ([]netip.Addr, error) {
	if r.addr.Is4() {
		return []netip.Addr{r.addr}, nil
	}
	return nil, nil
}

func (r testResolver) LookupIPv6(context.Context, string) ([]netip.Addr, error) {
	if r.addr.Is6() {
		return []netip.Addr{r.addr}, nil
	}
	return nil, nil
}

func (testResolver) ResolveECH(context.Context, string) ([]byte, error) {
	return nil, nil
}

func (testResolver) ExchangeContext(context.Context, *dns.Msg) (*dns.Msg, error) {
	return nil, errors.New("unexpected dns exchange")
}

func (testResolver) Invalid() bool { return true }

func (testResolver) ClearCache() {}

func (testResolver) ResetConnection() {}
