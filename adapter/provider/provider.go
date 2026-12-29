package provider

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Miku0139oao/aster-core/adapter"
	"github.com/Miku0139oao/aster-core/common/convert"
	"github.com/Miku0139oao/aster-core/common/utils"
	"github.com/Miku0139oao/aster-core/common/yaml"
	"github.com/Miku0139oao/aster-core/component/age"
	"github.com/Miku0139oao/aster-core/component/profile/cachefile"
	"github.com/Miku0139oao/aster-core/component/resource"
	C "github.com/Miku0139oao/aster-core/constant"
	P "github.com/Miku0139oao/aster-core/constant/provider"
	"github.com/Miku0139oao/aster-core/log"
	"github.com/Miku0139oao/aster-core/tunnel/statistic"

	"github.com/dlclark/regexp2"
	"github.com/metacubex/http"
)

const (
	ReservedName = "default"

	// maxSkipDetails limits the detail lines logged for one parsed content.
	maxSkipDetails = 10
)

type ProxySchema struct {
	Proxies []map[string]any `yaml:"proxies"`
}

type providerForApi struct {
	Name             string            `json:"name"`
	Type             string            `json:"type"`
	VehicleType      string            `json:"vehicleType"`
	Proxies          []C.Proxy         `json:"proxies"`
	TestUrl          string            `json:"testUrl"`
	ExpectedStatus   string            `json:"expectedStatus"`
	UpdatedAt        time.Time         `json:"updatedAt,omitempty"`
	SubscriptionInfo *SubscriptionInfo `json:"subscriptionInfo,omitempty"`
	LastError        string            `json:"lastError,omitempty"`
}

type baseProvider struct {
	mutex       sync.RWMutex
	name        string
	proxies     []C.Proxy
	healthCheck *HealthCheck
	version     uint32
}

func (bp *baseProvider) Name() string {
	return bp.name
}

func (bp *baseProvider) Version() uint32 {
	bp.mutex.RLock()
	defer bp.mutex.RUnlock()
	return bp.version
}

func (bp *baseProvider) Initial() error {
	bp.healthCheck.start()
	return nil
}

func (bp *baseProvider) HealthCheck() {
	bp.healthCheck.check()
}

func (bp *baseProvider) Type() P.ProviderType {
	return P.Proxy
}

func (bp *baseProvider) Proxies() []C.Proxy {
	bp.mutex.RLock()
	defer bp.mutex.RUnlock()
	return bp.proxies
}

func (bp *baseProvider) Count() int {
	bp.mutex.RLock()
	defer bp.mutex.RUnlock()
	return len(bp.proxies)
}

func (bp *baseProvider) Touch() {
	bp.healthCheck.touch()
}

func (bp *baseProvider) HealthCheckURL() string {
	return bp.healthCheck.url
}

func (bp *baseProvider) RegisterHealthCheckTask(url string, expectedStatus utils.IntRanges[uint16], filter string, interval uint) {
	bp.healthCheck.registerHealthCheckTask(url, expectedStatus, filter, interval)
}

func (bp *baseProvider) discardPendingTasks() {
	bp.healthCheck.discardPendingTasks()
}

func (bp *baseProvider) commitPendingTasks() {
	bp.healthCheck.commitPendingTasks()
}

func (bp *baseProvider) setProxies(proxies []C.Proxy) {
	bp.mutex.Lock()
	defer bp.mutex.Unlock()
	bp.proxies = proxies
	bp.version += 1
	bp.healthCheck.setProxies(proxies)
	if bp.healthCheck.auto() {
		go bp.healthCheck.checkInBackground()
	}
}

func (bp *baseProvider) Close() error {
	bp.healthCheck.close()
	return nil
}

// ProxySetProvider for auto gc
type ProxySetProvider struct {
	*proxySetProvider
}

type proxySetProvider struct {
	baseProvider
	*resource.Fetcher[[]C.Proxy]
	loaded atomic.Bool // the fetcher delivered proxies at least once
	// subscriptionInfo is replaced as a whole by background updates, a stored
	// value is never modified.
	subscriptionInfo atomic.Pointer[SubscriptionInfo]
}

