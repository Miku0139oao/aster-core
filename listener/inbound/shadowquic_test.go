package inbound_test

import (
	"net/netip"
	"strings"
	"testing"
	"time"

	"github.com/Miku0139oao/aster-core/adapter/outbound"
	C "github.com/Miku0139oao/aster-core/constant"
	"github.com/Miku0139oao/aster-core/listener/inbound"
	"github.com/Miku0139oao/aster-core/log"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	shadowQuicTestUsername = "shadowquic-user"
	shadowQuicTestPassword = "shadowquic-password"
)

func TestInboundShadowQuic(t *testing.T) {
	for _, test := range []struct {
		name          string
		clientVersion string
		serverVersion string
	}{
		{name: "v1", clientVersion: "v1", serverVersion: "v1"},
		{name: "v2", clientVersion: "v2", serverVersion: "v2"},
	} {
		test := test
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			testInboundShadowQuic(t, test.clientVersion, []string{test.serverVersion}, false)
		})
	}
}

// Old configurations may still enable the probe. The listener has to start
// without contacting the camouflage upstream and accept the configured versions.
func TestShadowQUICVersionProbeIsIgnored(t *testing.T) {
	for _, test := range []struct {
		name           string
		clientVersion  string
		serverVersions []string
	}{
		{name: "v1", clientVersion: "v1", serverVersions: []string{"v1"}},
		{name: "v2", clientVersion: "v2", serverVersions: []string{"v2"}},
		{name: "default versions", clientVersion: "v1"},
	} {
		test := test
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			testInboundShadowQuic(t, test.clientVersion, test.serverVersions, true)
		})
	}
}

func TestShadowQUICVersionProbeWarnsOnce(t *testing.T) {
	for _, test := range []struct {
		name             string
		quicVersionProbe bool
		warnings         int
	}{
		{name: "enabled", quicVersionProbe: true, warnings: 1},
		{name: "disabled", quicVersionProbe: false, warnings: 0},
	} {
		t.Run(test.name, func(t *testing.T) {
			start := nextClockTick()
			listenShadowQuic(t, []string{"v1"}, test.quicVersionProbe)

			warnings := 0
			for _, entry := range log.Recent() {
				if entry.Level == log.WARNING && !entry.Time.Before(start) && strings.Contains(entry.Message, "quic-version-probe") {
					warnings++
				}
			}
			assert.Equal(t, test.warnings, warnings)
		})
	}
}

// nextClockTick returns a wall clock time later than that of every event logged
// so far. The Windows clock is coarse enough for two subtests to share a reading.
func nextClockTick() time.Time {
	last := time.Now().Round(0)
	for {
		if now := time.Now().Round(0); now.After(last) {
			return now
		}
		time.Sleep(time.Millisecond)
	}
}

// listenShadowQuic starts a listener whose tunnel fails the test as soon as any
// UDP packet is sent to the camouflage upstream, during startup or later.
func listenShadowQuic(t *testing.T, versions []string, quicVersionProbe bool) (*inbound.ShadowQuic, *TestTunnel) {
	t.Helper()
	in, err := inbound.NewShadowQuic(&inbound.ShadowQuicOption{
		BaseOption: inbound.BaseOption{
			NameStr: "shadowquic_inbound",
			Listen:  "127.0.0.1",
			Port:    "0",
		},
		ALPN:                 []string{"h3"},
		QUICVersions:         versions,
		ZeroRTT:              true,
		MaxIdleTime:          30000,
		MaxDatagramFrameSize: 1400,
		Users:                []inbound.ShadowQuicUser{{Username: shadowQuicTestUsername, Password: shadowQuicTestPassword}},
		JLSUpstream: inbound.ShadowQuicJLSUpstream{
			Addr:             "127.0.0.1:1",
			QUICVersionProbe: quicVersionProbe,
		},
	})
	require.NoError(t, err)

	tunnel := NewHttpTestTunnel()
	t.Cleanup(func() { _ = tunnel.Close() })
	tunnel.HandleUDPPacketFn = func(packet C.UDPPacket, metadata *C.Metadata) {
		packet.Drop()
		t.Errorf("ShadowQUIC listener unexpectedly accessed JLS upstream %s", metadata.RemoteAddress())
	}

	require.NoError(t, in.Listen(tunnel))
	t.Cleanup(func() { _ = in.Close() })
	return in, tunnel
}

func testInboundShadowQuic(t *testing.T, clientVersion string, serverVersions []string, quicVersionProbe bool) {
	in, tunnel := listenShadowQuic(t, serverVersions, quicVersionProbe)

	addrPort, err := netip.ParseAddrPort(in.Address())
	if !assert.NoError(t, err) {
		return
	}

	outboundOptions := outbound.ShadowQuicOption{
		Name:                 "shadowquic_outbound",
		Server:               addrPort.Addr().String(),
		Port:                 int(addrPort.Port()),
		ALPN:                 []string{"h3"},
		QUICVersions:         []string{clientVersion},
		ZeroRTT:              true,
		MaxDatagramFrameSize: 1400,
		Username:             shadowQuicTestUsername,
		Password:             shadowQuicTestPassword,
	}
	outboundOptions.DialerForAPI = tunnel.NewDialer()
	outboundOptions.TunnelForAPI = tunnel
	out, err := outbound.NewShadowQuic(outboundOptions)
	if !assert.NoError(t, err) {
		return
	}
	defer out.Close()

	tunnel.DoTest(t, out)
}
