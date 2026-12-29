package tls

import (
	"bytes"
	"net"
	"testing"

	jlsTLS "github.com/metacubex/jls-tls"
	"github.com/metacubex/tls"
)

func TestUConfigCopiesECHConfigList(t *testing.T) {
	list := []byte{0xfe, 0x0d, 0x00, 0x01}
	config := &tls.Config{
		ServerName:                     "example.com",
		EncryptedClientHelloConfigList: list,
	}
	uConfig := UConfig(config)
	if !bytes.Equal(uConfig.EncryptedClientHelloConfigList, list) {
		t.Fatalf("utls config ECH list=%x, want %x", uConfig.EncryptedClientHelloConfigList, list)
	}
	if !bytes.Equal(config.EncryptedClientHelloConfigList, list) {
		t.Fatalf("source config ECH list mutated to %x", config.EncryptedClientHelloConfigList)
	}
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
	state := GetTLSConnectionState(conn)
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
