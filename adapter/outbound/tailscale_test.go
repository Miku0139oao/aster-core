//go:build with_gvisor && !no_tailscale

package outbound

import (
	"context"
	"errors"
	"net"
	"net/netip"
	"strings"
	"testing"
	"time"

	"github.com/Miku0139oao/aster-core/common/structure"
	C "github.com/Miku0139oao/aster-core/constant"
	"github.com/Miku0139oao/aster-core/dns"

	D "github.com/miekg/dns"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var errTailscaleTestDialer = errors.New("tailscale test dialer")

// tailscaleTestDialer records the remote address of every ListenPacket call
// and never opens a socket.
type tailscaleTestDialer struct {
	listened []netip.AddrPort
}

func (d *tailscaleTestDialer) DialContext(context.Context, string, string) (net.Conn, error) {
	return nil, errTailscaleTestDialer
}

func (d *tailscaleTestDialer) ListenPacket(_ context.Context, _, _ string, rAddrPort netip.AddrPort) (net.PacketConn, error) {
	d.listened = append(d.listened, rAddrPort)
	return nil, errTailscaleTestDialer
}

// tailscaleTestDNSClient answers every query with an empty response.
type tailscaleTestDNSClient struct{}

func (tailscaleTestDNSClient) ExchangeContext(_ context.Context, msg *D.Msg) (*D.Msg, error) {
	return new(D.Msg).SetReply(msg), nil
}

func (tailscaleTestDNSClient) Address() string { return "tailscale-test" }

func (tailscaleTestDNSClient) ResetConnection() {}

func TestTailscaleIPNVersion(t *testing.T) {
	version := tailscaleIPNVersion()
	assert.Regexp(t, `^\d+\.\d+\.\d+-`, version)
	assert.True(t, strings.HasSuffix(version, "-"+C.MihomoName+"-"+C.Version), "unexpected version %q", version)
	assert.NotContains(t, version, "\n")
}

func TestTailscaleListenAddress(t *testing.T) {
	tests := []struct {
		network string
		want    netip.AddrPort
	}{
		{network: "udp", want: netip.MustParseAddrPort("0.0.0.0:0")},
		{network: "udp4", want: netip.MustParseAddrPort("0.0.0.0:0")},
		{network: "udp6", want: netip.MustParseAddrPort("[::]:0")},
	}
	for _, tt := range tests {
		t.Run(tt.network, func(t *testing.T) {
			assert.Equal(t, tt.want, tailscaleListenAddrPort(tt.network))

			dialer := &tailscaleTestDialer{}
			proxy, err := NewTailscale(TailscaleOption{
				BasicOption: BasicOption{DialerForAPI: dialer},
				Name:        "tailscale-listen-" + tt.network,
			})
			require.NoError(t, err)
			t.Cleanup(func() { _ = proxy.Close() })

			_, err = proxy.server.SystemPacketListener(context.Background(), tt.network, ":0")
			require.ErrorIs(t, err, errTailscaleTestDialer)
			assert.Equal(t, []netip.AddrPort{tt.want}, dialer.listened)
		})
	}
}

func TestTailscaleRejectsInvalidTag(t *testing.T) {
	const name = "tailscale-invalid-tag"
	unregister := dns.RegisterTailscaleDnsClient(name, tailscaleTestDNSClient{})
	t.Cleanup(unregister)

	for _, tag := range []string{"", "mihomo", "tag:", "tag:1node", "tag:my_node"} {
		t.Run(tag, func(t *testing.T) {
			proxy, err := NewTailscale(TailscaleOption{Name: name, AdvertiseTags: []string{"tag:node", tag}})
			require.Error(t, err)
			assert.Nil(t, proxy)
			assert.Contains(t, err.Error(), "invalid advertise-tags")
			assert.Error(t, errors.Unwrap(err), "the reason must stay in the error chain")
		})
	}

	// A rejected outbound must not take over the DNS client of a running one.
	resolver := dns.NewResolver(dns.Config{Main: []dns.NameServer{{Net: "tailscale", Addr: name}}})
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	response, err := resolver.Resolver.ExchangeContext(ctx, new(D.Msg).SetQuestion("node.example.", D.TypeTXT))
	require.NoError(t, err)
	assert.Equal(t, D.RcodeSuccess, response.Rcode)
}

func TestTailscaleAdvertiseTags(t *testing.T) {
	decoder := structure.NewDecoder(structure.Option{TagName: "proxy", WeaklyTypedInput: true, KeyReplacer: structure.DefaultKeyReplacer})
	var option TailscaleOption
	require.NoError(t, decoder.Decode(map[string]any{
		"name":           "tailscale-tags",
		"advertise-tags": []any{"tag:node", "tag:exit-1"},
	}, &option))

	proxy, err := NewTailscale(option)
	require.NoError(t, err)
	t.Cleanup(func() { _ = proxy.Close() })
	assert.Equal(t, []string{"tag:node", "tag:exit-1"}, proxy.server.AdvertiseTags)
}
