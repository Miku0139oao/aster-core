package provider

import (
	"crypto/x509"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"sync"

	"github.com/Miku0139oao/aster-core/adapter"
	"github.com/Miku0139oao/aster-core/component/ca"
	"github.com/Miku0139oao/aster-core/component/dialer"
	"github.com/Miku0139oao/aster-core/component/resolver"
	C "github.com/Miku0139oao/aster-core/constant"
	P "github.com/Miku0139oao/aster-core/constant/provider"
)

const maxReusableProxyProviders = 256

// proxyProviderFingerprint captures everything that decides how a provider and
// its proxies behave. Providers with an identical fingerprint can be reused
// across configuration reloads, which keeps their connections, their sessions
// and the test results of their proxies.
type proxyProviderFingerprint struct {
	name          string
	typ           string
	path          string // resolved
	url           string
	proxy         string
	interval      int
	sizeLimit     int64
	filter        string
	excludeFilter string
	excludeType   string
	dialerProxy   string
	ageSecretKey  string
	skipInvalid   bool
	header        string
	payload       string
	override      string
	healthCheck   healthCheckSchema

	// Proxies keep the tunnel and the certificate pool they were built with.
	tunnel   C.Tunnel
	certPool *x509.CertPool
	// These are read for every new connection. Protocols that send all traffic
	// through one long-lived session would keep using the previous values.
	interfaceName string
	routingMark   int32
	disableIPv6   bool
	// It decides what a delay means. Results from before a change cannot be
	// compared with new ones, so they must not be kept.
	unifiedDelay bool
}

// newProxyProviderFingerprint has to be called while the general settings of the
// configuration being parsed are in effect. mapping is the source of schema.
func newProxyProviderFingerprint(name string, schema *proxyProviderSchema, path string, mapping map[string]any, tunnel C.Tunnel) proxyProviderFingerprint {
	return proxyProviderFingerprint{
		name:          name,
		typ:           schema.Type,
		path:          path,
		url:           schema.URL,
		proxy:         schema.Proxy,
		interval:      schema.Interval,
		sizeLimit:     schema.SizeLimit,
		filter:        schema.Filter,
		excludeFilter: schema.ExcludeFilter,
		excludeType:   schema.ExcludeType,
		dialerProxy:   schema.DialerProxy,
		ageSecretKey:  schema.AgeSecretKey,
		skipInvalid:   schema.SkipInvalid,
		header:        canonicalValue(schema.Header),
		payload:       canonicalValue(schema.Payload),
		// The decoded override holds compiled expressions, which cannot be
		// compared.
		override:    canonicalValue(sourceOption(mapping, "override")),
		healthCheck: schema.HealthCheck,

		tunnel:        tunnel,
		certPool:      ca.GetCertPool(),
		interfaceName: dialer.DefaultInterface.Load(),
		routingMark:   dialer.DefaultRoutingMark.Load(),
		disableIPv6:   resolver.DisableIPv6(),
		unifiedDelay:  adapter.UnifiedDelay.Load(),
	}
}

// sourceOption returns the entries of mapping the decoder may take for key. It
// does not distinguish between upper and lower case.
func sourceOption(mapping map[string]any, key string) map[string]any {
	entries := make(map[string]any, 1)
	for name, value := range mapping {
		if strings.EqualFold(name, key) {
			entries[name] = value
		}
	}
	return entries
}

// canonicalValue encodes a decoded configuration value. Two values have the same
// encoding only if they have the same types and content. The iteration order of
// maps has no influence.
func canonicalValue(value any) string {
	var b strings.Builder
	writeCanonicalValue(&b, value)
	return b.String()
}

