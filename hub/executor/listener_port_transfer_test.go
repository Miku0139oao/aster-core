package executor

import (
	"net"
	"strconv"
	"testing"

	"github.com/Miku0139oao/aster-core/adapter/inbound"
	"github.com/Miku0139oao/aster-core/config"
	C "github.com/Miku0139oao/aster-core/constant"
	"github.com/Miku0139oao/aster-core/listener"
	LC "github.com/Miku0139oao/aster-core/listener/config"
	IN "github.com/Miku0139oao/aster-core/listener/inbound"
	"github.com/Miku0139oao/aster-core/tunnel"

	"github.com/stretchr/testify/require"
)

// startMixedPort runs only a mixed port on a free loopback port. The listeners
// are closed and the settings put back at the end of the test.
func startMixedPort(t *testing.T) int {
	t.Helper()
	allowLan, bindAddress := listener.AllowLan(), listener.BindAddress()
	skipAuth, allowed, disallowed := inbound.SkipAuthPrefixes(), inbound.AllowedIPs(), inbound.DisAllowedIPs()
	previousPorts, previousTuic := listener.GetRequestedPorts(), listener.GetLastTuicConf()
	closeListeners := func() {
		require.NoError(t, listener.PatchInboundListeners(map[string]C.InboundListener{}, tunnel.Tunnel, true))
		listener.ReleaseDisabled(listener.Ports{}, false, tunnel.Tunnel)
	}
	t.Cleanup(func() {
		closeListeners()
		listener.SetAllowLan(allowLan)
		listener.SetBindAddress(bindAddress)
		inbound.SetSkipAuthPrefixes(skipAuth)
		inbound.SetAllowedIPs(allowed)
		inbound.SetDisAllowedIPs(disallowed)
		_ = listener.ReCreateHTTP(previousPorts.Port, tunnel.Tunnel)
		_ = listener.ReCreateMixed(previousPorts.MixedPort, tunnel.Tunnel)
		_ = listener.ReCreateTuic(previousTuic, tunnel.Tunnel)
	})

	closeListeners()
	listener.SetAllowLan(false)
	listener.SetBindAddress("*")
	port := freePort(t)
	require.NoError(t, listener.ReCreateMixed(port, tunnel.Tunnel))
	return port
}

func freePort(t *testing.T) int {
	t.Helper()
	probe, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	port := probe.Addr().(*net.TCPAddr).Port
	require.NoError(t, probe.Close())
	return port
}

func newHTTPInbound(t *testing.T, name string, port int) C.InboundListener {
	t.Helper()
	in, err := IN.NewHTTP(&IN.HTTPOption{BaseOption: IN.BaseOption{
		NameStr: name,
		Listen:  "127.0.0.1",
		Port:    strconv.Itoa(port),
	}})
	require.NoError(t, err)
	return in
}

func requirePortOpen(t *testing.T, port int) {
	t.Helper()
	conn, err := net.DialTimeout("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(port)), eventTimeout)
	require.NoError(t, err)
	require.NoError(t, conn.Close())
}

func TestReloadMovesPortToAnotherSetting(t *testing.T) {
	port := startMixedPort(t)
	general := &config.General{Inbound: config.Inbound{Port: port, BindAddress: "*"}}

	require.NoError(t, updateListeners(general, nil, true))

	require.Equal(t, port, listener.GetPorts().Port)
	require.Zero(t, listener.GetPorts().MixedPort)
	require.Zero(t, listener.GetRequestedPorts().MixedPort)
	requirePortOpen(t, port)
}

func TestReloadMovesPortToInboundListener(t *testing.T) {
	port := startMixedPort(t)
	general := &config.General{Inbound: config.Inbound{BindAddress: "*"}}
	in := newHTTPInbound(t, "http", port)

	require.NoError(t, updateListeners(general, map[string]C.InboundListener{"http": in}, true))

	require.Zero(t, listener.GetPorts().MixedPort)
	require.Equal(t, net.JoinHostPort("127.0.0.1", strconv.Itoa(port)), in.Address())
	requirePortOpen(t, port)
}

func TestFailedInboundListenerRestoresReleasedPort(t *testing.T) {
	port := startMixedPort(t)
	occupied, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = occupied.Close() })

	general := &config.General{Inbound: config.Inbound{
		AllowLan:    true,
		BindAddress: "127.0.0.1",
		TuicServer:  LC.TuicServer{Listen: "127.0.0.1:0"},
	}}
	// The first one takes the released port over before the second one fails.
	err = updateListeners(general, map[string]C.InboundListener{
		"a": newHTTPInbound(t, "a", port),
		"b": newHTTPInbound(t, "b", occupied.Addr().(*net.TCPAddr).Port),
	}, true)

	require.ErrorContains(t, err, `listen on listener "b"`)
	require.Equal(t, port, listener.GetPorts().MixedPort)
	require.Equal(t, port, listener.GetRequestedPorts().MixedPort)
	require.False(t, listener.AllowLan())
	requirePortOpen(t, port)
}

func TestReloadWithoutForceKeepsPort(t *testing.T) {
	port := startMixedPort(t)
	general := &config.General{Inbound: config.Inbound{BindAddress: "*"}}
	inboundPort := freePort(t)

	require.NoError(t, updateListeners(general, map[string]C.InboundListener{
		"http": newHTTPInbound(t, "http", inboundPort),
	}, false))
	require.Equal(t, port, listener.GetPorts().MixedPort)
	requirePortOpen(t, port)
	requirePortOpen(t, inboundPort)

	// The port stays in use, so another listener cannot take it over.
	require.Error(t, updateListeners(general, map[string]C.InboundListener{
		"http": newHTTPInbound(t, "http", port),
	}, false))
	require.Equal(t, port, listener.GetPorts().MixedPort)
	requirePortOpen(t, port)
}
