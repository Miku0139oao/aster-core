package config

import (
	"fmt"
	"net/netip"
	"reflect"
	"strings"
	"testing"

	"github.com/Miku0139oao/aster-core/common/orderedmap"
	"github.com/Miku0139oao/aster-core/common/structure"
	"github.com/Miku0139oao/aster-core/common/yaml"
	"github.com/Miku0139oao/aster-core/component/trafficcontrol"
	LC "github.com/Miku0139oao/aster-core/listener/config"
	"github.com/Miku0139oao/aster-core/log"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	yamlv3 "go.yaml.in/yaml/v3"
)

func findTestUnknownFields(t *testing.T, document string) []Issue {
	t.Helper()
	return findUnknownFields(parseTestDocument(t, document), reflect.TypeFor[RawConfig](), "")
}

func unknownFieldIssue(path string, line, column int, key, hint string) Issue {
	return Issue{
		Severity: SeverityWarning,
		Path:     path,
		Line:     line,
		Column:   column,
		Message:  fmt.Sprintf("unknown field %q is ignored", key),
		Hint:     hint,
	}
}

func TestUnknownFieldsAreReported(t *testing.T) {
	issues := findTestUnknownFields(t, `allow_lan: true
external-controler: 127.0.0.1:9090
mode: rule
dns:
  enable: true
  enhanced_mode: fake-ip
  fallback-filter:
    geo-ip: true
tun:
  enable: false
  auto-rotue: true
sniffer:
  sniff:
    HTTP:
      port: [80]
traffic-control:
  devices:
    - id: phone
      mack: 00:00:5e:00:53:01
made-up-section: some value
`)
	assert.Equal(t, []Issue{
		unknownFieldIssue("allow_lan", 1, 1, "allow_lan", "allow-lan"),
		unknownFieldIssue("external-controler", 2, 1, "external-controler", "external-controller"),
		unknownFieldIssue("dns.enhanced_mode", 6, 3, "enhanced_mode", "enhanced-mode"),
		unknownFieldIssue("dns.fallback-filter.geo-ip", 8, 5, "geo-ip", "geoip"),
		unknownFieldIssue("tun.auto-rotue", 11, 3, "auto-rotue", "auto-route"),
		unknownFieldIssue("sniffer.sniff.HTTP.port", 15, 7, "port", "ports"),
		unknownFieldIssue("traffic-control.devices[0].mack", 19, 7, "mack", "mac"),
		unknownFieldIssue("made-up-section", 20, 1, "made-up-section", ""),
	}, issues)
}

func TestUnknownFieldsBelowPath(t *testing.T) {
	// Only the root of the document has room for templates.
	root := parseTestDocument(t, "enable: true\nx-note: text\nenabel: &e true\n")
	issues := findUnknownFields(root, reflect.TypeFor[*RawDNS](), "dns")
	assert.Equal(t, []Issue{
		unknownFieldIssue("dns.x-note", 2, 1, "x-note", ""),
		unknownFieldIssue("dns.enabel", 3, 1, "enabel", "enable"),
	}, issues)
}

func TestUnknownFieldsIgnoreAnchors(t *testing.T) {
	issues := findTestUnknownFields(t, `x-defaults: {udp: true}
health: &health
  enable: true
templates:
  - options: &ws {network: ws}
&named shared: 1
leftover: *health
dns:
  x-note: text
proxies:
  - {<<: *ws, name: a}
`)
	assert.Equal(t, []Issue{
		unknownFieldIssue("leftover", 7, 1, "leftover", ""),
		unknownFieldIssue("dns.x-note", 9, 3, "x-note", ""),
	}, issues)
}

func TestUnknownFieldsFollowMerges(t *testing.T) {
	issues := findTestUnknownFields(t, `x-tun: &tun
  enable: true
  stak: system
  mut: 1500
tun:
  <<: *tun
  auto-rout: true
  mut: 9000
`)
	assert.Equal(t, []Issue{
		unknownFieldIssue("tun.auto-rout", 7, 3, "auto-rout", "auto-route"),
		unknownFieldIssue("tun.mut", 8, 3, "mut", "mtu"),
		unknownFieldIssue("tun.stak", 3, 3, "stak", "stack"),
	}, issues)
}

