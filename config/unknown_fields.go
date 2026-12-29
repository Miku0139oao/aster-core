package config

import (
	"encoding"
	"fmt"
	"reflect"
	"slices"
	"strings"

	"github.com/Miku0139oao/aster-core/common/structure"
	"github.com/Miku0139oao/aster-core/common/utils"
	"github.com/Miku0139oao/aster-core/common/yaml"
	"github.com/Miku0139oao/aster-core/log"
)

// maxLoggedIssues limits how many warnings one configuration prints.
const maxLoggedIssues = 20

// yamlField is a key accepted by a struct that is decoded from YAML.
type yamlField struct {
	name string
	typ  reflect.Type
}

var (
	yamlNodeType = reflect.TypeFor[yaml.Node]()

	// selfDecodingTypes are the interfaces through which a type reads its own
	// value, so that its fields say nothing about the keys it accepts.
	selfDecodingTypes = []reflect.Type{
		reflect.TypeFor[interface{ UnmarshalYAML(*yaml.Node) error }](),
		reflect.TypeFor[interface{ UnmarshalYAML(func(any) error) error }](),
		reflect.TypeFor[encoding.TextUnmarshaler](),
	}
)

// yamlFields lists the keys t accepts, including those of inlined structs. It
// returns nil when the keys of t cannot be known: t is not a struct, or it
// decodes itself through UnmarshalYAML or UnmarshalText.
func yamlFields(t reflect.Type) []yamlField {
	t = indirectType(t)
	if t.Kind() != reflect.Struct || decodesItself(t) {
		return nil
	}
	fields := make([]yamlField, 0, t.NumField())
	for i := 0; i < t.NumField(); i++ {
		field := t.Field(i)
		if !field.IsExported() && !field.Anonymous {
			continue
		}
		tag := field.Tag.Get("yaml")
		if tag == "" && !strings.Contains(string(field.Tag), ":") {
			tag = string(field.Tag)
		}
		if tag == "-" {
			continue
		}
		name, options, _ := strings.Cut(tag, ",")
		if slices.Contains(strings.Split(options, ","), "inline") {
			inlined := yamlFields(field.Type)
			if inlined == nil {
				// An inlined map collects every key that is left.
				return nil
			}
			fields = append(fields, inlined...)
			continue
		}
		if name == "" {
			name = strings.ToLower(field.Name)
		}
		fields = append(fields, yamlField{name: name, typ: field.Type})
	}
	return fields
}

// findUnknownFields returns a warning for every key below node that t does not
// accept. Values are never part of a message. At the root, keys starting with
// "x-" and keys that define a YAML anchor are left out, because both are used
// for shared templates.
func findUnknownFields(node *yaml.Node, t reflect.Type, path string) []Issue {
	finder := unknownFieldFinder{reported: make(map[*yaml.Node]struct{})}
	finder.walk(documentRoot(node), t, path)
	return finder.issues
}

type unknownFieldFinder struct {
	issues []Issue
	// reported holds the keys already in issues. A mapping can be reached many
	// times through aliases, but there is only one place to correct.
	reported map[*yaml.Node]struct{}
}

func (f *unknownFieldFinder) walk(node *yaml.Node, t reflect.Type, path string) {
	node = resolveAlias(node)
	if node == nil || !containsStruct(t) {
		return
	}
	t = indirectType(t)
	switch t.Kind() {
	case reflect.Slice, reflect.Array:
		if node.Kind != yaml.SequenceNode {
			return
		}
		for i, item := range node.Content {
			f.walk(item, t.Elem(), elementPath(path, i))
		}
	case reflect.Map:
		for _, entry := range mappingEntries(node) {
			f.walk(entry.value, t.Elem(), joinPath(path, entry.name))
		}
	case reflect.Struct:
		f.walkStruct(node, t, path)
	}
}

func (f *unknownFieldFinder) walkStruct(node *yaml.Node, t reflect.Type, path string) {
	fields := yamlFields(t)
	if fields == nil {
		return
	}
	types := make(map[string]reflect.Type, len(fields))
	names := make([]string, 0, len(fields))
	for _, field := range fields {
		types[field.name] = field.typ
		names = append(names, field.name)
	}
	for _, entry := range mappingEntries(node) {
		if typ, ok := types[entry.name]; ok {
			f.walk(entry.value, typ, joinPath(path, entry.name))
			continue
		}
		if path == "" && isTemplate(entry) {
			continue
		}
		if _, ok := f.reported[entry.key]; ok {
			continue
		}
		f.reported[entry.key] = struct{}{}
		f.issues = append(f.issues, Issue{
			Severity: SeverityWarning,
			Path:     joinPath(path, entry.name),
			Line:     entry.key.Line,
			Column:   entry.key.Column,
			Message:  unknownFieldMessage(entry.name),
			Hint:     utils.ClosestName(entry.name, names),
		})
	}
}

// isTemplate reports whether a top-level entry exists to be referenced from
// other places of the document.
func isTemplate(entry mappingEntry) bool {
	return strings.HasPrefix(entry.name, "x-") || definesAnchor(entry.key) || definesAnchor(entry.value)
}

func definesAnchor(node *yaml.Node) bool {
	return node.Anchor != "" || slices.ContainsFunc(node.Content, definesAnchor)
}

// containsStruct reports whether a value of type t can hold a struct whose keys
// are known, so that large lists of free-form maps are not walked for nothing.
func containsStruct(t reflect.Type) bool {
	for {
		t = indirectType(t)
		if decodesItself(t) {
			return false
		}
		switch t.Kind() {
		case reflect.Slice, reflect.Array, reflect.Map:
			t = t.Elem()
		default:
			return t.Kind() == reflect.Struct
		}
	}
}

func decodesItself(t reflect.Type) bool {
	if t == yamlNodeType {
		return true
	}
	pointer := reflect.PointerTo(t)
	return slices.ContainsFunc(selfDecodingTypes, pointer.Implements)
}

func indirectType(t reflect.Type) reflect.Type {
	for t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	return t
}

// unknownKeyReporter returns the callback that records keys ignored while the
// item at path, for example "proxies[7]", is decoded by common/structure.
func unknownKeyReporter(issues *issueCollector, path, name string) structure.UnusedKeyFunc {
	return func(reported, key string, known []string) {
		parent := path
		switch {
		case reported == "":
		case parent == "" || reported[0] == '[':
			parent += reported
		default:
			parent += "." + reported
		}
		issues.warn(joinPath(parent, key), name, utils.ClosestName(key, known), unknownFieldMessage(key))
	}
}

// unknownFieldMessage is shared by both ways to find an unknown field, because
// callers recognize the warning by its text.
func unknownFieldMessage(key string) string {
	return fmt.Sprintf("unknown field %q is ignored", key)
}

// logWarnings prints the warnings among issues, at most maxLoggedIssues of them
// followed by one line with the number left out.
func logWarnings(source string, issues []Issue) {
	total := 0
	for _, issue := range issues {
		if issue.Severity != SeverityWarning {
			continue
		}
		total++
		if total <= maxLoggedIssues {
			log.Warnln("%s", issue.Format(source))
		}
	}
	if total > maxLoggedIssues {
		summary := Issue{Severity: SeverityWarning, Message: fmt.Sprintf("%d more warning(s) not shown", total-maxLoggedIssues)}
		log.Warnln("%s", summary.Format(source))
	}
}
