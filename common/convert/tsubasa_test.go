//go:build !no_tsubasa

package convert_test

import (
	"encoding/base64"
	"strconv"
	"strings"
	"testing"

	"github.com/Miku0139oao/aster-core/common/convert"

	"github.com/stretchr/testify/require"
)

func TestConvertsV2RayTsubasa(t *testing.T) {
	raw := []byte("tsubasa://a:b:c%40%252F+%3A@example.org:65535?transport=udp&obfs=tls#Node%201\r\n" +
		"tsubasa://test@example.org:1?obfs=NONE&transport=UDP#Node%201\n" +
		"tsubasa://test@[2001:db8::1]:15300")
	for _, input := range [][]byte{raw, []byte(base64.StdEncoding.EncodeToString(raw))} {
		nodes, err := convert.ConvertsV2Ray(input)
		require.NoError(t, err)
		require.Len(t, nodes, 3)
		require.Equal(t, map[string]any{
			"type": "tsubasa", "name": "Node 1", "server": "example.org", "port": "65535",
			"password": "a:b:c@%2F+:", "obfs": true, "obfs-prefix": "tls", "udp": true,
		}, nodes[0])
		require.Equal(t, "Node 1-01", nodes[1]["name"])
		require.Equal(t, false, nodes[1]["obfs"])
		require.Equal(t, "none", nodes[1]["obfs-prefix"])
		require.Equal(t, "[2001:db8::1]:15300", nodes[2]["name"])
		require.Equal(t, "2001:db8::1", nodes[2]["server"])
		require.Equal(t, false, nodes[2]["obfs"])
		require.Equal(t, "", nodes[2]["obfs-prefix"])
	}
}

func TestConvertsV2RayTsubasaInvalid(t *testing.T) {
	var input strings.Builder
	for _, body := range []string{
		"host:1", "@host:1", "%zz@host:1", "test@:1", "test@host", "test@host:0",
		"test@host:65536", "test@host:abc", "test@host:1?transport=tcp", "test@host:1?obfs=other",
		"test@host:1?transport=udp&transport=tcp", "test@host:1?obfs=%zz",
		"test@host:1?via=", "test@host:1?look=example.org", "test@host:1?look=quic",
		"test@host:1?look=quic&sni=example.org&obfs=tls",
		"test@host:1?look=quic&sni=example.org&transport=faketcp",
		"test@host:1?look=tls&sni=example.org",
		"test@host:1?also=host2", "test@host:1?also=192.0.2.1&via=proxy",
		"test@host:1?transport=faketcp&also=192.0.2.1",
	} {
		input.WriteString("tsubasa://" + body + "#Node\n")
	}
	also16 := make([]string, 16)
	for i := range also16 {
		also16[i] = "192.0.2." + strconv.Itoa(i+1)
	}
	input.WriteString("tsubasa://test@host:1?also=" + strings.Join(also16, ",") + "#Node\n")
	input.WriteString("trojan://test@example.org:443#Node")
	nodes, err := convert.ConvertsV2Ray([]byte(input.String()))
	require.NoError(t, err)
	require.Len(t, nodes, 1)
	require.Equal(t, "trojan", nodes[0]["type"])
	require.Equal(t, "Node", nodes[0]["name"])
}

func TestConvertsV2RayTsubasaOptions(t *testing.T) {
	cases := []struct {
		link string
		want map[string]any
	}{
		{
			"tsubasa://own@relay.example:15300?via=chain-password#Relay",
			map[string]any{"type": "tsubasa", "name": "Relay", "server": "relay.example", "port": "15300", "password": "own", "obfs": false, "obfs-prefix": "", "udp": true, "via": "chain-password"},
		},
		{
			"tsubasa://pw@proxy.example:443?look=quic&sni=www.example.org#Look",
			map[string]any{"type": "tsubasa", "name": "Look", "server": "proxy.example", "port": "443", "password": "pw", "obfs": false, "obfs-prefix": "", "udp": true, "look": "quic", "sni": "www.example.org"},
		},
		{
			"tsubasa://pw@proxy.example:443?look=tls&sni=www.example.org&transport=faketcp#TLS",
			map[string]any{"type": "tsubasa", "name": "TLS", "server": "proxy.example", "port": "443", "password": "pw", "obfs": false, "obfs-prefix": "", "udp": true, "look": "tls", "sni": "www.example.org", "transport": "faketcp"},
		},
		{
			"tsubasa://pw@192.0.2.7:15300?also=2001:db8::7,192.0.2.8:15301#Also",
			map[string]any{"type": "tsubasa", "name": "Also", "server": "192.0.2.7", "port": "15300", "password": "pw", "obfs": false, "obfs-prefix": "", "udp": true, "also": "2001:db8::7,192.0.2.8:15301"},
		},
		{
			"tsubasa://pw@192.0.2.7:15300?transport=auto&also=192.0.2.8#AlsoAuto",
			map[string]any{"type": "tsubasa", "name": "AlsoAuto", "server": "192.0.2.7", "port": "15300", "password": "pw", "obfs": false, "obfs-prefix": "", "udp": true, "transport": "auto", "also": "192.0.2.8"},
		},
		{
			"tsubasa://pw@proxy.example:443?look=quic&look-name=www.example.org&transport=auto#LookAuto",
			map[string]any{"type": "tsubasa", "name": "LookAuto", "server": "proxy.example", "port": "443", "password": "pw", "obfs": false, "obfs-prefix": "", "udp": true, "look": "quic", "sni": "www.example.org", "transport": "auto"},
		},
		{
			"tsubasa://pw@proxy.example:15300?sni=stale.example#StaleSNI",
			map[string]any{"type": "tsubasa", "name": "StaleSNI", "server": "proxy.example", "port": "15300", "password": "pw", "obfs": false, "obfs-prefix": "", "udp": true},
		},
	}
	for _, tc := range cases {
		nodes, err := convert.ConvertsV2Ray([]byte(tc.link))
		require.NoError(t, err)
		require.Len(t, nodes, 1, tc.link)
		require.Equal(t, tc.want, nodes[0], tc.link)
	}
}