func (pp *proxySetProvider) MarshalJSON() ([]byte, error) {
	lastError, _ := pp.LastError()
	return json.Marshal(providerForApi{
		Name:             pp.Name(),
		Type:             pp.Type().String(),
		VehicleType:      pp.VehicleType().String(),
		Proxies:          pp.Proxies(),
		TestUrl:          pp.healthCheck.url,
		ExpectedStatus:   pp.healthCheck.expectedStatus.String(),
		UpdatedAt:        pp.UpdatedAt(),
		SubscriptionInfo: pp.subscriptionInfo.Load(),
		LastError:        lastError,
	})
}

func (pp *proxySetProvider) Name() string {
	return pp.Fetcher.Name()
}

func (pp *proxySetProvider) Update() error {
	_, _, err := pp.Fetcher.Update()
	return err
}

func (pp *proxySetProvider) Initial() error {
	if pp.Fetcher.Started() {
		// Reused by a later configuration: the proxies, their connections and
		// their test results stay as they are. The file watcher or the pull loop
		// keeps the content current and makes up for a failed load. A provider
		// with neither gets another attempt here until it has loaded once.
		if pp.loaded.Load() || pp.Fetcher.Refreshing() {
			return nil
		}
		return pp.Update()
	}
	if err := pp.baseProvider.Initial(); err != nil {
		return err
	}
	_, err := pp.Fetcher.Initial()
	if err != nil {
		return err
	}
	if subscriptionInfo := cachefile.Cache().GetSubscriptionInfo(pp.Name()); subscriptionInfo != "" {
		// a response received in the meantime is newer than the cached value
		pp.subscriptionInfo.CompareAndSwap(nil, NewSubscriptionInfo(subscriptionInfo))
	}
	pp.closeAllConnections()
	return nil
}

// publish receives every new proxy list from the fetcher.
func (pp *proxySetProvider) publish(proxies []C.Proxy) {
	pp.loaded.Store(true)
	pp.setProxies(proxies)
}

func (pp *proxySetProvider) closeAllConnections() {
	statistic.DefaultManager.Range(func(c statistic.Tracker) bool {
		for _, chain := range c.ProviderChains() {
			if chain == pp.Name() {
				_ = c.Close()
				break
			}
		}
		return true
	})
}

func (pp *proxySetProvider) Close() error {
	_ = pp.baseProvider.Close()
	return pp.Fetcher.Close()
}

func NewProxySetProvider(name string, interval time.Duration, payload []map[string]any, parser resource.Parser[[]C.Proxy], vehicle P.Vehicle, hc *HealthCheck) (*ProxySetProvider, error) {
	pd := &proxySetProvider{
		baseProvider: baseProvider{
			name:        name,
			proxies:     []C.Proxy{},
			healthCheck: hc,
		},
	}

	if len(payload) > 0 { // using as fallback proxies
		ps := ProxySchema{Proxies: payload}
		buf, err := yaml.Marshal(ps)
		if err != nil {
			return nil, err
		}
		proxies, err := parser(buf)
		if err != nil {
			return nil, err
		}
		pd.proxies = proxies
		// direct call setProxies on hc to avoid starting a health check process immediately, it should be done by Initial()
		hc.setProxies(proxies)
	}

	fetcher := resource.NewFetcher[[]C.Proxy](name, interval, vehicle, nil, parser, pd.publish)
	pd.Fetcher = fetcher
	if httpVehicle, ok := vehicle.(*resource.HTTPVehicle); ok {
		httpVehicle.SetInRead(func(resp *http.Response) {
			if subscriptionInfo := resp.Header.Get("subscription-userinfo"); subscriptionInfo != "" {
				cachefile.Cache().SetSubscriptionInfo(name, subscriptionInfo)
				pd.subscriptionInfo.Store(NewSubscriptionInfo(subscriptionInfo))
			}
		})
	}

	wrapper := &ProxySetProvider{pd}
	runtime.SetFinalizer(wrapper, (*ProxySetProvider).Close)
	return wrapper, nil
}

func (pp *ProxySetProvider) Close() error {
	runtime.SetFinalizer(pp, nil)
	releaseReusableProxyProvider(pp)
	return pp.proxySetProvider.Close()
}

