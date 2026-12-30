package convert_test

import (
	"crypto/ecdh"
	"crypto/rand"
	"encoding/base64"
	"net/url"
	"testing"

	"github.com/Miku0139oao/aster-core/adapter"
	. "github.com/Miku0139oao/aster-core/common/convert"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	testUUID             = "b831381d-6324-4d53-ad4f-8cda48b30811"
	testRealityPublicKey = "ppQ9FwLrLIa0AOrp1WvcyiaQ37vg2WSy_CD4bIdiTUw"
)

// convertOne converts a single link that must not be skipped.
func convertOne(t *testing.T, link string) map[string]any {
	t.Helper()
	proxies, skipped, err := ConvertsV2RayWithReport([]byte(link))
	require.NoError(t, err)
	require.Empty(t, skipped)
	require.Len(t, proxies, 1)
	return proxies[0]
}

// requireOutbound checks that the outbound accepts a converted proxy.
func requireOutbound(t *testing.T, mapping map[string]any) {
	t.Helper()
	proxy, err := adapter.ParseProxy(mapping)
	require.NoError(t, err)
	require.NoError(t, proxy.Close())
}

func TestConvertsV2RayAnyTLSReality(t *testing.T) {
	privateKey, err := ecdh.X25519().GenerateKey(rand.Reader)
	assert.NoError(t, err)
	publicKey := base64.RawURLEncoding.EncodeToString(privateKey.PublicKey().Bytes())
	query := url.Values{
		"security": {"reality"},
		"sni":      {"reality.example.com"},
		"fp":       {"chrome"},
		"pbk":      {publicKey},
		"sid":      {"0123456789abcdef"},
	}
	uri := (&url.URL{
		Scheme: "anytls", User: url.User("password"), Host: "server.example.com:443",
		RawQuery: query.Encode(), Fragment: "AnyTLS REALITY",
	}).String()

	proxies, err := ConvertsV2Ray([]byte(uri))
	assert.NoError(t, err)
	if assert.Len(t, proxies, 1) {
		assert.Equal(t, map[string]any{
			"public-key": publicKey,
			"short-id":   "0123456789abcdef",
		}, proxies[0]["reality-opts"])
		assert.Equal(t, "chrome", proxies[0]["client-fingerprint"])
		assert.NoError(t, func() error {
			_, err := adapter.ParseProxy(proxies[0])
			return err
		}())
	}
}

// https://v2.hysteria.network/zh/docs/developers/URI-Scheme/
func TestConvertsV2Ray_normal(t *testing.T) {
	hy2test := "hysteria2://letmein@example.com:8443/?insecure=1&obfs=salamander&obfs-password=gawrgura&pinSHA256=65b3acd7db555768304a16abb6f4366c1a0c0bb5cec81429617f0150d7d66726&sni=real.example.com&up=114&down=514&alpn=h3,h4#hy2test"

	expected := []map[string]interface{}{
		{
			"name":             "hy2test",
			"type":             "hysteria2",
			"server":           "example.com",
			"port":             "8443",
			"sni":              "real.example.com",
			"obfs":             "salamander",
			"obfs-password":    "gawrgura",
			"alpn":             []string{"h3", "h4"},
			"password":         "letmein",
			"up":               "114",
			"down":             "514",
			"skip-cert-verify": true,
			"fingerprint":      "65b3acd7db555768304a16abb6f4366c1a0c0bb5cec81429617f0150d7d66726",
		},
	}

	proxies, err := ConvertsV2Ray([]byte(hy2test))

	assert.Nil(t, err)
	assert.Equal(t, expected, proxies)

	_, err = adapter.ParseProxy(proxies[0])
	assert.NoError(t, err)
}

func TestConvertsV2Ray_hysteria2PortHopping(t *testing.T) {
	uri := "hysteria2://letmein@example.com:443,5000-6000/?sni=example.com#hop"
	proxies, err := ConvertsV2Ray([]byte(uri))
	assert.Nil(t, err)
	assert.Equal(t, "example.com", proxies[0]["server"])
	assert.Equal(t, "443", proxies[0]["port"])
	assert.Equal(t, "443,5000-6000", proxies[0]["ports"])

	_, err = adapter.ParseProxy(proxies[0])
	assert.NoError(t, err)
}

func TestConvertsV2Ray_hysteria2RealmScheme(t *testing.T) {
	uri := "hysteria2+realm://tok3n@rendezvous.example.com:8443/rid42?auth=letmein&stun=stun1:3478&stun=stun2:3478&sni=example.com#realm"
	proxies, err := ConvertsV2Ray([]byte(uri))
	assert.Nil(t, err)
	p := proxies[0]
	assert.Equal(t, "hysteria2", p["type"])
	assert.Equal(t, "letmein", p["password"])
	assert.Equal(t, map[string]any{
		"enable":       true,
		"server-url":   "https://rendezvous.example.com:8443",
		"token":        "tok3n",
		"realm-id":     "rid42",
		"stun-servers": []string{"stun1:3478", "stun2:3478"},
	}, p["realm-opts"])

	_, err = adapter.ParseProxy(p)
	assert.NoError(t, err)
}

