package provider

import (
	"fmt"
	"reflect"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/Miku0139oao/aster-core/common/structure"
	"github.com/Miku0139oao/aster-core/component/resource"
	C "github.com/Miku0139oao/aster-core/constant"
	P "github.com/Miku0139oao/aster-core/constant/provider"
	"github.com/Miku0139oao/aster-core/rules/common"
)

const maxReusableRuleProviders = 256

// ruleProviderFingerprint captures every input that affects a file/http rule
// provider's parsed strategy and fetch behavior. Providers with an identical
// fingerprint can be reused across config reloads instead of re-reading and
// re-parsing unchanged rule sets (and without restarting their watcher).
type ruleProviderFingerprint struct {
	name         string
	typ          string
	behavior     P.RuleBehavior
	format       P.RuleFormat
	path         string
	url          string
	proxy        string
	header       string
	pathInBundle string
	interval     int
	sizeLimit    int64
	payload      string
	parse        uintptr
	// parseKey identifies state captured by the parse function (for example
	// candidate geodata settings bound during configuration parsing), so a
	// provider is not reused with a parser bound to different state.
	parseKey string
}

type reusableRuleProviderEntry struct {
	provider *RuleSetProvider
	lastUsed time.Time
	seq      uint64
}

var (
	reusableRuleProvidersMu sync.Mutex
	reusableRuleProviders   = make(map[ruleProviderFingerprint]*reusableRuleProviderEntry)
	reusableRuleProviderSeq uint64
)

