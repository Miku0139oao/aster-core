package config

import (
	"context"
	"encoding/pem"
	"fmt"
	"io"
	stdlog "log"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/Miku0139oao/aster-core/component/ca"
	"github.com/Miku0139oao/aster-core/component/trie"
	C "github.com/Miku0139oao/aster-core/constant"
	RW "github.com/Miku0139oao/aster-core/rules/wrapper"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// checkTestConfig parses document with a collector that keeps going.
func checkTestConfig(t *testing.T, document string) (*Config, []Issue) {
	t.Helper()
	rawCfg, node, err := unmarshalRawConfig([]byte(document))
	require.NoError(t, err)
	issues := &issueCollector{keepGoing: true}
	cfg, err := parseRawConfig(rawCfg, issues)
	require.NoError(t, err)
	require.NotNil(t, cfg)
	issues.resolve(node)
	return cfg, issues.issues
}

func TestUnmarshalRawConfigNode(t *testing.T) {
	t.Run("valid", func(t *testing.T) {
		rawCfg, node, err := unmarshalRawConfig([]byte("mixed-port: 7890\n"))
		require.NoError(t, err)
		assert.Equal(t, 7890, rawCfg.MixedPort)
		assert.Equal(t, "*", rawCfg.BindAddress, "missing fields should keep their default")
		require.NotNil(t, nodeAt(node, "mixed-port"))
		assert.Equal(t, "7890", nodeAt(node, "mixed-port").Value)
	})

	t.Run("empty", func(t *testing.T) {
		rawCfg, _, err := unmarshalRawConfig(nil)
		require.NoError(t, err)
		assert.Equal(t, "*", rawCfg.BindAddress)
		assert.NotEmpty(t, rawCfg.DNS.DefaultNameserver)
	})

	t.Run("wrong type", func(t *testing.T) {
		document := []byte("mode: rule\nmixed-port: text\n")
		rawCfg, node, err := unmarshalRawConfig(document)
		require.Error(t, err)
		assert.Nil(t, rawCfg)
		line, _ := locate(node, "mixed-port")
		assert.Equal(t, 2, line, "the document is needed to point at the mistake")

		_, publicErr := UnmarshalRawConfig(document)
		assert.EqualError(t, publicErr, err.Error())
	})

	t.Run("not YAML", func(t *testing.T) {
		rawCfg, node, err := unmarshalRawConfig([]byte("mode: [rule\n"))
		require.Error(t, err)
		assert.Nil(t, rawCfg)
		assert.Nil(t, node)
	})
}

func TestParseReturnsFirstError(t *testing.T) {
	for _, test := range []struct {
		name     string
		document string
		want     string
	}{
		{
			name: "proxy",
			document: `
proxies:
  - {name: HK-01, type: socks5, server: 127.0.0.1, port: 1080}
  - {name: HK-02, type: nope}
  - {name: HK-03, type: nope}
`,
			want: "proxy 1 [HK-02]: ",
		},
		{
			name:     "proxy without a name",
			document: "proxies: [{type: nope}]\n",
			want:     "proxy 0: ",
		},
		{
			name: "duplicate proxy",
			document: `
proxies:
  - {name: HK-01, type: socks5, server: 127.0.0.1, port: 1080}
  - {name: HK-01, type: socks5, server: 127.0.0.1, port: 1081}
`,
			want: "proxy 1 [HK-01]: duplicate name",
		},
		{
			name:     "missing group name",
			document: "proxy-groups: [{type: select, proxies: [DIRECT]}]\n",
			want:     "proxy group 0: missing name",
		},
		{
			name: "duplicate group",
			document: `
proxy-groups:
  - {name: Auto, type: select, proxies: [DIRECT]}
  - {name: Auto, type: select, proxies: [DIRECT]}
`,
			want: "proxy group 1 [Auto]: duplicate name",
		},
		{
			name:     "group loop",
			document: "proxy-groups: [{name: b, type: select, proxies: [a]}, {name: a, type: select, proxies: [b]}]\n",
			want:     "loop is detected in ProxyGroup, please check following ProxyGroups: [a b]",
		},
		{
			name:     "proxy provider",
			document: "proxy-providers: {b: {type: nope}, a: {type: nope}}\n",
			want:     "parse proxy provider a error: ",
		},
		{
			name:     "listener",
			document: "listeners: [{name: in, type: nope}]\n",
			want:     "listener 0 [in]: ",
		},
		{
			name:     "rule provider",
			document: "rule-providers: {b: {type: nope}, a: {type: nope}}\n",
			want:     "rule provider a: ",
		},
		{
			name:     "rule",
			document: "rules: [\"MATCH,DIRECT\", \"DOMAIN,example.com,HK\", \"DOMAIN,example.com,US\"]\n",
			want:     "rules[1] [DOMAIN,example.com,HK] error: proxy [HK] not found",
		},
		{
			name:     "sub-rule",
			document: "sub-rules: {lan: [\"MATCH,DIRECT\", \"MATCH\"]}\n",
			want:     "sub-rules.lan[1] [MATCH] error: format invalid",
		},
		{
			name:     "tunnel",
			document: "tunnels: [{network: [tcp], address: \"127.0.0.1:0\", target: \"127.0.0.1:1\", proxy: HK}]\n",
			want:     "tunnel proxy HK not found",
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			cfg, err := Parse([]byte(test.document))
			require.Error(t, err)
			assert.Nil(t, cfg)
			assert.True(t, strings.HasPrefix(err.Error(), test.want), "%q does not start with %q", err.Error(), test.want)

			// Parsing the maps in a fixed order makes the error repeatable.
			for range 10 {
				_, again := Parse([]byte(test.document))
				assert.EqualError(t, again, err.Error())
			}
		})
	}
}

