package config

import (
	"fmt"
	"net/netip"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/Miku0139oao/aster-core/common/orderedmap"
	"github.com/Miku0139oao/aster-core/common/utils"
	"github.com/Miku0139oao/aster-core/common/yaml"
	"github.com/Miku0139oao/aster-core/component/process"
	"github.com/Miku0139oao/aster-core/component/trafficcontrol"
	C "github.com/Miku0139oao/aster-core/constant"
	LC "github.com/Miku0139oao/aster-core/listener/config"
	"github.com/Miku0139oao/aster-core/log"
	T "github.com/Miku0139oao/aster-core/tunnel"
)

// The values of "type" in each section. Where two of them are equally close to a
// misspelled one, the first is suggested.
var (
	proxyTypes = []string{
		"ss", "ssr", "socks5", "http", "vmess", "vless", "snell", "trojan", "hysteria2", "hysteria",
		"wireguard", "tuic", "tsubasa", "shadowquic", "gost-relay", "direct", "dns", "reject", "rematch",
		"ssh", "mieru", "anytls", "sudoku", "masque", "trusttunnel", "openvpn", "tailscale",
	}
	proxyGroupTypes = []string{"select", "url-test", "fallback", "load-balance"}
	providerTypes   = []string{"http", "file", "inline"}
	listenerTypes   = []string{
		"socks", "http", "tproxy", "redir", "mixed", "tunnel", "tun", "shadowsocks", "snell", "vmess", "vless",
		"trojan", "hysteria2", "hysteria2-realm", "tuic", "shadowquic", "anytls", "mieru", "sudoku", "trusttunnel",
	}
)

// namedSections are the sections whose items are referred to by name from other
// places. types is nil when the items have no type.
var namedSections = []struct {
	name  string
	kind  string
	types []string
}{
	{"proxies", kindProxy, proxyTypes},
	{"proxy-groups", kindProxy, proxyGroupTypes},
	{"proxy-providers", kindProxyProvider, providerTypes},
	{"rule-providers", kindRuleProvider, providerTypes},
	{"listeners", kindListener, listenerTypes},
	{"sub-rules", kindSubRule, nil},
}

// enumValues lists the values each type accepts, in the order they are shown.
var enumValues = map[reflect.Type][]string{
	reflect.TypeFor[log.LogLevel]():            {"silent", "error", "warning", "info", "debug"},
	reflect.TypeFor[T.TunnelMode]():            {"rule", "global", "direct"},
	reflect.TypeFor[process.FindProcessMode](): {"strict", "always", "off"},
	reflect.TypeFor[C.DNSMode]():               {"normal", "fake-ip", "redir-host"},
	reflect.TypeFor[C.FilterMode]():            {"blacklist", "whitelist", "rule"},
	reflect.TypeFor[C.TUNStack]():              {"gvisor", "system", "mixed", "mips"},
}

// tunnelFields has the fields of a tunnel without the method that decodes it.
type tunnelFields LC.Tunnel

var (
	rawConfigType    = reflect.TypeFor[RawConfig]()
	anyType          = reflect.TypeFor[any]()
	orderedMapType   = reflect.TypeFor[orderedmap.OrderedMap[string, any]]()
	tunnelType       = reflect.TypeFor[LC.Tunnel]()
	tunnelFieldsType = reflect.TypeFor[tunnelFields]()
	bitRateType      = reflect.TypeFor[trafficcontrol.BitRate]()
	byteSizeType     = reflect.TypeFor[trafficcontrol.ByteSize]()
	prefixType       = reflect.TypeFor[netip.Prefix]()
	addrType         = reflect.TypeFor[netip.Addr]()
)