func TestConvertsV2RayMieru(t *testing.T) {
	mierusTest := "mierus://user:pass@1.2.3.4?handshake-mode=HANDSHAKE_NO_WAIT&mtu=1400&multiplexing=MULTIPLEXING_HIGH&port=6666&port=9998-9999&port=6489&port=4896&profile=default&protocol=TCP&protocol=TCP&protocol=UDP&protocol=UDP&traffic-pattern=CCoQARoECAEQCiIYCAMQASoIMDAwMTAyMDMqCDA0MDUwNjA3"

	expected := []map[string]any{
		{
			"name":            "default:6666/TCP",
			"type":            "mieru",
			"server":          "1.2.3.4",
			"port":            6666,
			"transport":       "TCP",
			"udp":             true,
			"username":        "user",
			"password":        "pass",
			"multiplexing":    "MULTIPLEXING_HIGH",
			"handshake-mode":  "HANDSHAKE_NO_WAIT",
			"traffic-pattern": "CCoQARoECAEQCiIYCAMQASoIMDAwMTAyMDMqCDA0MDUwNjA3",
		},
		{
			"name":            "default:9998-9999/TCP",
			"type":            "mieru",
			"server":          "1.2.3.4",
			"port-range":      "9998-9999",
			"transport":       "TCP",
			"udp":             true,
			"username":        "user",
			"password":        "pass",
			"multiplexing":    "MULTIPLEXING_HIGH",
			"handshake-mode":  "HANDSHAKE_NO_WAIT",
			"traffic-pattern": "CCoQARoECAEQCiIYCAMQASoIMDAwMTAyMDMqCDA0MDUwNjA3",
		},
		{
			"name":            "default:6489/UDP",
			"type":            "mieru",
			"server":          "1.2.3.4",
			"port":            6489,
			"transport":       "UDP",
			"udp":             true,
			"username":        "user",
			"password":        "pass",
			"multiplexing":    "MULTIPLEXING_HIGH",
			"handshake-mode":  "HANDSHAKE_NO_WAIT",
			"traffic-pattern": "CCoQARoECAEQCiIYCAMQASoIMDAwMTAyMDMqCDA0MDUwNjA3",
		},
		{
			"name":            "default:4896/UDP",
			"type":            "mieru",
			"server":          "1.2.3.4",
			"port":            4896,
			"transport":       "UDP",
			"udp":             true,
			"username":        "user",
			"password":        "pass",
			"multiplexing":    "MULTIPLEXING_HIGH",
			"handshake-mode":  "HANDSHAKE_NO_WAIT",
			"traffic-pattern": "CCoQARoECAEQCiIYCAMQASoIMDAwMTAyMDMqCDA0MDUwNjA3",
		},
	}

	proxies, err := ConvertsV2Ray([]byte(mierusTest))

	assert.Nil(t, err)
	assert.Equal(t, expected, proxies)

	_, err = adapter.ParseProxy(proxies[0])
	assert.NoError(t, err)
}

func TestConvertsV2RayMieruMinimal(t *testing.T) {
	mierusTest := "mierus://user:pass@example.com?port=443&protocol=TCP&profile=simple"

	expected := []map[string]any{
		{
			"name":      "simple:443/TCP",
			"type":      "mieru",
			"server":    "example.com",
			"port":      443,
			"transport": "TCP",
			"udp":       true,
			"username":  "user",
			"password":  "pass",
		},
	}

	proxies, err := ConvertsV2Ray([]byte(mierusTest))

	assert.Nil(t, err)
	assert.Equal(t, expected, proxies)

	_, err = adapter.ParseProxy(proxies[0])
	assert.NoError(t, err)
}

func TestConvertsV2RayMieruFragment(t *testing.T) {
	mierusTest := "mierus://user:pass@example.com?port=443&protocol=TCP&profile=default#myproxy"

	proxies, err := ConvertsV2Ray([]byte(mierusTest))

	assert.Nil(t, err)
	assert.Len(t, proxies, 1)
	assert.Equal(t, "myproxy:443/TCP", proxies[0]["name"])

	_, err = adapter.ParseProxy(proxies[0])
	assert.NoError(t, err)
}

func TestConvertsV2RayVlessRealityVisionTCPWithoutHeaderType(t *testing.T) {
	vlessTest := "vless://a1b2c3d4-eacc-4433-981b-7e5f9a8b@142.98.76.54:34888?encryption=none&security=reality&type=tcp&sni=github.io&fp=chrome&pbk=ppQ9FwLrLIa0AOrp1WvcyiaQ37vg2WSy_CD4bIdiTUw&sid=6ba85179f3a2b4c5&flow=xtls-rprx-vision#My-VLESS-Reality-Vision"

	proxies, err := ConvertsV2Ray([]byte(vlessTest))

	assert.Nil(t, err)
	assert.Len(t, proxies, 1)
	assert.Equal(t, "tcp", proxies[0]["network"])
	assert.Equal(t, "xtls-rprx-vision", proxies[0]["flow"])
	assert.Equal(t, "none", proxies[0]["encryption"])
	assert.Equal(t, "github.io", proxies[0]["servername"])
	assert.NotContains(t, proxies[0], "http-opts")
	assert.NotContains(t, proxies[0], "h2-opts")

	_, err = adapter.ParseProxy(proxies[0])
	assert.NoError(t, err)
}

func TestConvertsV2RayVlessTCPHTTPHeaderType(t *testing.T) {
	vlessTest := "vless://uuid@example.com:443?security=tls&type=tcp&headerType=http&host=cdn.example.com&path=%2Fedge&method=POST#vless-http"

	proxies, err := ConvertsV2Ray([]byte(vlessTest))

	assert.Nil(t, err)
	assert.Len(t, proxies, 1)
	assert.Equal(t, "http", proxies[0]["network"])
	assert.Equal(t, map[string]any{
		"method": "POST",
		"path":   []string{"/edge"},
		"headers": map[string]any{
			"Host": []string{"cdn.example.com"},
		},
	}, proxies[0]["http-opts"])
	assert.NotContains(t, proxies[0], "h2-opts")

	_, err = adapter.ParseProxy(proxies[0])
	assert.NoError(t, err)
}

