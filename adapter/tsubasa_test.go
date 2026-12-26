//go:build !no_tsubasa

package adapter_test

import (
	"context"
	"fmt"
	"net"
	"net/netip"
	"strings"
	"testing"
	"time"

	"github.com/Miku0139oao/aster-core/adapter"
	"github.com/Miku0139oao/aster-core/common/convert"
	C "github.com/Miku0139oao/aster-core/constant"

	"github.com/stretchr/testify/require"
)

func TestTsubasaParseProxy(t *testing.T) {
	nodes, err := convert.ConvertsV2Ray([]byte("tsubasa://test@[2001:db8::1]:15300?obfs=tls#Test"))
	require.NoError(t, err)
	require.Len(t, nodes, 1)
	nodes[0]["dialer-proxy"] = "upstream"
	proxy, err := adapter.ParseProxy(nodes[0], adapter.WithProviderName("provider"))
	require.NoError(t, err)
	defer proxy.Close()
	require.Equal(t, C.Tsubasa, proxy.Type())
	require.Equal(t, "[2001:db8::1]:15300", proxy.Addr())
	require.True(t, proxy.SupportUDP())
	require.Equal(t, "upstream", proxy.ProxyInfo().DialerProxy)
	require.Equal(t, "provider", proxy.ProxyInfo().ProviderName)
}

func TestTsubasaOptions(t *testing.T) {
	options := map[string]any{
		"name": "Test", "type": "tsubasa", "server": "127.0.0.1", "port": 15300,
		"password": "test", "transport": "udp", "paths": 16, "mtu": 65507, "udp": false,
	}
	proxy, err := adapter.ParseProxy(options)
	require.NoError(t, err)
	defer proxy.Close()
	require.False(t, proxy.SupportUDP())
	_, err = proxy.ListenPacketContext(context.Background(), &C.Metadata{})
	require.ErrorIs(t, err, C.ErrNotSupport)

	for _, tc := range []struct {
		key   string
		value any
	}{
		{"port", 0},
		{"port", 65536},
		{"server", " "},
		{"password", ""},
		{"paths", 0},
		{"paths", 17},
		{"mtu", 1199},
		{"mtu", 65508},
		{"transport", "tcp"},
		{"obfs-prefix", "tls"},
		{"obfs-prefix", "invalid"},
	} {
		old, exists := options[tc.key]
		options[tc.key] = tc.value
		_, err = adapter.ParseProxy(options)
		require.Error(t, err, "%s=%v", tc.key, tc.value)
		if exists {
			options[tc.key] = old
		} else {
			delete(options, tc.key)
		}
	}
}

