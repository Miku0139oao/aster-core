package config

import (
	"encoding"
	"reflect"
	"testing"

	"github.com/Miku0139oao/aster-core/adapter"
	"github.com/Miku0139oao/aster-core/component/age"
	"github.com/Miku0139oao/aster-core/listener"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const multipleIssuesDocument = `log-level: verbose
proxies:
  - {name: HK-01, type: socks5, server: 127.0.0.1, port: 1080}
  - {name: HK-02, type: hysteria3}
rules:
  - DOMAIN,a.example.com,HK-02
  - DOMAIN,b.example.com,DIRCT
  - MATCH,DIRECT
`

func TestCheckReportsMultipleIssues(t *testing.T) {
	cfg, issues := Check([]byte(multipleIssuesDocument))
	assert.Nil(t, cfg)
	// The first rule only fails because HK-02 does.
	assert.Equal(t, []Issue{
		{
			Severity: SeverityError, Path: "log-level", Line: 1, Column: 12,
			Message: `invalid value "verbose" (expected silent, error, warning, info, debug)`,
		},
		{
			Severity: SeverityError, Path: "proxies[1].type", Line: 4, Column: 19,
			Message: `"HK-02": unsupport proxy type: hysteria3`, Hint: "hysteria2",
		},
		{
			Severity: SeverityError, Path: "rules[1]", Line: 7, Column: 5,
			Message: `"DOMAIN,b.example.com,DIRCT": proxy [DIRCT] not found`, Hint: "DIRECT",
		},
	}, issues)
}

func TestCheckIsRepeatable(t *testing.T) {
	const document = multipleIssuesDocument + `proxy-providers: {c: {type: nope}, a: {type: nope}, b: {type: nope}}
rule-providers: {c: {type: nope}, a: {type: nope}, b: {type: nope}}
hosts: {c.example.com: nope nope, a.example.com: [], b.example.com: [1, x]}
sub-rules: {b: [MATCH], a: [MATCH]}
`
	_, first := Check([]byte(document))
	require.Greater(t, len(first), 3)
	for range 20 {
		_, again := Check([]byte(document))
		require.Equal(t, first, again)
	}
}

func TestCheckReportsPosition(t *testing.T) {
	cfg, issues := Check([]byte(`x-base: &base
  type: socks5
  port: 1080
x-dns: &dns
  ipv6: maybe
  enhanced-mode: fakeip
proxies:
  - name: HK-01
    type: socks
    server: 127.0.0.1
    port: 1080
  - <<: *base
    name: JP-01
    server: 127.0.0.1
    udpp: true
  - <<: *base
    name: JP-02
dns:
  <<: *dns
  enable: false
rules:
  - {a: b}
  - MATCH,JP-1
`))
	assert.Nil(t, cfg)

	require.Len(t, issues, 7)
	assert.Contains(t, issues[4].Message, `"JP-02": `)
	assert.Contains(t, issues[4].Message, "server")
	issues[4].Message = ""

	assert.Equal(t, []Issue{
		{
			Severity: SeverityError, Path: "dns.ipv6", Line: 5, Column: 9,
			Message: "expected true or false, found text",
		},
		{
			Severity: SeverityError, Path: "dns.enhanced-mode", Line: 6, Column: 18,
			Message: `invalid value "fakeip" (expected normal, fake-ip, redir-host)`, Hint: "fake-ip",
		},
		{
			Severity: SeverityError, Path: "proxies[0].type", Line: 9, Column: 5,
			Message: `"HK-01": unsupport proxy type: socks`, Hint: "socks5",
		},
		{
			Severity: SeverityWarning, Path: "proxies[1].udpp", Line: 15, Column: 5,
			Message: `"JP-01": unknown field "udpp" is ignored`, Hint: "udp",
		},
		{Severity: SeverityError, Path: "proxies[2]", Line: 16, Column: 5},
		{
			Severity: SeverityError, Path: "rules[0]", Line: 22, Column: 5,
			Message: "expected text, found a mapping",
		},
		{
			// The decoder left the element before this one out.
			Severity: SeverityError, Path: "rules[1]", Line: 23, Column: 5,
			Message: `"MATCH,JP-1": proxy [JP-1] not found`, Hint: "JP-01",
		},
	}, issues)
}

func TestCheckReportsUnknownFieldsDespiteErrors(t *testing.T) {
	for _, test := range []struct {
		name  string
		extra string
	}{
		{"no error", ""},
		{"invalid rule", "rules: [\"MATCH,missing\"]\n"},
		{"rule that cannot be decoded", "rules: [{a: b}]\n"},
		{"invalid value", "log-level: verbose\n"},
	} {
		t.Run(test.name, func(t *testing.T) {
			_, issues := Check([]byte(`mixed-prot: 7890
proxies:
  - {name: HK-01, type: socks5, server: 127.0.0.1, port: 1080, udpp: true}
listeners:
  - {name: in, type: mixed, port: 17890, lisen: 127.0.0.1}
` + test.extra))

			var unknown []string
			errorCount := 0
			for _, issue := range issues {
				if issue.Severity == SeverityError {
					errorCount++
					continue
				}
				assert.Contains(t, issue.Message, "unknown field")
				unknown = append(unknown, issue.Path)
			}
			assert.Equal(t, []string{"mixed-prot", "proxies[0].udpp", "listeners[0].lisen"}, unknown)
			assert.Equal(t, test.extra != "", errorCount == 1, "found %d errors", errorCount)
		})
	}
}

func TestCheckAcceptsWarnings(t *testing.T) {
	cfg, issues := Check([]byte("mixed-prot: 7890\nmode: global\n"))
	require.NotNil(t, cfg)
	assert.Zero(t, cfg.General.MixedPort)
	assert.Equal(t, []Issue{unknownFieldIssue("mixed-prot", 1, 1, "mixed-prot", "mixed-port")}, issues)
}

func TestCheckEmptyDocument(t *testing.T) {
	for _, document := range []string{"", "\n", "# comment\n", "---\n"} {
		cfg, issues := Check([]byte(document))
		assert.NotNil(t, cfg, "document %q", document)
		assert.Empty(t, issues, "document %q", document)
	}
	cfg, issues := Check(nil)
	assert.NotNil(t, cfg)
	assert.Empty(t, issues)
}

func TestCheckUnreadableDocument(t *testing.T) {
	t.Run("not YAML", func(t *testing.T) {
		cfg, issues := Check([]byte("mode: nope\ndns: [1\nrules: nope\n"))
		assert.Nil(t, cfg)
		require.Len(t, issues, 1)
		assert.Equal(t, SeverityError, issues[0].Severity)
		assert.Positive(t, issues[0].Line)
		assert.Regexp(t, "^invalid YAML: ", issues[0].Message)
		assert.NotRegexp(t, `line \d`, issues[0].Message, "the line has its own field")
	})

	t.Run("not decryptable", func(t *testing.T) {
		cfg, issues := Check([]byte(age.FileHeader + "\nnope\n"))
		assert.Nil(t, cfg)
		require.Len(t, issues, 1)
		assert.Equal(t, SeverityError, issues[0].Severity)
		assert.Contains(t, issues[0].Message, "decrypt config error")
	})
}

func TestCheckUnexpectedShapes(t *testing.T) {
	for _, test := range []struct {
		name     string
		document string
		want     Issue
	}{
		{
			"text instead of a document",
			"text\n",
			Issue{Line: 1, Column: 1, Message: "expected a mapping, found text"},
		},
		{
			"mapping instead of a list",
			"proxies:\n  HK-01: {type: socks5}\nrules: [\"MATCH,HK-01\"]\n",
			Issue{Path: "proxies", Line: 2, Column: 3, Message: "expected a list, found a mapping"},
		},
		{
			"single value instead of a list",
			"rules: MATCH,DIRECT\n",
			Issue{Path: "rules", Line: 1, Column: 8, Message: "expected a list, found text"},
		},
		{
			"repeated key",
			"mode: rule\nmode: global\n",
			Issue{Path: "mode", Line: 2, Column: 1, Message: `the key "mode" is already defined at line 1`},
		},
		{
			"anchor inside itself",
			"hosts: &h\n  a: *h\n",
			Issue{Path: "hosts.a", Line: 2, Column: 6, Message: `anchor "h" contains itself`},
		},
		{
			"number out of range",
			"tun: {exclude-src-port: [80, 70000]}\n",
			Issue{
				Path: "tun.exclude-src-port[1]", Line: 1, Column: 30,
				Message: "expected a whole number from 0 to 65535, found a number that is out of range",
			},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			test.want.Severity = SeverityError
			cfg, issues := Check([]byte(test.document))
			assert.Nil(t, cfg)
			assert.Equal(t, []Issue{test.want}, issues)
		})
	}
}