func TestProxyGroupErrorsUseConfigOrder(t *testing.T) {
	// The groups are created in the order second, third, first.
	const document = `
proxy-groups:
  - {name: first, type: %s, proxies: [second]}
  - {name: second, type: %s, proxies: [DIRECT]}
  - {name: third, type: %s, proxies: [DIRECT]}
`
	for index, name := range []string{"first", "second", "third"} {
		types := []any{"select", "select", "select"}
		types[index] = "nope"
		_, err := Parse(fmt.Appendf(nil, document, types...))
		assert.ErrorContains(t, err, fmt.Sprintf("proxy group %d [%s]: ", index, name))
	}
}

func TestParseReportsUnknownFields(t *testing.T) {
	const document = `mixed-prot: 7890
proxies:
  - name: HK-01
    type: socks5
    server: 127.0.0.1
    port: 1080
    udpp: true
proxy-groups:
  - name: Auto
    type: select
    proxies: [HK-01]
    intervall: 300
proxy-providers:
  airport:
    type: inline
    payload:
      - {name: HK-02, type: socks5, server: 127.0.0.1, port: 1080}
    overide: {udp: true}
listeners:
  - name: in
    type: mixed
    port: 17890
    lisen: 127.0.0.1
rule-providers:
  ads:
    type: inline
    behavior: domain
    payload: [example.com]
    formt: yaml
`
	expected := []string{
		unknownFieldIssue("mixed-prot", 1, 1, "mixed-prot", "mixed-port").Format("config.yaml"),
		`config.yaml:7:5: proxies[0].udpp: "HK-01": unknown field "udpp" is ignored (did you mean "udp"?)`,
		`config.yaml:12:5: proxy-groups[0].intervall: "Auto": unknown field "intervall" is ignored (did you mean "interval"?)`,
		unknownFieldIssue("proxy-providers.airport.overide", 18, 5, "overide", "override").Format("config.yaml"),
		`config.yaml:23:5: listeners[0].lisen: "in": unknown field "lisen" is ignored (did you mean "listen"?)`,
		unknownFieldIssue("rule-providers.ads.formt", 29, 5, "formt", "format").Format("config.yaml"),
	}

	t.Run("accepted configuration", func(t *testing.T) {
		messages := loggedWarnings(t, "config.yaml", func() {
			_, err := Parse([]byte(document))
			assert.NoError(t, err)
		})
		assert.Equal(t, expected, messages)
	})

	t.Run("rejected configuration", func(t *testing.T) {
		messages := loggedWarnings(t, "config.yaml", func() {
			_, err := Parse([]byte(document + "rules: [\"MATCH,missing\"]\n"))
			assert.Error(t, err)
		})
		assert.Equal(t, expected, messages)
	})
}

