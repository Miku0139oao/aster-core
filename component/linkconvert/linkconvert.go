// Package linkconvert implements the convert-links command, which turns share
// links into a proxies section or a complete configuration.
package linkconvert

import (
	"bytes"
	"cmp"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"math"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/Miku0139oao/aster-core/adapter"
	"github.com/Miku0139oao/aster-core/common/convert"
	"github.com/Miku0139oao/aster-core/common/yaml"
	"github.com/Miku0139oao/aster-core/log"
)

const (
	exitOK      = 0
	exitFailure = 1
	exitUsage   = 2
)

const usage = `Usage: aster-core convert-links [-profile] <file or ->

Converts share links, one per line or as a Base64 subscription, into the proxies
section of a configuration. Use - to read standard input, which keeps the links
out of the shell history.

The output contains credentials. Restrict who can read the file you save it to.

The last message counts nodes and skipped items, not lines. A mierus link becomes
one node for each port, and its valid ports are kept when others are invalid.

Options:
  -profile
        write a complete configuration instead of only the proxies section`

const (
	profileGroup = "PROXY"
	profilePort  = 7890
)

// builtinNames always exist, so a configuration cannot use them for a node.
var builtinNames = []string{"DIRECT", "REJECT", "REJECT-DROP", "PASS", "PASS-RULE", "COMPATIBLE", "GLOBAL"}

// unnamed matches the names the converter gives to links without one: an empty
// name first, then "-01", "-02" and so on.
var unnamed = regexp.MustCompile(`^(-[0-9]{2,})?$`)

// Run executes the command with the arguments that follow its name and returns
// the process exit code: 0 on success, 1 when a link could not be converted or
// an I/O error occurred, 2 on wrong usage. Only the YAML result is written to
// stdout. Messages go to stderr and never contain a link or a credential.
//
// The last message counts the nodes in the output and the "skipped" messages
// before it. Neither is a number of lines: a link that lists several ports
// becomes several nodes, and is also reported when only some ports are invalid.
func Run(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	report := func(format string, values ...any) {
		_, _ = fmt.Fprintf(stderr, format+"\n", values...)
	}

	flags := flag.NewFlagSet("convert-links", flag.ContinueOnError)
	// The messages of the flag package repeat the arguments, which may be links.
	flags.SetOutput(io.Discard)
	profile := flags.Bool("profile", false, "")
	err := flags.Parse(args)
	switch {
	case errors.Is(err, flag.ErrHelp):
		report("%s", usage)
		return exitOK
	case err != nil:
		report("convert-links: unknown or invalid option\n\n%s", usage)
		return exitUsage
	case flags.NArg() != 1:
		report("convert-links: expected exactly one source, got %d\n\n%s", flags.NArg(), usage)
		return exitUsage
	}

	buf, err := readSource(flags.Arg(0), stdin)
	if err != nil {
		report("convert-links: read source: %s", err)
		return exitFailure
	}

	// Outbounds may log while they are created. Logs go to standard output by
	// default, where they would end up in the configuration.
	level := log.Level()
	log.SetLevel(log.SILENT)
	defer log.SetLevel(level)

	// The error only repeats that there are no proxies.
	proxies, skippedLines, _ := convert.ConvertsV2RayWithReport(buf)
	for _, line := range skippedLines {
		if line.Scheme == "" {
			report("skipped line %d: %s", line.Line, line.Reason)
		} else {
			report("skipped line %d (%s): %s", line.Line, line.Scheme, line.Reason)
		}
	}
	skipped := len(skippedLines)

	reserved := slices.Clone(builtinNames)
	if *profile {
		reserved = append(reserved, profileGroup)
	}
	assignNames(proxies, reserved)

	nodes := make([]any, 0, len(proxies))
	names := make([]any, 0, len(proxies))
	for _, proxy := range proxies {
		proxy = normalizeProxy(proxy)
		node, err := buildNode(proxy)
		if err != nil {
			report("skipped node %q (%s): %s", proxy["name"], proxy["type"], convert.DescribeError(err, proxy))
			skipped++
			continue
		}
		if skipsCertVerify(proxy) {
			report("warning: node %q (%s) does not verify the server certificate (skip-cert-verify: true)", proxy["name"], proxy["type"])
		}
		nodes = append(nodes, node)
		names = append(names, proxy["name"])
	}

	if len(nodes) > 0 {
		output, err := encodeDocument(nodes, names, *profile)
		if err == nil {
			_, err = stdout.Write(output)
		}
		if err != nil {
			report("convert-links: write output: %s", withoutPath(err))
			return exitFailure
		}
	} else if skipped == 0 {
		report("convert-links: no share links found")
	}

	report("%d converted, %d skipped", len(nodes), skipped)
	if len(nodes) == 0 || skipped > 0 {
		return exitFailure
	}
	return exitOK
}