// Check parses buf like Parse but keeps going after an error, so that one run
// reports every independent problem. Issues are sorted by their position in the
// document. The returned configuration is nil when any issue has error severity.
//
// Like Parse it changes live general settings for the duration of the call and
// needs hub/executor linked into the program. Use executor.CheckBytes where a
// configuration may be applied at the same time.
func Check(buf []byte) (*Config, []Issue) {
	rawCfg, node, err := unmarshalRawConfig(buf)
	if node == nil {
		return nil, []Issue{unreadableIssue(err)}
	}

	issues := &issueCollector{keepGoing: true, issues: findUnknownFields(node, rawConfigType, "")}
	repairer := newDocumentRepairer()
	if err != nil {
		rawCfg = repairer.decode(node, err)
		issues.issues = append(issues.issues, repairer.issues...)
		if rawCfg == nil {
			issues.resolve(node)
			return nil, issues.issues
		}
		markDefinedNames(issues, node)
	}

	found := len(issues.issues)
	cfg, err := parseRawConfig(rawCfg, issues)
	if err != nil {
		issues.add(SeverityError, "", "", "", err.Error())
	}
	parsed := repairer.inDocument(issues.issues[found:], node)
	issues.issues = append(issues.issues[:found:found], parsed...)
	issues.resolve(node)

	if slices.ContainsFunc(issues.issues, func(issue Issue) bool { return issue.Severity == SeverityError }) {
		return nil, issues.issues
	}
	return cfg, issues.issues
}

// unreadableIssue describes a document that cannot be decrypted or is not YAML.
func unreadableIssue(err error) Issue {
	line, message := splitDecodeError(err)
	if strings.HasPrefix(err.Error(), "yaml: ") {
		message = "invalid YAML: " + message
	}
	return Issue{Severity: SeverityError, Line: line, Message: message}
}

var (
	decodeErrorPrefix = regexp.MustCompile(`^(?:yaml: )?(?:unmarshal errors:\s+)?(?:line (\d+): )?`)
	decodeErrorValue  = regexp.MustCompile("(?s) `.*?`( into | as a )")
)

// splitDecodeError returns the line and the text of the first problem in an
// error of the YAML decoder. The text it quotes from the document is removed,
// because that may be a password. line is zero when the error does not have one.
func splitDecodeError(err error) (line int, message string) {
	message = decodeErrorValue.ReplaceAllString(err.Error(), "$1")
	prefix := decodeErrorPrefix.FindStringSubmatch(message)
	line, _ = strconv.Atoi(prefix[1])
	message, _, _ = strings.Cut(message[len(prefix[0]):], "\n")
	return line, message
}

// markDefinedNames marks everything the document gives a name as failed. When a
// part of the document cannot be decoded, the parser does not know the names in
// it, and references to them are not a second problem. The mark has no effect on
// items that do exist.
func markDefinedNames(issues *issueCollector, root *yaml.Node) {
	root = documentRoot(root)
	mark := func(key string, value *yaml.Node) {
		for _, section := range namedSections {
			if section.name != key {
				continue
			}
			for _, name := range definedNames(value) {
				issues.markFailed(section.kind, name)
			}
		}
	}
	for _, entry := range mappingEntries(root) {
		mark(entry.name, entry.value)
	}
	// The entries above leave out a section that is written a second time.
	for i := 0; i+1 < len(root.Content); i += 2 {
		mark(root.Content[i].Value, root.Content[i+1])
	}
}

// definedNames returns the names of the items in a section, which does not need
// to have the right shape: a list may be written as a mapping and the other way
// around.
func definedNames(section *yaml.Node) []string {
	section = resolveAlias(section)
	items := []*yaml.Node{section}
	if section.Kind == yaml.SequenceNode {
		items = section.Content
	}
	var names []string
	for _, item := range items {
		item = resolveAlias(item)
		if item.Kind == yaml.ScalarNode {
			names = append(names, item.Value)
			continue
		}
		if name := nodeAt(item, "name"); name != nil && name.Kind == yaml.ScalarNode {
			names = append(names, name.Value)
			continue
		}
		for _, entry := range mappingEntries(item) {
			names = append(names, entry.name)
		}
	}
	return names
}

