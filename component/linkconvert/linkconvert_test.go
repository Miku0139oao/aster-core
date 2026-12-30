package linkconvert_test

import (
	"bytes"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"testing/iotest"

	"github.com/Miku0139oao/aster-core/adapter"
	"github.com/Miku0139oao/aster-core/common/yaml"
	"github.com/Miku0139oao/aster-core/component/linkconvert"
	"github.com/Miku0139oao/aster-core/config"
	C "github.com/Miku0139oao/aster-core/constant"
	_ "github.com/Miku0139oao/aster-core/hub/executor" // provides a function config.Parse links to
	"github.com/Miku0139oao/aster-core/log"

	"github.com/stretchr/testify/require"
)

const (
	testUUID             = "b831381d-6324-4d53-ad4f-8cda48b30811"
	testPassword         = "hunter2secret"
	testRealityPublicKey = "ppQ9FwLrLIa0AOrp1WvcyiaQ37vg2WSy_CD4bIdiTUw"
)

func encode(s string) string {
	return base64.RawURLEncoding.EncodeToString([]byte(s))
}

func run(stdin string, args ...string) (code int, stdout, stderr string) {
	var out, messages bytes.Buffer
	code = linkconvert.Run(args, strings.NewReader(stdin), &out, &messages)
	return code, out.String(), messages.String()
}

func parseProxies(t *testing.T, output string) []map[string]any {
	t.Helper()
	var document struct {
		Proxies []map[string]any `yaml:"proxies"`
	}
	require.NoError(t, yaml.Unmarshal([]byte(output), &document))
	return document.Proxies
}

// convertOne converts a single link and checks that the outbound accepts the
// node read back from the output and knows all of its options.
func convertOne(t *testing.T, link string) map[string]any {
	t.Helper()
	code, stdout, stderr := run(link, "-")
	require.Zero(t, code, stderr)
	require.True(t, strings.HasSuffix(stderr, "1 converted, 0 skipped\n"), stderr)
	proxies := parseProxies(t, stdout)
	require.Len(t, proxies, 1)

	proxy, err := adapter.ParseProxy(proxies[0], adapter.WithUnusedKeyReporter(func(path, key string, _ []string) {
		if path == "" {
			t.Errorf("the outbound ignores the option %q", key)
		}
	}))
	require.NoError(t, err)
	require.NoError(t, proxy.Close())
	return proxies[0]
}

func TestRunConvertsEveryScheme(t *testing.T) {
	vmess := base64.StdEncoding.EncodeToString([]byte(`{"v":"2","ps":"node","add":"example.com","port":"443",` +
		`"id":"` + testUUID + `","aid":"0","scy":"auto","net":"tcp","type":"none","tls":"tls"}`))
	ssr := encode("example.com:443:origin:aes-256-cfb:plain:" + encode("password") + "/?remarks=" + encode("node"))
	realm := "token@example.com:443/realm?auth=password&stun=stun.example.com:3478&sni=example.com#node"

	for _, tt := range []struct{ name, link, proxyType string }{
		{"hysteria", "hysteria://example.com:443?auth=password&peer=example.com&upmbps=100&downmbps=100&alpn=hysteria#node", "hysteria"},
		{"hysteria2", "hysteria2://password@example.com:443?sni=example.com#node", "hysteria2"},
		{"hy2", "hy2://password@example.com:443?sni=example.com#node", "hysteria2"},
		{"hysteria2+realm", "hysteria2+realm://" + realm, "hysteria2"},
		{"hy2+realm", "hy2+realm://" + realm, "hysteria2"},
		{"tuic", "tuic://" + testUUID + ":password@example.com:443?congestion_control=bbr&alpn=h3&sni=example.com#node", "tuic"},
		{"tuic token", "tuic://token@example.com:443?alpn=h3#node", "tuic"},
		{"trojan", "trojan://password@example.com:443?sni=example.com#node", "trojan"},
		{"trojan ws", "trojan://password@example.com:443?type=ws&host=cdn.example.com&path=%2Fws#node", "trojan"},
		{"vless", "vless://" + testUUID + "@example.com:443?security=tls&type=tcp&sni=example.com#node", "vless"},
		{"vless ws", "vless://" + testUUID + "@example.com:443?security=tls&type=ws&host=cdn.example.com&path=%2Fws#node", "vless"},
		{"vless reality", "vless://" + testUUID + "@example.com:443?security=reality&type=tcp&sid=00112233&pbk=" + testRealityPublicKey + "#node", "vless"},
		{"vmess", "vmess://" + vmess, "vmess"},
		{"vmess aead", "vmess://" + testUUID + "@example.com:443?security=tls&type=tcp&encryption=auto#node", "vmess"},
		{"ss", "ss://" + encode("aes-256-gcm:password") + "@example.com:443#node", "ss"},
		{"ssr", "ssr://" + ssr, "ssr"},
		{"socks", "socks://user:password@example.com:443#node", "socks5"},
		{"socks5", "socks5://user:password@example.com:443#node", "socks5"},
		{"socks5h", "socks5h://user:password@example.com:443#node", "socks5"},
		{"http", "http://user:password@example.com:443#node", "http"},
		{"https", "https://user:password@example.com:443#node", "http"},
		{"anytls", "anytls://password@example.com:443?sni=example.com#node", "anytls"},
		{"mierus", "mierus://user:password@example.com?port=443&protocol=TCP#node", "mieru"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			proxy := convertOne(t, tt.link)
			require.Equal(t, tt.proxyType, proxy["type"])
			require.Contains(t, proxy["name"], "node")
			require.Equal(t, "example.com", proxy["server"])
			require.Equal(t, 443, proxy["port"])
		})
	}
}