func TestCheckHidesValues(t *testing.T) {
	_, issues := Check([]byte(`secret: [hunter2]
mixed-port: hunter2
authentication: "user:hunter2"
ss-config: {password: hunter2}
tun: hunter2
`))
	messages := make(map[string]string, len(issues))
	for _, issue := range issues {
		messages[issue.Path] = issue.Message
	}
	assert.Equal(t, map[string]string{
		"secret":         "expected text, found a list",
		"mixed-port":     "expected a whole number, found text",
		"authentication": "expected a list, found text",
		"ss-config":      "expected text, found a mapping",
		"tun":            "expected a mapping, found text",
	}, messages)
}

func TestCheckSuggestsValues(t *testing.T) {
	for _, test := range []struct {
		document string
		path     string
		hint     string
	}{
		{"log-level: warnin", "log-level", "warning"},
		{"mode: globl", "mode", "global"},
		{"find-process-mode: alway", "find-process-mode", "always"},
		{"dns: {enhanced-mode: fake_ip}", "dns.enhanced-mode", "fake-ip"},
		{"dns: {fake-ip-filter-mode: whitelst}", "dns.fake-ip-filter-mode", "whitelist"},
		{"tun: {stack: gvisr}", "tun.stack", "gvisor"},
		{"proxies: [{name: a, type: trojn}]", "proxies[0].type", "trojan"},
		{"proxy-groups: [{name: a, type: selct, proxies: [DIRECT]}]", "proxy-groups[0].type", "select"},
		{"listeners: [{name: a, type: mixd}]", "listeners[0].type", "mixed"},
		{"proxy-providers: {a: {type: fil}}", "proxy-providers.a.type", "file"},
		{"rule-providers: {a.b: {type: htp, behavior: domain}}", `rule-providers["a.b"].type`, "http"},
	} {
		t.Run(test.path, func(t *testing.T) {
			_, issues := Check([]byte(test.document))
			require.Len(t, issues, 1)
			assert.Equal(t, SeverityError, issues[0].Severity)
			assert.Equal(t, test.path, issues[0].Path)
			assert.Equal(t, test.hint, issues[0].Hint)
			assert.Equal(t, 1, issues[0].Line)
		})
	}
}