// nameUnknownType makes an error about the type of an item point at the type and
// adds the closest valid one.
func nameUnknownType(issue *Issue, root *yaml.Node) {
	for _, section := range namedSections {
		rest, ok := strings.CutPrefix(issue.Path, section.name)
		if !ok || rest == "" || (rest[0] != '.' && rest[0] != '[') || section.types == nil {
			continue
		}
		path := issue.Path + ".type"
		node := nodeAt(root, path)
		if node == nil || node.Kind != yaml.ScalarNode || slices.Contains(section.types, node.Value) {
			return
		}
		// An item with an unknown type can be rejected for another reason first.
		if !strings.Contains(issue.Message, "type") || !strings.Contains(issue.Message, node.Value) {
			return
		}
		issue.Path = path
		issue.Hint = utils.ClosestName(node.Value, section.types)
		return
	}
}

// documentRepairer decodes a document that has invalid values. It records an
// issue for each of them and leaves them out, so that they keep their default
// and everything else can still be checked. The document itself is not changed,
// because the positions of later issues are looked up in it.
type documentRepairer struct {
	issues []Issue
	// incomplete holds the paths of the values that are left out.
	incomplete []string
	// removed holds the list elements that are left out.
	removed map[*yaml.Node]struct{}
	// repaired holds the result for each invalid value. One that is used in many
	// places through an alias only has to be corrected once.
	repaired map[repairKey]*yaml.Node
	// active holds the values being repaired, to notice an anchor that contains
	// itself.
	active map[*yaml.Node]struct{}
}

type repairKey struct {
	node *yaml.Node
	typ  reflect.Type
}

func newDocumentRepairer() *documentRepairer {
	return &documentRepairer{
		removed:  make(map[*yaml.Node]struct{}),
		repaired: make(map[repairKey]*yaml.Node),
		active:   make(map[*yaml.Node]struct{}),
	}
}

// decode returns the configuration in a document that the decoder rejected with
// err, or nil when nothing of it can be used. At least one issue is recorded.
func (r *documentRepairer) decode(root *yaml.Node, err error) *RawConfig {
	repaired := r.repair(documentRoot(root), rawConfigType, "")
	if repaired == nil {
		return nil
	}
	rawCfg := DefaultRawConfig()
	if again := repaired.Decode(rawCfg); again != nil {
		err, rawCfg = again, nil
	}
	if rawCfg == nil || len(r.issues) == 0 {
		// Every part is valid on its own, but not all of them together.
		line, message := splitDecodeError(err)
		r.issues = append(r.issues, Issue{Severity: SeverityError, Line: line, Message: message})
	}
	return rawCfg
}

// repair returns what is left of node when everything that cannot be decoded
// into t is taken out: node itself if it is valid, a changed copy, or nil.
func (r *documentRepairer) repair(node *yaml.Node, t reflect.Type, path string) *yaml.Node {
	t = indirectType(t)
	target := resolveAlias(node)
	key := repairKey{target, t}
	if repaired, ok := r.repaired[key]; ok {
		r.incomplete = append(r.incomplete, path)
		return repaired
	}
	if _, ok := r.active[target]; ok {
		r.leaveOut(node, path, fmt.Sprintf("anchor %q contains itself", target.Anchor), "")
		return nil
	}
	if tryDecode(node, t) == nil {
		return node
	}

	r.active[target] = struct{}{}
	repaired := r.repairValue(target, t, path)
	delete(r.active, target)
	r.repaired[key] = repaired
	return repaired
}

func (r *documentRepairer) repairValue(node *yaml.Node, t reflect.Type, path string) *yaml.Node {
	types, hasEntries := entryTypesOf(t)
	element := elementTypeOf(t)

	var repaired *yaml.Node
	switch {
	case node.Kind == yaml.MappingNode && hasEntries:
		repaired = r.repairMapping(node, t, types, path)
	case node.Kind == yaml.SequenceNode && element != nil:
		repaired = r.repairSequence(node, element, path)
	default:
		message, hint := describeMismatch(node, t)
		if node.Kind == yaml.ScalarNode && t.Kind() == reflect.Slice {
			// A single value in place of a list is what the only element should be.
			list := &yaml.Node{Kind: yaml.SequenceNode, Tag: "!!seq", Content: []*yaml.Node{node}}
			if tryDecode(list, t) == nil {
				r.report(node, path, message, hint)
				return list
			}
		}
		r.leaveOut(node, path, message, hint)
		return nil
	}

	if err := tryDecode(repaired, t); err != nil {
		_, message := splitDecodeError(err)
		r.leaveOut(node, path, message, "")
		return nil
	}
	return repaired
}

