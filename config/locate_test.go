package config

import (
	"strconv"
	"testing"

	"github.com/Miku0139oao/aster-core/common/yaml"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func parseTestDocument(t *testing.T, document string) *yaml.Node {
	t.Helper()
	root, err := yaml.ParseNode([]byte(document))
	require.NoError(t, err)
	return root
}

const locateTestDocument = `mixed-port: 7890
node: &node
  name: shared
  ws-opts:
    path: /ws
proxies:
  - name: first
    type: ss
  - *node
  - <<: *node
    name: merged
  - <<: [{udp: true}, *node]
    skip_cert_verify: true
rule-providers:
  a.b:
    url: https://example.com/a
  'say "hi"':
    url: https://example.com/b
`

func TestLocate(t *testing.T) {
	root := parseTestDocument(t, locateTestDocument)
	for _, test := range []struct {
		name         string
		path         string
		line, column int
	}{
		{"top-level key", "mixed-port", 1, 1},
		{"other spelling", "Mixed_Port", 1, 1},
		{"list key", "proxies", 6, 1},
		{"list element", "proxies[0]", 7, 5},
		{"key of a list element", "proxies[0].type", 8, 5},
		{"alias", "proxies[1]", 2, 7},
		{"key below an alias", "proxies[1].name", 3, 3},
		{"merged key", "proxies[2].ws-opts.path", 5, 5},
		{"overridden merged key", "proxies[2].name", 11, 5},
		{"first of several merges", "proxies[3].udp", 12, 11},
		{"second of several merges", "proxies[3].name", 3, 3},
		{"merged key in another spelling", "proxies[3].WS_OPTS.path", 5, 5},
		{"dash instead of underscore", "proxies[3].skip-cert-verify", 13, 5},
		{"quoted key", `rule-providers["a.b"].url`, 16, 5},
		{"bracketed key without quotes", "rule-providers[a.b].url", 16, 5},
		{"key with quotes", `rule-providers["say \"hi\""].url`, 18, 5},

		{"missing key", "proxies[0].plugin-opts.mode", 7, 5},
		{"missing element", "proxies[9].name", 6, 1},
		{"missing quoted key", `rule-providers["c.d"]`, 14, 1},
		{"below a scalar", "mixed-port.value", 1, 1},
		{"missing top-level key", "dns.enable", 0, 0},
		{"no path", "", 0, 0},
	} {
		t.Run(test.name, func(t *testing.T) {
			line, column := locate(root, test.path)
			assert.Equal(t, test.line, line, "line")
			assert.Equal(t, test.column, column, "column")
		})
	}
}

func TestNodeAt(t *testing.T) {
	root := parseTestDocument(t, locateTestDocument)
	for _, test := range []struct {
		path, want string
	}{
		{"mixed-port", "7890"},
		{"proxies[0].name", "first"},
		{"proxies[1].name", "shared"},
		{"proxies[2].name", "merged"},
		{"proxies[2].ws-opts.path", "/ws"},
		{"proxies[3].udp", "true"},
		{"proxies[3].Skip-Cert-Verify", "true"},
		{`rule-providers["a.b"].url`, "https://example.com/a"},
	} {
		node := nodeAt(root, test.path)
		if assert.NotNil(t, node, test.path) {
			assert.Equal(t, test.want, node.Value, test.path)
		}
	}

	// An alias is replaced by what it refers to.
	alias := nodeAt(root, "proxies[1]")
	require.NotNil(t, alias)
	assert.Equal(t, yaml.MappingNode, alias.Kind)
	assert.Same(t, nodeAt(root, "node"), alias)

	document := nodeAt(root, "")
	require.NotNil(t, document)
	assert.Equal(t, yaml.MappingNode, document.Kind)
}

func TestNodeAtRejectsMalformedPaths(t *testing.T) {
	root := parseTestDocument(t, locateTestDocument)
	for _, path := range []string{
		".", "[", "]", "[]", `["`, `[""]`,
		"dns", "proxies[", "proxies[]", "proxies[-1]", "proxies[x]", "proxies[0]name", "proxies[4]",
		"proxies[99999999999999999999]", "proxies.name",
		`rule-providers["a.b`, `rule-providers["a.b"`, `rule-providers["a.b"]url`, "rule-providers[", "rule-providers[]",
	} {
		assert.Nil(t, nodeAt(root, path), "path %q", path)
	}
}

func TestNodeAtPrefersExactKey(t *testing.T) {
	root := parseTestDocument(t, "a-b: 1\na_b: 2\nA_B: 3\n")
	for path, want := range map[string]string{"a-b": "1", "a_b": "2", "A_B": "3", "A-b": "1"} {
		node := nodeAt(root, path)
		if assert.NotNil(t, node, path) {
			assert.Equal(t, want, node.Value, path)
		}
	}
}

func TestLocateEmptyDocument(t *testing.T) {
	roots := map[string]*yaml.Node{
		"nil":         nil,
		"zero":        {},
		"no content":  {Kind: yaml.DocumentNode},
		"empty":       parseTestDocument(t, ""),
		"comment":     parseTestDocument(t, "# nothing here\n"),
		"null":        parseTestDocument(t, "---\n"),
		"only scalar": parseTestDocument(t, "text\n"),
	}
	for name, root := range roots {
		t.Run(name, func(t *testing.T) {
			for _, path := range []string{"dns", "dns.enable", "proxies[0]", `["a.b"]`} {
				assert.Nil(t, nodeAt(root, path), path)
				line, column := locate(root, path)
				assert.Zero(t, line, path)
				assert.Zero(t, column, path)
			}
		})
	}
	assert.Nil(t, nodeAt(nil, ""))
	assert.Nil(t, nodeAt(&yaml.Node{Kind: yaml.DocumentNode}, ""))
}

func TestLocateRecursiveMerge(t *testing.T) {
	root := parseTestDocument(t, "a: &a\n  <<: [*a, *a]\n  b: 1\n")

	line, column := locate(root, "a.b")
	assert.Equal(t, []int{3, 3}, []int{line, column})

	line, column = locate(root, "a.c")
	assert.Equal(t, []int{1, 1}, []int{line, column})
}

func TestQuotedMergeKeyIsAnOrdinaryKey(t *testing.T) {
	root := parseTestDocument(t, "a:\n  \"<<\": {b: 1}\n")
	assert.Nil(t, nodeAt(root, "a.b"))
	assert.NotNil(t, nodeAt(root, "a.<<.b"))
}

func TestJoinPath(t *testing.T) {
	for _, test := range []struct {
		parent, key, want string
	}{
		{"", "dns", "dns"},
		{"dns", "enable", "dns.enable"},
		{"proxies[37].ws-opts", "path", "proxies[37].ws-opts.path"},
		{"proxy-providers", "機場 A", "proxy-providers.機場 A"},
		{"rule-providers", "a.b", `rule-providers["a.b"]`},
		{"rule-providers", "a[0]", `rule-providers["a[0]"]`},
		{"rule-providers", `say "hi"`, `rule-providers["say \"hi\""]`},
		{"rule-providers", "it's", `rule-providers["it's"]`},
		{"", "+.example.com", `["+.example.com"]`},
		{"hosts", "", `hosts[""]`},
		{"hosts", "a\nb", `hosts["a\nb"]`},
	} {
		assert.Equal(t, test.want, joinPath(test.parent, test.key))
	}
	assert.Equal(t, "proxies[37]", elementPath("proxies", 37))
}

func TestPathsFindTheirKey(t *testing.T) {
	keys := []string{
		"plain", "with space", "機場", "a.b", "+.example.com", "a[0]", "x]y", "[x]", "it's", `say "hi"`,
		`"quoted"`, `back\slash`, "a\nb", "1", "", "<<", "a:b",
	}
	for _, key := range keys {
		t.Run(strconv.Quote(key), func(t *testing.T) {
			root := parseTestDocument(t, "outer:\n  "+strconv.Quote(key)+":\n    leaf: found\n")

			path := joinPath(joinPath("outer", key), "leaf")
			node := nodeAt(root, path)
			require.NotNil(t, node, path)
			assert.Equal(t, "found", node.Value)

			// common/structure writes the key of a map without quotes.
			path = "outer[" + key + "].leaf"
			node = nodeAt(root, path)
			require.NotNil(t, node, path)
			assert.Equal(t, "found", node.Value)

			line, column := locate(root, path)
			assert.Equal(t, []int{3, 5}, []int{line, column})
		})
	}
}