func TestUnknownFieldsReportSharedKeyOnce(t *testing.T) {
	issues := findTestUnknownFields(t, `sniffer:
  sniff:
    HTTP: &ports
      port: [80]
    TLS: *ports
    QUIC:
      <<: *ports
`)
	assert.Equal(t, []Issue{
		unknownFieldIssue("sniffer.sniff.HTTP.port", 4, 7, "port", "ports"),
	}, issues)
}

func TestUnknownFieldsRecursiveMerge(t *testing.T) {
	issues := findTestUnknownFields(t, "dns: &dns\n  <<: [*dns, *dns]\n  enabel: true\n")
	assert.Equal(t, []Issue{
		unknownFieldIssue("dns.enabel", 3, 3, "enabel", "enable"),
	}, issues)
}

func TestUnknownFieldsStopAtFreeFormValues(t *testing.T) {
	assert.Empty(t, findTestUnknownFields(t, `dns:
  nameserver-policy:
    "+.example.com": 1.1.1.1
    "geosite:cn": [223.5.5.5]
  proxy-server-nameserver-policy:
    www.example.com: 1.1.1.1
hosts:
  router.example.com: 192.168.0.1
proxies:
  - {name: a, type: ss, made-up: 1}
proxy-groups:
  - {name: b, type: select, made-up: 1}
proxy-providers:
  airport: {type: http, made-up: 1}
rule-providers:
  a.b: {type: http, made-up: 1}
listeners:
  - {name: c, type: mixed, made-up: 1}
sub-rules:
  made-up: ["MATCH,DIRECT"]
tunnels:
  - tcp/udp,127.0.0.1:6553,1.1.1.1:53,DIRECT
  - {network: [tcp], address: 127.0.0.1:7777, target: 1.1.1.1:53, made-up: 1}
skip-auth-prefixes: [127.0.0.1/8]
tuic-server:
  users: {made-up: password}
`))
}

func TestUnknownFieldsUnexpectedShapes(t *testing.T) {
	for _, document := range []string{
		"",
		"# comment\n",
		"---\n",
		"text\n",
		"- allow_lan: true\n",
		"dns:\ntun: text\nsniffer: [1, 2]\ntraffic-control: {devices: {a: 1}}\n",
	} {
		assert.Empty(t, findTestUnknownFields(t, document), "document %q", document)
	}
	assert.Empty(t, findUnknownFields(nil, reflect.TypeFor[RawConfig](), ""))
}

func TestDefaultConfigHasNoUnknownFields(t *testing.T) {
	document, err := yaml.Marshal(DefaultRawConfig())
	require.NoError(t, err)
	assert.Empty(t, findTestUnknownFields(t, string(document)))
}

type InlinedStruct struct {
	ID string `yaml:"id"`
}

type InlinedPointer struct {
	Name string `yaml:"name,omitempty"`
}

type EmbeddedStruct struct {
	Value string `yaml:"value"`
}

type yamlFieldsSample struct {
	InlinedStruct   `yaml:",inline"`
	*InlinedPointer `yaml:",inline"`
	EmbeddedStruct
	Plain   string
	Ignored string `yaml:"-"`
	Count   *int   `yaml:",omitempty"`
	hidden  string
}

func yamlFieldNames(fields []yamlField) []string {
	names := make([]string, 0, len(fields))
	for _, field := range fields {
		names = append(names, field.name)
	}
	return names
}