func (r *documentRepairer) repairMapping(node *yaml.Node, t reflect.Type, types entryTypes, path string) *yaml.Node {
	// An ordered map takes the entries as they are written, without looking for
	// repeated keys and merge keys.
	ordered := t == orderedMapType

	content := make([]*yaml.Node, 0, len(node.Content))
	lines := make(map[string]int, len(node.Content)/2)
	var merge []*yaml.Node
	for i := 0; i+1 < len(node.Content); i += 2 {
		key, value := node.Content[i], node.Content[i+1]
		scalar := resolveAlias(key)
		if scalar.Kind != yaml.ScalarNode {
			r.leaveOut(key, path, "a key has to be plain text", "")
			continue
		}
		name := scalar.Value
		if !ordered {
			if line, ok := lines[name]; ok {
				r.report(key, joinPath(path, name), fmt.Sprintf("the key %q is already defined at line %d", name, line), "")
				continue
			}
			lines[name] = key.Line
			if isMergeKey(key) {
				merge = []*yaml.Node{key, value}
				continue
			}
		}

		typ := types.of(name)
		if typ == nil { // an unknown field, which the decoder ignores
			content = append(content, key, value)
			continue
		}
		if repaired := r.repair(value, typ, joinPath(path, name)); repaired != nil {
			content = append(content, key, repaired)
		}
	}

	if merge != nil {
		// A merged value does not matter when the mapping has its own, so the merge
		// is judged together with the other entries.
		if tryDecode(withContent(node, append(slices.Clone(content), merge...)), t) != nil {
			merge[1] = r.repairMerge(merge[1], t, path)
		}
		if merge[1] != nil {
			content = append(content, merge...)
		}
	}
	return withContent(node, content)
}

// repairMerge is repair for the value of a merge key in the mapping at path.
func (r *documentRepairer) repairMerge(value *yaml.Node, t reflect.Type, path string) *yaml.Node {
	if value.Kind != yaml.SequenceNode {
		return r.repairMergeSource(value, t, path)
	}
	sources := make([]*yaml.Node, 0, len(value.Content))
	for _, source := range value.Content {
		if repaired := r.repairMergeSource(source, t, path); repaired != nil {
			sources = append(sources, repaired)
		}
	}
	return withContent(value, sources)
}

func (r *documentRepairer) repairMergeSource(source *yaml.Node, t reflect.Type, path string) *yaml.Node {
	if resolveAlias(source).Kind != yaml.MappingNode {
		r.leaveOut(source, path, "a merge key needs a mapping or a list of mappings", "")
		return nil
	}
	return r.repair(source, t, path)
}

func (r *documentRepairer) repairSequence(node *yaml.Node, element reflect.Type, path string) *yaml.Node {
	content := make([]*yaml.Node, 0, len(node.Content))
	for i, item := range node.Content {
		repaired := r.repair(item, element, elementPath(path, i))
		if repaired == nil {
			r.removed[item] = struct{}{}
			continue
		}
		content = append(content, repaired)
	}
	return withContent(node, content)
}

// leaveOut is report for a value that is missing in the result.
func (r *documentRepairer) leaveOut(node *yaml.Node, path, message, hint string) {
	r.report(node, path, message, hint)
	r.incomplete = append(r.incomplete, path)
}

func (r *documentRepairer) report(node *yaml.Node, path, message, hint string) {
	r.issues = append(r.issues, Issue{
		Severity: SeverityError,
		Path:     path,
		Line:     node.Line,
		Column:   node.Column,
		Message:  message,
		Hint:     hint,
	})
}