func canonicalProviderHeader(header map[string][]string) string {
	if len(header) == 0 {
		return ""
	}
	keys := make([]string, 0, len(header))
	for key := range header {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	var b strings.Builder
	for _, key := range keys {
		b.WriteString(key)
		b.WriteByte(0)
		for _, value := range header[key] {
			b.WriteString(value)
			b.WriteByte(0)
		}
		b.WriteByte(1)
	}
	return b.String()
}

func lookupReusableRuleProvider(fp ruleProviderFingerprint) *RuleSetProvider {
	reusableRuleProvidersMu.Lock()
	defer reusableRuleProvidersMu.Unlock()
	entry, ok := reusableRuleProviders[fp]
	if !ok {
		return nil
	}
	if entry.provider == nil || entry.provider.closed.Load() {
		delete(reusableRuleProviders, fp)
		return nil
	}
	reusableRuleProviderSeq++
	entry.lastUsed = time.Now()
	entry.seq = reusableRuleProviderSeq
	return entry.provider
}

func registerReusableRuleProvider(fp ruleProviderFingerprint, provider P.RuleProvider) {
	rp, ok := provider.(*RuleSetProvider)
	if !ok || rp == nil {
		return
	}
	reusableRuleProvidersMu.Lock()
	defer reusableRuleProvidersMu.Unlock()
	if len(reusableRuleProviders) >= maxReusableRuleProviders {
		var oldestKey ruleProviderFingerprint
		var oldestSeq uint64
		found := false
		for key, entry := range reusableRuleProviders {
			if !found || entry.seq < oldestSeq {
				oldestKey, oldestSeq, found = key, entry.seq, true
			}
		}
		if found {
			delete(reusableRuleProviders, oldestKey)
		}
	}
	reusableRuleProviderSeq++
	reusableRuleProviders[fp] = &reusableRuleProviderEntry{
		provider: rp,
		lastUsed: time.Now(),
		seq:      reusableRuleProviderSeq,
	}
}

// RetainReusableRuleProviders drops registry entries for providers that are no
// longer part of the active rule-provider configuration, so removed or replaced
// providers are not kept alive (with their watchers and parsed strategies)
// until LRU eviction. Providers still present in providers are kept.
func RetainReusableRuleProviders(providers map[string]P.RuleProvider) {
	live := make(map[*RuleSetProvider]struct{}, len(providers))
	for _, provider := range providers {
		if rp, ok := provider.(*RuleSetProvider); ok && rp != nil {
			live[rp] = struct{}{}
		}
	}
	reusableRuleProvidersMu.Lock()
	for key, entry := range reusableRuleProviders {
		if _, ok := live[entry.provider]; !ok {
			delete(reusableRuleProviders, key)
		}
	}
	reusableRuleProvidersMu.Unlock()
}

func releaseReusableRuleProvider(rp *RuleSetProvider) {
	reusableRuleProvidersMu.Lock()
	defer reusableRuleProvidersMu.Unlock()
	for key, entry := range reusableRuleProviders {
		if entry.provider == rp {
			delete(reusableRuleProviders, key)
		}
	}
}

type ruleProviderSchema struct {
	Type         string              `provider:"type"`
	Behavior     string              `provider:"behavior"`
	Path         string              `provider:"path,omitempty"`
	URL          string              `provider:"url,omitempty"`
	Proxy        string              `provider:"proxy,omitempty"`
	Format       string              `provider:"format,omitempty"`
	Interval     int                 `provider:"interval,omitempty"`
	SizeLimit    int64               `provider:"size-limit,omitempty"`
	Payload      []string            `provider:"payload,omitempty"`
	Header       map[string][]string `provider:"header,omitempty"`
	PathInBundle string              `provider:"path-in-bundle,omitempty"`
}

type parseOption struct {
	onUnusedKey structure.UnusedKeyFunc
}

// ParseOption customizes ParseRuleProvider.
type ParseOption func(opt *parseOption)

// WithUnusedKeyReporter reports configuration keys the provider ignores.
func WithUnusedKeyReporter(report structure.UnusedKeyFunc) ParseOption {
	return func(opt *parseOption) {
		opt.onUnusedKey = report
	}
}

func ParseRuleProvider(name string, mapping map[string]any, parse common.ParseRuleFunc, makeBundleFile func(pathInBundle string) resource.BundleFile, options ...ParseOption) (P.RuleProvider, error) {
	return parseRuleProvider(name, mapping, parse, "", makeBundleFile, options...)
}

// ParseRuleProviderWithParseKey is like ParseRuleProvider but includes parseKey
// in the provider reuse fingerprint. Callers that bind the parse function to
// configuration state (for example candidate geodata settings while parsing a
// config) pass a key describing that state so providers parsed with different
// state are not reused.
func ParseRuleProviderWithParseKey(name string, mapping map[string]any, parse common.ParseRuleFunc, parseKey string, makeBundleFile func(pathInBundle string) resource.BundleFile, options ...ParseOption) (P.RuleProvider, error) {
	return parseRuleProvider(name, mapping, parse, parseKey, makeBundleFile, options...)
}

func parseRuleProvider(name string, mapping map[string]any, parse common.ParseRuleFunc, parseKey string, makeBundleFile func(pathInBundle string) resource.BundleFile, options ...ParseOption) (P.RuleProvider, error) {
	opt := parseOption{}
	for _, o := range options {
		o(&opt)
	}
	schema := &ruleProviderSchema{}
	decoder := structure.NewDecoder(structure.Option{TagName: "provider", WeaklyTypedInput: true, OnUnusedKey: opt.onUnusedKey})
	if err := decoder.Decode(mapping, schema); err != nil {
		return nil, err
	}
	if schema.Interval < 0 || schema.SizeLimit < 0 {
		return nil, fmt.Errorf("rule provider interval and size-limit cannot be negative")
	}
	behavior, err := P.ParseBehavior(schema.Behavior)
	if err != nil {
		return nil, err
	}
	format, err := P.ParseRuleFormat(schema.Format)
	if err != nil {
		return nil, err
	}

	if schema.Type == "inline" {
		return NewInlineProvider(name, behavior, schema.Payload, parse), nil
	}

	var resolvedPath string
	switch schema.Type {
	case "file":
		resolvedPath = C.Path.Resolve(schema.Path)
		if !C.Path.IsSafePath(resolvedPath) {
			return nil, C.Path.ErrNotSafePath(resolvedPath)
		}
	case "http":
		resolvedPath = C.Path.GetPathByHash("rules", schema.URL)
		if schema.Path != "" {
			resolvedPath = C.Path.Resolve(schema.Path)
			if !C.Path.IsSafePath(resolvedPath) {
				return nil, C.Path.ErrNotSafePath(resolvedPath)
			}
		}
	default:
		return nil, fmt.Errorf("unsupported vehicle type: %s", schema.Type)
	}

	interval := time.Duration(uint(schema.Interval)) * time.Second
	fp := ruleProviderFingerprint{
		name:         name,
		typ:          schema.Type,
		behavior:     behavior,
		format:       format,
		path:         resolvedPath,
		url:          schema.URL,
		proxy:        schema.Proxy,
		header:       canonicalProviderHeader(schema.Header),
		pathInBundle: schema.PathInBundle,
		interval:     schema.Interval,
		sizeLimit:    schema.SizeLimit,
		payload:      strings.Join(schema.Payload, "\x00"),
		parseKey:     parseKey,
	}
	if parse != nil {
		fp.parse = reflect.ValueOf(parse).Pointer()
	}
	if reused := lookupReusableRuleProvider(fp); reused != nil {
		return reused, nil
	}

	var vehicle P.Vehicle
	switch schema.Type {
	case "file":
		vehicle = resource.NewFileVehicle(resolvedPath)
	case "http":
		vehicle = resource.NewHTTPVehicle(schema.URL, resolvedPath, schema.Proxy, schema.Header, resource.DefaultHttpTimeout, schema.SizeLimit)
	}

	provider := NewRuleSetProvider(name, behavior, format, interval, vehicle, schema.Payload, makeBundleFile(schema.PathInBundle), parse)
	registerReusableRuleProvider(fp, provider)
	return provider, nil
}
