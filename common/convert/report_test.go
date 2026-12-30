package convert_test

import (
	"encoding/base64"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/Miku0139oao/aster-core/common/convert"
	"github.com/Miku0139oao/aster-core/log"

	"github.com/stretchr/testify/require"
)

// captureWarnings returns the warnings logged while run is executing.
func captureWarnings(t *testing.T, run func()) []string {
	t.Helper()
	sub := log.SubscribeLevel(log.WARNING)
	require.NotNil(t, sub)
	defer log.UnSubscribe(sub)

	run()

	// Events arrive in order, so everything run logged precedes this one.
	const end = "end of captured warnings"
	log.Errorln(end)

	var warnings []string
	timeout := time.After(5 * time.Second)
	for {
		select {
		case event := <-sub:
			if event.Payload == end {
				return warnings
			}
			warnings = append(warnings, event.Payload)
		case <-timeout:
			t.Fatal("timed out waiting for log events")
		}
	}
}

func TestReportListsSkippedLines(t *testing.T) {
	encode := func(s string) string { return base64.StdEncoding.EncodeToString([]byte(s)) }
	longestScheme := strings.Repeat("a", 32)

	var (
		lines []string
		want  []convert.Skipped
	)
	// An empty reason marks a line that must not be reported.
	for _, tt := range []struct{ line, scheme, reason string }{
		{"", "", ""},
		{"# comment with vless://link", "", ""},
		{" \t \r", "", ""},
		{"trojan://password@example.com:443#ok", "", ""},
		{"plain text", "", "missing link scheme"},
		{"some text://example.com", "", "invalid link scheme"},
		{"1abc://example.com", "", "invalid link scheme"},
		{"://example.com", "", "invalid link scheme"},
		{longestScheme + "a://example.com", "", "invalid link scheme"},
		{longestScheme + "://example.com", longestScheme, "unsupported link scheme"},
		{"SNELL://password@example.com:443", "snell", "unsupported link scheme"},
		{"hysteria://example.com:port", "hysteria", "malformed link"},
		{"hy2://password@example.com:port", "hy2", "malformed link"},
		{"tuic://token@example.com:port", "tuic", "malformed link"},
		{"trojan://pass%zz@example.com:443", "trojan", "malformed link"},
		{"vless://id@example.com:port", "vless", "malformed link"},
		{"vless://id@:443", "vless", "missing server host"},
		{"vless://id@example.com", "vless", "missing server port"},
		{"vless://id@example.com:443?type=ws&ed=many", "vless", "invalid WebSocket early data size"},
		{"vless://" + encode("auto:id@example.com:443") + "?tls=1", "vless", "invalid or unsupported link parameters"},
		{"vless://" + encode("id%zz@example.com:443"), "vless", "invalid credentials"},
		{"vless://" + encode("id@example.com"), "vless", "missing server port"},
		{"vmess://id@example.com:port", "vmess", "malformed link"},
		{"vmess://id@example.com", "vmess", "missing server port"},
		{"vmess://" + encode("not json"), "vmess", "invalid JSON content"},
		{"vmess://" + encode(`{"add":"example.com"}`), "vmess", "missing node name"},
		{"ss://password@example.com:port", "ss", "malformed link"},
		{"ss://example.com", "ss", "invalid base64 content"},
		{"ss://" + base64.RawURLEncoding.EncodeToString([]byte("password")) + "@example.com:443", "ss", "invalid credentials"},
		{"ssr://!!!", "ssr", "invalid base64 content"},
		{"ssr://" + encode("example.com:443"), "ssr", "malformed link"},
		{"ssr://" + encode("example.com:443/?remarks=node"), "ssr", "malformed link"},
		{"socks5://example.com:port", "socks5", "malformed link"},
		{"http://:8080", "http", "missing server host"},
		{"socks5://example.com", "socks5", "missing server port"},
		{"anytls://password@example.com:port", "anytls", "malformed link"},
		{"anytls://password@:443", "anytls", "missing server host"},
		{"anytls://password@example.com", "anytls", "missing server port"},
		{"anytls://password@example.com:443?security=reality", "anytls", "missing REALITY public key"},
		{"mierus://user:pass%zz@example.com", "mierus", "malformed link"},
		{"mierus://user:password@?port=443&protocol=TCP", "mierus", "missing server host"},
		{"mierus://user:password@example.com?port=443", "mierus", "port and protocol lists do not match"},
		// One report per line, and the valid ports of the line are kept.
		{"mierus://user:password@example.com?port=a&port=b&port=443&protocol=TCP&protocol=TCP&protocol=TCP#ok", "mierus", "invalid server port"},
	} {
		lines = append(lines, tt.line)
		if tt.reason != "" {
			want = append(want, convert.Skipped{Line: len(lines), Scheme: tt.scheme, Reason: tt.reason})
		}
	}

	text := strings.Join(lines, "\n")
	for name, input := range map[string]string{"plain": text, "base64": encode(text)} {
		t.Run(name, func(t *testing.T) {
			warnings := captureWarnings(t, func() {
				proxies, skipped, err := convert.ConvertsV2RayWithReport([]byte(input))
				require.NoError(t, err)
				require.Equal(t, want, skipped)
				require.Len(t, proxies, 2)
				require.Equal(t, "ok", proxies[0]["name"])
				require.Equal(t, "ok:443/TCP", proxies[1]["name"])
			})
			require.Empty(t, warnings, "the report is left to the caller")
		})
	}
}