func TestYAMLFields(t *testing.T) {
	fields := yamlFields(reflect.TypeFor[**yamlFieldsSample]())
	assert.Equal(t, []string{"id", "name", "embeddedstruct", "plain", "count"}, yamlFieldNames(fields))
	assert.True(t, fields[4].typ == reflect.TypeFor[*int]())

	// A struct without fields is known to accept nothing.
	empty := yamlFields(reflect.TypeFor[struct{}]())
	assert.NotNil(t, empty)
	assert.Empty(t, empty)

	type collectsRest struct {
		Name string         `yaml:"name"`
		Rest map[string]any `yaml:",inline"`
	}
	for _, typ := range []reflect.Type{
		reflect.TypeFor[any](),
		reflect.TypeFor[string](),
		reflect.TypeFor[map[string]any](),
		reflect.TypeFor[[]RawDNS](),
		reflect.TypeFor[yaml.Node](),
		reflect.TypeFor[collectsRest](),
		// UnmarshalYAML with a node, UnmarshalYAML with a function, UnmarshalText.
		reflect.TypeFor[*orderedmap.OrderedMap[string, any]](),
		reflect.TypeFor[LC.Tunnel](),
		reflect.TypeFor[netip.Prefix](),
	} {
		assert.Nil(t, yamlFields(typ), typ.String())
	}
}

// collectYAMLStructs records the fields of every struct reachable from t.
func collectYAMLStructs(t reflect.Type, seen map[reflect.Type][]yamlField) {
	for t.Kind() == reflect.Pointer || t.Kind() == reflect.Slice || t.Kind() == reflect.Map {
		t = t.Elem()
	}
	if _, ok := seen[t]; ok {
		return
	}
	fields := yamlFields(t)
	if fields == nil {
		return
	}
	seen[t] = fields
	for _, field := range fields {
		collectYAMLStructs(field.typ, seen)
	}
}

func TestYAMLFieldsMatchDecoder(t *testing.T) {
	structs := make(map[reflect.Type][]yamlField)
	collectYAMLStructs(reflect.TypeFor[RawConfig](), structs)
	collectYAMLStructs(reflect.TypeFor[yamlFieldsSample](), structs)
	for _, typ := range []reflect.Type{
		reflect.TypeFor[RawConfig](),
		reflect.TypeFor[RawSniffingConfig](),
		reflect.TypeFor[trafficcontrol.RawDevicePolicy](),
	} {
		_, ok := structs[typ]
		assert.True(t, ok, "%s was not reached", typ)
	}

	for typ, fields := range structs {
		var document strings.Builder
		for _, name := range append(yamlFieldNames(fields), "no-such-field") {
			fmt.Fprintf(&document, "%q: null\n", name)
		}
		decoder := yamlv3.NewDecoder(strings.NewReader(document.String()))
		decoder.KnownFields(true)
		err := decoder.Decode(reflect.New(typ).Interface())

		// The decoder rejects the invented key and none of the listed ones.
		var typeError *yamlv3.TypeError
		if assert.ErrorAs(t, err, &typeError, typ.String()) && assert.Len(t, typeError.Errors, 1, typ.String()) {
			assert.Contains(t, typeError.Errors[0], "no-such-field")
		}
	}
}

func TestUnknownKeyReporter(t *testing.T) {
	const document = `proxies:
  - name: HK-01
    skip-cert-verfiy: true
    ws_opts:
      pth: /secret
    hosts:
      a.example.com:
        hots: 192.0.2.1
    peers:
      - port: 443
      - prot: 443
`
	type itemOption struct {
		Name           string `proxy:"name"`
		SkipCertVerify bool   `proxy:"skip-cert-verify,omitempty"`
		WSOpts         struct {
			Path string `proxy:"path,omitempty"`
		} `proxy:"ws-opts,omitempty"`
		Hosts map[string]struct {
			Host string `proxy:"host,omitempty"`
		} `proxy:"hosts,omitempty"`
		Peers []struct {
			Port int `proxy:"port,omitempty"`
		} `proxy:"peers,omitempty"`
	}

	var raw struct {
		Proxies []map[string]any `yaml:"proxies"`
	}
	require.NoError(t, yaml.Unmarshal([]byte(document), &raw))
	require.Len(t, raw.Proxies, 1)

	issues := &issueCollector{}
	decoder := structure.NewDecoder(structure.Option{
		TagName:     "proxy",
		KeyReplacer: structure.DefaultKeyReplacer,
		OnUnusedKey: unknownKeyReporter(issues, "proxies[0]", "HK-01"),
	})
	require.NoError(t, decoder.Decode(raw.Proxies[0], &itemOption{}))
	issues.resolve(parseTestDocument(t, document))

	named := func(path string, line, column int, key, hint string) Issue {
		issue := unknownFieldIssue(path, line, column, key, hint)
		issue.Message = `"HK-01": ` + issue.Message
		return issue
	}
	assert.Equal(t, []Issue{
		named("proxies[0].skip-cert-verfiy", 3, 5, "skip-cert-verfiy", "skip-cert-verify"),
		named("proxies[0].ws-opts.pth", 5, 7, "pth", "path"),
		named("proxies[0].hosts[a.example.com].hots", 8, 9, "hots", "host"),
		named("proxies[0].peers[1].prot", 11, 9, "prot", "port"),
	}, issues.issues)
}