// inDocument returns the issues of the parser as they apply to the document. The
// parser counts list elements without those the decoder left out. It also
// complains about values that are only missing because they are invalid.
func (r *documentRepairer) inDocument(issues []Issue, root *yaml.Node) []Issue {
	indexes := make(map[string][]int)
	r.listIndexes(documentRoot(root), rawConfigType, "", indexes)

	kept := make([]Issue, 0, len(issues))
	for _, issue := range issues {
		issue.Path = documentPath(issue.Path, indexes)
		if issue.Severity == SeverityError {
			if r.isIncomplete(issue.Path) {
				continue
			}
			nameUnknownType(&issue, root)
		}
		kept = append(kept, issue)
	}
	return kept
}

// isIncomplete reports whether the value at path, or a part of it, is left out.
func (r *documentRepairer) isIncomplete(path string) bool {
	return path != "" && slices.ContainsFunc(r.incomplete, func(missing string) bool {
		rest, ok := strings.CutPrefix(missing, path)
		return ok && endsPart(rest)
	})
}

// listIndexes finds the lists that lost elements while they were decoded. For
// the path of such a list, indexes gets the position in the document of every
// element that is left. Besides invalid elements the decoder drops empty ones,
// unless their type has a nil value.
func (r *documentRepairer) listIndexes(node *yaml.Node, t reflect.Type, path string, indexes map[string][]int) {
	node, t = resolveAlias(node), indirectType(t)
	if node == nil {
		return
	}
	switch node.Kind {
	case yaml.SequenceNode:
		element := elementTypeOf(t)
		if element == nil {
			return
		}
		kept := make([]int, 0, len(node.Content))
		for i, item := range node.Content {
			if _, ok := r.removed[item]; ok || (item.ShortTag() == "!!null" && !hasNil(element)) {
				continue
			}
			kept = append(kept, i)
			if element != anyType { // the parser never points into free-form lists
				r.listIndexes(item, element, elementPath(path, i), indexes)
			}
		}
		if len(kept) < len(node.Content) {
			indexes[path] = kept
		}
	case yaml.MappingNode:
		types, ok := entryTypesOf(t)
		if !ok || t == anyType {
			return
		}
		for _, entry := range mappingEntries(node) {
			if typ := types.of(entry.name); typ != nil {
				r.listIndexes(entry.value, typ, joinPath(path, entry.name), indexes)
			}
		}
	}
}

// documentPath replaces the list indexes in path as described by indexes.
func documentPath(path string, indexes map[string][]int) string {
	if len(indexes) == 0 {
		return path
	}
	for i := 0; i < len(path); i++ {
		if path[i] != '[' {
			continue
		}
		kept, ok := indexes[path[:i]]
		if !ok {
			continue
		}
		number, rest, ok := strings.Cut(path[i+1:], "]")
		if !ok {
			continue
		}
		index, err := strconv.Atoi(number)
		if err != nil || index < 0 || index >= len(kept) {
			continue
		}
		path = elementPath(path[:i], kept[index]) + rest
	}
	return path
}

// entryTypes holds the types the entries of a mapping are decoded into.
type entryTypes struct {
	fields map[string]reflect.Type
	// other is the type for every key that is not in fields, nil when such an
	// entry is ignored.
	other reflect.Type
}

func (e entryTypes) of(key string) reflect.Type {
	if t, ok := e.fields[key]; ok {
		return t
	}
	return e.other
}

// entryTypesOf returns false when t cannot be decoded from a mapping or nothing
// is known about the entries.
func entryTypesOf(t reflect.Type) (entryTypes, bool) {
	switch {
	case t == orderedMapType:
		return entryTypes{other: anyType}, true
	case t == tunnelType:
		t = tunnelFieldsType
	case decodesItself(t):
		return entryTypes{}, false
	}
	switch t.Kind() {
	case reflect.Interface:
		return entryTypes{other: t}, true
	case reflect.Map:
		return entryTypes{other: t.Elem()}, true
	case reflect.Struct:
		fields := yamlFields(t)
		if fields == nil {
			return entryTypes{}, false
		}
		types := make(map[string]reflect.Type, len(fields))
		for _, field := range fields {
			types[field.name] = field.typ
		}
		return entryTypes{fields: types}, true
	default:
		return entryTypes{}, false
	}
}

