package openvpn

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/binary"
	"encoding/pem"
	"math/big"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/metacubex/tls"
)

// newTestServerCredentials generates a throwaway CA and server certificate for
// in-memory TLS handshakes.
func newTestServerCredentials(t *testing.T) (caPEM, certPEM, keyPEM []byte) {
	t.Helper()
	now := time.Now()
	caKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	caTemplate := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "openvpn-test-ca"},
		NotBefore:             now.Add(-time.Hour),
		NotAfter:              now.Add(24 * time.Hour),
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature,
		BasicConstraintsValid: true,
		IsCA:                  true,
	}
	caDER, err := x509.CreateCertificate(rand.Reader, caTemplate, caTemplate, &caKey.PublicKey, caKey)
	if err != nil {
		t.Fatal(err)
	}
	caCert, err := x509.ParseCertificate(caDER)
	if err != nil {
		t.Fatal(err)
	}

	leafKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	leafTemplate := &x509.Certificate{
		SerialNumber:          big.NewInt(2),
		Subject:               pkix.Name{CommonName: "openvpn-test-server"},
		NotBefore:             now.Add(-time.Hour),
		NotAfter:              now.Add(24 * time.Hour),
		KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		BasicConstraintsValid: true,
		DNSNames:              []string{"openvpn.test"},
	}
	leafDER, err := x509.CreateCertificate(rand.Reader, leafTemplate, caCert, &leafKey.PublicKey, caKey)
	if err != nil {
		t.Fatal(err)
	}
	keyDER, err := x509.MarshalECPrivateKey(leafKey)
	if err != nil {
		t.Fatal(err)
	}
	caPEM = pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: caDER})
	certPEM = pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: leafDER})
	keyPEM = pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER})
	return caPEM, certPEM, keyPEM
}

func newTestTLSConnPair(t *testing.T) (*tls.Conn, *tls.Conn) {
	t.Helper()
	_, certPEM, keyPEM := newTestServerCredentials(t)
	cert, err := tls.X509KeyPair(certPEM, keyPEM)
	if err != nil {
		t.Fatal(err)
	}
	clientRaw, serverRaw := net.Pipe()
	t.Cleanup(func() {
		_ = clientRaw.Close()
		_ = serverRaw.Close()
	})
	serverConn := tls.Server(serverRaw, &tls.Config{Certificates: []tls.Certificate{cert}})
	clientConn := tls.Client(clientRaw, &tls.Config{InsecureSkipVerify: true})

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	serverErr := make(chan error, 1)
	go func() { serverErr <- serverConn.HandshakeContext(ctx) }()
	if err := clientConn.HandshakeContext(ctx); err != nil {
		t.Fatal(err)
	}
	if err := <-serverErr; err != nil {
		t.Fatal(err)
	}
	return clientConn, serverConn
}

func writeFromTLSServer(conn *tls.Conn, data []byte, closeAfter bool) <-chan error {
	errCh := make(chan error, 1)
	go func() {
		_, err := conn.Write(data)
		if err == nil && closeAfter {
			err = conn.Close()
		}
		errCh <- err
	}()
	return errCh
}

func waitServerWrite(t *testing.T, errCh <-chan error) {
	t.Helper()
	select {
	case err := <-errCh:
		if err != nil {
			t.Fatalf("server write: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("server write did not complete")
	}
}

func TestReadPushReplyReturnsErrors(t *testing.T) {
	tests := []struct {
		name       string
		response   []byte
		closeAfter bool
		wantErr    string
	}{
		{"valid", []byte("PUSH_REPLY,ifconfig 10.8.0.2 255.255.255.0\x00"), false, ""},
		{"auth failed", []byte("AUTH_FAILED\x00"), false, "openvpn authentication failed"},
		{"exit", []byte("EXIT\x00"), false, "openvpn server terminated the control session"},
		{"truncated eof", []byte("PUSH_REPLY,ifconfig 10.8.0.2 255.255.255.0"), true, "read push reply"},
		{"oversized", bytes.Repeat([]byte("PUSH_REPLY,"), 1700), false, "exceeds"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			clientConn, serverConn := newTestTLSConnPair(t)
			// The oversized case stops reading once the cap is exceeded, so the
			// server write may still be in flight; cleanup closes the pipe.
			_ = writeFromTLSServer(serverConn, tc.response, tc.closeAfter)

			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			client := &Client{}
			client.tlsConn.Store(clientConn)
			reply, err := client.readPushReply(ctx)
			if tc.wantErr == "" {
				if err != nil {
					t.Fatalf("readPushReply: %v", err)
				}
				if reply == nil || len(reply.Prefixes) != 1 || reply.Prefixes[0].String() != "10.8.0.2/24" {
					t.Fatalf("unexpected push reply: %#v", reply)
				}
			} else {
				if err == nil {
					t.Fatalf("expected error containing %q, got nil", tc.wantErr)
				}
				if !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("error %q does not contain %q", err.Error(), tc.wantErr)
				}
				if reply != nil {
					t.Fatalf("unexpected reply on error: %#v", reply)
				}
			}
		})
	}
}

func TestReadServerKeyMethodBoundsBufferedPayload(t *testing.T) {
	t.Run("valid", func(t *testing.T) {
		clientConn, serverConn := newTestTLSConnPair(t)
		errCh := writeFromTLSServer(serverConn, encodeTestServerKeyMethod2Record(), false)

		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		client := &Client{}
		client.tlsConn.Store(clientConn)
		record, err := client.readServerKeyMethod(ctx)
		if err != nil {
			t.Fatalf("readServerKeyMethod: %v", err)
		}
		if record.Options != "V4,dev-type tun" || record.PeerInfo != "IV_VER=test\n" {
			t.Fatalf("unexpected record: %#v", record)
		}
		waitServerWrite(t, errCh)
	})

	t.Run("oversized", func(t *testing.T) {
		clientConn, serverConn := newTestTLSConnPair(t)
		// A header that declares a 65535-byte options string keeps
		// parseServerKeyMethod2Record reporting a truncated record while the
		// stream keeps growing.
		stream := binary.BigEndian.AppendUint32(nil, 0)
		stream = append(stream, KeyMethod2)
		stream = append(stream, bytes.Repeat([]byte{0x01}, keySourceRandomSize*2)...)
		stream = append(stream, 0xff, 0xff)
		stream = append(stream, bytes.Repeat([]byte{'A'}, 17*1024)...)
		_ = writeFromTLSServer(serverConn, stream, false)

		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		client := &Client{}
		client.tlsConn.Store(clientConn)
		if _, err := client.readServerKeyMethod(ctx); err == nil {
			t.Fatal("expected error for oversized key method 2 record")
		} else if !strings.Contains(err.Error(), "exceeds") {
			t.Fatalf("unexpected error: %v", err)
		}
	})
}