// InlineProvider for auto gc
type InlineProvider struct {
	*inlineProvider
}

type inlineProvider struct {
	baseProvider
	updateAt time.Time
}

func (ip *inlineProvider) MarshalJSON() ([]byte, error) {
	return json.Marshal(providerForApi{
		Name:           ip.Name(),
		Type:           ip.Type().String(),
		VehicleType:    ip.VehicleType().String(),
		Proxies:        ip.Proxies(),
		TestUrl:        ip.healthCheck.url,
		ExpectedStatus: ip.healthCheck.expectedStatus.String(),
		UpdatedAt:      ip.updateAtSnapshot(),
	})
}

func (ip *inlineProvider) updateAtSnapshot() time.Time {
	ip.mutex.RLock()
	defer ip.mutex.RUnlock()
	return ip.updateAt
}

func (ip *inlineProvider) VehicleType() P.VehicleType {
	return P.Inline
}

func (ip *inlineProvider) Update() error {
	// make api update happy
	ip.mutex.Lock()
	ip.updateAt = time.Now()
	ip.mutex.Unlock()
	return nil
}

func NewInlineProvider(name string, payload []map[string]any, parser resource.Parser[[]C.Proxy], hc *HealthCheck) (*InlineProvider, error) {
	ps := ProxySchema{Proxies: payload}
	buf, err := yaml.Marshal(ps)
	if err != nil {
		return nil, err
	}
	proxies, err := parser(buf)
	if err != nil {
		return nil, err
	}
	// direct call setProxies on hc to avoid starting a health check process immediately, it should be done by Initial()
	hc.setProxies(proxies)

	ip := &inlineProvider{
		baseProvider: baseProvider{
			name:        name,
			proxies:     proxies,
			healthCheck: hc,
		},
		updateAt: time.Now(),
	}
	wrapper := &InlineProvider{ip}
	runtime.SetFinalizer(wrapper, (*InlineProvider).Close)
	return wrapper, nil
}

func (ip *InlineProvider) Close() error {
	runtime.SetFinalizer(ip, nil)
	releaseReusableProxyProvider(ip)
	return ip.baseProvider.Close()
}

// CompatibleProvider for auto gc
type CompatibleProvider struct {
	*compatibleProvider
}

type compatibleProvider struct {
	baseProvider
}

func (cp *compatibleProvider) MarshalJSON() ([]byte, error) {
	return json.Marshal(providerForApi{
		Name:           cp.Name(),
		Type:           cp.Type().String(),
		VehicleType:    cp.VehicleType().String(),
		Proxies:        cp.Proxies(),
		TestUrl:        cp.healthCheck.url,
		ExpectedStatus: cp.healthCheck.expectedStatus.String(),
	})
}

func (cp *compatibleProvider) Update() error {
	return nil
}

func (cp *compatibleProvider) VehicleType() P.VehicleType {
	return P.Compatible
}

func NewCompatibleProvider(name string, proxies []C.Proxy, hc *HealthCheck) (*CompatibleProvider, error) {
	if len(proxies) == 0 {
		return nil, errors.New("provider need one proxy at least")
	}

	pd := &compatibleProvider{
		baseProvider: baseProvider{
			name:        name,
			proxies:     proxies,
			healthCheck: hc,
		},
	}

	wrapper := &CompatibleProvider{pd}
	runtime.SetFinalizer(wrapper, (*CompatibleProvider).Close)
	return wrapper, nil
}

func (cp *CompatibleProvider) Close() error {
	runtime.SetFinalizer(cp, nil)
	return cp.compatibleProvider.Close()
}

// ProxiesParserOption configures NewProxiesParser.
type ProxiesParserOption struct {
	ProviderName  string
	Tunnel        C.Tunnel
	Filter        string
	ExcludeFilter string
	ExcludeType   string
	DialerProxy   string
	Override      overrideSchema
	AgeSecretKey  string
	// SkipInvalid leaves out the proxies that cannot be used, as long as one is
	// left. Without it a single invalid proxy rejects the whole content.
	SkipInvalid bool
}

// skipReport collects what is left out while a content is parsed.
type skipReport struct {
	total   int
	details []string // the first maxSkipDetails ones
}