func TestRunWritesCleanNodes(t *testing.T) {
	t.Run("key order", func(t *testing.T) {
		code, stdout, stderr := run("vless://"+testUUID+"@example.com:443?security=tls&type=ws&path=%2Fws#node", "-")
		require.Zero(t, code, stderr)

		document, err := yaml.ParseNode([]byte(stdout))
		require.NoError(t, err)
		root := document.Content[0]
		require.Equal(t, "proxies", root.Content[0].Value)
		var keys []string
		for i, node := range root.Content[1].Content[0].Content {
			if i%2 == 0 {
				keys = append(keys, node.Value)
			}
		}
		require.Greater(t, len(keys), 4)
		require.Equal(t, []string{"name", "type", "server", "port"}, keys[:4])
		require.True(t, slices.IsSorted(keys[4:]), keys)
	})

	t.Run("empty strings", func(t *testing.T) {
		proxy := convertOne(t, "hysteria2://password@example.com:443#node")
		require.Equal(t, map[string]any{
			"name":             "node",
			"type":             "hysteria2",
			"server":           "example.com",
			"port":             443,
			"password":         "password",
			"skip-cert-verify": false,
		}, proxy)
	})

	t.Run("nested empty strings", func(t *testing.T) {
		proxy := convertOne(t, "vless://"+testUUID+"@example.com:443?type=ws#node")
		options, ok := proxy["ws-opts"].(map[string]any)
		require.True(t, ok)
		require.NotContains(t, options, "path")
		headers, ok := options["headers"].(map[string]any)
		require.True(t, ok)
		require.NotContains(t, headers, "Host")
		require.NotEmpty(t, headers["User-Agent"])
	})

	t.Run("ignored options", func(t *testing.T) {
		proxy := convertOne(t, "anytls://password@example.com:443#node")
		require.Equal(t, "password", proxy["password"])
		require.NotContains(t, proxy, "username")
	})

	t.Run("json values", func(t *testing.T) {
		proxy := convertOne(t, "vmess://"+base64.StdEncoding.EncodeToString([]byte(
			`{"ps":"node","add":"example.com","port":8443,"id":"`+testUUID+`","aid":0,"net":"grpc","tls":"tls","alpn":""}`)))
		require.Equal(t, 8443, proxy["port"])
		require.Equal(t, 0, proxy["alterId"])
		require.NotContains(t, proxy, "alpn")
		require.NotContains(t, proxy, "grpc-opts")
	})

	t.Run("text that looks like another type", func(t *testing.T) {
		for _, password := range []string{"0123456", "1e10", "true", "null", "2024-01-01", "~", "a: b #c", "line\nbreak", "\xff\xfe"} {
			// Percent-encoding every byte keeps the link valid.
			var escaped strings.Builder
			for _, b := range []byte(password) {
				fmt.Fprintf(&escaped, "%%%02X", b)
			}
			proxy := convertOne(t, "trojan://"+escaped.String()+"@example.com:443#node")
			require.Equal(t, password, proxy["password"])
		}
	})

	t.Run("shadowsocks without encryption", func(t *testing.T) {
		proxy := convertOne(t, "ss://"+encode("none:")+"@example.com:443#node")
		require.Equal(t, "none", proxy["cipher"])
		require.Equal(t, "", proxy["password"])
	})
}