// readSource reads the file name, or stdin when name is "-". Its errors never
// contain name, which is a link when the user mistook the argument.
func readSource(name string, stdin io.Reader) ([]byte, error) {
	var (
		buf []byte
		err error
	)
	if name == "-" {
		buf, err = io.ReadAll(stdin)
	} else {
		buf, err = os.ReadFile(name)
	}
	if err != nil {
		if strings.Contains(name, "://") {
			return nil, errors.New("the argument is a link instead of a file, use - and pass links through standard input")
		}
		return nil, withoutPath(err)
	}
	// Some Windows editors add a byte order mark, which would hide the scheme of
	// the first link.
	return bytes.TrimPrefix(buf, []byte("\ufeff")), nil
}

// withoutPath returns the reason of a file error without the file name.
func withoutPath(err error) error {
	var pathErr *fs.PathError
	if errors.As(err, &pathErr) {
		return pathErr.Err
	}
	return err
}

// assignNames gives every proxy a unique name that is not reserved. Links
// without a name are called <type>-<number>. Names chosen by the user are kept
// whenever possible, so generated names avoid all of them.
func assignNames(proxies []map[string]any, reserved []string) {
	used := make(map[string]bool, len(reserved)+len(proxies))
	for _, name := range reserved {
		used[name] = true
	}
	taken := maps.Clone(used)
	for _, proxy := range proxies {
		if name := linkName(proxy); name != "" {
			taken[name] = true
		}
	}

	numbers := make(map[string]int)
	generate := func(format, base string) string {
		for {
			numbers[base]++
			name := fmt.Sprintf(format, base, numbers[base])
			if !taken[name] {
				taken[name] = true
				return name
			}
		}
	}
	for _, proxy := range proxies {
		name := linkName(proxy)
		if name == "" {
			name = generate("%s-%d", fmt.Sprint(proxy["type"]))
		} else if used[name] {
			name = generate("%s-%02d", name)
		}
		used[name] = true
		proxy["name"] = name
	}
}

// linkName returns the name given by the link, or an empty string.
func linkName(proxy map[string]any) string {
	name, _ := proxy["name"].(string)
	if unnamed.MatchString(strings.TrimSpace(name)) {
		return ""
	}
	return name
}

// normalizeProxy returns a copy of proxy the way it is written to the output.
func normalizeProxy(proxy map[string]any) map[string]any {
	result := make(map[string]any, len(proxy))
	for key, value := range proxy {
		if value = normalize(value); value != nil {
			result[key] = value
		}
	}
	if text, ok := result["port"].(string); ok {
		if port, err := strconv.Atoi(text); err == nil {
			result["port"] = port
		}
	}
	// The option is mandatory, but the cipher none works without a password.
	if _, ok := result["password"]; !ok && result["type"] == "ss" {
		result["password"] = ""
	}
	return result
}

// normalize drops empty strings and the containers that are empty without them.
// It returns nil when nothing is left.
func normalize(value any) any {
	switch value := value.(type) {
	case string:
		if value == "" {
			return nil
		}
	case float64: // numbers of a JSON link
		if value == math.Trunc(value) && math.Abs(value) < 1<<53 {
			return int64(value)
		}
	case []string:
		items := make([]any, 0, len(value))
		for _, item := range value {
			items = append(items, item)
		}
		return normalize(items)
	case []any:
		items := make([]any, 0, len(value))
		for _, item := range value {
			if item = normalize(item); item != nil {
				items = append(items, item)
			}
		}
		if len(items) == 0 {
			return nil
		}
		return items
	case map[string]any:
		result := make(map[string]any, len(value))
		for key, item := range value {
			if item = normalize(item); item != nil {
				result[key] = item
			}
		}
		if len(result) == 0 {
			return nil
		}
		return result
	}
	return value
}

