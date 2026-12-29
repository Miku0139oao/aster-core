package provider

import (
	"errors"
	"fmt"
	"time"

	"github.com/Miku0139oao/aster-core/common/structure"
	"github.com/Miku0139oao/aster-core/common/utils"
	"github.com/Miku0139oao/aster-core/component/resource"
	C "github.com/Miku0139oao/aster-core/constant"
	P "github.com/Miku0139oao/aster-core/constant/provider"
)

var errVehicleType = errors.New("unsupport vehicle type")

type healthCheckSchema struct {
	Enable         bool   `provider:"enable"`
	URL            string `provider:"url,omitempty"`
	Interval       int    `provider:"interval,omitempty"`
	TestTimeout    int    `provider:"timeout,omitempty"`
	Lazy           bool   `provider:"lazy,omitempty"`
	ExpectedStatus string `provider:"expected-status,omitempty"`
}

type proxyProviderSchema struct {
	Type          string           `provider:"type"`
	Path          string           `provider:"path,omitempty"`
	URL           string           `provider:"url,omitempty"`
	Proxy         string           `provider:"proxy,omitempty"`
	Interval      int              `provider:"interval,omitempty"`
	Filter        string           `provider:"filter,omitempty"`
	ExcludeFilter string           `provider:"exclude-filter,omitempty"`
	ExcludeType   string           `provider:"exclude-type,omitempty"`
	DialerProxy   string           `provider:"dialer-proxy,omitempty"`
	SizeLimit     int64            `provider:"size-limit,omitempty"`
	Payload       []map[string]any `provider:"payload,omitempty"`
	AgeSecretKey  string           `provider:"age-secret-key,omitempty"`
	SkipInvalid   bool             `provider:"skip-invalid,omitempty"`

	HealthCheck healthCheckSchema   `provider:"health-check,omitempty"`
	Override    overrideSchema      `provider:"override,omitempty"`
	Header      map[string][]string `provider:"header,omitempty"`
}

type parseOption struct {
	onUnusedKey structure.UnusedKeyFunc
}

// ParseOption customizes ParseProxyProvider.
type ParseOption func(opt *parseOption)

// WithUnusedKeyReporter reports configuration keys the provider ignores. It
// does not cover the proxies a provider contains.
func WithUnusedKeyReporter(report structure.UnusedKeyFunc) ParseOption {
	return func(opt *parseOption) {
		opt.onUnusedKey = report
	}
}

// ParseProxyProvider returns the provider that mapping describes. When an earlier
// call returned one for the same configuration, it returns that provider again,
// so its connections and test results survive a reload. The provider may be in
// use, and the new configuration may still turn out to be invalid. Therefore
// nothing that affects the running provider is changed here, see
// CommitHealthCheckTasks.
func ParseProxyProvider(name string, mapping map[string]any, tunnel C.Tunnel, options ...ParseOption) (P.ProxyProvider, error) {
	opt := parseOption{}
	for _, o := range options {
		o(&opt)
	}
	decoder := structure.NewDecoder(structure.Option{TagName: "provider", WeaklyTypedInput: true, OnUnusedKey: opt.onUnusedKey})

	schema := &proxyProviderSchema{
		HealthCheck: healthCheckSchema{
			Lazy: true,
		},
	}
	if err := decoder.Decode(mapping, schema); err != nil {
		return nil, err
	}

	if schema.Interval < 0 || schema.HealthCheck.Interval < 0 || schema.HealthCheck.TestTimeout < 0 || schema.SizeLimit < 0 {
		return nil, errors.New("provider interval, health-check timeout, and size-limit cannot be negative")
	}

	expectedStatus, err := utils.NewUnsignedRanges[uint16](schema.HealthCheck.ExpectedStatus)
	if err != nil {
		return nil, err
	}

	var hcInterval uint
	if schema.HealthCheck.Enable {
		if schema.HealthCheck.Interval == 0 {
			schema.HealthCheck.Interval = 300
		}
		hcInterval = uint(schema.HealthCheck.Interval)
	}

	var path string
	switch schema.Type {
	case "file":
		path = C.Path.Resolve(schema.Path)
		if !C.Path.IsSafePath(path) {
			return nil, C.Path.ErrNotSafePath(path)
		}
	case "http":
		path = C.Path.GetPathByHash("proxies", schema.URL)
		if schema.Path != "" {
			path = C.Path.Resolve(schema.Path)
			if !C.Path.IsSafePath(path) {
				return nil, C.Path.ErrNotSafePath(path)
			}
		}
	case "inline":
	default:
		return nil, fmt.Errorf("%w: %s", errVehicleType, schema.Type)
	}

	fingerprint := newProxyProviderFingerprint(name, schema, path, mapping, tunnel)
	if reused := lookupReusableProxyProvider(fingerprint); reused != nil {
		// The groups of this configuration register their tasks again. Those in
		// effect are not touched.
		reused.discardPendingTasks()
		return reused, nil
	}

	hc := NewHealthCheck([]C.Proxy{}, schema.HealthCheck.URL, uint(schema.HealthCheck.TestTimeout), hcInterval, schema.HealthCheck.Lazy, expectedStatus)

	parser, err := NewProxiesParser(ProxiesParserOption{
		ProviderName:  name,
		Tunnel:        tunnel,
		Filter:        schema.Filter,
		ExcludeFilter: schema.ExcludeFilter,
		ExcludeType:   schema.ExcludeType,
		DialerProxy:   schema.DialerProxy,
		Override:      schema.Override,
		AgeSecretKey:  schema.AgeSecretKey,
		SkipInvalid:   schema.SkipInvalid,
	})
	if err != nil {
		return nil, err
	}

	interval := time.Duration(uint(schema.Interval)) * time.Second

	var provider reusableProxyProvider
	switch schema.Type {
	case "file":
		provider, err = NewProxySetProvider(name, interval, schema.Payload, parser, resource.NewFileVehicle(path), hc)
	case "http":
		vehicle := resource.NewHTTPVehicle(schema.URL, path, schema.Proxy, schema.Header, resource.DefaultHttpTimeout, schema.SizeLimit)
		provider, err = NewProxySetProvider(name, interval, schema.Payload, parser, vehicle, hc)
	default: // inline, other types were rejected above
		provider, err = NewInlineProvider(name, schema.Payload, parser, hc)
	}
	if err != nil {
		return nil, err
	}

	registerReusableProxyProvider(fingerprint, provider)
	return provider, nil
}