func TestTsubasaExtendedOptions(t *testing.T) {
	valid := []map[string]any{
		{"name": "Look", "type": "tsubasa", "server": "127.0.0.1", "port": 15300, "password": "test", "look": "quic", "sni": "www.google.com"},
		{"name": "TLS", "type": "tsubasa", "server": "127.0.0.1", "port": 15300, "password": "test", "look": "tls", "look-name": "www.google.com", "transport": "faketcp"},
		{"name": "Auto", "type": "tsubasa", "server": "127.0.0.1", "port": 15300, "password": "test", "transport": "faketcp-auto"},
		{"name": "LookAuto", "type": "tsubasa", "server": "127.0.0.1", "port": 15300, "password": "test", "look": "quic", "sni": "www.google.com", "transport": "auto"},
		{"name": "Also", "type": "tsubasa", "server": "192.0.2.7", "port": 15300, "password": "test", "also": "2001:db8::7,192.0.2.8:15301"},
		{"name": "AlsoAuto", "type": "tsubasa", "server": "192.0.2.7", "port": 15300, "password": "test", "transport": "auto", "also": "192.0.2.8"},
		{"name": "AlsoMax", "type": "tsubasa", "server": "192.0.2.7", "port": 15300, "password": "test", "also": tsubasaAlsoList(15)},
		{"name": "StaleSNI", "type": "tsubasa", "server": "192.0.2.7", "port": 15300, "password": "test", "sni": "www.google.com"},
		{"name": "Via", "type": "tsubasa", "server": "192.0.2.7", "port": 15300, "password": "end", "via": "chain"},
		{"name": "ViaPassword", "type": "tsubasa", "server": "192.0.2.7", "port": 15300, "password": "end", "via-password": "chain"},
		{"name": "UDPProxy", "type": "tsubasa", "server": "192.0.2.7", "port": 15300, "password": "test", "dialer-proxy": "upstream"},
	}
	for _, options := range valid {
		proxy, err := adapter.ParseProxy(options)
		require.NoError(t, err, options)
		require.NoError(t, proxy.Close())
	}
	base := map[string]any{"name": "Test", "type": "tsubasa", "server": "127.0.0.1", "port": 15300, "password": "test"}
	for _, tc := range []map[string]any{
		{"look": "quic"},
		{"look": "bad", "sni": "example.org"},
		{"look": "quic", "sni": "example.org", "obfs": true},
		{"look": "quic", "sni": "example.org", "transport": "faketcp"},
		{"look": "tls", "sni": "example.org", "transport": "udp"},
		{"also": "not-an-ip"},
		{"also": tsubasaAlsoList(16)},
		{"also": "192.0.2.1", "via": "chain"},
		{"also": "192.0.2.1", "transport": "faketcp"},
		{"transport": "faketcp", "dialer-proxy": "upstream"},
		{"transport": "auto", "dialer-proxy": "upstream"},
		{"look": "tls", "look-name": "example.org", "transport": "faketcp", "interface-name": "tun0"},
		{"transport": "faketcp-auto", "routing-mark": 123},
		{"transport": "invalid"},
	} {
		options := make(map[string]any, len(base)+len(tc))
		for k, v := range base {
			options[k] = v
		}
		for k, v := range tc {
			options[k] = v
		}
		_, err := adapter.ParseProxy(options)
		require.Error(t, err, tc)
	}
}

func tsubasaAlsoList(n int) string {
	parts := make([]string, n)
	for i := range parts {
		parts[i] = fmt.Sprintf("2001:db8::%d", i+1)
	}
	return strings.Join(parts, ",")
}

type tsubasaDialCall struct {
	ctx              context.Context
	network, address string
}

type tsubasaDialer chan tsubasaDialCall

func (d tsubasaDialer) DialContext(ctx context.Context, network, address string) (net.Conn, error) {
	select {
	case d <- tsubasaDialCall{ctx, network, address}:
	case <-ctx.Done():
	}
	<-ctx.Done()
	return nil, ctx.Err()
}

func (tsubasaDialer) ListenPacket(context.Context, string, string, netip.AddrPort) (net.PacketConn, error) {
	return nil, C.ErrNotSupport
}

func TestTsubasaHandshakeCancellation(t *testing.T) {
	dialer := make(tsubasaDialer)
	proxy, err := adapter.ParseProxy(map[string]any{
		"name": "Test", "type": "tsubasa", "server": "127.0.0.1", "port": 15300,
		"password": "test", "dialer-proxy": "upstream",
	}, adapter.WithDialerForAPI(dialer))
	require.NoError(t, err)
	defer proxy.Close()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, err := proxy.DialContext(ctx, &C.Metadata{Host: "example.org", DstPort: 443})
		done <- err
	}()

	var call tsubasaDialCall
	select {
	case call = <-dialer:
		require.Equal(t, "udp", call.network)
		require.Equal(t, "127.0.0.1:15300", call.address)
	case err := <-done:
		t.Fatalf("dial failed before reaching API dialer: %v", err)
	case <-time.After(3 * time.Second):
		t.Fatal("API dialer was not called")
	}
	cancel()
	select {
	case err := <-done:
		require.ErrorIs(t, err, context.Canceled)
	case <-time.After(time.Second):
		t.Fatal("dial did not return after cancellation")
	}
	// 请求取消不应中止共享握手，关闭代理时才回收正在拨号的连接。
	require.NoError(t, call.ctx.Err())
	require.NoError(t, proxy.Close())
	require.ErrorIs(t, call.ctx.Err(), context.Canceled)
	_, err = proxy.DialContext(context.Background(), &C.Metadata{})
	require.ErrorIs(t, err, net.ErrClosed)
}