func TestConvertsV2RayVlessHTTPTransportUsesH2Opts(t *testing.T) {
	vlessTest := "vless://uuid@example.com:443?security=tls&type=http&host=cdn.example.com&path=%2Fgrpc#vless-h2"

	proxies, err := ConvertsV2Ray([]byte(vlessTest))

	assert.Nil(t, err)
	assert.Len(t, proxies, 1)
	assert.Equal(t, "h2", proxies[0]["network"])
	assert.Equal(t, map[string]any{
		"host": []string{"cdn.example.com"},
		"path": "/grpc",
	}, proxies[0]["h2-opts"])
	assert.NotContains(t, proxies[0], "http-opts")

	_, err = adapter.ParseProxy(proxies[0])
	assert.NoError(t, err)
}

// Regression test for MetaCubeX/mihomo#2738: the legacy v2rayN-style
// base64-JSON VMess parser must place `host` under h2-opts.host instead
// of stranding it inside a non-existent h2-opts.headers.Host key.
func TestConvertsV2RayVmessBase64H2Transport(t *testing.T) {
	// base64 payload decodes to:
	// {"v":"2","ps":"demo","add":"server.example.com","port":"443",
	//  "id":"b831381d-6324-4d53-ad4f-8cda48b30811","aid":"0","scy":"auto",
	//  "net":"h2","type":"none","host":"cdn.example.com","path":"/grpc","tls":"tls"}
	vmessTest := "vmess://eyJ2IjoiMiIsInBzIjoiZGVtbyIsImFkZCI6InNlcnZlci5leGFtcGxlLmNvbSIsInBvcnQiOiI0NDMiLCJpZCI6ImI4MzEzODFkLTYzMjQtNGQ1My1hZDRmLThjZGE0OGIzMDgxMSIsImFpZCI6IjAiLCJzY3kiOiJhdXRvIiwibmV0IjoiaDIiLCJ0eXBlIjoibm9uZSIsImhvc3QiOiJjZG4uZXhhbXBsZS5jb20iLCJwYXRoIjoiL2dycGMiLCJ0bHMiOiJ0bHMifQ=="

	proxies, err := ConvertsV2Ray([]byte(vmessTest))

	assert.Nil(t, err)
	assert.Len(t, proxies, 1)
	assert.Equal(t, "h2", proxies[0]["network"])
	assert.Equal(t, map[string]any{
		"host": []string{"cdn.example.com"},
		"path": "/grpc",
	}, proxies[0]["h2-opts"])
	assert.NotContains(t, proxies[0], "http-opts")

	_, err = adapter.ParseProxy(proxies[0])
	assert.NoError(t, err)
}

// `net: http` with `type != "http"` is remapped to h2 transport
// at converter.go's network-resolution step, so it must produce the
// same h2-opts shape as `net: h2`. Guards against regression if the
// remap rule is changed later.
func TestConvertsV2RayVmessBase64HTTPRemappedToH2Transport(t *testing.T) {
	// base64 payload decodes to:
	// {"v":"2","ps":"demo-http-remapped","add":"server.example.com","port":"443",
	//  "id":"b831381d-6324-4d53-ad4f-8cda48b30811","aid":"0","scy":"auto",
	//  "net":"http","type":"none","host":"cdn.example.com","path":"/grpc","tls":"tls"}
	vmessTest := "vmess://eyJ2IjoiMiIsInBzIjoiZGVtby1odHRwLXJlbWFwcGVkIiwiYWRkIjoic2VydmVyLmV4YW1wbGUuY29tIiwicG9ydCI6IjQ0MyIsImlkIjoiYjgzMTM4MWQtNjMyNC00ZDUzLWFkNGYtOGNkYTQ4YjMwODExIiwiYWlkIjoiMCIsInNjeSI6ImF1dG8iLCJuZXQiOiJodHRwIiwidHlwZSI6Im5vbmUiLCJob3N0IjoiY2RuLmV4YW1wbGUuY29tIiwicGF0aCI6Ii9ncnBjIiwidGxzIjoidGxzIn0="

	proxies, err := ConvertsV2Ray([]byte(vmessTest))

	assert.Nil(t, err)
	assert.Len(t, proxies, 1)
	assert.Equal(t, "h2", proxies[0]["network"])
	assert.Equal(t, map[string]any{
		"host": []string{"cdn.example.com"},
		"path": "/grpc",
	}, proxies[0]["h2-opts"])
	assert.NotContains(t, proxies[0], "http-opts")

	_, err = adapter.ParseProxy(proxies[0])
	assert.NoError(t, err)
}

// httpupgrade is a ws-opts mode of the ws transport, not a network of its
// own, so links with type=httpupgrade must become network ws with
// v2ray-http-upgrade set.
func TestConvertsV2RayVlessHTTPUpgrade(t *testing.T) {
	for _, tt := range []struct {
		name     string
		link     string
		fastOpen bool
	}{
		{"without ed", "vless://uuid@example.com:443?security=tls&type=httpupgrade&host=cdn.example.com&path=%2Fup#vless-hu", false},
		{"with ed", "vless://uuid@example.com:443?security=tls&type=httpupgrade&host=cdn.example.com&path=%2Fup&ed=2048#vless-hu", true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			proxies, err := ConvertsV2Ray([]byte(tt.link))
			assert.Nil(t, err)
			assert.Len(t, proxies, 1)
			assert.Equal(t, "ws", proxies[0]["network"])

			wsOpts, ok := proxies[0]["ws-opts"].(map[string]any)
			assert.True(t, ok)
			assert.Equal(t, true, wsOpts["v2ray-http-upgrade"])
			assert.Equal(t, "/up", wsOpts["path"])
			assert.Equal(t, "cdn.example.com", wsOpts["headers"].(map[string]any)["Host"])
			if tt.fastOpen {
				assert.Equal(t, true, wsOpts["v2ray-http-upgrade-fast-open"])
			} else {
				assert.NotContains(t, wsOpts, "v2ray-http-upgrade-fast-open")
			}
			assert.NotContains(t, wsOpts, "max-early-data")

			_, err = adapter.ParseProxy(proxies[0])
			assert.NoError(t, err)
		})
	}
}

