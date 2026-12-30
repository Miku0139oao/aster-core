package yaml_test

import (
	"testing"

	"github.com/Miku0139oao/aster-core/common/yaml"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestParseNodePositions(t *testing.T) {
	root, err := yaml.ParseNode([]byte(`# comment
port: 7890
dns: &dns
  enable: true
proxies:
  - name: first
  - *dns
`))
	require.NoError(t, err)
	require.Equal(t, yaml.DocumentNode, root.Kind)
	require.Len(t, root.Content, 1)

	mapping := root.Content[0]
	require.Equal(t, yaml.MappingNode, mapping.Kind)
	require.Len(t, mapping.Content, 6)

	assertPosition := func(node *yaml.Node, value string, line, column int) {
		t.Helper()
		assert.Equal(t, value, node.Value)
		assert.Equal(t, line, node.Line, "line of %q", value)
		assert.Equal(t, column, node.Column, "column of %q", value)
	}
	assertPosition(mapping.Content[0], "port", 2, 1)
	assertPosition(mapping.Content[1], "7890", 2, 7)
	assertPosition(mapping.Content[2], "dns", 3, 1)

	dns := mapping.Content[3]
	assert.Equal(t, "dns", dns.Anchor)
	require.Len(t, dns.Content, 2)
	assertPosition(dns.Content[0], "enable", 4, 3)
	assertPosition(dns.Content[1], "true", 4, 11)

	proxies := mapping.Content[5]
	require.Equal(t, yaml.SequenceNode, proxies.Kind)
	require.Len(t, proxies.Content, 2)
	assert.Equal(t, 6, proxies.Content[0].Line)
	assert.Equal(t, 5, proxies.Content[0].Column)

	alias := proxies.Content[1]
	require.Equal(t, yaml.AliasNode, alias.Kind)
	assert.Equal(t, 7, alias.Line)
	assert.Same(t, dns, alias.Alias)
}

func TestParseNodeKeepsUnknownContent(t *testing.T) {
	// Nothing is decoded, so a value of the wrong type is not an error yet.
	root, err := yaml.ParseNode([]byte("port: not-a-number\nport: 1\n"))
	require.NoError(t, err)
	require.Len(t, root.Content, 1)
	assert.Len(t, root.Content[0].Content, 4)
}

func TestParseNodeEmptyDocument(t *testing.T) {
	root, err := yaml.ParseNode(nil)
	require.NoError(t, err)
	require.NotNil(t, root)
	assert.Zero(t, root.Kind)
	assert.Empty(t, root.Content)
}

func TestParseNodeSyntaxError(t *testing.T) {
	root, err := yaml.ParseNode([]byte("proxies: [\n"))
	require.Error(t, err)
	assert.Nil(t, root)
}
