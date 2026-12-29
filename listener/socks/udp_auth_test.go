package socks

import (
	"net"
	"testing"
	"time"

	"github.com/Miku0139oao/aster-core/adapter/inbound"
	"github.com/Miku0139oao/aster-core/component/auth"
	C "github.com/Miku0139oao/aster-core/constant"
	authStore "github.com/Miku0139oao/aster-core/listener/auth"
	LC "github.com/Miku0139oao/aster-core/listener/config"

	"github.com/stretchr/testify/require"
)

type countingUDPTunnel struct {
	packets chan C.UDPPacket
}

func newCountingUDPTunnel() *countingUDPTunnel {
	return &countingUDPTunnel{packets: make(chan C.UDPPacket, 8)}
}

func (t *countingUDPTunnel) HandleTCPConn(net.Conn, *C.Metadata) {}
func (t *countingUDPTunnel) HandleUDPPacket(packet C.UDPPacket, _ *C.Metadata) {
	t.packets <- packet
}
func (t *countingUDPTunnel) NatTable() C.NatTable { return nil }

func sendSocksUDPDatagram(t *testing.T, listenAddr string) {
	t.Helper()
	addr, err := net.ResolveUDPAddr("udp4", listenAddr)
	require.NoError(t, err)
	conn, err := net.DialUDP("udp4", nil, addr)
	require.NoError(t, err)
	defer conn.Close()
	datagram := append([]byte{0, 0, 0, 1, 127, 0, 0, 1, 0, 53}, []byte("payload")...)
	_, err = conn.Write(datagram)
	require.NoError(t, err)
}

func TestSocksUDPRequiresAuthentication(t *testing.T) {
	require.False(t, socksUDPRequiresAuthentication(nil))
	require.False(t, socksUDPRequiresAuthentication(authStore.Nil))
	require.False(t, socksUDPRequiresAuthentication(authStore.NewAuthStore(nil)))
	authenticator := auth.NewAuthenticator([]auth.AuthUser{{User: "alice", Pass: "secret"}})
	require.NotNil(t, authenticator)
	require.True(t, socksUDPRequiresAuthentication(authStore.NewAuthStore(authenticator)))
}

func TestUDPRelayDropsDatagramsWhenUsersConfigured(t *testing.T) {
	authenticator := auth.NewAuthenticator([]auth.AuthUser{{User: "alice", Pass: "secret"}})
	tunnel := newCountingUDPTunnel()
	l, err := NewUDPWithConfig(LC.AuthServer{
		Enable:    true,
		Listen:    "127.0.0.1:0",
		AuthStore: authStore.NewAuthStore(authenticator),
	}, inbound.NewListenConfig(), tunnel)
	require.NoError(t, err)
	defer l.Close()

	sendSocksUDPDatagram(t, l.Address())

	select {
	case packet := <-tunnel.packets:
		packet.Drop()
		t.Fatal("unauthenticated SOCKS5 UDP datagram was relayed although users are configured")
	case <-time.After(250 * time.Millisecond):
	}
}

func TestUDPRelayRelaysDatagramsWhenUsersUnset(t *testing.T) {
	tunnel := newCountingUDPTunnel()
	l, err := NewUDPWithConfig(LC.AuthServer{
		Enable:    true,
		Listen:    "127.0.0.1:0",
		AuthStore: authStore.NewAuthStore(nil),
	}, inbound.NewListenConfig(), tunnel)
	require.NoError(t, err)
	defer l.Close()

	sendSocksUDPDatagram(t, l.Address())

	select {
	case packet := <-tunnel.packets:
		packet.Drop()
	case <-time.After(2 * time.Second):
		t.Fatal("SOCKS5 UDP datagram was not relayed when no authentication is configured")
	}
}

func TestUDPRelayReevaluatesAuthenticationAtRuntime(t *testing.T) {
	store := authStore.NewAuthStore(nil)
	tunnel := newCountingUDPTunnel()
	l, err := NewUDPWithConfig(LC.AuthServer{
		Enable:    true,
		Listen:    "127.0.0.1:0",
		AuthStore: store,
	}, inbound.NewListenConfig(), tunnel)
	require.NoError(t, err)
	defer l.Close()

	// Adding users on a config reload must make the live UDP listener drop datagrams.
	authenticator := auth.NewAuthenticator([]auth.AuthUser{{User: "alice", Pass: "secret"}})
	require.NotNil(t, authenticator)
	store.SetAuthenticator(authenticator)
	sendSocksUDPDatagram(t, l.Address())

	select {
	case packet := <-tunnel.packets:
		packet.Drop()
		t.Fatal("unauthenticated SOCKS5 UDP datagram was relayed after authentication was enabled at runtime")
	case <-time.After(250 * time.Millisecond):
	}

	// Removing users must make the same listener relay datagrams again.
	store.SetAuthenticator(nil)
	sendSocksUDPDatagram(t, l.Address())

	select {
	case packet := <-tunnel.packets:
		packet.Drop()
	case <-time.After(2 * time.Second):
		t.Fatal("SOCKS5 UDP datagram was not relayed after authentication was disabled at runtime")
	}
}