func TestParseRawConfigLogsWarnings(t *testing.T) {
	rawCfg, err := UnmarshalRawConfig([]byte("hosts: {\"*invalid.example.com\": 192.0.2.1}\n"))
	require.NoError(t, err)
	messages := loggedWarnings(t, "config.yaml", func() {
		_, err = ParseRawConfig(rawCfg)
	})
	require.NoError(t, err)
	require.Len(t, messages, 1)
	assert.Contains(t, messages[0], `config.yaml: hosts["*invalid.example.com"]: `)
}

func TestInvalidHostIsSkippedWithWarning(t *testing.T) {
	var (
		cfg *Config
		err error
	)
	messages := loggedWarnings(t, "config.yaml", func() {
		cfg, err = Parse([]byte(`hosts:
  "*invalid.example.com": 192.0.2.1
  router.example.com: 192.0.2.2
  "*.lan.example.com": [192.0.2.3, 192.0.2.4]
`))
	})
	require.NoError(t, err)

	require.Len(t, messages, 1)
	assert.Contains(t, messages[0], `config.yaml:2:3: hosts["*invalid.example.com"]: invalid domain "*invalid.example.com": `)
	assert.Contains(t, messages[0], "the entry is ignored")

	router := cfg.Hosts.Search("router.example.com")
	require.NotNil(t, router)
	assert.Equal(t, []netip.Addr{netip.MustParseAddr("192.0.2.2")}, router.Data().IPs)
	lan := cfg.Hosts.Search("nas.lan.example.com")
	require.NotNil(t, lan)
	assert.Len(t, lan.Data().IPs, 2)
	assert.Nil(t, cfg.Hosts.Search("xinvalid.example.com"))
}

func TestHostAliases(t *testing.T) {
	t.Run("cycle", func(t *testing.T) {
		_, err := Parse([]byte(`hosts:
  a.example.com: b.example.com
  b.example.com: c.example.com
  c.example.com: a.example.com
`))
		assert.EqualError(t, err, `hosts["c.example.com"]: there is a cycle in domain name mapping`)
	})

	t.Run("alias of itself", func(t *testing.T) {
		cfg, err := Parse([]byte(`hosts:
  a.example.com: a.example.com
  b.example.com: a.example.com
`))
		require.NoError(t, err)
		alias := cfg.Hosts.Search("b.example.com")
		require.NotNil(t, alias)
		assert.Equal(t, "a.example.com", alias.Data().Domain)
	})

	t.Run("invalid value", func(t *testing.T) {
		_, err := Parse([]byte("hosts: {a.example.com: [192.0.2.1, nope]}\n"))
		assert.ErrorContains(t, err, `hosts["a.example.com"]: `)
	})
}

func TestInvalidDomainErrorNamesField(t *testing.T) {
	for _, test := range []struct {
		field    string
		document string
	}{
		{"sniffer.skip-domain[1]", `sniffer: {skip-domain: [example.com, "*foo.com"]}`},
		{"sniffer.force-domain[0]", `sniffer: {force-domain: ["*foo.com"]}`},
		{"dns.fake-ip-filter[1]", `dns: {enhanced-mode: fake-ip, fake-ip-filter: [example.com, "*foo.com"]}`},
		{"dns.fallback-filter.domain[1]", `dns: {fallback: [1.1.1.1], fallback-filter: {geoip: false, domain: [example.com, "*foo.com"]}}`},
		{`dns.nameserver-policy["*foo.com"]`, `dns: {nameserver-policy: {example.com: 1.1.1.1, "*foo.com": 1.1.1.1}}`},
		{`dns.nameserver-policy["example.com,*foo.com"]`, `dns: {nameserver-policy: {"example.com,*foo.com": 1.1.1.1}}`},
		{`dns.proxy-server-nameserver-policy["*foo.com"]`, `dns: {proxy-server-nameserver: [1.1.1.1], proxy-server-nameserver-policy: {"*foo.com": 1.1.1.1}}`},
	} {
		t.Run(test.field, func(t *testing.T) {
			_, err := Parse([]byte(test.document))
			require.ErrorIs(t, err, trie.ErrInvalidDomain)
			assert.ErrorContains(t, err, test.field+`: invalid domain "*foo.com": `)

			_, issues := checkTestConfig(t, test.document)
			require.Len(t, issues, 1)
			assert.Equal(t, SeverityError, issues[0].Severity)
			assert.Equal(t, test.field, issues[0].Path)
			assert.Equal(t, 1, issues[0].Line)
		})
	}
}

