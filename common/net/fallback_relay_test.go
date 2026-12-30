package net_test

import (
	"bytes"
	"crypto/rand"
	"crypto/tls"
	"encoding/base64"
	"encoding/binary"
	"io"
	"net"
	"os"
	"testing"
	"time"

	N "github.com/Miku0139oao/aster-core/common/net"
	"github.com/Miku0139oao/aster-core/component/ca"
	C "github.com/Miku0139oao/aster-core/constant"
	LC "github.com/Miku0139oao/aster-core/listener/config"
	"github.com/Miku0139oao/aster-core/listener/jls"
	"github.com/Miku0139oao/aster-core/listener/reality"
	"github.com/Miku0139oao/aster-core/listener/restls"
	"github.com/Miku0139oao/aster-core/listener/shadowtls"
	"github.com/Miku0139oao/aster-core/listener/tlsmirror"

	"github.com/stretchr/testify/require"
)

const (
	clientHelloTestTimeout = 500 * time.Millisecond
	// clientHelloTestLimit only stops a broken test from hanging.
	clientHelloTestLimit = 15 * time.Second

	clientHelloServerName = "example.com"
)

// clientHelloTunnel connects the listeners to the camouflage website.
type clientHelloTunnel struct{}

func (clientHelloTunnel) HandleTCPConn(conn net.Conn, metadata *C.Metadata) {
	target, err := net.DialTimeout("tcp", metadata.RemoteAddress(), clientHelloTestLimit)
	if err != nil {
		_ = conn.Close()
		return
	}
	N.Relay(conn, target)
}

func (clientHelloTunnel) HandleUDPPacket(packet C.UDPPacket, _ *C.Metadata) { packet.Drop() }

func (clientHelloTunnel) NatTable() C.NatTable { return nil }

type clientHelloBuilder interface {
	NewListener(net.Listener) net.Listener
}

func clientHelloShadowTLS(version int) func(*testing.T, string) (clientHelloBuilder, error) {
	return func(_ *testing.T, website string) (clientHelloBuilder, error) {
		return shadowtls.New(LC.ShadowTLS{
			Enable:    true,
			Version:   version,
			Password:  "password",
			Users:     []LC.ShadowTLSUser{{Name: "user", Password: "password"}},
			Handshake: LC.ShadowTLSHandshakeOptions{Dest: website},
		}, clientHelloTunnel{})
	}
}

func clientHelloReality(t *testing.T, website string) (clientHelloBuilder, error) {
	return reality.Config{
		Dest:        website,
		PrivateKey:  base64.RawURLEncoding.EncodeToString(clientHelloKey(t)),
		ShortID:     []string{"0123456789abcdef"},
		ServerNames: []string{clientHelloServerName},
	}.Build(clientHelloTunnel{})
}

func clientHelloJLS(_ *testing.T, website string) (clientHelloBuilder, error) {
	return jls.New(LC.JLSConfig{
		Enable: true,
		Users:  []LC.JLSUser{{Username: "user", Password: "password"}},
		SNI:    clientHelloServerName,
		Dest:   website,
	}, clientHelloTunnel{})
}

func clientHelloRESTLS(_ *testing.T, website string) (clientHelloBuilder, error) {
	return restls.New(LC.ResTLS{
		Enable:   true,
		Dest:     website,
		Password: "password",
	}, clientHelloTunnel{}), nil
}

func clientHelloTLSMirror(t *testing.T, website string) (clientHelloBuilder, error) {
	return tlsmirror.Config{
		PrimaryKey: base64.StdEncoding.EncodeToString(clientHelloKey(t)),
		Dest:       website,
	}.Build(clientHelloTunnel{}), nil
}

func clientHelloKey(t *testing.T) []byte {
	t.Helper()
	key := make([]byte, 32)
	_, err := rand.Read(key)
	require.NoError(t, err)
	return key
}

// clientHelloEchoServer returns the address of a server that echoes what it
// receives. With a TLS config it is an ordinary TLS server.
func clientHelloEchoServer(t *testing.T, config *tls.Config) string {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	address := listener.Addr().String()
	if config != nil {
		listener = tls.NewListener(listener, config)
	}
	t.Cleanup(func() { _ = listener.Close() })
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			go func() {
				defer conn.Close()
				_, _ = io.Copy(conn, conn)
			}()
		}
	}()
	return address
}

