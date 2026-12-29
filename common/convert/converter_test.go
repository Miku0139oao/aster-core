package convert_test

import (
	"crypto/ecdh"
	"crypto/rand"
	"encoding/base64"
	"net/url"
	"testing"
	"time"

	"github.com/Miku0139oao/aster-core/adapter"
	. "github.com/Miku0139oao/aster-core/common/convert"
	"github.com/Miku0139oao/aster-core/log"

	"github.com/stretchr/testify/assert"
)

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
	sub := log.SubscribeLevel(log.WARNING)
	if sub == nil {
		t.Skip("log subscription unavailable")
	}
	defer log.UnSubscribe(sub)

	_, err := ConvertsV2Ray([]byte("vless://" + uuid + "@:443?security=tls#Node"))
	assert.Error(t, err)
	select {
	case ev := <-sub:
		assert.NotContains(t, ev.Payload, uuid)
		assert.Contains(t, ev.Payload, "scheme:vless")
	case <-time.After(2 * time.Second):
		t.Fatal("expected warning log event")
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