func TestConvertsV2RayVlessWSNotHTTPUpgrade(t *testing.T) {
	proxies, err := ConvertsV2Ray([]byte("vless://uuid@example.com:443?security=tls&type=ws&host=cdn.example.com&path=%2Fws&ed=2048#vless-ws"))
	assert.Nil(t, err)
	assert.Len(t, proxies, 1)
	assert.Equal(t, "ws", proxies[0]["network"])
	wsOpts := proxies[0]["ws-opts"].(map[string]any)
	assert.NotContains(t, wsOpts, "v2ray-http-upgrade")
	assert.Equal(t, 2048, wsOpts["max-early-data"])
}

func TestConvertsV2RayVmessBase64HTTPUpgrade(t *testing.T) {
	for _, tt := range []struct {
		name     string
		path     string
		fastOpen bool
	}{
		{"without ed", "/up", false},
		{"with ed", "/up?ed=2048", true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			payload := `{"v":"2","ps":"vmess-hu","add":"server.example.com","port":"443",` +
				`"id":"b831381d-6324-4d53-ad4f-8cda48b30811","aid":"0","scy":"auto",` +
				`"net":"httpupgrade","type":"none","host":"cdn.example.com","path":"` + tt.path + `","tls":"tls"}`
			vmessTest := "vmess://" + base64.StdEncoding.EncodeToString([]byte(payload))

			proxies, err := ConvertsV2Ray([]byte(vmessTest))
			assert.Nil(t, err)
			assert.Len(t, proxies, 1)
			assert.Equal(t, "ws", proxies[0]["network"])

			wsOpts, ok := proxies[0]["ws-opts"].(map[string]any)
			assert.True(t, ok)
			assert.Equal(t, true, wsOpts["v2ray-http-upgrade"])
			assert.Equal(t, "/up", wsOpts["path"])
			assert.Equal(t, map[string]any{"Host": "cdn.example.com"}, wsOpts["headers"])
			if tt.fastOpen {
				assert.Equal(t, true, wsOpts["v2ray-http-upgrade-fast-open"])
			} else {
				assert.NotContains(t, wsOpts, "v2ray-http-upgrade-fast-open")
			}
			assert.NotContains(t, wsOpts, "max-early-data")

			_, err = adapter.ParseProxy(proxies[0])
			assert.NoError(t, err)
		})
	}
}

func TestConvertsV2RayTrojanHTTPUpgrade(t *testing.T) {
	proxies, err := ConvertsV2Ray([]byte("trojan://secret@example.com:443?security=tls&type=httpupgrade&host=cdn.example.com&path=%2Fup#trojan-hu"))
	assert.Nil(t, err)
	assert.Len(t, proxies, 1)
	assert.Equal(t, "ws", proxies[0]["network"])

	wsOpts, ok := proxies[0]["ws-opts"].(map[string]any)
	assert.True(t, ok)
	assert.Equal(t, true, wsOpts["v2ray-http-upgrade"])
	assert.Equal(t, "/up", wsOpts["path"])
	assert.Equal(t, "cdn.example.com", wsOpts["headers"].(map[string]any)["Host"])

	_, err = adapter.ParseProxy(proxies[0])
	assert.NoError(t, err)
}

func TestRealityLinkKeepsMLKEM(t *testing.T) {
	for _, tt := range []struct {
		name, query string
		want        any
	}{
		{"absent", "", nil},
		{"empty", "&support-x25519mlkem768=", nil},
		{"true", "&support-x25519mlkem768=true", true},
		{"one", "&support-x25519mlkem768=1", true},
		{"false", "&support-x25519mlkem768=false", false},
		{"zero", "&support-x25519mlkem768=0", false},
		{"invalid", "&support-x25519mlkem768=invalid", nil},
	} {
		for _, scheme := range []string{"vless", "vmess", "anytls"} {
			t.Run(scheme+"/"+tt.name, func(t *testing.T) {
				link := scheme + "://" + testUUID + "@example.com:443" +
					"?security=reality&type=tcp&sid=00112233&pbk=" + testRealityPublicKey + tt.query
				want := map[string]any{"public-key": testRealityPublicKey, "short-id": "00112233"}
				if tt.want != nil {
					want["support-x25519mlkem768"] = tt.want
				}
				for _, input := range []string{link, base64.StdEncoding.EncodeToString([]byte(link))} {
					proxy := convertOne(t, input)
					require.Equal(t, want, proxy["reality-opts"])
					requireOutbound(t, proxy)
				}
			})
		}
	}

	for _, scheme := range []string{"vless", "vmess"} {
		t.Run(scheme+"/no public key", func(t *testing.T) {
			proxy := convertOne(t, scheme+"://"+testUUID+"@example.com:443?security=reality&type=tcp&support-x25519mlkem768=true")
			require.NotContains(t, proxy, "reality-opts")
			requireOutbound(t, proxy)
		})
	}
	t.Run("anytls/no public key", func(t *testing.T) {
		proxies, skipped, err := ConvertsV2RayWithReport([]byte("anytls://password@example.com:443?security=reality&support-x25519mlkem768=true"))
		require.Error(t, err)
		require.Empty(t, proxies)
		require.Equal(t, []Skipped{{Line: 1, Scheme: "anytls", Reason: "missing REALITY public key"}}, skipped)
	})
}

