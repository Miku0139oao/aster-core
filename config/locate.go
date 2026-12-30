package config

import (
	"strconv"
	"strings"
	"unicode"

	"github.com/Miku0139oao/aster-core/common/structure"
	"github.com/Miku0139oao/aster-core/common/yaml"
)

// Paths in this package name a location in the document, for example
// "proxies[37].ws-opts.path". A key that contains a dot, a bracket or a quote is
// written as rule-providers["a.b"].
//
// The paths common/structure reports are understood as well. They write the key
// of a map without quotes, as in headers[Host], whatever the key contains.

// joinPath appends key to parent, quoting it when necessary. parent is empty at
// the root.
func joinPath(parent, key string) string {
	if key == "" || strings.ContainsAny(key, `.[]"'`) || strings.ContainsFunc(key, unicode.IsControl) {
		return parent + "[" + strconv.Quote(key) + "]"
	}
	if parent == "" {
		return key
	}
	return parent + "." + key
}

// elementPath appends the index of a sequence element to parent.
func elementPath(parent string, index int) string {
	return parent + "[" + strconv.Itoa(index) + "]"
}

// nodeAt returns the value at path, or nil when the document has none. Aliases
// and merge keys are followed. A key matches exactly or, failing that, when it
// differs only in case or in "_" instead of "-".
func nodeAt(root *yaml.Node, path string) *yaml.Node {
	value, _ := walkPath(root, path)
	return value
}

// locate returns the 1-based position of path: that of the key for a mapping
// entry and that of the value for a sequence element. When path does not exist
// the position of its closest existing parent is returned, or zeros when there
// is none.
func locate(root *yaml.Node, path string) (line, column int) {
	_, position := walkPath(root, path)
	if position == nil {
		return 0, 0
	}
	return position.Line, position.Column
}

// walkPath follows path from root. value is nil when the document does not have
// the whole path. position is the node that marks the last part that exists: the
// key of a mapping entry or the value of a sequence element. It is nil when not
// even the first part exists, because the document itself is not a useful
// position.
func walkPath(root *yaml.Node, path string) (value, position *yaml.Node) {
	value = documentRoot(root)
	for value != nil && path != "" {
		next, at, rest, ok := stepInto(value, path)
		if !ok {
			return nil, position
		}
		value, position, path = next, at, rest
	}
	return value, position
}

// stepInto resolves the first part of path below node and returns its value, the
// node that marks its position and the remaining path.
func stepInto(node *yaml.Node, path string) (*yaml.Node, *yaml.Node, string, bool) {
	switch node.Kind {
	case yaml.SequenceNode:
		index, rest, ok := cutIndex(path)
		if !ok || index >= len(node.Content) {
			return nil, nil, "", false
		}
		value := resolveAlias(node.Content[index])
		return value, value, rest, true
	case yaml.MappingNode:
		entry, rest, ok := cutEntry(mappingEntries(node), path)
		if !ok {
			return nil, nil, "", false
		}
		return resolveAlias(entry.value), entry.key, rest, true
	default:
		return nil, nil, "", false
	}
}

// cutIndex splits a leading "[37]" off path.
func cutIndex(path string) (int, string, bool) {
	end := strings.IndexByte(path, ']')
	if path[0] != '[' || end < 0 || !endsPart(path[end+1:]) {
		return 0, "", false
	}
	index, err := strconv.Atoi(path[1:end])
	if err != nil || index < 0 {
		return 0, "", false
	}
	return index, strings.TrimPrefix(path[end+1:], "."), true
}

// cutEntry splits the leading key off path and looks it up in entries. The
// entries decide where an unquoted key in brackets ends, because it may contain
// brackets itself.
func cutEntry(entries []mappingEntry, path string) (mappingEntry, string, bool) {
	if path[0] != '[' {
		key, rest := path, ""
		if end := strings.IndexAny(path, ".["); end >= 0 {
			key, rest = path[:end], strings.TrimPrefix(path[end:], ".")
		}
		entry, ok := findEntry(entries, key)
		return entry, rest, ok
	}
	if key, rest, ok := cutQuotedKey(path); ok {
		if entry, found := findEntry(entries, key); found {
			return entry, rest, true
		}
	}
	for end := 1; end < len(path); end++ {
		if path[end] != ']' || !endsPart(path[end+1:]) {
			continue
		}
		if entry, found := findEntry(entries, path[1:end]); found {
			return entry, strings.TrimPrefix(path[end+1:], "."), true
		}
	}
	return mappingEntry{}, "", false
}

