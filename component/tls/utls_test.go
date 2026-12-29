package tls_test

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/binary"
	"net"
	"testing"
	"time"

	"github.com/Miku0139oao/aster-core/component/ca"
	"github.com/Miku0139oao/aster-core/component/ech"
	tlsC "github.com/Miku0139oao/aster-core/component/tls"

	jlsTLS "github.com/metacubex/jls-tls"
	"github.com/metacubex/tls"
	utls "github.com/metacubex/utls"
	"github.com/stretchr/testify/require"
)

const handshakeTestTimeout = 10 * time.Second

// recordConn keeps a copy of everything that is written to the connection.
type recordConn struct {
	net.Conn
	sent bytes.Buffer
}

func (c *recordConn) Write(b []byte) (int, error) {
	n, err := c.Conn.Write(b)
	c.sent.Write(b[:n])
	return n, err
}

// parseClientHello reads the ClientHello from the first TLS record.
func parseClientHello(t *testing.T, sent []byte) *utls.PubClientHelloMsg {
	t.Helper()
	const recordHeaderLen = 5
	const recordTypeHandshake = 22
	require.Greater(t, len(sent), recordHeaderLen)
	require.EqualValues(t, recordTypeHandshake, sent[0])
	recordLen := int(binary.BigEndian.Uint16(sent[3:recordHeaderLen]))
	require.GreaterOrEqual(t, len(sent), recordHeaderLen+recordLen)
	hello := utls.UnmarshalClientHello(sent[recordHeaderLen : recordHeaderLen+recordLen])
	require.NotNil(t, hello)
	return hello
}

func newHandshakeServerConfig(t *testing.T) *tls.Config {
	t.Helper()
	certificate, privateKey, _, err := ca.NewRandomTLSKeyPair(ca.KeyPairTypeP256)
	require.NoError(t, err)
	keyPair, err := tls.X509KeyPair([]byte(certificate), []byte(privateKey))
	require.NoError(t, err)
	return &tls.Config{
		Certificates: []tls.Certificate{keyPair},
		// h2 comes first, so it wins whenever the client offers it.
		NextProtos: []string{"h2", "http/1.1"},
	}
}

// websocketHandshake connects the way wss does with a browser fingerprint. It
// returns the ClientHello seen on the wire and the state after the handshake.
func websocketHandshake(t *testing.T, serverConfig, clientConfig *tls.Config, echConfig *ech.Config) (*utls.PubClientHelloMsg, tls.ConnectionState) {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer func() { _ = listener.Close() }()

	serverErr := make(chan error, 1)
	go func() {
		conn, err := listener.Accept()
		if err != nil {
			serverErr <- err
			return
		}
		defer func() { _ = conn.Close() }()
		if err = conn.SetDeadline(time.Now().Add(handshakeTestTimeout)); err != nil {
			serverErr <- err
			return
		}
		serverErr <- tls.Server(conn, serverConfig).Handshake()
	}()

	rawConn, err := net.Dial("tcp", listener.Addr().String())
	require.NoError(t, err)
	defer func() { _ = rawConn.Close() }()
	require.NoError(t, rawConn.SetDeadline(time.Now().Add(handshakeTestTimeout)))
	recorder := &recordConn{Conn: rawConn}

	ctx := context.Background()
	uConfig := tlsC.UConfig(clientConfig)
	require.NoError(t, echConfig.ClientHandleUTLS(ctx, uConfig))
	fingerprint, ok := tlsC.GetFingerprint("chrome")
	require.True(t, ok)
	conn := tlsC.UClient(recorder, uConfig, fingerprint)
	require.NoError(t, tlsC.BuildWebsocketHandshakeState(conn, uConfig))
	require.NoError(t, conn.HandshakeContext(ctx))
	require.NoError(t, <-serverErr)

	return parseClientHello(t, recorder.sent.Bytes()), tlsC.GetTLSConnectionState(conn)
}