// elementTypeOf returns the type the elements of a list are decoded into, or nil
// when t cannot be decoded from a list.
func elementTypeOf(t reflect.Type) reflect.Type {
	if decodesItself(t) {
		return nil
	}
	switch t.Kind() {
	case reflect.Interface:
		return t
	case reflect.Slice:
		return t.Elem()
	default:
		return nil
	}
}

// hasNil reports whether the decoder keeps an empty list element of type t.
func hasNil(t reflect.Type) bool {
	switch t.Kind() {
	case reflect.Interface, reflect.Pointer, reflect.Map, reflect.Slice:
		return true
	default:
		return false
	}
}

func tryDecode(node *yaml.Node, t reflect.Type) error {
	return node.Decode(reflect.New(t).Interface())
}

func withContent(node *yaml.Node, content []*yaml.Node) *yaml.Node {
	changed := *node
	changed.Content = content
	return &changed
}

// describeMismatch explains why node cannot be decoded into t. The value is only
// part of the message where it cannot be a secret.
func describeMismatch(node *yaml.Node, t reflect.Type) (message, hint string) {
	if values, ok := enumValues[t]; ok {
		expected := strings.Join(values, ", ")
		if node.Kind != yaml.ScalarNode {
			return fmt.Sprintf("expected one of %s, found %s", expected, describeNode(node)), ""
		}
		return fmt.Sprintf("invalid value %q (expected %s)", node.Value, expected), utils.ClosestName(node.Value, values)
	}

	if node.Kind == yaml.ScalarNode {
		var err error
		switch {
		case t == bitRateType:
			_, err = trafficcontrol.ParseBitRate(node.Value)
		case t == byteSizeType:
			_, err = trafficcontrol.ParseByteSize(node.Value)
		case t == tunnelType, t.Kind() == reflect.Interface:
			err = tryDecode(node, t)
		}
		if err != nil {
			_, message = splitDecodeError(err)
			return message, ""
		}
		if isInteger(t) && isNumber(node) {
			return fmt.Sprintf("expected %s, found a number that is out of range", describeType(t)), ""
		}
	}
	return fmt.Sprintf("expected %s, found %s", describeType(t), describeNode(node)), ""
}

func describeType(t reflect.Type) string {
	switch t {
	case prefixType:
		return "an IP prefix such as 192.168.0.0/16"
	case addrType:
		return "an IP address"
	case tunnelType:
		return "a mapping or text such as tcp/udp,127.0.0.1:6553,1.1.1.1:53"
	case orderedMapType:
		return "a mapping"
	}
	switch t.Kind() {
	case reflect.Bool:
		return "true or false"
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		return "a whole number"
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		if t.Bits() < 64 {
			return fmt.Sprintf("a whole number from 0 to %d", uint64(1)<<t.Bits()-1)
		}
		return "a whole number that is not negative"
	case reflect.String:
		return "text"
	case reflect.Slice:
		return "a list"
	case reflect.Map, reflect.Struct:
		return "a mapping"
	default:
		return "a different value"
	}
}

func describeNode(node *yaml.Node) string {
	switch node.Kind {
	case yaml.MappingNode:
		return "a mapping"
	case yaml.SequenceNode:
		return "a list"
	}
	if isNumber(node) {
		return "a number"
	}
	switch node.ShortTag() {
	case "!!bool":
		return "true or false"
	case "!!null":
		return "nothing"
	default:
		return "text"
	}
}

func isInteger(t reflect.Type) bool {
	switch t.Kind() {
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64,
		reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		return true
	default:
		return false
	}
}

func isNumber(node *yaml.Node) bool {
	tag := node.ShortTag()
	return tag == "!!int" || tag == "!!float"
}