func writeCanonicalValue(b *strings.Builder, value any) {
	// Counts and lengths make sure that no content looks like a separator.
	v := reflect.ValueOf(value)
	switch v.Kind() {
	case reflect.Map:
		entries := make([]string, 0, v.Len())
		for iter := v.MapRange(); iter.Next(); {
			entries = append(entries, canonicalValue(iter.Key().Interface())+canonicalValue(iter.Value().Interface()))
		}
		slices.Sort(entries)
		fmt.Fprintf(b, "%T{%d}", value, len(entries))
		for _, entry := range entries {
			b.WriteString(entry)
		}
	case reflect.Slice, reflect.Array:
		fmt.Fprintf(b, "%T[%d]", value, v.Len())
		for i := 0; i < v.Len(); i++ {
			writeCanonicalValue(b, v.Index(i).Interface())
		}
	default:
		text := fmt.Sprint(value)
		fmt.Fprintf(b, "%T(%d)%s", value, len(text), text)
	}
}

// reusableProxyProvider is implemented by the providers of this package.
type reusableProxyProvider interface {
	P.ProxyProvider
	discardPendingTasks()
	commitPendingTasks()
}

type reusableProxyProviderEntry struct {
	provider reusableProxyProvider
	seq      uint64 // of the last use, the lowest one is evicted first
}

var (
	reusableProxyProvidersMu sync.Mutex
	reusableProxyProviders   = make(map[proxyProviderFingerprint]*reusableProxyProviderEntry)
	reusableProxyProviderSeq uint64
)

func lookupReusableProxyProvider(fingerprint proxyProviderFingerprint) reusableProxyProvider {
	reusableProxyProvidersMu.Lock()
	defer reusableProxyProvidersMu.Unlock()
	entry, ok := reusableProxyProviders[fingerprint]
	if !ok {
		return nil
	}
	reusableProxyProviderSeq++
	entry.seq = reusableProxyProviderSeq
	return entry.provider
}

func registerReusableProxyProvider(fingerprint proxyProviderFingerprint, provider reusableProxyProvider) {
	reusableProxyProvidersMu.Lock()
	defer reusableProxyProvidersMu.Unlock()
	if len(reusableProxyProviders) >= maxReusableProxyProviders {
		var oldest proxyProviderFingerprint
		var oldestSeq uint64
		found := false
		for key, entry := range reusableProxyProviders {
			if !found || entry.seq < oldestSeq {
				oldest, oldestSeq, found = key, entry.seq, true
			}
		}
		if found {
			delete(reusableProxyProviders, oldest)
		}
	}
	reusableProxyProviderSeq++
	reusableProxyProviders[fingerprint] = &reusableProxyProviderEntry{provider: provider, seq: reusableProxyProviderSeq}
}

// releaseReusableProxyProvider makes sure that a closed provider is not reused.
func releaseReusableProxyProvider(provider reusableProxyProvider) {
	reusableProxyProvidersMu.Lock()
	defer reusableProxyProvidersMu.Unlock()
	for key, entry := range reusableProxyProviders {
		if entry.provider == provider {
			delete(reusableProxyProviders, key)
		}
	}
}

// RetainReusableProxyProviders drops the reuse registry entries of providers
// that are not part of the active configuration, so removed or replaced
// providers can be finalized and closed. Call it only after the configuration
// was applied.
func RetainReusableProxyProviders(providers map[string]P.ProxyProvider) {
	active := make(map[reusableProxyProvider]struct{}, len(providers))
	for _, provider := range providers {
		if provider, ok := provider.(reusableProxyProvider); ok {
			active[provider] = struct{}{}
		}
	}
	reusableProxyProvidersMu.Lock()
	defer reusableProxyProvidersMu.Unlock()
	for key, entry := range reusableProxyProviders {
		if _, ok := active[entry.provider]; !ok {
			delete(reusableProxyProviders, key)
		}
	}
}

// CommitHealthCheckTasks applies the health check tasks that groups registered
// while the configuration was parsed. Until it is called, a provider that is
// already running keeps its previous tasks, so a configuration that fails to
// parse has no effect on it.
func CommitHealthCheckTasks(providers map[string]P.ProxyProvider) {
	for _, provider := range providers {
		if provider, ok := provider.(reusableProxyProvider); ok {
			provider.commitPendingTasks()
		}
	}
}