func TestUnknownKeyReporterPaths(t *testing.T) {
	for _, test := range []struct {
		item, reported, key, want string
	}{
		{"proxies[7]", "", "udpp", "proxies[7].udpp"},
		{"proxies[7]", "ws-opts", "pth", "proxies[7].ws-opts.pth"},
		{"proxies[7]", "[key]", "pth", "proxies[7][key].pth"},
		{"proxies[7]", "", "a.b", `proxies[7]["a.b"]`},
		{"", "", "key", "key"},
		{"", "ws-opts", "pth", "ws-opts.pth"},
	} {
		issues := &issueCollector{}
		unknownKeyReporter(issues, test.item, "")(test.reported, test.key, nil)
		if assert.Len(t, issues.issues, 1) {
			assert.Equal(t, test.want, issues.issues[0].Path)
			assert.Equal(t, SeverityWarning, issues.issues[0].Severity)
			assert.Equal(t, unknownFieldMessage(test.key), issues.issues[0].Message)
			assert.Empty(t, issues.issues[0].Hint)
		}
	}
}

// loggedWarnings returns the messages with the given prefix that run logs.
func loggedWarnings(t *testing.T, prefix string, run func()) []string {
	t.Helper()
	level := log.Level()
	log.SetLevel(log.INFO)
	defer log.SetLevel(level)

	marker := "start of " + t.Name()
	log.Warnln("%s", marker)
	run()

	var messages []string
	for _, entry := range log.Recent() {
		switch {
		case entry.Message == marker:
			messages = nil
		case entry.Level == log.WARNING && strings.HasPrefix(entry.Message, prefix):
			messages = append(messages, entry.Message)
		}
	}
	return messages
}

func TestLogWarnings(t *testing.T) {
	warnings := make([]Issue, 0, maxLoggedIssues+5)
	for i := range maxLoggedIssues + 5 {
		warnings = append(warnings, unknownFieldIssue(fmt.Sprintf("key-%d", i), i+1, 1, fmt.Sprintf("key-%d", i), ""))
	}
	formatted := func(issues []Issue) []string {
		lines := make([]string, 0, len(issues))
		for _, issue := range issues {
			lines = append(lines, issue.Format("config.yaml"))
		}
		return lines
	}

	t.Run("within the limit", func(t *testing.T) {
		messages := loggedWarnings(t, "config.yaml", func() { logWarnings("config.yaml", warnings[:maxLoggedIssues]) })
		assert.Equal(t, formatted(warnings[:maxLoggedIssues]), messages)
	})

	t.Run("above the limit", func(t *testing.T) {
		messages := loggedWarnings(t, "config.yaml", func() { logWarnings("config.yaml", warnings) })
		require.Len(t, messages, maxLoggedIssues+1)
		assert.Equal(t, formatted(warnings[:maxLoggedIssues]), messages[:maxLoggedIssues])
		assert.Contains(t, messages[maxLoggedIssues], "5 more warning")
	})

	t.Run("errors are left to the caller", func(t *testing.T) {
		issues := []Issue{{Severity: SeverityError, Path: "mode", Message: "invalid mode"}, warnings[0]}
		messages := loggedWarnings(t, "config.yaml", func() { logWarnings("config.yaml", issues) })
		assert.Equal(t, formatted(warnings[:1]), messages)
	})

	t.Run("nothing to report", func(t *testing.T) {
		assert.Empty(t, loggedWarnings(t, "config.yaml", func() { logWarnings("config.yaml", nil) }))
	})
}
