package adapter

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/Miku0139oao/aster-core/common/atomic"
	"github.com/Miku0139oao/aster-core/common/queue"
	"github.com/Miku0139oao/aster-core/common/utils"
	"github.com/Miku0139oao/aster-core/component/ca"
	C "github.com/Miku0139oao/aster-core/constant"
	"github.com/Miku0139oao/aster-core/log"

	"github.com/metacubex/http"
)

var UnifiedDelay = atomic.NewBool(false)

const (
	defaultHistoriesNum = 10
	// maxExtraHistories bounds the per-URL delay states kept on each proxy.
	// The API accepts an arbitrary url for every delay test, so an unbounded
	// map both retains memory forever and bloats every /proxies response as
	// the "extra" field grows with each distinct URL ever tested.
	maxExtraHistories = 8
)

type internalProxyState struct {
	alive   atomic.Bool
	history *queue.Queue[C.DelayHistory]
}

// Empty results are shared because MarshalJSON is the only consumer and a
// freshly allocated empty slice/map per proxy dominated dashboard polls.
var (
	emptyDelayHistories   = []C.DelayHistory{}
	emptyExtraDelayStates = map[string]C.ProxyState{}
)

type extraDelayEntry struct {
	url   string
	state *internalProxyState
}

// pinnedTestUrls holds configured health-check URLs (group test URLs and
// provider health-check URLs). Their per-URL delay state is retained outside
// the evictable LRU so periodic checks of many distinct URLs sharing one
// proxy cannot evict each other's state.
var pinnedTestUrls sync.Map

// RegisterTestURL records url as a configured health-check URL. Per-URL delay
// state for registered URLs is pinned and never evicted from the bounded
// extraDelayStore LRU.
func RegisterTestURL(url string) {
	url = strings.TrimSpace(url)
	if url == "" {
		return
	}
	pinnedTestUrls.Store(url, struct{}{})
}

func isPinnedTestURL(url string) bool {
	_, ok := pinnedTestUrls.Load(url)
	return ok
}

// extraDelayStore is a tiny mutex-guarded LRU of per-URL delay states.
// Configured test URLs registered through RegisterTestURL are kept in a
// separate pinned map that is never evicted.
type extraDelayStore struct {
	mu      sync.Mutex
	entries []extraDelayEntry // least recently used first
	pinned  map[string]*internalProxyState
}

func newInternalProxyState() *internalProxyState {
	return &internalProxyState{
		history: queue.New[C.DelayHistory](defaultHistoriesNum),
		alive:   atomic.NewBool(true),
	}
}

func (s *extraDelayStore) load(url string) (*internalProxyState, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if state, ok := s.pinned[url]; ok {
		return state, true
	}
	for i := range s.entries {
		if s.entries[i].url != url {
			continue
		}
		state := s.entries[i].state
		if isPinnedTestURL(url) {
			// The URL was registered after its first test; move it out of the
			// evictable LRU so it cannot be dropped later.
			s.removeLocked(i)
			s.pinLocked(url, state)
			return state, true
		}
		entry := s.entries[i]
		copy(s.entries[i:], s.entries[i+1:])
		s.entries[len(s.entries)-1] = entry
		return entry.state, true
	}
	return nil, false
}

func (s *extraDelayStore) loadOrStore(url string) *internalProxyState {
	if state, ok := s.load(url); ok {
		return state
	}
	state := newInternalProxyState()
	s.mu.Lock()
	defer s.mu.Unlock()
	for i := range s.entries {
		if s.entries[i].url == url {
			state := s.entries[i].state
			if isPinnedTestURL(url) {
				s.removeLocked(i)
				s.pinLocked(url, state)
			}
			return state
		}
	}
	if state, ok := s.pinned[url]; ok {
		return state
	}
	if isPinnedTestURL(url) {
		s.pinLocked(url, state)
		return state
	}
	if len(s.entries) >= maxExtraHistories {
		copy(s.entries, s.entries[1:])
		s.entries = s.entries[:len(s.entries)-1]
	}
	s.entries = append(s.entries, extraDelayEntry{url: url, state: state})
	return state
}

func (s *extraDelayStore) removeLocked(i int) {
	copy(s.entries[i:], s.entries[i+1:])
	s.entries[len(s.entries)-1] = extraDelayEntry{}
	s.entries = s.entries[:len(s.entries)-1]
}

func (s *extraDelayStore) pinLocked(url string, state *internalProxyState) {
	if s.pinned == nil {
		s.pinned = make(map[string]*internalProxyState)
	}
	s.pinned[url] = state
}

func (s *extraDelayStore) snapshot() map[string]C.ProxyState {
	s.mu.Lock()
	n := len(s.entries) + len(s.pinned)
	if n == 0 {
		s.mu.Unlock()
		return emptyExtraDelayStates
	}
	entries := append([]extraDelayEntry(nil), s.entries...)
	for url, state := range s.pinned {
		entries = append(entries, extraDelayEntry{url: url, state: state})
	}
	s.mu.Unlock()
	histories := make(map[string]C.ProxyState, len(entries))
	for _, entry := range entries {
		histories[entry.url] = C.ProxyState{
			Alive:   entry.state.alive.Load(),
			History: entry.state.history.Copy(),
		}
	}
	return histories
}