// clientHelloWebsite starts the camouflage website, an ordinary TLS server that
// echoes what it receives, and returns its address.
func clientHelloWebsite(t *testing.T) string {
	t.Helper()
	certificatePEM, privateKeyPEM, _, err := ca.NewRandomTLSKeyPair(ca.KeyPairTypeP256)
	require.NoError(t, err)
	certificate, err := tls.X509KeyPair([]byte(certificatePEM), []byte(privateKeyPEM))
	require.NoError(t, err)
	return clientHelloEchoServer(t, &tls.Config{Certificates: []tls.Certificate{certificate}})
}

// clientHelloListen serves builder on a loopback port and returns the address.
func clientHelloListen(t *testing.T, builder clientHelloBuilder) string {
	t.Helper()
	base, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	listener := builder.NewListener(base)
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			// No client of these tests authenticates, so nothing is expected here.
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			_ = conn.Close()
		}
	}()
	t.Cleanup(func() {
		_ = listener.Close()
		<-done
	})
	return base.Addr().String()
}

// clientHelloWaitForTimeout opens a connection, sends the given bytes, stays
// silent from then on and waits until the listener closes the connection.
// Connections accepted earlier are then past the timeout as well.
func clientHelloWaitForTimeout(t *testing.T, address string, sent []byte) {
	t.Helper()
	start := time.Now()
	conn, err := net.DialTimeout("tcp", address, clientHelloTestLimit)
	require.NoError(t, err)
	defer conn.Close()
	require.NoError(t, conn.SetDeadline(start.Add(clientHelloTestLimit)))
	if len(sent) > 0 {
		_, err = conn.Write(sent)
		require.NoError(t, err)
	}
	_, err = io.Copy(io.Discard, conn)
	require.NotErrorIs(t, err, os.ErrDeadlineExceeded, "the silent connection was not closed")
	require.GreaterOrEqual(t, time.Since(start), clientHelloTestTimeout, "the connection was closed before the timeout")
}

func clientHelloEcho(t *testing.T, conn net.Conn, message string) {
	t.Helper()
	_, err := io.WriteString(conn, message)
	require.NoError(t, err)
	reply := make([]byte, len(message))
	_, err = io.ReadFull(conn, reply)
	require.NoError(t, err)
	require.Equal(t, message, string(reply))
}

// clientHelloRecords returns payload in TLS records of the given type. Every
// record but the last one carries size bytes.
func clientHelloRecords(recordType byte, payload []byte, size int) []byte {
	var records []byte
	for len(payload) > 0 {
		n := min(size, len(payload))
		records = append(records, recordType, 0x03, 0x01)
		records = binary.BigEndian.AppendUint16(records, uint16(n))
		records = append(records, payload[:n]...)
		payload = payload[n:]
	}
	return records
}

// clientHelloFragmentingConn spreads the ClientHello of a TLS client over several
// TLS records.
type clientHelloFragmentingConn struct {
	net.Conn
	done bool
}

func (c *clientHelloFragmentingConn) Write(p []byte) (int, error) {
	if c.done {
		return c.Conn.Write(p)
	}
	// crypto/tls writes the ClientHello as a single record.
	c.done = true
	if _, err := c.Conn.Write(clientHelloRecords(p[0], p[5:], 50)); err != nil {
		return 0, err
	}
	return len(p), nil
}

func TestFallbackRelayOutlivesHandshakeTimeout(t *testing.T) {
	N.ClientHelloTimeoutForTest(t, clientHelloTestTimeout)
	website := clientHelloWebsite(t)

	for _, test := range []struct {
		name       string
		build      func(*testing.T, string) (clientHelloBuilder, error)
		fragmented bool
	}{
		{name: "ShadowTLS", build: clientHelloShadowTLS(3)},
		{name: "REALITY", build: clientHelloReality},
		{name: "JLS", build: clientHelloJLS},
		{name: "JLS with a fragmented ClientHello", build: clientHelloJLS, fragmented: true},
		{name: "RESTLS", build: clientHelloRESTLS},
		{name: "TLSMirror", build: clientHelloTLSMirror},
	} {
		t.Run(test.name, func(t *testing.T) {
			builder, err := test.build(t, website)
			require.NoError(t, err)
			address := clientHelloListen(t, builder)

			conn, err := net.DialTimeout("tcp", address, clientHelloTestLimit)
			require.NoError(t, err)
			if test.fragmented {
				conn = &clientHelloFragmentingConn{Conn: conn}
			}
			client := tls.Client(conn, &tls.Config{
				ServerName:         clientHelloServerName,
				InsecureSkipVerify: true,
			})
			defer client.Close()
			require.NoError(t, client.SetDeadline(time.Now().Add(2*clientHelloTestLimit)))
			require.NoError(t, client.Handshake())

			clientHelloEcho(t, client, "before the timeout")
			clientHelloWaitForTimeout(t, address, nil)
			clientHelloEcho(t, client, "after the timeout")
		})
	}
}

