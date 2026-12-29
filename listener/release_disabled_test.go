package listener

import (
	"testing"

	LC "github.com/Miku0139oao/aster-core/listener/config"

	"github.com/stretchr/testify/require"
)

func TestReleaseDisabledClosesAndRestoresPort(t *testing.T) {
	isolateListenerSettings(t)
	port := freeLoopbackPort(t)
	require.NoError(t, ReCreateMixed(port, recreateStubTunnel{}))

	restore := ReleaseDisabled(Ports{}, false, recreateStubTunnel{})
	require.Nil(t, mixedListener)
	require.Zero(t, GetRequestedPorts().MixedPort)
	requireTCPPortFree(t, port)

	restore()
	requireServing(t, port)
	require.Equal(t, port, GetPorts().MixedPort)
	require.Equal(t, port, GetRequestedPorts().MixedPort)
}

func TestReleaseDisabledKeepsEnabledListener(t *testing.T) {
	isolateListenerSettings(t)
	port := freeLoopbackPort(t)
	require.NoError(t, ReCreateMixed(port, recreateStubTunnel{}))
	running := mixedListener

	// Another port is a change for ReCreateMixed, which keeps the old one on
	// failure.
	restore := ReleaseDisabled(Ports{MixedPort: freeLoopbackPort(t)}, false, recreateStubTunnel{})
	require.Same(t, running, mixedListener)
	restore()
	require.Same(t, running, mixedListener)
	require.Equal(t, port, GetRequestedPorts().MixedPort)
	requireServing(t, port)
}

func TestReleaseDisabledKeepsRequestOfStoppedListener(t *testing.T) {
	isolateListenerSettings(t)
	_, port := occupyTCPPort(t)
	require.Error(t, ReCreateMixed(port, recreateStubTunnel{}))

	ReleaseDisabled(Ports{}, false, recreateStubTunnel{})()
	require.Nil(t, mixedListener)
	require.Equal(t, port, GetRequestedPorts().MixedPort)
}

func TestReleaseDisabledRestoresServerConfigs(t *testing.T) {
	isolateListenerSettings(t)
	shadowSocksPort, vmessPort := freeLoopbackPort(t), freeLoopbackPort(t)
	shadowSocks := "ss://aes-256-gcm:password@" + loopbackAddress(shadowSocksPort)
	vmess := "vmess://user:b831381d-6324-4d53-ad4f-8cda48b30811@" + loopbackAddress(vmessPort)
	tuicConfig := LC.TuicServer{Enable: true, Listen: loopbackAddress(freeLoopbackPort(t)), Token: []string{"token"}}
	require.NoError(t, ReCreateShadowSocks(shadowSocks, recreateStubTunnel{}))
	require.NoError(t, ReCreateVmess(vmess, recreateStubTunnel{}))
	require.NoError(t, ReCreateTuic(tuicConfig, recreateStubTunnel{}))

	restore := ReleaseDisabled(Ports{}, false, recreateStubTunnel{})
	require.True(t, shadowSocksListener == nil)
	require.Nil(t, vmessListener)
	require.Nil(t, tuicListener)
	requireTCPPortFree(t, shadowSocksPort)
	requireTCPPortFree(t, vmessPort)

	restore()
	requireServing(t, shadowSocksPort)
	requireServing(t, vmessPort)
	require.NotNil(t, tuicListener)
	require.Equal(t, shadowSocks, GetRequestedPorts().ShadowSocksConfig)
	require.Equal(t, vmess, GetRequestedPorts().VmessConfig)
	require.Equal(t, tuicConfig, GetLastTuicConf())
}

func TestReleaseDisabledKeepsServerThatCannotBeRestored(t *testing.T) {
	isolateListenerSettings(t)
	port := freeLoopbackPort(t)
	require.NoError(t, ReCreateShadowSocks("ss://aes-256-gcm:password@"+loopbackAddress(port), recreateStubTunnel{}))
	running := shadowSocksListener

	_, occupiedPort := occupyTCPPort(t)
	for _, failed := range []string{"not a url", "ss://aes-256-gcm:password@" + loopbackAddress(occupiedPort)} {
		require.Error(t, ReCreateShadowSocks(failed, recreateStubTunnel{}))
		ReleaseDisabled(Ports{}, false, recreateStubTunnel{})()
		require.Same(t, running, shadowSocksListener)
		require.Equal(t, failed, GetRequestedPorts().ShadowSocksConfig)
		requireServing(t, port)
	}
}