type Proxy struct {
	C.ProxyAdapter
	alive   atomic.Bool
	history *queue.Queue[C.DelayHistory]
	extra   extraDelayStore
}

// Adapter implements C.Proxy
func (p *Proxy) Adapter() C.ProxyAdapter {
	return p.ProxyAdapter
}

// AliveForTestUrl implements C.Proxy
func (p *Proxy) AliveForTestUrl(url string) bool {
	if state, ok := p.extra.load(url); ok {
		return state.alive.Load()
	}

	return p.alive.Load()
}

// DialContext implements C.ProxyAdapter
func (p *Proxy) DialContext(ctx context.Context, metadata *C.Metadata) (C.Conn, error) {
	conn, err := p.ProxyAdapter.DialContext(ctx, metadata)
	return conn, err
}

// ListenPacketContext implements C.ProxyAdapter
func (p *Proxy) ListenPacketContext(ctx context.Context, metadata *C.Metadata) (C.PacketConn, error) {
	pc, err := p.ProxyAdapter.ListenPacketContext(ctx, metadata)
	return pc, err
}

// DelayHistory implements C.Proxy
func (p *Proxy) DelayHistory() []C.DelayHistory {
	histories := p.history.Copy()
	if len(histories) == 0 {
		return emptyDelayHistories
	}
	return histories
}

// DelayHistoryForTestUrl implements C.Proxy
func (p *Proxy) DelayHistoryForTestUrl(url string) []C.DelayHistory {
	state, ok := p.extra.load(url)
	if !ok {
		return emptyDelayHistories
	}
	histories := state.history.Copy()
	if len(histories) == 0 {
		return emptyDelayHistories
	}
	return histories
}

// ExtraDelayHistories return all delay histories for each test URL
// implements C.Proxy
func (p *Proxy) ExtraDelayHistories() map[string]C.ProxyState {
	return p.extra.snapshot()
}

// LastDelayForTestUrl return last history record of the specified URL. if proxy is not alive, return the max value of uint16.
// implements C.Proxy
func (p *Proxy) LastDelayForTestUrl(url string) (delay uint16) {
	var maxDelay uint16 = 0xffff

	alive := false
	var history C.DelayHistory

	if state, ok := p.extra.load(url); ok {
		alive = state.alive.Load()
		history = state.history.Last()
	}

	if !alive || history.Delay == 0 {
		return maxDelay
	}
	return history.Delay
}

type proxyJSONExtras struct {
	History      []C.DelayHistory        `json:"history"`
	Extra        map[string]C.ProxyState `json:"extra"`
	Alive        bool                    `json:"alive"`
	Name         string                  `json:"name"`
	UDP          bool                    `json:"udp"`
	UOT          bool                    `json:"uot"`
	XUDP         bool                    `json:"xudp"`
	TFO          bool                    `json:"tfo"`
	MPTCP        bool                    `json:"mptcp"`
	SMUX         bool                    `json:"smux"`
	Interface    string                  `json:"interface"`
	RoutingMark  int                     `json:"routing-mark"`
	ProviderName string                  `json:"provider-name"`
	DialerProxy  string                  `json:"dialer-proxy"`
}

func (p *Proxy) proxyJSONExtras() proxyJSONExtras {
	proxyInfo := p.ProxyInfo()
	return proxyJSONExtras{
		History:      p.DelayHistory(),
		Extra:        p.ExtraDelayHistories(),
		Alive:        p.alive.Load(),
		Name:         p.Name(),
		UDP:          p.SupportUDP(),
		UOT:          p.SupportUOT(),
		XUDP:         proxyInfo.XUDP,
		TFO:          proxyInfo.TFO,
		MPTCP:        proxyInfo.MPTCP,
		SMUX:         proxyInfo.SMUX,
		Interface:    proxyInfo.Interface,
		RoutingMark:  proxyInfo.RoutingMark,
		ProviderName: proxyInfo.ProviderName,
		DialerProxy:  proxyInfo.DialerProxy,
	}
}