func TestErrorsNameField(t *testing.T) {
	for _, test := range []struct {
		name     string
		document string
		want     string
	}{
		{"nameserver scheme", `dns: {nameserver: [1.1.1.1, "foo://1.1.1.1"]}`, "dns.nameserver[1]: unsupported scheme: foo"},
		{"nameserver port", `dns: {direct-nameserver: ["1.1.1.1:port"]}`, "dns.direct-nameserver[0]: "},
		{"policy nameserver", `dns: {nameserver-policy: {example.com: [1.1.1.1, "rcode://nope"]}}`, `dns.nameserver-policy["example.com"][1]: unsupported RCode type: nope`},
		{"default nameserver", `dns: {default-nameserver: [1.1.1.1, "tls://1.0.0.1", dns.example.com]}`, "dns.default-nameserver[2]: default nameserver should be pure IP"},
		{"fake IP range", `dns: {fake-ip-range: "fdfe::/64"}`, "dns.fake-ip-range: must be a IPv4 prefix"},
		{"fallback filter", `dns: {fallback: [1.1.1.1], fallback-filter: {geoip: false, ipcidr: [192.0.2.0/24, nope]}}`, "dns.fallback-filter.ipcidr[1]: "},
		{"address", `sniffer: {skip-src-address: [192.0.2.0/24, nope]}`, "sniffer.skip-src-address[1]: "},
		{"sniffer", `sniffer: {sniff: {TLS: {}, HTPP: {}}}`, "sniffer.sniff.HTPP: sniffer [HTPP] not found"},
		{"sniffer port", `sniffer: {sniff: {TLS: {ports: [port]}}}`, "sniffer.sniff.TLS.ports: "},
		{"missing rule set", `sniffer: {force-domain: ["rule-set:ads"]}`, "sniffer.force-domain[0]: rule set [ads] not found"},
		{
			"rule set behavior",
			`{rule-providers: {lan: {type: inline, behavior: ipcidr, payload: [192.0.2.0/24]}}, sniffer: {skip-domain: ["rule-set:lan"]}}`,
			"sniffer.skip-domain[0]: rule provider type error, expect domain, actual ",
		},
		{
			"fake IP rule",
			`dns: {enhanced-mode: fake-ip, fake-ip-filter-mode: rule, fake-ip-filter: ["MATCH,fake-ip", "DOMAIN,example.com,DIRECT"]}`,
			"dns.fake-ip-filter[1] [DOMAIN,example.com,DIRECT] error: invalid action 'direct'",
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			_, err := Parse([]byte(test.document))
			assert.ErrorContains(t, err, test.want)
		})
	}
}

func TestNameServerErrorsHideCredentials(t *testing.T) {
	_, err := Parse([]byte(`dns: {nameserver: ["https://user:hunter2@dns.example.com:port/private-token"]}`))
	require.ErrorContains(t, err, "dns.nameserver[0]: ")
	assert.NotContains(t, err.Error(), "hunter2")
	assert.NotContains(t, err.Error(), "private-token")
}

func TestFallbackServerWarnings(t *testing.T) {
	parse := func(t *testing.T, fallback ...string) []Issue {
		t.Helper()
		rawCfg := DefaultRawConfig()
		rawCfg.DNS.EnhancedMode = C.DNSFakeIP
		rawCfg.DNS.Fallback = fallback
		rawCfg.DNS.FallbackFilter.GeoIP = false
		issues := &issueCollector{}
		dnsCfg, err := parseDNS(rawCfg, nil, newParseContext(&General{}), issues)
		require.NoError(t, err)
		require.Len(t, dnsCfg.FakeIPSkipper.Host, 1)
		return issues.issues
	}

	// These servers have no address or a valid one.
	assert.Empty(t, parse(t, "system"))
	assert.Empty(t, parse(t, "dhcp://system"))
	assert.Empty(t, parse(t, "1.1.1.1", "tls://dns.example.com", "https://dns.example.com/dns-query"))

	issues := parse(t, "https://user:hunter2@*dns.example.com/private-token")
	require.Len(t, issues, 1)
	assert.Equal(t, SeverityWarning, issues[0].Severity)
	assert.Equal(t, "dns.fallback", issues[0].Path)
	assert.Contains(t, issues[0].Message, "invalid domain")
	assert.Contains(t, issues[0].Message, "*dns.example.com")
	assert.NotContains(t, issues[0].Message, "hunter2")
	assert.NotContains(t, issues[0].Message, "private-token")
}