func TestXHTTPLinkKeepsHeaders(t *testing.T) {
	convertExtra := func(t *testing.T, extra string) map[string]any {
		t.Helper()
		query := url.Values{"security": {"tls"}, "type": {"xhttp"}, "path": {"/x"}, "extra": {extra}}
		proxy := convertOne(t, "vless://"+testUUID+"@example.com:443?"+query.Encode()+"#xhttp")
		requireOutbound(t, proxy)
		opts, ok := proxy["xhttp-opts"].(map[string]any)
		require.True(t, ok)
		return opts
	}
	for _, tt := range []struct {
		name, headers string
		want          map[string]any
	}{
		{"strings", `{"X-Token":"abc","X-Site":"example"}`, map[string]any{"X-Token": "abc", "X-Site": "example"}},
		{"mixed", `{"X-Token":"abc","X-Bool":true,"X-Null":null,"X-Number":1000000,"X-Object":{},"X-List":["a"]}`, map[string]any{"X-Token": "abc"}},
		{"no string left", `{"X-Number":1,"X-Null":null}`, nil},
		{"empty", `{}`, nil},
		{"not an object", `"X-Token"`, nil},
	} {
		check := func(t *testing.T, opts map[string]any) {
			t.Helper()
			if tt.want == nil {
				require.NotContains(t, opts, "headers")
			} else {
				require.Equal(t, tt.want, opts["headers"])
			}
		}
		t.Run("upload/"+tt.name, func(t *testing.T) {
			check(t, convertExtra(t, `{"headers":`+tt.headers+`}`))
		})
		t.Run("download/"+tt.name, func(t *testing.T) {
			opts := convertExtra(t, `{"downloadSettings":{"address":"download.example.com","port":443,"security":"tls",`+
				`"xhttpSettings":{"path":"/x","headers":`+tt.headers+`}}}`)
			require.NotContains(t, opts, "headers")
			download, ok := opts["download-settings"].(map[string]any)
			require.True(t, ok)
			check(t, download)
		})
	}
}

func TestHysteria2UserInfo(t *testing.T) {
	for _, tt := range []struct{ name, link, password string }{
		{"plain", "hysteria2://letmein@192.0.2.1:443/#hy2", "letmein"},
		{"escaped", "hysteria2://test%20%2B%2F%3A%40%23%3F%25@192.0.2.1:443/#hy2", "test +/:@#?%"},
		{"user and password", "hy2://user:pass%20word%2B@192.0.2.1:443/#hy2", "user:pass word+"},
		{"literal percent escape", "hy2://test%252F@192.0.2.1:443/#hy2", "test%2F"},
		{"literal plus", "hy2://test+value@192.0.2.1:443/#hy2", "test+value"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			proxy := convertOne(t, tt.link)
			require.Equal(t, tt.password, proxy["password"])
			requireOutbound(t, proxy)
		})
	}
}

func TestHysteria2IPv6PortHopping(t *testing.T) {
	for _, tt := range []struct {
		name, link, server, port string
		ports                    any
	}{
		{"port and range", "hysteria2://letmein@[2001:db8::1]:443,5000-6000/?sni=example.com#hop", "2001:db8::1", "443", "443,5000-6000"},
		{"range only", "hysteria2://letmein@[2001:db8::1]:5000-6000/?sni=example.com#hop", "2001:db8::1", "5000", "5000-6000"},
		{"zone", "hysteria2://letmein@[fe80::1%25eth0]:443,5000-6000/?sni=example.com#hop", "fe80::1%eth0", "443", "443,5000-6000"},
		{"single port", "hysteria2://letmein@[2001:db8::1]:8443/?sni=example.com#hop", "2001:db8::1", "8443", nil},
		{"no port", "hysteria2://letmein@[2001:db8::1]/?sni=example.com#hop", "2001:db8::1", "443", nil},
	} {
		t.Run(tt.name, func(t *testing.T) {
			proxy := convertOne(t, tt.link)
			require.Equal(t, tt.server, proxy["server"])
			require.Equal(t, tt.port, proxy["port"])
			require.Equal(t, tt.ports, proxy["ports"])
			requireOutbound(t, proxy)
		})
	}
}

func TestShadowsocksPaddedBase64(t *testing.T) {
	// The padding is present and the two alphabets differ for this content.
	content := []byte("aes-256-gcm:~~~~@192.0.2.1:8888")
	for name, encoding := range map[string]*base64.Encoding{
		"padded":          base64.StdEncoding,
		"unpadded":        base64.RawStdEncoding,
		"url-safe padded": base64.URLEncoding,
		"url-safe":        base64.RawURLEncoding,
	} {
		t.Run(name, func(t *testing.T) {
			proxy := convertOne(t, "ss://"+encoding.EncodeToString(content)+"#ss-legacy")
			require.Equal(t, "ss-legacy", proxy["name"])
			require.Equal(t, "192.0.2.1", proxy["server"])
			require.Equal(t, "8888", proxy["port"])
			require.Equal(t, "aes-256-gcm", proxy["cipher"])
			require.Equal(t, "~~~~", proxy["password"])
			requireOutbound(t, proxy)
		})
	}
}

func TestVLESSEncodedAuthority(t *testing.T) {
	const query = "?security=tls&type=tcp&sni=front.example.com#encoded"
	for _, tt := range []struct{ name, user, content, server, uuid string }{
		{"host", testUUID + "@", "example.com:443", "example.com", testUUID},
		{"id and host", "", testUUID + "@example.com:443", "example.com", testUUID},
		{"id and IPv6 host", "", testUUID + "@[2001:db8::1]:443", "2001:db8::1", testUUID},
		{"escaped id", "", "my%20id%40home@example.com:443", "example.com", "my id@home"},
	} {
		for name, encoding := range map[string]*base64.Encoding{
			"padded":   base64.StdEncoding,
			"unpadded": base64.RawStdEncoding,
		} {
			t.Run(tt.name+"/"+name, func(t *testing.T) {
				proxy := convertOne(t, "vless://"+tt.user+encoding.EncodeToString([]byte(tt.content))+query)
				require.Equal(t, "encoded", proxy["name"])
				require.Equal(t, tt.server, proxy["server"])
				require.Equal(t, "443", proxy["port"])
				require.Equal(t, tt.uuid, proxy["uuid"])
				require.Equal(t, true, proxy["tls"])
				require.Equal(t, "front.example.com", proxy["servername"])
				requireOutbound(t, proxy)
			})
		}
	}
}