func TestRunMakesNamesUnique(t *testing.T) {
	const server = "trojan://password@example.com:443"
	links := strings.Join([]string{
		server,
		server,
		server + "#trojan-1",
		server + "#A",
		server + "#A",
		server + "#A-01",
		server + "#PROXY",
		server + "#DIRECT",
	}, "\n")

	for _, tt := range []struct {
		name string
		args []string
		want []string
	}{
		{"proxies", []string{"-"}, []string{"trojan-2", "trojan-3", "trojan-1", "A", "A-01", "A-01-01", "PROXY", "DIRECT-01"}},
		{"profile", []string{"-profile", "-"}, []string{"trojan-2", "trojan-3", "trojan-1", "A", "A-01", "A-01-01", "PROXY-01", "DIRECT-01"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			code, stdout, stderr := run(links, tt.args...)
			require.Zero(t, code, stderr)
			var names []string
			for _, proxy := range parseProxies(t, stdout) {
				name, ok := proxy["name"].(string)
				require.True(t, ok)
				names = append(names, name)
			}
			require.Equal(t, tt.want, names)
		})
	}
}

func TestRunProfile(t *testing.T) {
	// Saved by a Windows editor: byte order mark and CRLF line endings.
	links := "\ufeff" + strings.Join([]string{
		"trojan://password@example.com:443#PROXY",
		"vless://" + testUUID + "@example.com:443?security=tls&type=ws&host=cdn.example.com&path=%2Fws#GLOBAL",
		"socks5://user:password@example.com:1080#Tokyo",
		"anytls://password@example.com:443#Tokyo",
		"ss://" + encode("aes-256-gcm:password") + "@example.com:443",
	}, "\r\n") + "\r\n"
	source := filepath.Join(t.TempDir(), "links.txt")
	require.NoError(t, os.WriteFile(source, []byte(links), 0o600))

	code, stdout, stderr := run("", "-profile", source)
	require.Zero(t, code, stderr)
	require.True(t, strings.HasSuffix(stderr, "5 converted, 0 skipped\n"), stderr)

	names := []string{"PROXY-01", "GLOBAL-01", "Tokyo", "Tokyo-01", "ss-1"}
	var document map[string]any
	require.NoError(t, yaml.Unmarshal([]byte(stdout), &document))
	require.Len(t, document, 5, "nothing else is configured, in particular no controller")
	require.Equal(t, 7890, document["mixed-port"])
	require.Equal(t, false, document["allow-lan"])
	require.Equal(t, []any{"MATCH,PROXY"}, document["rules"])
	members := make([]any, 0, len(names))
	for _, name := range names {
		members = append(members, name)
	}
	require.Equal(t, []any{map[string]any{"name": "PROXY", "type": "select", "proxies": members}}, document["proxy-groups"])

	cfg, err := config.Parse([]byte(stdout))
	require.NoError(t, err)
	t.Cleanup(func() {
		for _, proxy := range cfg.Proxies {
			_ = proxy.Close()
		}
	})
	require.Equal(t, 7890, cfg.General.MixedPort)
	require.False(t, cfg.General.AllowLan)
	require.Empty(t, cfg.Controller.ExternalController)
	require.Contains(t, cfg.Proxies, "PROXY")
	require.Equal(t, C.Selector, cfg.Proxies["PROXY"].Type())
	for _, name := range names {
		require.Contains(t, cfg.Proxies, name)
	}
	require.Len(t, cfg.Rules, 1)
	require.Equal(t, C.MATCH, cfg.Rules[0].RuleType())
	require.Equal(t, "PROXY", cfg.Rules[0].Adapter())
}