// buildNode encodes proxy and checks that the outbound accepts the encoded form.
// It removes the options the outbound ignores from proxy, because a
// configuration that contains them is reported as having unknown fields.
func buildNode(proxy map[string]any) (*yaml.Node, error) {
	node, err := encodeProxy(proxy)
	if err != nil {
		return nil, err
	}
	buf, err := yaml.Marshal(node)
	if err != nil {
		return nil, err
	}
	var mapping map[string]any
	if err = yaml.Unmarshal(buf, &mapping); err != nil {
		return nil, err
	}
	var ignored []string
	parsed, err := adapter.ParseProxy(mapping, adapter.WithUnusedKeyReporter(func(path, key string, _ []string) {
		if path == "" {
			ignored = append(ignored, key)
		}
	}))
	if err != nil {
		return nil, err
	}
	_ = parsed.Close()
	if len(ignored) == 0 {
		return node, nil
	}
	for _, key := range ignored {
		delete(proxy, key)
	}
	return encodeProxy(proxy)
}

func encodeProxy(proxy map[string]any) (*yaml.Node, error) {
	return encodeMapping(proxy, "name", "type", "server", "port")
}

func encodeDocument(nodes, names []any, profile bool) ([]byte, error) {
	document := map[string]any{"proxies": nodes}
	if profile {
		group, err := encodeMapping(map[string]any{
			"name":    profileGroup,
			"type":    "select",
			"proxies": names,
		}, "name", "type")
		if err != nil {
			return nil, err
		}
		document["mixed-port"] = profilePort
		document["allow-lan"] = false
		document["proxy-groups"] = []any{group}
		document["rules"] = []any{"MATCH," + profileGroup}
	}
	root, err := encodeMapping(document, "mixed-port", "allow-lan", "proxies", "proxy-groups", "rules")
	if err != nil {
		return nil, err
	}
	return yaml.Marshal(root)
}

// encodeMapping encodes the keys listed in first in that order, followed by the
// others in alphabetical order.
func encodeMapping(mapping map[string]any, first ...string) (*yaml.Node, error) {
	rank := func(key string) int {
		if index := slices.Index(first, key); index >= 0 {
			return index
		}
		return len(first)
	}
	keys := slices.SortedFunc(maps.Keys(mapping), func(a, b string) int {
		return cmp.Or(cmp.Compare(rank(a), rank(b)), cmp.Compare(a, b))
	})

	node := &yaml.Node{Kind: yaml.MappingNode}
	for _, key := range keys {
		value, err := encodeValue(mapping[key])
		if err != nil {
			return nil, err
		}
		keyNode := &yaml.Node{}
		keyNode.SetString(key)
		node.Content = append(node.Content, keyNode, value)
	}
	return node, nil
}

func encodeValue(value any) (*yaml.Node, error) {
	switch value := value.(type) {
	case *yaml.Node:
		return value, nil
	case string:
		node := &yaml.Node{}
		node.SetString(value)
		return node, nil
	case []any:
		node := &yaml.Node{Kind: yaml.SequenceNode}
		for _, item := range value {
			itemNode, err := encodeValue(item)
			if err != nil {
				return nil, err
			}
			node.Content = append(node.Content, itemNode)
		}
		return node, nil
	case map[string]any:
		return encodeMapping(value)
	default:
		node := &yaml.Node{}
		if err := node.Encode(value); err != nil {
			return nil, err
		}
		return node, nil
	}
}

// skipsCertVerify reports whether value enables skip-cert-verify at any depth.
func skipsCertVerify(value any) bool {
	switch value := value.(type) {
	case []any:
		return slices.ContainsFunc(value, skipsCertVerify)
	case map[string]any:
		for key, item := range value {
			if (key == "skip-cert-verify" && item == true) || skipsCertVerify(item) {
				return true
			}
		}
	}
	return false
}
