package dns

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"math/big"
	mathrand "math/rand/v2"
	"net"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"

	C "github.com/Miku0139oao/aster-core/constant"

	"github.com/metacubex/quic-go"
	"github.com/metacubex/tls"
)

func newLoopbackCert(t *testing.T, ip net.IP) (tls.Certificate, *x509.CertPool) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "aster-doh-probe-test"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		BasicConstraintsValid: true,
		IsCA:                  true,
		IPAddresses:           []net.IP{ip},
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	leaf, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	pool := x509.NewCertPool()
	pool.AddCert(leaf)
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key, Leaf: leaf}, pool
}

// listenSamePortTCPAndUDP binds a TCP listener on a loopback port and a UDP
// socket on the same port number, as required by probeH3 (which dials the same
// host:port over both UDP and TCP).
func listenSamePortTCPAndUDP(t *testing.T, listen func(addr string) (net.Listener, error)) (net.Listener, *net.UDPConn) {
	t.Helper()
	var lastErr error
	for attempt := 0; attempt < 256; attempt++ {
		// Try an OS-assigned port on the first attempt, then random ports:
		// Windows hosts with excluded port ranges (Hyper-V/WSL/Docker) reject
		// both TCP and UDP binds with WSAEACCES for large port blocks, and
		// Windows allocates UDP port 0 sequentially so retries would crawl
		// through a single excluded block.
		port := 0
		if attempt > 0 {
			port = 20000 + mathrand.IntN(40000)
		}
		udpConn, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: port})
		if err != nil {
			lastErr = err
			continue
		}
		p := udpConn.LocalAddr().(*net.UDPAddr).Port
		ln, err := listen(net.JoinHostPort("127.0.0.1", strconv.Itoa(p)))
		if err == nil {
			return ln, udpConn
		}
		lastErr = err
		_ = udpConn.Close()
	}
	t.Fatalf("could not bind matching TCP and UDP loopback ports: %v", lastErr)
	return nil, nil
}

func drainUDP(t *testing.T, conn *net.UDPConn) {
	t.Helper()
	t.Cleanup(func() { _ = conn.Close() })
	go func() {
		buf := make([]byte, 4096)
		for {
			if _, _, err := conn.ReadFrom(buf); err != nil {
				return
			}
		}
	}()
}

func newProbeTestDoH(host string) *dnsOverHTTPS {
	return &dnsOverHTTPS{
		url:    &url.URL{Scheme: "https", Host: host},
		dialer: newDNSDialer(nil, nil, ""),
		quicConfig: &quic.Config{
			KeepAlivePeriod:      QUICKeepAlivePeriod,
			TokenStore:           newQUICTokenStore(),
			HandshakeIdleTimeout: 2 * time.Second,
		},
		httpVersions: []C.HTTPVersion{C.HTTPVersion3, C.HTTPVersion11},
	}
}

// TestProbeH3TLSProbeUsesServerName verifies that the TLS probe sends SNI and
// performs default certificate verification instead of failing with an empty
// ServerName and misclassifying every upstream as QUIC-only.
func TestProbeH3TLSProbeUsesServerName(t *testing.T) {
	cert, pool := newLoopbackCert(t, net.IPv4(127, 0, 0, 1))
	ln, udpConn := listenSamePortTCPAndUDP(t, func(addr string) (net.Listener, error) {
		return tls.Listen("tcp", addr, &tls.Config{Certificates: []tls.Certificate{cert}})
	})
	t.Cleanup(func() { _ = ln.Close() })
	drainUDP(t, udpConn)
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				if tc, ok := c.(*tls.Conn); ok {
					_ = tc.Handshake()
				}
				_ = c.Close()
			}(conn)
		}
	}()

	doh := newProbeTestDoH(ln.Addr().String())
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	addr, err := doh.probeH3(ctx, &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12})
	if err == nil {
		t.Fatalf("probeH3 returned addr=%q, want TLS to win over the silent QUIC probe", addr)
	}
	if !strings.Contains(err.Error(), "TLS was faster") {
		t.Fatalf("probeH3 err = %v, want TLS-faster error", err)
	}
}

// TestProbeH3TLSErrorWaitsForQUIC verifies that a TLS probe failure is not
// treated as proof that HTTP/3 works: probeH3 must wait for the QUIC probe and
// surface its failure instead of returning addr,nil.
func TestProbeH3TLSErrorWaitsForQUIC(t *testing.T) {
	ln, udpConn := listenSamePortTCPAndUDP(t, func(addr string) (net.Listener, error) {
		return net.Listen("tcp", addr)
	})
	t.Cleanup(func() { _ = ln.Close() })
	drainUDP(t, udpConn)
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			_ = conn.Close() // fail the TLS handshake immediately
		}
	}()

	doh := newProbeTestDoH(ln.Addr().String())
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	start := time.Now()
	addr, err := doh.probeH3(ctx, &tls.Config{MinVersion: tls.VersionTLS12})
	if err == nil {
		t.Fatalf("probeH3 returned addr=%q, want the QUIC probe failure", addr)
	}
	if elapsed := time.Since(start); elapsed < 100*time.Millisecond {
		t.Fatalf("probeH3 returned after %s without waiting for the QUIC probe", elapsed)
	}
}