func TestReportIsReturnedWithError(t *testing.T) {
	proxies, skipped, err := convert.ConvertsV2RayWithReport([]byte("\r\nsnell://password@example.com:443\r\n"))
	require.EqualError(t, err, "convert v2ray subscribe error: format invalid")
	require.Nil(t, proxies)
	require.Equal(t, []convert.Skipped{{Line: 2, Scheme: "snell", Reason: "unsupported link scheme"}}, skipped)

	proxies, err = convert.ConvertsV2Ray([]byte("snell://password@example.com:443"))
	require.EqualError(t, err, "convert v2ray subscribe error: format invalid")
	require.Nil(t, proxies)
}

// Names are part of the user's configuration. A rejected vless, vmess or ss link
// does not take a name, so the remaining nodes keep theirs.
func TestSkippedLinksKeepNodeNames(t *testing.T) {
	for _, tt := range []struct{ name, skipped, want string }{
		{"unsupported scheme", "snell://password@example.com:443#Node", "Node"},
		{"malformed link", "vless://id@example.com:port#Node", "Node"},
		{"missing port", "vless://id@example.com#Node", "Node"},
		{
			"method in encoded VLESS link",
			"vless://" + base64.StdEncoding.EncodeToString([]byte("auto:id@example.com:443")) + "?tls=1#Node",
			"Node",
		},
		{"missing REALITY public key", "anytls://password@example.com:443?security=reality#Node", "Node-01"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			proxies, err := convert.ConvertsV2Ray([]byte(tt.skipped + "\ntrojan://password@example.com:443#Node"))
			require.NoError(t, err)
			require.Len(t, proxies, 1)
			require.Equal(t, tt.want, proxies[0]["name"])
		})
	}
}