func TestNameServerPolicyKeys(t *testing.T) {
	for key, want := range map[string][]string{
		"example.com":               {"example.com"},
		"example.com,+.example.org": {"example.com", "+.example.org"},
		"geosite:cn":                {"geosite:cn"},
		"GeoSite:CN,Private":        {"geosite:CN", "geosite:Private"},
		"Rule-Set:Ads":              {"rule-set:Ads"},
		"rule-set:ads,cn":           {"rule-set:ads", "rule-set:cn"},
		"example.com,rule-set:ads":  {"example.com", "rule-set:ads"},
	} {
		assert.Equal(t, want, splitPolicyKey(key), key)
	}

	cfg, err := Parse([]byte(`
rule-providers:
  ads: {type: inline, behavior: domain, payload: [ads.example.com]}
  cn: {type: inline, behavior: domain, payload: [cn.example.com]}
dns:
  nameserver-policy:
    "example.com,example.org": 1.1.1.1
    "rule-set:ads,cn": [1.0.0.1, 1.0.0.2]
`))
	require.NoError(t, err)
	policy := cfg.DNS.NameServerPolicy
	require.Len(t, policy, 4)
	assert.Equal(t, "example.com", policy[0].Domain)
	assert.Equal(t, "example.org", policy[1].Domain)
	assert.Len(t, policy[1].NameServers, 1)
	assert.True(t, policy[2].Matcher.MatchDomain("ads.example.com"))
	assert.False(t, policy[2].Matcher.MatchDomain("cn.example.com"))
	assert.True(t, policy[3].Matcher.MatchDomain("cn.example.com"))
	assert.Len(t, policy[3].NameServers, 2)
}

func TestCustomCertificateAlias(t *testing.T) {
	for _, test := range []struct {
		name     string
		document string
		want     []string
	}{
		{"none", "tls: {}", nil},
		{"original spelling", "tls: {custom-certifactes: [old]}", []string{"old"}},
		{"alias", "tls: {custom-certificates: [new]}", []string{"new"}},
		{"both", "tls: {custom-certificates: [new], custom-certifactes: [old]}", []string{"old"}},
		{"original spelling is empty", "tls: {custom-certificates: [new], custom-certifactes: []}", []string{}},
	} {
		t.Run(test.name, func(t *testing.T) {
			var cfg *Config
			messages := loggedWarnings(t, "config.yaml", func() {
				var err error
				cfg, err = Parse([]byte(test.document))
				// Whether a certificate is usable only matters once it is applied.
				require.NoError(t, err)
			})
			assert.Equal(t, test.want, cfg.TLS.CustomTrustCert)
			assert.Empty(t, messages)
		})
	}
}

func TestCustomCertificateAppliesOnFirstParse(t *testing.T) {
	// The proxy accepts every CONNECT request with an empty 200 response.
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	server.Config.ErrorLog = stdlog.New(io.Discard, "", 0)
	server.StartTLS()
	t.Cleanup(server.Close)
	certificate := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw})

	document := fmt.Sprintf("proxies: [{name: local, type: http, server: 127.0.0.1, port: %d, tls: true}]\n",
		server.Listener.Addr().(*net.TCPAddr).Port)
	dial := func(t *testing.T, document string) error {
		t.Helper()
		pool := ca.GetCertPool()
		cfg, err := Parse([]byte(document))
		require.NoError(t, err)
		assert.True(t, pool == ca.GetCertPool(), "parsing should not change the certificates in use")

		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		conn, err := cfg.Proxies["local"].DialContext(ctx, &C.Metadata{NetWork: C.TCP, Host: "example.com", DstPort: 443})
		if err != nil {
			return err
		}
		return conn.Close()
	}

	require.ErrorContains(t, dial(t, document), "certificate")
	require.NoError(t, dial(t, document+fmt.Sprintf("tls: {custom-certifactes: [%q]}\n", certificate)))
	require.ErrorContains(t, dial(t, document), "certificate", "the certificate should not outlive its configuration")
}