// cutQuotedKey splits a leading ["key"] off path.
func cutQuotedKey(path string) (key, rest string, ok bool) {
	if !strings.HasPrefix(path, `["`) {
		return "", "", false
	}
	quoted, err := strconv.QuotedPrefix(path[1:])
	if err != nil {
		return "", "", false
	}
	key, err = strconv.Unquote(quoted)
	if err != nil {
		return "", "", false
	}
	rest, ok = strings.CutPrefix(path[1+len(quoted):], "]")
	if !ok || !endsPart(rest) {
		return "", "", false
	}
	return key, strings.TrimPrefix(rest, "."), true
}

// endsPart reports whether rest, the text after a closing bracket, starts
// another part of the path or is empty.
func endsPart(rest string) bool {
	return rest == "" || rest[0] == '.' || rest[0] == '['
}

// findEntry prefers the entry with exactly this name over one that is spelled in
// a way common/structure accepts too.
func findEntry(entries []mappingEntry, name string) (mappingEntry, bool) {
	for _, entry := range entries {
		if entry.name == name {
			return entry, true
		}
	}
	name = structure.DefaultKeyReplacer.Replace(name)
	for _, entry := range entries {
		if strings.EqualFold(structure.DefaultKeyReplacer.Replace(entry.name), name) {
			return entry, true
		}
	}
	return mappingEntry{}, false
}

// mappingEntry is one entry of a mapping. key and value are the nodes as they
// are written, so either may be an alias.
type mappingEntry struct {
	name  string
	key   *yaml.Node
	value *yaml.Node
}

// mappingEntries returns what a mapping contains once its merge keys are
// applied: its own entries in document order, followed by the merged ones they
// do not override. The result is empty when node is not a mapping.
func mappingEntries(node *yaml.Node) []mappingEntry {
	var entries []mappingEntry
	names := make(map[string]struct{})
	// An anchor can be merged into itself, and the same one many times over.
	visited := make(map[*yaml.Node]struct{})

	var collect func(node *yaml.Node)
	collect = func(node *yaml.Node) {
		node = resolveAlias(node)
		if node == nil || node.Kind != yaml.MappingNode {
			return
		}
		if _, ok := visited[node]; ok {
			return
		}
		visited[node] = struct{}{}

		var merged []*yaml.Node
		for i := 0; i+1 < len(node.Content); i += 2 {
			key, value := node.Content[i], node.Content[i+1]
			if isMergeKey(key) {
				merged = append(merged, value)
				continue
			}
			scalar := resolveAlias(key)
			if scalar == nil || scalar.Kind != yaml.ScalarNode {
				continue
			}
			if _, ok := names[scalar.Value]; ok {
				continue
			}
			names[scalar.Value] = struct{}{}
			entries = append(entries, mappingEntry{name: scalar.Value, key: key, value: value})
		}
		for _, value := range merged {
			source := resolveAlias(value)
			if source != nil && source.Kind == yaml.SequenceNode {
				for _, item := range source.Content {
					collect(item)
				}
				continue
			}
			collect(source)
		}
	}
	collect(node)
	return entries
}

func isMergeKey(key *yaml.Node) bool {
	return key.Kind == yaml.ScalarNode && key.Value == "<<" && key.ShortTag() == "!!merge"
}

// documentRoot returns the top-level value of a parsed document, or nil when it
// is empty.
func documentRoot(node *yaml.Node) *yaml.Node {
	if node != nil && node.Kind == yaml.DocumentNode {
		if len(node.Content) == 0 {
			return nil
		}
		node = node.Content[0]
	}
	node = resolveAlias(node)
	if node == nil || node.Kind == 0 {
		return nil
	}
	return node
}

func resolveAlias(node *yaml.Node) *yaml.Node {
	for node != nil && node.Kind == yaml.AliasNode {
		node = node.Alias
	}
	return node
}