func TestAnyTLSLinkCredentials(t *testing.T) {
	for _, tt := range []struct{ name, userInfo string }{
		{"password", "secret"},
		{"user and password", "user:secret"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			proxy := convertOne(t, "anytls://"+tt.userInfo+"@example.com:443?sni=front.example.com#anytls")
			require.Equal(t, "secret", proxy["password"])
			require.NotContains(t, proxy, "username")

			outbound, err := adapter.ParseProxy(proxy, adapter.WithUnusedKeyReporter(func(path, key string, _ []string) {
				t.Errorf("the outbound ignores the option %q at %q", key, path)
			}))
			require.NoError(t, err)
			require.NoError(t, outbound.Close())
		})
	}
}

func TestTrojanWebsocketHost(t *testing.T) {
	for _, network := range []string{"ws", "httpupgrade"} {
		for _, tt := range []struct {
			name, query string
			host        any
		}{
			{"with host", "&host=cdn.example.com", "cdn.example.com"},
			{"host and sni", "&sni=front.example.com&host=cdn.example.com", "cdn.example.com"},
			{"without host", "", nil},
			{"empty host", "&host=", nil},
		} {
			t.Run(network+"/"+tt.name, func(t *testing.T) {
				proxy := convertOne(t, "trojan://secret@192.0.2.1:443?security=tls&type="+network+"&path=%2Fws"+tt.query+"#trojan-ws")
				require.Equal(t, "ws", proxy["network"])
				wsOpts, ok := proxy["ws-opts"].(map[string]any)
				require.True(t, ok)
				require.Equal(t, "/ws", wsOpts["path"])
				headers, ok := wsOpts["headers"].(map[string]any)
				require.True(t, ok)
				require.NotEmpty(t, headers["User-Agent"])
				if tt.host == nil {
					require.NotContains(t, headers, "Host")
				} else {
					require.Equal(t, tt.host, headers["Host"])
				}
				requireOutbound(t, proxy)
			})
		}
	}
}

func TestSupportedSchemes(t *testing.T) {
	encode := func(s string) string { return base64.RawURLEncoding.EncodeToString([]byte(s)) }
	vmess := base64.StdEncoding.EncodeToString([]byte(`{"v":"2","ps":"node","add":"example.com","port":"443",` +
		`"id":"` + testUUID + `","aid":"0","scy":"auto","net":"tcp","type":"none","tls":"tls"}`))
	ssr := encode("example.com:443:origin:aes-256-cfb:plain:" + encode("password") + "/?remarks=" + encode("node"))
	realm := "token@rendezvous.example.com:8443/realm?auth=password&stun=stun.example.com:3478&sni=example.com#node"

	for _, tt := range []struct{ name, scheme, body, proxyType string }{
		{"hysteria", "hysteria", "example.com:443?auth=password&peer=example.com&upmbps=100&downmbps=100&alpn=hysteria#node", "hysteria"},
		{"hysteria2", "hysteria2", "password@example.com:443?sni=example.com#node", "hysteria2"},
		{"hy2", "hy2", "password@example.com:443?sni=example.com#node", "hysteria2"},
		{"hysteria2+realm", "hysteria2+realm", realm, "hysteria2"},
		{"hy2+realm", "hy2+realm", realm, "hysteria2"},
		{"tuic", "tuic", testUUID + ":password@example.com:443?congestion_control=bbr&alpn=h3&sni=example.com#node", "tuic"},
		{"tuic token", "tuic", "token@example.com:443?alpn=h3#node", "tuic"},
		{"trojan", "trojan", "password@example.com:443?sni=example.com#node", "trojan"},
		{"vless", "vless", testUUID + "@example.com:443?security=tls&type=tcp&sni=example.com#node", "vless"},
		{"vmess", "vmess", vmess, "vmess"},
		{"vmess aead", "vmess", testUUID + "@example.com:443?security=tls&type=tcp&encryption=auto#node", "vmess"},
		{"ss", "ss", encode("aes-256-gcm:password") + "@example.com:443#node", "ss"},
		{"ssr", "ssr", ssr, "ssr"},
		{"socks", "socks", "user:password@example.com:1080#node", "socks5"},
		{"socks5", "socks5", "user:password@example.com:1080#node", "socks5"},
		{"socks5h", "socks5h", "user:password@example.com:1080#node", "socks5"},
		{"http", "http", "user:password@example.com:8080#node", "http"},
		{"https", "https", "user:password@example.com:8443#node", "http"},
		{"anytls", "anytls", "password@example.com:443?sni=example.com#node", "anytls"},
		{"mierus", "mierus", "user:password@example.com?port=443&protocol=TCP#node", "mieru"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			proxy := convertOne(t, tt.scheme+"://"+tt.body)
			require.Equal(t, tt.proxyType, proxy["type"])
			require.Contains(t, proxy["name"], "node")
			requireOutbound(t, proxy)
		})
	}
}