func (r *skipReport) add(detail string) {
	r.total++
	if len(r.details) < maxSkipDetails {
		r.details = append(r.details, detail)
	}
}

func (r *skipReport) log(providerName string, loaded int) {
	if r.total == 0 {
		return
	}
	log.Warnln("[Provider] %s: %d proxies loaded, %d skipped", providerName, loaded, r.total)
	for _, detail := range r.details {
		log.Warnln("[Provider] %s: skipped %s", providerName, detail)
	}
}

// describeSkippedLink names a subscription line by its position, because the
// link itself contains credentials.
func describeSkippedLink(skipped convert.Skipped) string {
	if skipped.Scheme == "" {
		return fmt.Sprintf("line %d: %s", skipped.Line, skipped.Reason)
	}
	return fmt.Sprintf("line %d (%s): %s", skipped.Line, skipped.Scheme, skipped.Reason)
}

// containsLink reports whether at least one of the skipped lines is a share link.
func containsLink(skippedLines []convert.Skipped) bool {
	return slices.ContainsFunc(skippedLines, func(skipped convert.Skipped) bool { return skipped.Scheme != "" })
}

// describeProxy names a proxy the way the provider's content does, which is also
// what filter, exclude-filter and exclude-type are matched against.
func describeProxy(idx int, name string, proxyType string) string {
	if proxyType == "" {
		return fmt.Sprintf("proxy %d [%s]", idx, name)
	}
	return fmt.Sprintf("proxy %d [%s] type %s", idx, name, proxyType)
}