func TestRunReportsProblems(t *testing.T) {
	const valid = "trojan://password@example.com:443#ok"
	for _, tt := range []struct{ name, input, stderr string }{
		{
			"skipped lines",
			"# comment\nsnell://password@example.com:443\nplain text\n" + valid,
			"skipped line 2 (snell): unsupported link scheme\n" +
				"skipped line 3: missing link scheme\n" +
				"1 converted, 2 skipped\n",
		},
		{
			"rejected node",
			"vless://" + testUUID + "@example.com:443?security=reality&type=tcp&pbk=short#bad\n" + valid,
			"skipped node \"bad\" (vless): invalid REALITY public key\n" +
				"1 converted, 1 skipped\n",
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			code, stdout, stderr := run(tt.input, "-")
			require.Equal(t, 1, code)
			require.Equal(t, tt.stderr, stderr)
			proxies := parseProxies(t, stdout)
			require.Len(t, proxies, 1)
			require.Equal(t, "ok", proxies[0]["name"])
		})
	}

	// The total counts nodes and messages, so it can exceed the number of lines.
	for _, tt := range []struct {
		name, ports string
		code        int
		stderr      string
	}{
		{
			"line with several nodes",
			"port=443&protocol=TCP&port=8443&protocol=TCP",
			0,
			"2 converted, 0 skipped\n",
		},
		{
			"line with some invalid ports",
			"port=first&protocol=TCP&port=443&protocol=TCP&port=second&protocol=TCP&port=8443&protocol=TCP",
			1,
			"skipped line 1 (mierus): invalid server port\n" +
				"2 converted, 1 skipped\n",
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			code, stdout, stderr := run("mierus://user:password@example.com?"+tt.ports+"#node", "-")
			require.Equal(t, tt.code, code)
			require.Equal(t, tt.stderr, stderr)
			proxies := parseProxies(t, stdout)
			require.Len(t, proxies, 2)
			require.Equal(t, "node:443/TCP", proxies[0]["name"])
			require.Equal(t, 443, proxies[0]["port"])
			require.Equal(t, "node:8443/TCP", proxies[1]["name"])
			require.Equal(t, 8443, proxies[1]["port"])
		})
	}

	t.Run("certificate verification", func(t *testing.T) {
		code, _, stderr := run("socks5://example.com:1080#first\n"+valid+"\nhysteria2://password@example.com:443?insecure=1#second", "-")
		require.Zero(t, code)
		require.Equal(t, "warning: node \"first\" (socks5) does not verify the server certificate (skip-cert-verify: true)\n"+
			"warning: node \"second\" (hysteria2) does not verify the server certificate (skip-cert-verify: true)\n"+
			"3 converted, 0 skipped\n", stderr)
	})

	t.Run("nested certificate verification", func(t *testing.T) {
		extra := `{"downloadSettings":{"address":"download.example.com","port":443,"security":"tls",` +
			`"tlsSettings":{"allowInsecure":true},"xhttpSettings":{"path":"/x"}}}`
		code, _, stderr := run("vless://"+testUUID+"@example.com:443?security=tls&type=xhttp&path=%2Fx&extra="+url.QueryEscape(extra)+"#node", "-")
		require.Zero(t, code, stderr)
		require.Contains(t, stderr, "warning: node \"node\" (vless)")
	})
}

func TestRunHidesCredentials(t *testing.T) {
	const invalidOptions = "invalid options"
	for _, tt := range []struct{ name, link, reason string }{
		{"malformed link", "trojan://" + testPassword + "%zz@example.com:443", "malformed link"},
		{"unsupported scheme", "snell://" + testPassword + "@example.com:443", "unsupported link scheme"},
		{"no link", "password: " + testPassword, "missing link scheme"},
		{"repeated value", "vless://" + testUUID + "@example.com:443?encryption=" + testPassword + "#node", invalidOptions},
		{
			"repeated part of a value",
			"vless://" + testUUID + "@example.com:443?encryption=mlkem768x25519plus.native.0rtt." + testRealityPublicKey + "." + testPassword + "#node",
			invalidOptions,
		},
		{"truncated value", "vless://" + testUUID + "@example.com:443?flow=" + testUUID + "#node", invalidOptions},
		{"password as cipher", "ss://" + encode(testPassword+":aes-256-gcm") + "@example.com:443#node", "invalid credentials"},
		{"credentials in the host", "vless://" + encode("auto:"+testUUID+"@example.com:443") + "?tls=1", "invalid or unsupported link parameters"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			code, stdout, stderr := run(tt.link, "-")
			require.Equal(t, 1, code)
			require.Empty(t, stdout)
			require.Contains(t, stderr, tt.reason)
			require.True(t, strings.HasSuffix(stderr, "0 converted, 1 skipped\n"), stderr)
			requireNoCredentials(t, stderr)
		})
	}

	t.Run("converted node", func(t *testing.T) {
		code, stdout, stderr := run("socks5://user:"+testPassword+"@example.com:1080#node", "-")
		require.Zero(t, code)
		require.Contains(t, stdout, testPassword)
		require.Contains(t, stderr, "warning")
		requireNoCredentials(t, stderr)
	})

	link := "vless://" + testUUID + "@example.com:443?encryption=" + testPassword
	for _, tt := range []struct {
		name string
		args []string
		code int
	}{
		{"link as file name", []string{link}, 1},
		{"link as file name with option", []string{"-profile", link}, 1},
		{"password as file name", []string{testPassword}, 1},
		{"two links", []string{link, link}, 2},
		{"link as option", []string{"-" + link}, 2},
		{"link as option value", []string{"-profile=" + link, "-"}, 2},
	} {
		t.Run(tt.name, func(t *testing.T) {
			code, stdout, stderr := run("", tt.args...)
			require.Equal(t, tt.code, code)
			require.Empty(t, stdout)
			require.NotEmpty(t, stderr)
			requireNoCredentials(t, stderr)
		})
	}
}