func TestLogsNeverContainLinks(t *testing.T) {
	const (
		id       = "b831381d-6324-4d53-ad4f-8cda48b30811"
		password = "hunter2secret"
		host     = "server.example.com"
	)
	links := []string{
		"vless://" + id + "@" + host + "?security=reality#Node",
		"vless://" + id + "@" + host + ":" + password,
		"vless://" + id + "@" + host + ":443?type=ws&ed=" + password,
		"vless://" + base64.StdEncoding.EncodeToString([]byte("auto:"+id+"@"+host+":443")) + "?tls=1",
		"vmess://" + id + "@" + host + "?security=tls#Node",
		"vmess://" + base64.StdEncoding.EncodeToString([]byte(`{"add":"`+host+`","id":"`+id+`"}`)),
		"trojan://" + password + "%zz@" + host + ":443",
		"ss://" + password + "." + host,
		"socks5://user:" + password + "@" + host,
		"anytls://" + password + "@" + host + ":443?security=reality",
		"mierus://user:" + password + "@" + host + "?port=" + password + "&protocol=TCP",
		"snell://" + password + "@" + host + ":443",
		// Neither text without a scheme nor text before "://" may leak.
		"password: " + password,
		id + "://" + host,
		password + "_x://" + host,
	}
	for _, link := range links {
		warnings := captureWarnings(t, func() {
			proxies, err := convert.ConvertsV2Ray([]byte(link + "\ntrojan://password@example.org:443#ok"))
			require.NoError(t, err)
			require.Len(t, proxies, 1)
			require.Equal(t, "ok", proxies[0]["name"])
		})
		require.Len(t, warnings, 2, "one detail line and the total")
		for _, warning := range warnings {
			require.NotContains(t, warning, id)
			require.NotContains(t, warning, password)
			require.NotContains(t, warning, host)
		}
		require.Contains(t, warnings[0], "line 1")
	}
}

func TestDescribeError(t *testing.T) {
	const hidden = "invalid options"
	proxy := map[string]any{
		"name":     "Tokyo",
		"type":     "vless",
		"server":   "server.example.com",
		"port":     "8443",
		"sni":      "",
		"udp":      true,
		"password": "Hunter2-Secret",
		"uuid":     `quo"ted`,
		"alpn":     []string{"h3", "first-protocol"},
		"keys":     []any{"listed-key"},
		"ws-opts": map[string]any{
			"path":    "/nested-path",
			"headers": map[string]any{"Host": []string{"front.invalid"}},
		},
	}
	for _, tt := range []struct{ name, message, want string }{
		{"string", "bad value: Hunter2-Secret", hidden},
		{"different case", "bad value: HUNTER2-SECRET", hidden},
		{"part of a string", "bad value: hunter2", hidden},
		{"quoted string", `bad value: "quo\"ted"`, hidden},
		{"string list", "bad value: first-protocol", hidden},
		{"list", "bad value: listed-key", hidden},
		{"nested map", "bad value: /nested-path", hidden},
		{"string list in nested map", "bad value: front.invalid", hidden},
		{"no value", "Missing Field", "Missing Field"},
		{"name, type and server", "vless Tokyo at server.example.com failed", "vless Tokyo at server.example.com failed"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			require.Equal(t, tt.want, convert.DescribeError(errors.New(tt.message), proxy))
		})
	}

	t.Run("credentials in server", func(t *testing.T) {
		proxy := map[string]any{"name": "node", "type": "ss", "server": "secret@example.com"}
		require.Equal(t, hidden, convert.DescribeError(errors.New("lookup secret@example.com"), proxy))
	})
}

func TestSkippedLogIsLimited(t *testing.T) {
	require.Empty(t, captureWarnings(t, func() {
		_, err := convert.ConvertsV2Ray([]byte("# comment\n\ntrojan://password@example.com:443"))
		require.NoError(t, err)
	}))

	const count = 25
	warnings := captureWarnings(t, func() {
		_, err := convert.ConvertsV2Ray([]byte(strings.Repeat("snell://password@example.com:443\n", count)))
		require.Error(t, err)
	})
	require.Len(t, warnings, 11)
	for i, warning := range warnings[:10] {
		require.Equal(t, fmt.Sprintf("[Convert] skipped line %d (snell): unsupported link scheme", i+1), warning)
	}
	require.Equal(t, fmt.Sprintf("[Convert] %d lines skipped in total", count), warnings[10])
}