// MarshalJSON implements C.ProxyAdapter
func (p *Proxy) MarshalJSON() ([]byte, error) {
	inner, err := p.ProxyAdapter.MarshalJSON()
	if err != nil {
		return inner, err
	}

	extras := p.proxyJSONExtras()
	trimmed := bytes.TrimSpace(inner)
	if len(trimmed) >= 2 && trimmed[0] == '{' && trimmed[len(trimmed)-1] == '}' {
		encoded, err := json.Marshal(extras)
		if err != nil {
			return nil, err
		}
		if len(trimmed) == 2 {
			out := make([]byte, 0, len(encoded))
			out = append(out, '{')
			out = append(out, encoded[1:]...)
			return out, nil
		}
		out := make([]byte, 0, len(trimmed)+len(encoded))
		out = append(out, trimmed[:len(trimmed)-1]...)
		out = append(out, ',')
		out = append(out, encoded[1:]...)
		return out, nil
	}

	// Fall back to a map round-trip for adapters that do not emit a JSON
	// object, preserving the previous tolerant behaviour.
	mapping := map[string]any{}
	_ = json.Unmarshal(inner, &mapping)
	mapping["history"] = extras.History
	mapping["extra"] = extras.Extra
	mapping["alive"] = extras.Alive
	mapping["name"] = extras.Name
	mapping["udp"] = extras.UDP
	mapping["uot"] = extras.UOT
	mapping["xudp"] = extras.XUDP
	mapping["tfo"] = extras.TFO
	mapping["mptcp"] = extras.MPTCP
	mapping["smux"] = extras.SMUX
	mapping["interface"] = extras.Interface
	mapping["routing-mark"] = extras.RoutingMark
	mapping["provider-name"] = extras.ProviderName
	mapping["dialer-proxy"] = extras.DialerProxy
	return json.Marshal(mapping)
}

// URLTest get the delay for the specified URL
// implements C.Proxy
func (p *Proxy) URLTest(ctx context.Context, url string, expectedStatus utils.IntRanges[uint16]) (t uint16, err error) {
	var satisfied bool

	defer func() {
		alive := err == nil
		record := C.DelayHistory{Time: time.Now()}
		if alive {
			record.Delay = t
		}

		p.alive.Store(alive)
		p.history.Put(record)
		if p.history.Len() > defaultHistoriesNum {
			p.history.Pop()
		}

		state := p.extra.loadOrStore(url)

		if !satisfied {
			record.Delay = 0
			alive = false
		}

		state.alive.Store(alive)
		state.history.Put(record)
		if state.history.Len() > defaultHistoriesNum {
			state.history.Pop()
		}
	}()

	unifiedDelay := UnifiedDelay.Load()

	addr, err := urlToMetadata(url)
	if err != nil {
		return
	}

	start := time.Now()
	instance, err := p.DialContext(ctx, &addr)
	if err != nil {
		return
	}
	defer func() {
		_ = instance.Close()
	}()

	req, err := http.NewRequest(http.MethodHead, url, nil)
	if err != nil {
		return
	}
	req = req.WithContext(ctx)

	tlsConfig, err := ca.GetTLSConfig(ca.Option{})
	if err != nil {
		return
	}

	transport := &http.Transport{
		DialContext: func(context.Context, string, string) (net.Conn, error) {
			return instance, nil
		},
		// from http.DefaultTransport
		MaxIdleConns:          100,
		IdleConnTimeout:       90 * time.Second,
		TLSHandshakeTimeout:   10 * time.Second,
		ExpectContinueTimeout: 1 * time.Second,
		TLSClientConfig:       tlsConfig,
	}

	client := http.Client{
		Timeout:   30 * time.Second,
		Transport: transport,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}

	defer client.CloseIdleConnections()

	resp, err := client.Do(req)
	if err != nil {
		return
	}

	_ = resp.Body.Close()

	if unifiedDelay {
		second := time.Now()
		var ignoredErr error
		var secondResp *http.Response
		secondResp, ignoredErr = client.Do(req)
		if ignoredErr == nil {
			resp = secondResp
			_ = resp.Body.Close()
			start = second
		} else {
			if strings.HasPrefix(url, "http://") {
				log.Errorln("%s failed to get the second response from %s: %v", p.Name(), url, ignoredErr)
				log.Warnln("It is recommended to use HTTPS for provider.health-check.url and group.url to ensure better reliability. Due to some proxy providers hijacking test addresses and not being compatible with repeated HEAD requests, using HTTP may result in failed tests.")
			}
		}
	}

	satisfied = resp != nil && (expectedStatus == nil || expectedStatus.Check(uint16(resp.StatusCode)))
	t = uint16(time.Since(start) / time.Millisecond)
	if t == 0 {
		// a zero delay means a failed test to callers, so report a test
		// that completed in under a millisecond as 1 ms
		t = 1
	}
	return
}

func NewProxy(adapter C.ProxyAdapter) *Proxy {
	return &Proxy{
		ProxyAdapter: adapter,
		history:      queue.New[C.DelayHistory](defaultHistoriesNum),
		alive:        atomic.NewBool(true),
	}
}

func urlToMetadata(rawURL string) (addr C.Metadata, err error) {
	u, err := url.Parse(rawURL)
	if err != nil {
		return
	}

	port := u.Port()
	if port == "" {
		switch u.Scheme {
		case "https":
			port = "443"
		case "http":
			port = "80"
		default:
			err = fmt.Errorf("%s scheme not Support", rawURL)
			return
		}
	}

	err = addr.SetRemoteAddress(net.JoinHostPort(u.Hostname(), port))
	return
}