func TestConvertsV2RaySSSIP002Base64UserInfo(t *testing.T) {
	payload := "aes-256-gcm:pa>ssxy"
	for _, tt := range []struct {
		name     string
		link     string
		cipher   string
		password string
	}{
		{
			name:     "padded url-safe",
			link:     "ss://" + base64.URLEncoding.EncodeToString([]byte(payload)) + "@example.com:8388#padurl",
			cipher:   "aes-256-gcm",
			password: "pa>ssxy",
		},
		{
			name:     "raw url-safe",
			link:     "ss://" + base64.RawURLEncoding.EncodeToString([]byte(payload)) + "@example.com:8388#rawurl",
			cipher:   "aes-256-gcm",
			password: "pa>ssxy",
		},
		{
			name:     "padded standard",
			link:     "ss://" + base64.StdEncoding.EncodeToString([]byte(payload)) + "@example.com:8388#stdurl",
			cipher:   "aes-256-gcm",
			password: "pa>ssxy",
		},
		{
			name:     "plain userinfo",
			link:     "ss://aes-256-gcm:p%40ss@example.com:8388#plain",
			cipher:   "aes-256-gcm",
			password: "p@ss",
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			proxies, err := ConvertsV2Ray([]byte(tt.link))
			assert.Nil(t, err)
			if assert.Len(t, proxies, 1) {
				assert.Equal(t, tt.cipher, proxies[0]["cipher"])
				assert.Equal(t, tt.password, proxies[0]["password"])
				assert.Equal(t, "example.com", proxies[0]["server"])
				assert.Equal(t, "8388", proxies[0]["port"])

				_, err := adapter.ParseProxy(proxies[0])
				assert.NoError(t, err)
			}
		})
	}
}

func TestConvertsV2RaySSLegacyPaddedBase64(t *testing.T) {
	payload := []byte("aes-256-gcm:password@1.2.3.4:443")
	for _, tt := range []struct {
		name string
		enc  *base64.Encoding
	}{
		{"padded standard", base64.StdEncoding},
		{"padded url-safe", base64.URLEncoding},
		{"raw standard", base64.RawStdEncoding},
	} {
		t.Run(tt.name, func(t *testing.T) {
			link := "ss://" + tt.enc.EncodeToString(payload) + "#legacy"
			proxies, err := ConvertsV2Ray([]byte(link))
			assert.Nil(t, err)
			if assert.Len(t, proxies, 1) {
				assert.Equal(t, "legacy", proxies[0]["name"])
				assert.Equal(t, "1.2.3.4", proxies[0]["server"])
				assert.Equal(t, "443", proxies[0]["port"])
				assert.Equal(t, "aes-256-gcm", proxies[0]["cipher"])
				assert.Equal(t, "password", proxies[0]["password"])

				_, err := adapter.ParseProxy(proxies[0])
				assert.NoError(t, err)
			}
		})
	}
}

func TestConvertsV2RayHysteria2PercentEncodedPassword(t *testing.T) {
	proxies, err := ConvertsV2Ray([]byte("hysteria2://p%40ss%3Aword@example.com:443/?sni=example.com#enc"))
	assert.Nil(t, err)
	if assert.Len(t, proxies, 1) {
		assert.Equal(t, "p@ss:word", proxies[0]["password"])
		assert.Equal(t, "example.com", proxies[0]["server"])
	}
}

func TestConvertsV2RayHysteria2IPv6PortHopping(t *testing.T) {
	t.Run("port hopping", func(t *testing.T) {
		uri := "hysteria2://pass@[2001:db8::1]:443,5000-6000/?sni=example.com#hop"
		proxies, err := ConvertsV2Ray([]byte(uri))
		assert.Nil(t, err)
		if assert.Len(t, proxies, 1) {
			assert.Equal(t, "2001:db8::1", proxies[0]["server"])
			assert.Equal(t, "443", proxies[0]["port"])
			assert.Equal(t, "443,5000-6000", proxies[0]["ports"])

			_, err := adapter.ParseProxy(proxies[0])
			assert.NoError(t, err)
		}
	})
	t.Run("plain port", func(t *testing.T) {
		uri := "hysteria2://pass@[2001:db8::1]:8443/?sni=example.com#plain"
		proxies, err := ConvertsV2Ray([]byte(uri))
		assert.Nil(t, err)
		if assert.Len(t, proxies, 1) {
			assert.Equal(t, "2001:db8::1", proxies[0]["server"])
			assert.Equal(t, "8443", proxies[0]["port"])
			assert.NotContains(t, proxies[0], "ports")
		}
	})
}

func TestConvertsV2RaySocksHTTPUserInfo(t *testing.T) {
	for _, tt := range []struct {
		name     string
		link     string
		typ      string
		username string
		password string
	}{
		{"plain username only", "socks5://test@example.com:1080#s1", "socks5", "test", ""},
		{"percent-encoded", "socks5://u%40x:p%3Ass@example.com:1080#s2", "socks5", "u@x", "p:ss"},
		{"colon in password", "http://user:pa:ss@example.com:8080#s3", "http", "user", "pa:ss"},
		{
			name:     "base64 userinfo",
			link:     "socks5://" + base64.StdEncoding.EncodeToString([]byte("user:pass")) + "@example.com:1080#s4",
			typ:      "socks5",
			username: "user",
			password: "pass",
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			proxies, err := ConvertsV2Ray([]byte(tt.link))
			assert.Nil(t, err)
			if assert.Len(t, proxies, 1) {
				assert.Equal(t, tt.typ, proxies[0]["type"])
				assert.Equal(t, tt.username, proxies[0]["username"])
				assert.Equal(t, tt.password, proxies[0]["password"])

				_, err := adapter.ParseProxy(proxies[0])
				assert.NoError(t, err)
			}
		})
	}
}

func TestConvertsV2RayBase64URLSubscriptionBody(t *testing.T) {
	line := "vless://uuid@example.com:443?security=tls#测试"
	raw := base64.RawURLEncoding.EncodeToString([]byte(line))
	padded := base64.URLEncoding.EncodeToString([]byte(line))
	// The fixture must actually exercise the URL-safe alphabet.
	assert.Contains(t, raw, "-")
	for _, body := range []string{raw, padded} {
		proxies, err := ConvertsV2Ray([]byte(body))
		assert.Nil(t, err)
		if assert.Len(t, proxies, 1) {
			assert.Equal(t, "测试", proxies[0]["name"])
			assert.Equal(t, "example.com", proxies[0]["server"])
		}
	}
}