func requireNoCredentials(t *testing.T, message string) {
	t.Helper()
	message = strings.ToLower(message)
	require.NotContains(t, message, "://")
	require.NotContains(t, message, testPassword)
	require.NotContains(t, message, strings.ToLower(encode(testPassword)))
	for _, part := range strings.Split(testUUID, "-") {
		require.NotContains(t, message, part)
	}
}

func TestRunUsage(t *testing.T) {
	for _, tt := range []struct {
		name string
		args []string
		code int
	}{
		{"no source", nil, 2},
		{"option without source", []string{"-profile"}, 2},
		{"two sources", []string{"first.txt", "second.txt"}, 2},
		{"option after source", []string{"-", "-profile"}, 2},
		{"unknown option", []string{"-unknown", "-"}, 2},
		{"invalid option value", []string{"-profile=maybe", "-"}, 2},
		{"short help", []string{"-h"}, 0},
		{"long help", []string{"--help"}, 0},
	} {
		t.Run(tt.name, func(t *testing.T) {
			code, stdout, stderr := run("trojan://password@example.com:443#node", tt.args...)
			require.Equal(t, tt.code, code)
			require.Empty(t, stdout)
			require.Contains(t, stderr, "Usage: aster-core convert-links [-profile] <file or ->")
		})
	}
}

func TestRunEmptyInput(t *testing.T) {
	for name, input := range map[string]string{
		"empty":       "",
		"blank lines": "\n \r\n\n",
		"comments":    "# nothing here\n",
	} {
		for _, args := range [][]string{{"-"}, {"-profile", "-"}} {
			t.Run(name+" "+strings.Join(args, " "), func(t *testing.T) {
				code, stdout, stderr := run(input, args...)
				require.Equal(t, 1, code)
				require.Empty(t, stdout)
				require.Equal(t, "convert-links: no share links found\n0 converted, 0 skipped\n", stderr)
			})
		}
	}
}

type failingWriter struct{ err error }

func (w failingWriter) Write([]byte) (int, error) { return 0, w.err }

func TestRunReportsIOErrors(t *testing.T) {
	broken := errors.New("broken stream")

	t.Run("missing file", func(t *testing.T) {
		source := filepath.Join(t.TempDir(), "missing.txt")
		code, stdout, stderr := run("", source)
		require.Equal(t, 1, code)
		require.Empty(t, stdout)
		require.Contains(t, stderr, "convert-links: read source: ")
		require.NotContains(t, stderr, "missing.txt")
	})

	t.Run("stdin", func(t *testing.T) {
		var stdout, stderr bytes.Buffer
		require.Equal(t, 1, linkconvert.Run([]string{"-"}, iotest.ErrReader(broken), &stdout, &stderr))
		require.Empty(t, stdout.String())
		require.Equal(t, "convert-links: read source: broken stream\n", stderr.String())
	})

	t.Run("stdout", func(t *testing.T) {
		var stderr bytes.Buffer
		stdin := strings.NewReader("trojan://password@example.com:443#node")
		require.Equal(t, 1, linkconvert.Run([]string{"-"}, stdin, failingWriter{broken}, &stderr))
		require.Equal(t, "convert-links: write output: broken stream\n", stderr.String())
	})
}

func TestRunRestoresLogLevel(t *testing.T) {
	previous := log.Level()
	t.Cleanup(func() { log.SetLevel(previous) })
	log.SetLevel(log.WARNING)
	require.Zero(t, linkconvert.Run([]string{"-"}, strings.NewReader("trojan://password@example.com:443#node"), io.Discard, io.Discard))
	require.Equal(t, log.WARNING, log.Level())
}