func TestWebsocketHandshakeKeepsALPNWithECH(t *testing.T) {
	const publicName = "public.example.com"
	const serverName = "private.example.com"

	t.Run("with ECH", func(t *testing.T) {
		configBase64, keyPEM, err := ech.GenECHConfig(publicName)
		require.NoError(t, err)
		configList, err := base64.StdEncoding.DecodeString(configBase64)
		require.NoError(t, err)
		serverConfig := newHandshakeServerConfig(t)
		require.NoError(t, ech.LoadECHKey(keyPEM, serverConfig))

		hello, state := websocketHandshake(t, serverConfig, &tls.Config{
			ServerName:         serverName,
			InsecureSkipVerify: true,
			// Offering h2 inside ECH would make the server pick it.
			NextProtos: []string{"h2", "http/1.1"},
		}, &ech.Config{
			GetEncryptedClientHelloConfigList: func(context.Context, string) ([]byte, error) {
				return configList, nil
			},
		})
		require.Equal(t, publicName, hello.ServerName)
		require.Equal(t, []string{"h2", "http/1.1"}, hello.AlpnProtocols)
		require.True(t, state.ECHAccepted)
		require.Equal(t, "http/1.1", state.NegotiatedProtocol)
	})

	t.Run("without ECH", func(t *testing.T) {
		hello, state := websocketHandshake(t, newHandshakeServerConfig(t), &tls.Config{
			ServerName:         serverName,
			InsecureSkipVerify: true,
			NextProtos:         []string{"http/1.1"},
		}, nil)
		require.Equal(t, serverName, hello.ServerName)
		require.Equal(t, []string{"http/1.1"}, hello.AlpnProtocols)
		require.False(t, state.ECHAccepted)
		require.Equal(t, "http/1.1", state.NegotiatedProtocol)
	})
}

func TestUConfigCopiesECHConfigList(t *testing.T) {
	configList := []byte{0x00, 0x02, 0x01, 0x02}
	config := &tls.Config{
		ServerName:                     "example.com",
		EncryptedClientHelloConfigList: configList,
	}
	uConfig := tlsC.UConfig(config)
	require.Equal(t, configList, uConfig.EncryptedClientHelloConfigList)
	require.Equal(t, configList, config.EncryptedClientHelloConfigList)

	require.Nil(t, tlsC.UConfig(&tls.Config{ServerName: "example.com"}).EncryptedClientHelloConfigList)
}

type jlsStateConn struct {
	net.Conn
	state jlsTLS.ConnectionState
}

func (c jlsStateConn) ConnectionState() jlsTLS.ConnectionState {
	return c.state
}

func TestGetTLSConnectionStateJLSConn(t *testing.T) {
	conn := jlsStateConn{state: jlsTLS.ConnectionState{
		Version:            jlsTLS.VersionTLS13,
		HandshakeComplete:  true,
		CipherSuite:        jlsTLS.TLS_AES_128_GCM_SHA256,
		CurveID:            jlsTLS.X25519,
		NegotiatedProtocol: "h2",
		ServerName:         "example.com",
		ECHAccepted:        true,
	}}
	state := tlsC.GetTLSConnectionState(conn)
	if state.NegotiatedProtocol != "h2" {
		t.Fatalf("NegotiatedProtocol = %q, want %q", state.NegotiatedProtocol, "h2")
	}
	if state.Version != tls.VersionTLS13 || !state.HandshakeComplete {
		t.Fatalf("Version=%x HandshakeComplete=%v, want TLS1.3 complete", state.Version, state.HandshakeComplete)
	}
	if state.CipherSuite != tls.TLS_AES_128_GCM_SHA256 || state.CurveID != tls.X25519 {
		t.Fatalf("CipherSuite=%x CurveID=%x, want AES_128_GCM and X25519", state.CipherSuite, state.CurveID)
	}
	if state.ServerName != "example.com" || !state.ECHAccepted {
		t.Fatalf("ServerName=%q ECHAccepted=%v, want example.com and true", state.ServerName, state.ECHAccepted)
	}
}