func TestParsePreparesRules(t *testing.T) {
	const document = `rules: ["DOMAIN,example.com,REJECT", "MATCH,DIRECT"]`
	first, err := Parse([]byte(document))
	require.NoError(t, err)
	second, err := Parse([]byte(document))
	require.NoError(t, err)

	assert.Greater(t, second.GeoMatcherGeneration, first.GeoMatcherGeneration)
	require.Len(t, first.Rules, 2)
	assert.NotNil(t, RW.StatsOf(first.Rules))
	assert.False(t, RW.StatsOf(first.Rules) == RW.StatsOf(second.Rules))
}

func TestParseNestedSubRules(t *testing.T) {
	cfg, err := Parse([]byte(`
rule-providers:
  ads: {type: inline, behavior: domain, payload: [ads.example.com]}
sub-rules:
  outer:
    - SUB-RULE,(NETWORK,tcp),inner
    - RULE-SET,ads,PASS
    - MATCH,DIRECT
  inner:
    - RULE-SET,ads,REJECT
    - SUB-RULE,(DOMAIN-SUFFIX,example.org),last
    - MATCH,DIRECT
  last:
    - MATCH,REJECT-DROP
rules:
  - SUB-RULE,(NETWORK,tcp),outer
  - SUB-RULE,(NETWORK,udp),inner
  - MATCH,DIRECT
`))
	require.NoError(t, err)
	require.Len(t, cfg.SubRules, 3)
	require.Len(t, cfg.Rules, 3)

	for host, want := range map[string]string{
		"ads.example.com": "REJECT",
		"www.example.org": "REJECT-DROP",
		"www.example.com": "DIRECT",
	} {
		matched, adapter := cfg.Rules[0].Match(&C.Metadata{NetWork: C.TCP, Host: host, DstPort: 443}, C.RuleMatchHelper{})
		assert.True(t, matched, host)
		assert.Equal(t, want, adapter, host)
	}

	_, err = Parse([]byte(`
sub-rules:
  a: ["SUB-RULE,(NETWORK,tcp),b"]
  b: ["SUB-RULE,(NETWORK,tcp),a"]
`))
	assert.EqualError(t, err, "sub-rule error: circular references [a->b->a]")

	_, err = Parse([]byte("rules: [\"SUB-RULE,(NETWORK,tcp),missing\"]\n"))
	assert.ErrorContains(t, err, "sub-rule [missing] not found")
}

func TestParseValidatesIPTables(t *testing.T) {
	_, err := Parse([]byte("iptables: {enable: true}\ntun: {enable: true}\n"))
	if runtime.GOOS == "linux" {
		assert.ErrorContains(t, err, "iptables and tun cannot be enabled together")
	} else {
		assert.NoError(t, err)
	}
}

func TestTuicServerBBRProfile(t *testing.T) {
	const document = `tuic-server:
  enable: false
  congestion-controller: bbr
  cwnd: 10
`
	for _, test := range []struct {
		name     string
		document string
		want     string
	}{
		{"set", document + "  bbr-profile: aggressive\n", "aggressive"},
		{"not set", document, ""},
	} {
		t.Run(test.name, func(t *testing.T) {
			cfg, issues := checkTestConfig(t, test.document)
			assert.Empty(t, issues)
			assert.Equal(t, test.want, cfg.General.TuicServer.BBRProfile)
			assert.Equal(t, "bbr", cfg.General.TuicServer.CongestionController)
			assert.Equal(t, 10, cfg.General.TuicServer.CWND)
			assert.Empty(t, findTestUnknownFields(t, test.document))
		})
	}
}

