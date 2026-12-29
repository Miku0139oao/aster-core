package yaml

import (
	"go.yaml.in/yaml/v3"
)

// Node is the syntax tree of a document including line and column positions.
type Node = yaml.Node

// The values of Node.Kind. An empty document has kind zero.
const (
	DocumentNode = yaml.DocumentNode
	SequenceNode = yaml.SequenceNode
	MappingNode  = yaml.MappingNode
	ScalarNode   = yaml.ScalarNode
	AliasNode    = yaml.AliasNode
)

// ParseNode parses in without decoding it into a value.
func ParseNode(in []byte) (*Node, error) {
	node := &Node{}
	if err := yaml.Unmarshal(in, node); err != nil {
		return nil, err
	}
	return node, nil
}