func TestListedEnumValuesAreAccepted(t *testing.T) {
	for typ, values := range enumValues {
		decode := func(value string) error {
			return reflect.New(typ).Interface().(encoding.TextUnmarshaler).UnmarshalText([]byte(value))
		}
		for _, value := range values {
			assert.NoError(t, decode(value), "%s %q", typ, value)
		}
		assert.Error(t, decode("nope"), typ.String())
	}
}

func TestListedTypesAreSupported(t *testing.T) {
	const unsupported = "unsupport proxy type"

	// Without a name every known type fails right after it is recognized, so
	// nothing is created.
	parseProxy := func(typ string) error {
		_, err := adapter.ParseProxy(map[string]any{"type": typ})
		return err
	}
	parseListener := func(typ string) error {
		_, err := listener.ParseListener(map[string]any{"type": typ})
		return err
	}
	for _, test := range []struct {
		section string
		types   []string
		parse   func(string) error
	}{
		{"proxies", proxyTypes, parseProxy},
		{"listeners", listenerTypes, parseListener},
	} {
		t.Run(test.section, func(t *testing.T) {
			require.ErrorContains(t, test.parse("nope"), unsupported)
			for _, typ := range test.types {
				if err := test.parse(typ); assert.Error(t, err, typ) {
					assert.NotContains(t, err.Error(), unsupported, typ)
				}
			}
		})
	}

	t.Run("proxy-groups", func(t *testing.T) {
		for _, typ := range proxyGroupTypes {
			_, issues := Check([]byte("proxy-groups: [{name: a, type: " + typ + ", proxies: [DIRECT]}]\n"))
			assert.Empty(t, issues, typ)
		}
	})

	t.Run("providers", func(t *testing.T) {
		for _, typ := range providerTypes {
			_, issues := Check([]byte("proxy-providers: {a: {type: " + typ + "}}\n" +
				"rule-providers: {a: {type: " + typ + ", behavior: domain}}\n"))
			for _, issue := range issues {
				assert.NotContains(t, issue.Message, "vehicle type", typ)
			}
		}
	})
}