func TestParseKeepsGoing(t *testing.T) {
	const document = `proxies:
  - {name: HK-01, type: socks5, server: 127.0.0.1, port: 1080}
  - {name: HK-02, type: nope}
  - {name: HK-03, type: socks5, server: 127.0.0.1, port: 1080, dialer-proxy: HK-1}
proxy-groups:
  - {name: Auto, type: select, proxies: [HK-01, HK-02, HK-1]}
  - {name: Broken, type: nope, proxies: [DIRECT]}
  - {name: Nested, type: select, proxies: [Broken, DIRECT]}
rule-providers:
  ads: {type: nope}
rules:
  - DOMAIN,a.example.com,HK-02
  - RULE-SET,ads,DIRECT
  - DOMAIN,b.example.com,Autoo
  - DOMAIN,c.example.com,Auto
  - RULE-SET,adz,DIRECT
  - DOMAIN,d.example.com,Broken
  - MATCH,DIRECT
hosts:
  router.example.com: [192.0.2.1, nope]
sniffer:
  skip-domain: [example.com, "*foo.com"]
tunnels:
  - {network: [tcp], address: "127.0.0.1:0", target: "127.0.0.1:1", proxy: HK-02}
dns:
  nameserver: [1.1.1.1, "foo://1.1.1.1"]
  fake-ip-range: nope
`
	type problem struct {
		path string
		line int
		hint string
	}
	expected := []problem{
		{"proxies[1]", 3, ""},
		{"proxies[2].dialer-proxy", 4, "HK-01"},
		{"proxy-groups[0].proxies[2]", 6, "HK-01"},
		{"proxy-groups[1]", 7, ""},
		{"rule-providers.ads", 10, ""},
		{"rules[2]", 14, "Auto"},
		{"rules[4]", 16, ""},
		{`hosts["router.example.com"]`, 20, ""},
		{"sniffer.skip-domain[1]", 22, ""},
		{"dns.nameserver[1]", 26, ""},
		{"dns.fake-ip-range", 27, ""},
	}

	cfg, first := checkTestConfig(t, document)
	problems := make([]problem, 0, len(first))
	for _, issue := range first {
		assert.Equal(t, SeverityError, issue.Severity, issue.Path)
		problems = append(problems, problem{issue.Path, issue.Line, issue.Hint})
	}
	assert.Equal(t, expected, problems)
	assert.Contains(t, cfg.Proxies, "Auto")
	assert.Contains(t, cfg.Proxies, "Nested")
	assert.Contains(t, cfg.Proxies, "GLOBAL")
	assert.NotContains(t, cfg.Proxies, "Broken")

	for range 20 {
		_, again := checkTestConfig(t, document)
		require.Equal(t, first, again)
	}

	_, err := Parse([]byte(document))
	assert.ErrorContains(t, err, "proxy 1 [HK-02]: ")
}

func TestFailedItemsAreReportedOnce(t *testing.T) {
	for _, test := range []struct {
		name     string
		document string
		want     []string
	}{
		{
			name: "group loop",
			document: `
proxy-groups:
  - {name: a, type: select, proxies: [b]}
  - {name: b, type: select, proxies: [a]}
  - {name: c, type: select, proxies: [DIRECT]}
rules: ["DOMAIN,example.com,a", "MATCH,c"]
`,
			want: []string{"proxy-groups"},
		},
		{
			name: "only provider of a group",
			document: `
proxy-providers:
  airport: {type: nope}
proxy-groups:
  - {name: All, type: select, include-all-providers: true}
  - {name: Listed, type: select, use: [airport]}
  - {name: Misspelled, type: select, use: [airprot]}
`,
			want: []string{"proxy-providers.airport", "proxy-groups[2].use[0]"},
		},
		{
			name: "rule set",
			document: `
rule-providers:
  ads: {type: nope}
sub-rules:
  lan: ["RULE-SET,ads,DIRECT"]
rules: ["SUB-RULE,(NETWORK,tcp),lan", "AND,((NETWORK,tcp),(RULE-SET,ads)),DIRECT"]
sniffer: {skip-domain: ["rule-set:ads"]}
dns: {nameserver-policy: {"rule-set:ads": 1.1.1.1}}
`,
			want: []string{"rule-providers.ads"},
		},
		{
			name: "listener",
			document: `
listeners:
  - {name: in, type: nope}
aster:
  secret: 0123456789abcdef0123456789abcdef
  managed-listeners: [in, out]
`,
			want: []string{"listeners[0]", "aster.managed-listeners[1]"},
		},
		{
			name: "invalid nameserver",
			document: `
dns:
  default-nameserver: ["foo://1.1.1.1"]
  proxy-server-nameserver: ["foo://1.1.1.1"]
  proxy-server-nameserver-policy: {example.com: 1.1.1.1}
`,
			want: []string{"dns.default-nameserver[0]", "dns.proxy-server-nameserver[0]"},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			_, issues := checkTestConfig(t, test.document)
			paths := make([]string, 0, len(issues))
			for _, issue := range issues {
				paths = append(paths, issue.Path)
			}
			assert.Equal(t, test.want, paths)
		})
	}
}