// NewProxiesParser returns the parser for the content of a proxy provider, which
// is a list of proxies in YAML or share links. The parser logs what it skipped.
func NewProxiesParser(option ProxiesParserOption) (resource.Parser[[]C.Proxy], error) {
	var excludeTypeArray []string
	if option.ExcludeType != "" {
		excludeTypeArray = strings.Split(option.ExcludeType, "|")
	}

	var excludeFilterRegs []*regexp2.Regexp
	if option.ExcludeFilter != "" {
		for _, excludeFilter := range strings.Split(option.ExcludeFilter, "`") {
			excludeFilterReg, err := regexp2.Compile(excludeFilter, regexp2.None)
			if err != nil {
				return nil, fmt.Errorf("invalid excludeFilter regex: %w", err)
			}
			excludeFilterRegs = append(excludeFilterRegs, excludeFilterReg)
		}
	}

	var filterRegs []*regexp2.Regexp
	for _, filter := range strings.Split(option.Filter, "`") {
		filterReg, err := regexp2.Compile(filter, regexp2.None)
		if err != nil {
			return nil, fmt.Errorf("invalid filter regex: %w", err)
		}
		filterRegs = append(filterRegs, filterReg)
	}

	if option.AgeSecretKey != "" {
		if err := age.VeritySecretKeys(option.AgeSecretKey); err != nil {
			return nil, fmt.Errorf("invalid age-secret-key: %w", err)
		}
	}

	parse := func(buf []byte, report *skipReport) ([]C.Proxy, error) {
		schema := &ProxySchema{}

		// decrypt config
		buf, err := age.DecryptBytes(buf, option.AgeSecretKey)
		if err != nil {
			return nil, fmt.Errorf("decrypt config error: %w", err)
		}

		fromLinks := false
		if err := yaml.Unmarshal(buf, schema); err != nil {
			proxies, skippedLinks, err1 := convert.ConvertsV2RayWithReport(buf)
			if err1 != nil && !containsLink(skippedLinks) {
				// Most likely a broken YAML document, every line of which counts as
				// skipped. The YAML error says what is wrong with it.
				return nil, fmt.Errorf("%w, %w", err, err1)
			}
			for _, skipped := range skippedLinks {
				report.add(describeSkippedLink(skipped))
			}
			if err1 != nil {
				// The YAML error quotes the content, which is a list of links here.
				return nil, err1
			}
			schema.Proxies = proxies
			fromLinks = true
		}

		if schema.Proxies == nil {
			return nil, errors.New("file must have a `proxies` field")
		}

		var (
			proxies    = []C.Proxy{}
			proxiesSet = map[string]struct{}{}
			// Overrides modify the mapping, so each one is used only once even
			// if several filters match it.
			selected     = make([]bool, len(schema.Proxies))
			invalid      int
			firstInvalid error
		)
		// Select proxies in filter order so that multiple filter patterns keep
		// sorting proxies by the order in which the filters appear. Filtering
		// always uses the original names before any override is applied.
		order := make([]int, 0, len(schema.Proxies))
		for _, filterReg := range filterRegs {
			for idx, mapping := range schema.Proxies {
				if selected[idx] {
					continue
				}
				if len(excludeTypeArray) > 0 {
					mType, ok := mapping["type"]
					if !ok {
						continue
					}
					pType, ok := mType.(string)
					if !ok {
						continue
					}
					excluded := false
					for _, excludeType := range excludeTypeArray {
						if strings.EqualFold(pType, excludeType) {
							excluded = true
							break
						}
					}
					if excluded {
						continue
					}
				}
				mName, ok := mapping["name"]
				if !ok {
					continue
				}
				name, ok := mName.(string)
				if !ok {
					continue
				}
				if len(excludeFilterRegs) > 0 {
					excluded := false
					for _, excludeFilterReg := range excludeFilterRegs {
						if mat, _ := excludeFilterReg.MatchString(name); mat {
							excluded = true
							break
						}
					}
					if excluded {
						continue
					}
				}
				if len(option.Filter) > 0 {
					if mat, _ := filterReg.MatchString(name); !mat {
						continue
					}
				}
				selected[idx] = true
				order = append(order, idx)
			}
		}

		for _, idx := range order {
			mapping := schema.Proxies[idx]
			// Messages describe the proxy the way it was before the override.
			originalName, _ := mapping["name"].(string)
			originalType, _ := mapping["type"].(string)

			// Errors may repeat values of the proxy. Those of a link must not reach
			// the log or the API, so only a checked text of the error is kept.
			withoutLink := func(err error) error { return err }
			if fromLinks {
				original := maps.Clone(mapping)
				withoutLink = func(err error) error {
					return errors.New(convert.DescribeError(err, original))
				}
			}

			if len(option.DialerProxy) > 0 {
				mapping["dialer-proxy"] = option.DialerProxy
			}

			var (
				name  string
				proxy C.Proxy
			)
			err := option.Override.Apply(mapping)
			if err == nil {
				var ok bool
				if name, ok = mapping["name"].(string); !ok {
					err = errors.New("proxy name must be a string")
				}
			}
			if err != nil {
				err = fmt.Errorf("%s override error: %w", describeProxy(idx, originalName, originalType), withoutLink(err))
			} else {
				// Deduplicate on the final name so that proxies renamed to the same
				// name by an override are not added twice.
				if _, ok := proxiesSet[name]; ok {
					continue
				}
				proxy, err = adapter.ParseProxy(mapping, adapter.WithTunnelForAPI(option.Tunnel), adapter.WithProviderName(option.ProviderName))
				if err != nil {
					err = fmt.Errorf("%s error: %w", describeProxy(idx, originalName, originalType), withoutLink(err))
				}
			}
			if err != nil {
				if !option.SkipInvalid {
					return nil, fmt.Errorf("%w (set skip-invalid: true to ignore invalid proxies)", err)
				}
				report.add(err.Error())
				invalid++
				if firstInvalid == nil {
					firstInvalid = err
				}
				continue
			}

			proxiesSet[name] = struct{}{}
			proxies = append(proxies, proxy)
		}

		if len(proxies) == 0 {
			if firstInvalid != nil {
				return nil, fmt.Errorf("all %d selected proxies are invalid, the first one: %w", invalid, firstInvalid)
			}
			if len(option.Filter) > 0 {
				return nil, errors.New("doesn't match any proxy, please check your filter")
			}
			return nil, errors.New("file doesn't have any proxy")
		}

		return proxies, nil
	}

	return func(buf []byte) ([]C.Proxy, error) {
		report := &skipReport{}
		proxies, err := parse(buf, report)
		report.log(option.ProviderName, len(proxies))
		return proxies, err
	}, nil
}