// ShadowTLS is missing here: it reads the length that the request seems to
// announce before it relays anything.
func TestPlainRelayOutlivesHandshakeTimeout(t *testing.T) {
	N.ClientHelloTimeoutForTest(t, clientHelloTestTimeout)
	website := clientHelloEchoServer(t, nil)

	for _, test := range []struct {
		name  string
		build func(*testing.T, string) (clientHelloBuilder, error)
	}{
		{name: "REALITY", build: clientHelloReality},
		{name: "JLS", build: clientHelloJLS},
		{name: "RESTLS", build: clientHelloRESTLS},
		{name: "TLSMirror", build: clientHelloTLSMirror},
	} {
		t.Run(test.name, func(t *testing.T) {
			builder, err := test.build(t, website)
			require.NoError(t, err)
			address := clientHelloListen(t, builder)

			client, err := net.DialTimeout("tcp", address, clientHelloTestLimit)
			require.NoError(t, err)
			defer client.Close()
			require.NoError(t, client.SetDeadline(time.Now().Add(2*clientHelloTestLimit)))

			clientHelloEcho(t, client, "GET / HTTP/1.1\r\n\r\n")
			clientHelloWaitForTimeout(t, address, nil)
			clientHelloEcho(t, client, "after the timeout")
		})
	}
}

func TestHandshakeTimeoutClosesStalledPeer(t *testing.T) {
	N.ClientHelloTimeoutForTest(t, clientHelloTestTimeout)
	website := clientHelloWebsite(t)

	var (
		request           = []byte("GET / HTTP/1.1\r\n\r\n")
		applicationHeader = []byte{N.TLSRecordApplicationData, 0x03, 0x03, 0x40, 0x00}
		alertHeader       = []byte{N.TLSRecordAlert, 0x03, 0x01, 0x00, 0x02}
		oldVersionHeader  = []byte{N.TLSRecordHandshake, 0x02, 0x00, 0x01, 0x2c}
		warning           = clientHelloRecords(N.TLSRecordAlert, []byte{1, 90}, 2)
		// The header announces 300 bytes, which never arrive completely.
		message = append([]byte{1, 0x00, 0x01, 0x2c}, bytes.Repeat([]byte{3}, 200)...)
	)
	for _, test := range []struct {
		name  string
		build func(*testing.T, string) (clientHelloBuilder, error)
		sent  []byte
	}{
		{name: "ShadowTLS v2/not TLS", build: clientHelloShadowTLS(2), sent: request},
		{name: "ShadowTLS v2/application data header", build: clientHelloShadowTLS(2), sent: applicationHeader},
		{name: "ShadowTLS v3/not TLS", build: clientHelloShadowTLS(3), sent: request},
		{name: "ShadowTLS v3/application data header", build: clientHelloShadowTLS(3), sent: applicationHeader},
		{name: "RESTLS/application data header", build: clientHelloRESTLS, sent: applicationHeader},
		{name: "RESTLS/alert header", build: clientHelloRESTLS, sent: alertHeader},
		{name: "JLS/alert header", build: clientHelloJLS, sent: alertHeader},
		{name: "JLS/ignored alert", build: clientHelloJLS, sent: warning},
		{name: "JLS/old version header", build: clientHelloJLS, sent: oldVersionHeader},
		{name: "JLS/first byte of the ClientHello", build: clientHelloJLS, sent: clientHelloRecords(N.TLSRecordHandshake, message[:1], 1)},
		{name: "JLS/fragments of the ClientHello", build: clientHelloJLS, sent: clientHelloRecords(N.TLSRecordHandshake, message, 50)},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			builder, err := test.build(t, website)
			require.NoError(t, err)
			clientHelloWaitForTimeout(t, clientHelloListen(t, builder), test.sent)
		})
	}
}