func TestConvertsV2RayBase64SubscriptionBodyWhitespace(t *testing.T) {
	asciiLine := "vless://uuid@example.com:443?security=tls#abcde"
	rawStd := base64.RawStdEncoding.EncodeToString([]byte(asciiLine))
	// The fixture must exercise a raw body whose length is 3 mod 4 and becomes
	// 0 mod 4 once a trailing newline is appended.
	assert.Equal(t, 3, len(rawStd)%4)
	for _, tt := range []struct {
		name string
		body string
	}{
		{"padded standard LF", base64.StdEncoding.EncodeToString([]byte(asciiLine)) + "\n"},
		{"padded standard CRLF", base64.StdEncoding.EncodeToString([]byte(asciiLine)) + "\r\n"},
		{"raw standard len3 LF", rawStd + "\n"},
		{"padded url-safe LF", base64.URLEncoding.EncodeToString([]byte("vless://uuid@example.com:443?security=tls#测试")) + "\n"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			proxies, err := ConvertsV2Ray([]byte(tt.body))
			assert.Nil(t, err)
			if assert.Len(t, proxies, 1) {
				assert.Equal(t, "example.com", proxies[0]["server"])
			}
		})
	}
}

func TestConvertsV2RayUniqueNames(t *testing.T) {
	body := "vless://uuid@example.com:443?security=tls#A\n" +
		"vless://uuid@example.com:443?security=tls#A-01\n" +
		"vless://uuid@example.com:443?security=tls#A"
	proxies, err := ConvertsV2Ray([]byte(body))
	assert.Nil(t, err)
	if assert.Len(t, proxies, 3) {
		assert.Equal(t, "A", proxies[0]["name"])
		assert.Equal(t, "A-01", proxies[1]["name"])
		assert.Equal(t, "A-02", proxies[2]["name"])
	}
}

func TestConvertsV2RayVlessErrorDoesNotConsumeName(t *testing.T) {
	body := "vless://uuid@:443?security=tls#Node\n" +
		"vless://uuid@example.com:443?security=tls#Node"
	proxies, err := ConvertsV2Ray([]byte(body))
	assert.Nil(t, err)
	if assert.Len(t, proxies, 1) {
		assert.Equal(t, "Node", proxies[0]["name"])
	}
}

func TestConvertsV2RayVlessErrorDoesNotLogCredential(t *testing.T) {
	const uuid = "11111111-2222-3333-4444-555555555555"
	warnings := captureWarnings(t, func() {
		_, err := ConvertsV2Ray([]byte("vless://" + uuid + "@:443?security=tls#Node"))
		assert.Error(t, err)
	})
	require.NotEmpty(t, warnings)
	assert.Contains(t, warnings[0], "line 1 (vless)")
	for _, warning := range warnings {
		assert.NotContains(t, warning, uuid)
	}
}

func TestConvertsV2RayVlessXHTTPExtraScalarTypes(t *testing.T) {
	for _, tt := range []struct {
		name  string
		extra string
		want  map[string]any
	}{
		{
			name:  "string ranges and numeric padding",
			extra: `{"scMaxEachPostBytes":"1000000-2000000","scMinPostsIntervalMs":"30-50","uplinkChunkSize":"4096","xPaddingBytes":100,"xmux":{"hKeepAlivePeriod":"30"}}`,
			want: map[string]any{
				"sc-max-each-post-bytes":   "1000000-2000000",
				"sc-min-posts-interval-ms": "30-50",
				"uplink-chunk-size":        "4096",
				"x-padding-bytes":          "100",
				"reuse-settings":           map[string]any{"h-keep-alive-period": 30},
			},
		},
		{
			name:  "numbers and string padding range",
			extra: `{"scMaxEachPostBytes":1000000,"scMinPostsIntervalMs":30,"uplinkChunkSize":4096,"xPaddingBytes":"100-1000","xmux":{"hKeepAlivePeriod":15}}`,
			want: map[string]any{
				"sc-max-each-post-bytes":   "1000000",
				"sc-min-posts-interval-ms": "30",
				"uplink-chunk-size":        "4096",
				"x-padding-bytes":          "100-1000",
				"reuse-settings":           map[string]any{"h-keep-alive-period": 15},
			},
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			link := "vless://uuid@example.com:443?security=tls&type=xhttp&mode=auto&path=%2F&extra=" + url.QueryEscape(tt.extra)
			proxies, err := ConvertsV2Ray([]byte(link))
			assert.Nil(t, err)
			if assert.Len(t, proxies, 1) {
				xhttpOpts, ok := proxies[0]["xhttp-opts"].(map[string]any)
				assert.True(t, ok)
				for k, v := range tt.want {
					assert.Equal(t, v, xhttpOpts[k], k)
				}

				_, err := adapter.ParseProxy(proxies[0])
				assert.NoError(t, err)
			}
		})
	}
}

func TestConvertsV2RaySSErrorsAreReported(t *testing.T) {
	encode := func(s string) string { return base64.RawURLEncoding.EncodeToString([]byte(s)) }
	for _, tt := range []struct{ name, link, reason string }{
		{"no port in legacy link", "ss://" + encode("aes-256-gcm:password@example.com") + "#Node", "missing server port"},
		{"userinfo is not base64", "ss://aes_256!@example.com:8388#Node", "invalid credentials"},
		{"unknown cipher", "ss://" + encode("unknown:password") + "@example.com:8388#Node", "invalid credentials"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			proxies, skipped, err := ConvertsV2RayWithReport([]byte(tt.link + "\nss://aes-256-gcm:password@example.com:8388#Node"))
			require.NoError(t, err)
			require.Equal(t, []Skipped{{Line: 1, Scheme: "ss", Reason: tt.reason}}, skipped)
			require.Len(t, proxies, 1)
			require.Equal(t, "Node", proxies[0]["name"], "a skipped link does not take the name")
		})
	}
}
