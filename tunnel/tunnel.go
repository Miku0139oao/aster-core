package tunnel

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"sync"
	stdatomic "sync/atomic"
	"time"

	"github.com/Miku0139oao/aster-core/common/atomic"
	N "github.com/Miku0139oao/aster-core/common/net"
	"github.com/Miku0139oao/aster-core/common/utils"
	"github.com/Miku0139oao/aster-core/component/iface"
	"github.com/Miku0139oao/aster-core/component/kerneldirect"
	"github.com/Miku0139oao/aster-core/component/loopback"
	"github.com/Miku0139oao/aster-core/component/nat"
	"github.com/Miku0139oao/aster-core/component/process"
	"github.com/Miku0139oao/aster-core/component/proxydialer"
	"github.com/Miku0139oao/aster-core/component/resolver"
	"github.com/Miku0139oao/aster-core/component/slowdown"
	"github.com/Miku0139oao/aster-core/component/sniffer"
	C "github.com/Miku0139oao/aster-core/constant"
	"github.com/Miku0139oao/aster-core/constant/features"
	P "github.com/Miku0139oao/aster-core/constant/provider"
	icontext "github.com/Miku0139oao/aster-core/context"
	"github.com/Miku0139oao/aster-core/log"
	RW "github.com/Miku0139oao/aster-core/rules/wrapper"
	"github.com/Miku0139oao/aster-core/tunnel/statistic"

	"golang.org/x/exp/slices"
)

const (
	queueCapacity = 64 // chan capacity tcpQueue and udpQueue

	// udpWorkerCapacity is the queue length of one UDP worker. All flows of the
	// worker share it, so it holds more than the burst of a single flow.
	udpWorkerCapacity          = 256
	udpWorkerCapacityLowMemory = 64 // under with_low_memory
)

var (
	status        = atomic.NewInt32Enum(Suspend)
	udpInit       sync.Once
	udpQueues     []chan C.PacketAdapter
	natTable      = nat.New()
	rules         []C.Rule
	ruleStats     *RW.PassStats // statistics shared by rules, nil when they count for themselves
	ruleIndex     []domainRun   // domain index of rules, nil without ruleStats
	listeners     = make(map[string]C.InboundListener)
	subRules      map[string][]C.Rule
	proxies       = make(map[string]C.Proxy)
	providers     map[string]P.ProxyProvider
	ruleProviders map[string]P.RuleProvider
	configMux     sync.RWMutex

	// for compatibility, lazy init
	tcpQueue  chan C.ConnContext
	tcpInOnce sync.Once
	udpQueue  chan C.PacketAdapter
	udpInOnce sync.Once

	// Outbound Rule
	mode = Rule

	// default timeout for UDP session
	udpTimeout = 60 * time.Second

	findProcessMode = atomic.NewInt32Enum(process.FindProcessStrict)

	ruleUpdateCallback   = utils.NewCallback[P.RuleProvider]()
	routingState         stdatomic.Pointer[routingSnapshot]
	snifferState         stdatomic.Pointer[snifferSnapshot]
	udpNATAdmissionDrops stdatomic.Uint64
)

type snifferSnapshot struct {
	dispatcher *sniffer.Dispatcher
	enabled    bool
}

type routingSnapshot struct {
	proxies       map[string]C.Proxy
	providers     map[string]P.ProxyProvider
	ruleProviders map[string]P.RuleProvider
	rules         []C.Rule
	ruleStats     *RW.PassStats
	ruleIndex     []domainRun
	subRules      map[string][]C.Rule
	mode          TunnelMode
}

// ruleMatchContext holds per-match mutable state for RuleMatchHelper
// callbacks. The helper func values are bound once in the pool New func so
// resolveMetadata does not allocate closures on every TCP/UDP flow.
type ruleMatchContext struct {
	metadata             *C.Metadata
	state                *routingSnapshot
	resolved             bool
	attemptProcessLookup bool
	helper               C.RuleMatchHelper
}

var ruleMatchContextPool = sync.Pool{
	New: func() any {
		ctx := new(ruleMatchContext)
		ctx.helper = C.RuleMatchHelper{
			ResolveIP:     ctx.resolveIP,
			FindProcess:   ctx.findProcess,
			CheckPassRule: ctx.checkPassRule,
		}
		return ctx
	},
}

func init() {
	publishRoutingState()
	snifferState.Store(&snifferSnapshot{})
}

// publishRoutingState must be called while configMux is held, except during
// package initialization before concurrent access is possible.
func publishRoutingState() {
	routingState.Store(&routingSnapshot{
		proxies:       proxies,
		providers:     providers,
		ruleProviders: ruleProviders,
		rules:         rules,
		ruleStats:     ruleStats,
		ruleIndex:     ruleIndex,
		subRules:      subRules,
		mode:          mode,
	})
}

type tunnel struct{}

var (
	Tunnel                    = tunnel{}
	_      C.Tunnel           = Tunnel
	_      P.Tunnel           = Tunnel
	_      proxydialer.Tunnel = Tunnel
)

func (t tunnel) HandleTCPConn(conn net.Conn, metadata *C.Metadata) {
	connCtx := icontext.NewConnContext(conn, metadata)
	handleTCPConn(connCtx)
}

func initUDP() {
	numUDPWorkers := 4
	if num := runtime.GOMAXPROCS(0); num > numUDPWorkers {
		numUDPWorkers = num
	}

	udpQueues = make([]chan C.PacketAdapter, numUDPWorkers)
	for i := 0; i < numUDPWorkers; i++ {
		queue := make(chan C.PacketAdapter, udpWorkerQueueCapacity())
		udpQueues[i] = queue
		go processUDP(queue)
	}
}

// udpWorkerQueueCapacity returns the queue length of one UDP worker.
func udpWorkerQueueCapacity() int {
	if features.WithLowMemory {
		return udpWorkerCapacityLowMemory
	}
	return udpWorkerCapacity
}

// HandleUDPPacket queues one inbound packet for a worker without blocking. All
// packets of a flow go through the same worker, which keeps them in the order in
// which they arrive.
func (t tunnel) HandleUDPPacket(packet C.UDPPacket, metadata *C.Metadata) {
	udpInit.Do(initUDP)

	packetAdapter := C.NewPacketAdapter(packet, metadata)

	select {
	case udpQueues[udpQueueIndex(packetAdapter.Key())] <- packetAdapter:
	default:
		packetAdapter.Drop()
		recordUDPDrop(&udpWorkerQueueDrops, "worker queue limit reached")
	}
}

// udpQueueIndex picks the worker shard for a flow.
//
// Hashing the whole UDPNatKey (two strings, two AddrPorts and more) costs about
// 37 ns per packet. The AddrPort is the hot discriminator and is enough to
// spread ordinary flows, so it is hashed alone when it is valid.
//
// The raw path (sing inbounds pass a customAddr with no AddrPort) must still
// hash the whole key: hashing only the valid parts would collapse every such
// flow onto one shard and serialise them behind a single worker.
func udpQueueIndex(key C.UDPNatKey) uint {
	var hash uint64
	if key.AddrPort.IsValid() {
		hash = utils.MapHashComparable(key.AddrPort)
	} else {
		hash = utils.MapHashComparable(key)
	}
	return uint(hash) % uint(len(udpQueues))
}

func (t tunnel) NatTable() C.NatTable {
	return natTable
}

func (t tunnel) Proxies() map[string]C.Proxy {
	return routingState.Load().proxies
}

func (t tunnel) Providers() map[string]P.ProxyProvider {
	return routingState.Load().providers
}

func (t tunnel) RuleProviders() map[string]P.RuleProvider {
	return routingState.Load().ruleProviders
}

// externalRuleProviderRefs holds rule-provider names consumed outside tunnel
// rules: sniffer force-domain / skip-domain / skip-src-address /
// skip-dst-address matchers and dns.fake-ip-filter / dns.nameserver-policy.
// Those matchers bind the provider object at parse time and observe refreshes
// in place, so they can change host and routing decisions without any tunnel
// rule edit.
var externalRuleProviderRefs stdatomic.Pointer[map[string]struct{}]

// UpdateExternalRuleProviderReferences replaces the set of rule-provider names
// that are consumed outside tunnel rules (sniffer matchers, dns.fake-ip-filter
// and dns.nameserver-policy). RuleProviderReferenced reports them as
// referenced so provider refreshes still flush learned kernel-direct state.
func UpdateExternalRuleProviderReferences(names []string) {
	set := make(map[string]struct{}, len(names))
	for _, name := range names {
		if name != "" {
			set[name] = struct{}{}
		}
	}
	externalRuleProviderRefs.Store(&set)
}

// RuleProviderReferenced reports whether any active rule (including rules
// nested inside logical rules or sub-rules) references the named rule provider,
// or whether a matcher outside tunnel rules (sniffer, dns fake-ip-filter /
// nameserver-policy) consumes it. A provider update that nothing consumes
// cannot change routing decisions, so callers can skip flushing learned
// kernel-direct state for it.
func RuleProviderReferenced(name string) bool {
	state := routingState.Load()
	if state == nil {
		return true
	}
	if refs := externalRuleProviderRefs.Load(); refs != nil {
		if _, ok := (*refs)[name]; ok {
			return true
		}
	}
	contains := func(rules []C.Rule) bool {
		for _, rule := range rules {
			for _, providerName := range rule.ProviderNames() {
				if providerName == name {
					return true
				}
			}
		}
		return false
	}
	if contains(state.rules) {
		return true
	}
	for _, rules := range state.subRules {
		if contains(rules) {
			return true
		}
	}
	return false
}

func (t tunnel) RuleUpdateCallback() *utils.Callback[P.RuleProvider] {
	return ruleUpdateCallback
}

func OnSuspend() {
	status.Store(Suspend)
}

func OnInnerLoading() {
	status.Store(Inner)
}

func OnRunning() {
	status.Store(Running)
}

func Status() TunnelStatus {
	return status.Load()
}

func SetSniffing(enabled bool) {
	for {
		current := snifferState.Load()
		if current == nil || current.dispatcher == nil || !current.dispatcher.Enable() {
			return
		}
		next := &snifferSnapshot{dispatcher: current.dispatcher, enabled: enabled}
		if snifferState.CompareAndSwap(current, next) {
			return
		}
	}
}

func IsSniffing() bool {
	current := snifferState.Load()
	return current != nil && current.enabled
}

// TCPIn return fan-in queue
// Deprecated: using Tunnel instead
func TCPIn() chan<- C.ConnContext {
	tcpInOnce.Do(func() {
		tcpQueue = make(chan C.ConnContext, queueCapacity)
		go func() {
			for connCtx := range tcpQueue {
				go handleTCPConn(connCtx)
			}
		}()
	})
	return tcpQueue
}

// UDPIn return fan-in udp queue
// Deprecated: using Tunnel instead
func UDPIn() chan<- C.PacketAdapter {
	udpInOnce.Do(func() {
		udpQueue = make(chan C.PacketAdapter, queueCapacity)
		go func() {
			for packet := range udpQueue {
				Tunnel.HandleUDPPacket(packet, packet.Metadata())
			}
		}()
	})
	return udpQueue
}

// NatTable return nat table
func NatTable() C.NatTable {
	return natTable
}

// Rules return all rules
func Rules() []C.Rule {
	return routingState.Load().rules
}

func Listeners() map[string]C.InboundListener {
	return listeners
}

// UpdateRules handle update rules
func UpdateRules(newRules []C.Rule, newSubRule map[string][]C.Rule, rp map[string]P.RuleProvider) {
	newStats := RW.StatsOf(newRules)
	newIndex := newRuleIndex(newRules, newStats)
	configMux.Lock()
	retired := ruleProviders
	rules = newRules
	// These belong to the rule list, so every later snapshot carries them until
	// the list is replaced.
	ruleStats = newStats
	ruleIndex = newIndex
	ruleProviders = rp
	subRules = newSubRule
	publishRoutingState()
	configMux.Unlock()
	closeRetiredProviders(retired, rp)
	kerneldirect.Flush()
}

// Proxies return all proxies.
func Proxies() map[string]C.Proxy {
	return routingState.Load().proxies
}

// Providers return all compatible providers.
func Providers() map[string]P.ProxyProvider {
	return routingState.Load().providers
}

// RuleProviders return all loaded rule providers.
func RuleProviders() map[string]P.RuleProvider {
	return routingState.Load().ruleProviders
}

func sameProvider(left, right any) bool {
	if left == nil || right == nil {
		return left == nil && right == nil
	}
	leftValue, rightValue := reflect.ValueOf(left), reflect.ValueOf(right)
	if leftValue.Type() != rightValue.Type() {
		return false
	}
	if leftValue.Kind() == reflect.Pointer {
		return leftValue.Pointer() == rightValue.Pointer()
	}
	if leftValue.Type().Comparable() {
		return leftValue.Interface() == rightValue.Interface()
	}
	return false
}

func closeRetiredProviders[T P.Provider](previous, current map[string]T) {
	for _, oldProvider := range previous {
		stillActive := false
		for _, newProvider := range current {
			if sameProvider(oldProvider, newProvider) {
				stillActive = true
				break
			}
		}
		if stillActive {
			continue
		}
		if closer, ok := any(oldProvider).(io.Closer); ok {
			_ = closer.Close()
		}
	}
}

// UpdateProxies handle update proxies.
func UpdateProxies(newProxies map[string]C.Proxy, newProviders map[string]P.ProxyProvider) {
	configMux.Lock()
	retired := providers
	proxies = newProxies
	providers = newProviders
	publishRoutingState()
	configMux.Unlock()
	closeRetiredProviders(retired, newProviders)
	kerneldirect.Flush()
}

func UpdateListeners(newListeners map[string]C.InboundListener) {
	configMux.Lock()
	defer configMux.Unlock()
	listeners = newListeners
}

func UpdateSniffer(dispatcher *sniffer.Dispatcher) {
	enabled := dispatcher != nil && dispatcher.Enable()
	snifferState.Store(&snifferSnapshot{dispatcher: dispatcher, enabled: enabled})
}

// Mode return current mode
func Mode() TunnelMode {
	return routingState.Load().mode
}

// SetMode change the mode of tunnel
func SetMode(m TunnelMode) {
	configMux.Lock()
	mode = m
	publishRoutingState()
	configMux.Unlock()
	kerneldirect.Flush()
}

func FindProcessMode() process.FindProcessMode {
	return findProcessMode.Load()
}

// SetFindProcessMode replace SetAlwaysFindProcess
// always find process info if legacyAlways = true or mode.Always() = true, may be increase many memory
func SetFindProcessMode(mode process.FindProcessMode) {
	findProcessMode.Store(mode)
}

func isHandle(t C.Type) bool {
	status := status.Load()
	return status == Running || (status == Inner && t == C.INNER)
}

func fixMetadata(metadata *C.Metadata) {
	// first unmap dstIP
	metadata.DstIP = metadata.DstIP.Unmap()
	// handle IP string on host. ParseAddr allocates on failure, so skip hosts
	// that cannot be an address (empty, domains) on the per-packet path.
	if !hostLooksLikeIP(metadata.Host) {
		return
	}
	if ip, err := netip.ParseAddr(metadata.Host); err == nil {
		metadata.DstIP = ip.Unmap()
		metadata.Host = ""
	}
}

// hostLooksLikeIP reports whether host might be an IP literal. False negatives
// only skip ParseAddr for values that would fail anyway.
func hostLooksLikeIP(host string) bool {
	n := len(host)
	if n == 0 {
		return false
	}
	sawColon := false
	sawDot := false
	for i := 0; i < n; i++ {
		c := host[i]
		switch {
		case c == ':':
			sawColon = true
		case c == '.':
			sawDot = true
		case c == '%':
			// IPv6 zone id; the remainder is an interface name, not hex.
			return sawColon
		case c >= '0' && c <= '9':
		case c >= 'a' && c <= 'f', c >= 'A' && c <= 'F':
		default:
			return false
		}
	}
	return sawColon || sawDot
}

func needLookupIP(metadata *C.Metadata) bool {
	return resolver.MappingEnabled() && metadata.Host == "" && metadata.DstIP.IsValid()
}

func preHandleMetadata(metadata *C.Metadata) error {
	// preprocess enhanced-mode metadata
	if needLookupIP(metadata) {
		host, exist := resolver.FindHostByIP(metadata.DstIP)
		if exist {
			metadata.Host = host
			metadata.DNSMode = C.DNSMapping
			if resolver.IsFakeIP(metadata.DstIP) {
				// only clear dstIP if it is confirmed to be a fake IP
				metadata.DstIP = netip.Addr{}
				metadata.DNSMode = C.DNSFakeIP
			} else if node, ok := resolver.DefaultHosts.Search(host, false); ok {
				// redir-host should lookup the hosts
				metadata.DstIP, _ = node.RandIP()
			} else if node != nil && node.IsDomain {
				metadata.Host = node.Domain
			}
		} else if resolver.IsFakeIP(metadata.DstIP) {
			return fmt.Errorf("fake DNS record %s missing", metadata.DstIP)
		}
	} else if metadata.Host != "" {
		// try use domain mapping; empty Host cannot match a domain mapping
		if node, ok := resolver.DefaultHosts.Search(metadata.Host, true); ok {
			metadata.Host = node.Domain
		}
	}

	return nil
}

// preCheckMetadata performs the only failing part of preHandleMetadata without
// cloning and mutating the complete per-packet metadata object. startUDPFlow
// runs it only when creating a flow, never on already-loaded flows.
func preCheckMetadata(metadata *C.Metadata) error {
	if !needLookupIP(metadata) {
		return nil
	}
	if _, exist := resolver.FindHostByIP(metadata.DstIP); !exist && resolver.IsFakeIP(metadata.DstIP) {
		return fmt.Errorf("fake DNS record %s missing", metadata.DstIP)
	}
	return nil
}

func resolveMetadata(metadata *C.Metadata) (proxy C.Proxy, rule C.Rule, err error) {
	state := routingState.Load()
	if metadata.SpecialProxy != "" {
		var exist bool
		proxy, exist = state.proxies[metadata.SpecialProxy]
		if !exist {
			err = fmt.Errorf("proxy %s not found", metadata.SpecialProxy)
		}
		return
	}

	resolved := false
	if metadata.Host != "" {
		if node, ok := resolver.DefaultHosts.Search(metadata.Host, false); ok {
			metadata.DstIP, _ = node.RandIP()
			resolved = true
		}
	}

	findMode := FindProcessMode()
	switch state.mode {
	case Direct, Global:
		// Original resolveMetadata ran FindProcessAlways before the mode
		// switch, so Direct/Global still populated process metadata.
		if findMode != process.FindProcessAlways {
			if state.mode == Direct {
				proxy = state.proxies["DIRECT"]
			} else {
				proxy = state.proxies["GLOBAL"]
			}
			return
		}
	}

	ctx := ruleMatchContextPool.Get().(*ruleMatchContext)
	ctx.metadata = metadata
	ctx.state = state
	ctx.resolved = resolved
	ctx.attemptProcessLookup = metadata.Type != C.INNER
	defer func() {
		ctx.metadata = nil
		ctx.state = nil
		ruleMatchContextPool.Put(ctx)
	}()
	helper := ctx.helper
	switch findMode {
	case process.FindProcessAlways:
		ctx.findProcess()
		helper.FindProcess = nil
	case process.FindProcessOff:
		helper.FindProcess = nil
	}
	switch state.mode {
	case Direct:
		proxy = state.proxies["DIRECT"]
	case Global:
		proxy = state.proxies["GLOBAL"]
	default:
		proxy, rule, err = matchWithState(metadata, helper, state)
	}
	return
}

func (c *ruleMatchContext) resolveIP() {
	metadata := c.metadata
	if metadata == nil || c.resolved || metadata.Host == "" || metadata.Resolved() {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), resolver.DefaultDNSTimeout)
	defer cancel()
	ip, err := resolver.ResolveIP(ctx, metadata.Host)
	if err != nil {
		log.Debugln("[DNS] resolve %s error: %s", metadata.Host, err.Error())
	} else {
		log.Debugln("[DNS] %s --> %s", metadata.Host, ip.String())
		metadata.DstIP = ip
	}
	c.resolved = true
}

func (c *ruleMatchContext) findProcess() {
	metadata := c.metadata
	if metadata == nil || !c.attemptProcessLookup {
		return
	}
	c.attemptProcessLookup = false
	if !features.CMFA {
		// normal check for process
		uid, path, err := process.FindProcessName(metadata.NetWork.String(), metadata.SrcIP, int(metadata.SrcPort))
		if err != nil {
			log.Debugln("[Process] find process error for %s: %v", metadata.String(), err)
		} else {
			metadata.Process = filepath.Base(path)
			metadata.ProcessPath = path
			metadata.Uid = uid

			if pkg, err := process.FindPackageName(metadata); err == nil { // for android (not CMFA) package names
				metadata.Process = pkg
			}
		}
		return
	}
	// check package names
	pkg, err := process.FindPackageName(metadata)
	if err != nil {
		log.Debugln("[Process] find process error for %s: %v", metadata.String(), err)
	} else {
		metadata.Process = pkg
	}
}

func (c *ruleMatchContext) checkPassRule(adapterName string) bool {
	state := c.state
	metadata := c.metadata
	if state == nil || metadata == nil {
		return false
	}
	adapter, ok := state.proxies[adapterName]
	if !ok {
		return false
	}
	for a := adapter; a != nil; a = a.Unwrap(metadata, false) {
		if a.Type() == C.PassRule {
			return true
		}
	}
	return false
}

// processUDP starts a loop to handle udp packet
func processUDP(queue chan C.PacketAdapter) {
	for packet := range queue {
		handleUDPConn(packet)
	}
}

// handleUDPConn checks one packet, normalizes its destination and hands it to its
// flow, which it creates when there is none.
func handleUDPConn(packet C.PacketAdapter) {
	metadata := packet.Metadata()
	if !isHandle(metadata.Type) {
		packet.Drop()
		return
	}

	if !metadata.Valid() {
		packet.Drop()
		log.Warnln("[Metadata] not valid: %#v", metadata)
		return
	}
	fixMetadata(metadata) // fix some metadata not set via metadata.SetRemoteAddr or metadata.SetRemoteAddress

	key := packet.Key()
	if !key.IsValid() {
		packet.Drop()
		log.Warnln("[UDP] reject packet with invalid source NAT key")
		return
	}
	sender, loaded, admitted := natTable.GetOrCreate(key, func() C.PacketSender {
		sender := newPacketSender()
		state := snifferState.Load()
		if state != nil && state.enabled && state.dispatcher != nil {
			return state.dispatcher.UDPSniff(packet, sender)
		}
		return sender
	})
	if !admitted {
		packet.Drop()
		recordUDPDrop(&udpNATAdmissionDrops, "NAT flow limit reached")
		return
	}
	if !loaded {
		startUDPFlow(packet, key, sender)
		return
	}
	sender.Send(packet) // nonblocking
}

// startUDPFlow sends the first packet of a flow and dials its outbound in the
// background. sender is the entry just created for key in natTable.
func startUDPFlow(packet C.PacketAdapter, key C.UDPNatKey, sender C.PacketSender) {
	originMetadata := packet.Metadata()

	// Only flow creation needs this fake-IP mapping check. Established
	// flows resolve packets through their stored NAT mapping, so doing the
	// pool reverse lookup for every datagram serialized unrelated flows
	// behind the fake-IP pool mutex (and a bbolt read when persistent).
	if err := preCheckMetadata(originMetadata); err != nil {
		sender.Close()
		natTable.Delete(key)
		packet.Drop()
		log.Debugln("[Metadata PreHandle] error: %s", err)
		return
	}

	writeBackTarget := packet.WriteBackTarget()

	dial := func() (C.PacketConn, C.WriteBackProxy, error) {
		metadata := originMetadata.Clone() // don't modify PacketAdapter's metadata

		if err := sender.DoSniff(metadata); err != nil {
			log.Warnln("[UDP] DoSniff error: %s", err.Error())
			return nil, nil, err
		}

		if err := preHandleMetadata(metadata); err != nil {
			log.Warnln("[UDP] Destination metadata became invalid: %s", err)
			return nil, nil, err
		}

		proxy, rule, err := resolveMetadata(metadata)
		if err != nil {
			log.Warnln("[UDP] Parse metadata failed: %s", err.Error())
			return nil, nil, err
		}
		observeKernelDirectFlow(metadata, proxy)

		dialMetadata := metadata.Pure()
		ctx, cancel := context.WithTimeout(context.Background(), C.DefaultUDPTimeout)
		defer cancel()
		rawPc, err := retry(ctx, func(ctx context.Context) (C.PacketConn, error) {
			return proxy.ListenPacketContext(ctx, dialMetadata)
		}, func(err error) {
			logMetadataErr(metadata, rule, proxy, err)
		})
		if err != nil {
			return nil, nil, err
		}
		// ListenPacketContext / ResolveUDP may fill DstIP for domain-only
		// DIRECT UDP. Lobby-issued battle IPs often arrive as UDP first.
		observeKernelDirectFlow(dialMetadata, proxy)
		logMetadata(metadata, rule, rawPc)

		pc := statistic.NewUDPTracker(rawPc, statistic.DefaultManager, metadata, rule, 0, 0, true)

		sender.AddMapping(originMetadata, dialMetadata)
		oAddrPort := dialMetadata.AddrPort()
		writeBackProxy := nat.NewWriteBackProxy(writeBackTarget)

		go handleUDPToLocal(writeBackProxy, pc, sender, key, oAddrPort)
		return pc, writeBackProxy, nil
	}

	// The queue owns packet after Send, so dial must not use it.
	sender.Send(packet) // nonblocking

	go func() {
		pc, proxy, err := dial()
		if err != nil {
			sender.Close()
			natTable.Delete(key)
			return
		}
		sender.Process(pc, proxy)
	}()
}

func handleTCPConn(connCtx C.ConnContext) {
	if !isHandle(connCtx.Metadata().Type) {
		_ = connCtx.Conn().Close()
		return
	}

	defer func(conn net.Conn) {
		_ = conn.Close()
	}(connCtx.Conn())

	metadata := connCtx.Metadata()
	if !metadata.Valid() {
		log.Warnln("[Metadata] not valid: %#v", metadata)
		return
	}
	fixMetadata(metadata) // fix some metadata not set via metadata.SetRemoteAddr or metadata.SetRemoteAddress

	// Do not drop REDIR/TUN SYNs here. auto-redirect has already stolen the
	// only copy of the packet; returning would blackhole DIRECT and any
	// unmarked proxy dial (konjac-ai, mo2, etc.). Loop prevention belongs
	// on DIRECT.CheckConn + ObserveFlow + the zero-byte reaper.

	preHandleFailed := false
	if err := preHandleMetadata(metadata); err != nil {
		log.Debugln("[Metadata PreHandle] error: %s", err)
		preHandleFailed = true
	}

	conn := connCtx.Conn()
	conn.ResetPeeked() // reset before sniffer
	state := snifferState.Load()
	if state != nil && state.enabled && state.dispatcher != nil {
		// Try to sniff a domain when `preHandleMetadata` failed, this is usually
		// caused by a "Fake DNS record missing" error when enhanced-mode is fake-ip.
		if state.dispatcher.TCPSniff(conn, metadata) {
			// we now have a domain name
			preHandleFailed = false
		}
	}

	// If both trials have failed, we can do nothing but give up
	if preHandleFailed {
		log.Debugln("[Metadata PreHandle] failed to sniff a domain for connection %s --> %s, give up",
			metadata.SourceDetail(), metadata.RemoteAddress())
		return
	}

	peekMutex := sync.Mutex{}
	if !conn.Peeked() {
		peekMutex.Lock()
		go func() {
			defer peekMutex.Unlock()
			_ = conn.SetReadDeadline(time.Now().Add(200 * time.Millisecond))
			_, _ = conn.Peek(1)
			_ = conn.SetReadDeadline(time.Time{})
		}()
	}

	proxy, rule, err := resolveMetadata(metadata)
	if err != nil {
		log.Warnln("[Metadata] parse failed: %s", err.Error())
		return
	}
	observeKernelDirectFlow(metadata, proxy)

	dialMetadata := metadata
	if len(metadata.Host) > 0 {
		if node, ok := resolver.DefaultHosts.Search(metadata.Host, false); ok {
			if dstIp, _ := node.RandIP(); !resolver.IsFakeIP(dstIp) {
				dialMetadata.DstIP = dstIp
				dialMetadata.DNSMode = C.DNSHosts
				dialMetadata = dialMetadata.Pure()
			}
		}
	}

	var peekBytes []byte
	var peekLen int

	ctx, cancel := context.WithTimeout(context.Background(), C.DefaultTCPTimeout)
	defer cancel()
	remoteConn, err := retry(ctx, func(ctx context.Context) (remoteConn C.Conn, err error) {
		remoteConn, err = proxy.DialContext(ctx, dialMetadata)
		if err != nil {
			return
		}

		if N.NeedHandshake(remoteConn) {
			defer func() {
				if err != nil {
					_ = remoteConn.Close()
					for _, chain := range remoteConn.Chains() {
						if chain == "REJECT" {
							err = nil
							return
						}
					}
					remoteConn = nil
				}
			}()
			peekMutex.Lock()
			defer peekMutex.Unlock()
			peekBytes, _ = conn.Peek(conn.Buffered())
			_, err = remoteConn.Write(peekBytes)
			if err != nil {
				return
			}
			if peekLen = len(peekBytes); peekLen > 0 {
				_, _ = conn.Discard(peekLen)
			}
		}
		return
	}, func(err error) {
		logMetadataErr(metadata, rule, proxy, err)
	})
	if err != nil {
		return
	}
	// resolveMetadata may not have a dest IP yet (domain-only match).
	// After a successful DIRECT dial the peer address is known.
	observeKernelDirectFlowAfterDial(metadata, proxy, remoteConn)
	logMetadata(metadata, rule, remoteConn)

	remoteConn = statistic.NewTCPTracker(remoteConn, statistic.DefaultManager, metadata, rule, int64(peekLen), 0, true)
	defer func(remoteConn C.Conn) {
		_ = remoteConn.Close()
	}(remoteConn)

	_ = conn.SetReadDeadline(time.Now()) // stop unfinished peek
	peekMutex.Lock()
	defer peekMutex.Unlock()
	_ = conn.SetReadDeadline(time.Time{}) // reset
	handleSocket(conn, remoteConn)
}

func logMetadataErr(metadata *C.Metadata, rule C.Rule, proxy C.ProxyAdapter, err error) {
	if rule == nil {
		log.Warnln("[%s] dial %s %s --> %s error: %s", strings.ToUpper(metadata.NetWork.String()), proxy.Name(), metadata.SourceDetail(), metadata.RemoteAddress(), err.Error())
	} else {
		log.Warnln("[%s] dial %s (match %s/%s) %s --> %s error: %s", strings.ToUpper(metadata.NetWork.String()), proxy.Name(), rule.RuleType().String(), rule.Payload(), metadata.SourceDetail(), metadata.RemoteAddress(), err.Error())
	}
}

func logMetadata(metadata *C.Metadata, rule C.Rule, remoteConn C.Connection) {
	if !log.Enabled(log.INFO) {
		return
	}
	switch {
	case metadata.SpecialProxy != "":
		log.Infoln("[%s] %s --> %s using %s", strings.ToUpper(metadata.NetWork.String()), metadata.SourceDetail(), metadata.RemoteAddress(), remoteConn.Chains().String())
	case rule != nil:
		if rule.Payload() != "" {
			log.Infoln("[%s] %s --> %s match %s using %s", strings.ToUpper(metadata.NetWork.String()), metadata.SourceDetail(), metadata.RemoteAddress(), fmt.Sprintf("%s(%s)", rule.RuleType().String(), rule.Payload()), remoteConn.Chains().String())
		} else {
			log.Infoln("[%s] %s --> %s match %s using %s", strings.ToUpper(metadata.NetWork.String()), metadata.SourceDetail(), metadata.RemoteAddress(), rule.RuleType().String(), remoteConn.Chains().String())
		}
	case Mode() == Global:
		log.Infoln("[%s] %s --> %s using GLOBAL", strings.ToUpper(metadata.NetWork.String()), metadata.SourceDetail(), metadata.RemoteAddress())
	case Mode() == Direct:
		log.Infoln("[%s] %s --> %s using DIRECT", strings.ToUpper(metadata.NetWork.String()), metadata.SourceDetail(), metadata.RemoteAddress())
	default:
		log.Infoln("[%s] %s --> %s doesn't match any rule using %s", strings.ToUpper(metadata.NetWork.String()), metadata.SourceDetail(), metadata.RemoteAddress(), remoteConn.Chains().String())
	}
}

func match(metadata *C.Metadata, helper C.RuleMatchHelper) (C.Proxy, C.Rule, error) {
	return matchWithState(metadata, helper, routingState.Load())
}

func matchWithState(metadata *C.Metadata, helper C.RuleMatchHelper, state *routingSnapshot) (C.Proxy, C.Rule, error) {
	var rematchChain []string
	for {
		var rematchProxy C.Proxy
		var rematchRule C.Rule
		scanned, stats, index := getRules(metadata, state)
		stop := len(scanned) // position the scan ends on, for stats
	GetRules:
		for i := 0; i < len(scanned); i++ {
			if len(index) != 0 && i == index[0].start {
				i = index[0].next(metadata.RuleHost())
				index = index[1:]
				if i == len(scanned) {
					break
				}
			}

			rule := scanned[i]
			var matched bool
			var ada string
			if stats != nil {
				// StatsOf only accepts lists that consist of this type.
				matched, ada = rule.(*RW.RuleWrapper).MatchScan(metadata, helper)
			} else {
				matched, ada = rule.Match(metadata, helper)
			}
			if !matched {
				continue
			}
			adapter, ok := state.proxies[ada]
			if !ok {
				continue
			}

			// parse multi-layer nesting
			for adapter := adapter; adapter != nil; adapter = adapter.Unwrap(metadata, false) {
				if adapter.Type() == C.Pass {
					log.Debugln("%s match Pass rule", adapter.Name())
					continue GetRules
				}
				if adapter.Type() == C.Rematch {
					log.Debugln("%s match Rematch rule", adapter.Name())
					rematchProxy = adapter
					rematchRule = rule
					stop = i
					break GetRules
				}
			}

			if metadata.NetWork == C.UDP && !adapter.SupportUDP() {
				log.Debugln("%s UDP is not supported", adapter.Name())
				continue
			}

			if stats != nil {
				stats.Record(i, time.Now().UnixNano())
			}
			return adapter, rule, nil
		}
		if stats != nil {
			stats.Record(stop, time.Now().UnixNano())
		}
		if rematchProxy != nil {
			if slices.Contains(rematchChain, rematchProxy.Name()) {
				log.Warnln("[Rule] rematch cycle detected on %s", rematchProxy.Name())
				return rematchProxy, rematchRule, nil
			}
			rematchChain = append(rematchChain, rematchProxy.Name())
			conn, err := rematchProxy.DialContext(context.Background(), metadata) // not a real connection, just for metadata update
			if conn != nil {
				_ = conn.Close()
			}
			if err != nil {
				log.Warnln("[Rule] rematch proxy %s failed to update metadata: %s", rematchProxy.Name(), err)
				return rematchProxy, rematchRule, nil
			}
			log.Debugln("[Rule] rematch proxy %s update metadata to rematch-name=%q sub-rule=%q", rematchProxy.Name(), metadata.InName, metadata.SpecialRules)
			continue
		}
		return state.proxies["DIRECT"], nil, nil
	}
}

// getRules returns the rule list for metadata together with its shared statistics
// and domain index. Both are nil for a sub-rule list, whose rules are neither
// counted nor indexed, and for a list whose rules count for themselves.
func getRules(metadata *C.Metadata, state *routingSnapshot) ([]C.Rule, *RW.PassStats, []domainRun) {
	if sr, ok := state.subRules[metadata.SpecialRules]; ok {
		return sr, nil, nil
	}
	return state.rules, state.ruleStats, state.ruleIndex
}

func observeKernelDirectFlow(metadata *C.Metadata, proxy C.ProxyAdapter) {
	if !kerneldirect.HasConsumers() {
		return
	}
	if metadata == nil || !kernelDirectProxyIsDirect(metadata, proxy) {
		return
	}
	addr := metadata.DstIP.Unmap()
	if !addr.IsValid() || resolver.IsFakeIP(addr) {
		return
	}
	host := metadata.Host
	if host == "" {
		host = addr.String()
	}
	kerneldirect.ObserveFlow(host, addr, 10*time.Minute)
}

// kernelDirectProxyIsDirect reports whether the selected outbound is DIRECT
// after unwrapping groups (漏網之魚, 節點選擇, URLTest, etc.). Learning only
// C.Direct adapters left MATCH/group→DIRECT dests in TUN, so Aster's own
// SYN was auto-redirected again and leaked zero-byte connections.
func kernelDirectProxyIsDirect(metadata *C.Metadata, proxy C.ProxyAdapter) bool {
	if proxy == nil {
		return false
	}
	for i := 0; i < 16; i++ {
		switch proxy.Type() {
		case C.Direct, C.Compatible:
			return true
		}
		next := proxy.Unwrap(metadata, false)
		if next == nil {
			return false
		}
		nextAdapter := next.Adapter()
		if nextAdapter == nil || nextAdapter == proxy {
			return false
		}
		proxy = nextAdapter
	}
	return false
}

func observeKernelDirectFlowAfterDial(metadata *C.Metadata, proxy C.ProxyAdapter, remote net.Conn) {
	if metadata == nil || !kernelDirectProxyIsDirect(metadata, proxy) {
		return
	}
	if !metadata.DstIP.IsValid() || resolver.IsFakeIP(metadata.DstIP) {
		if addr := destIPFromConn(remote); addr.IsValid() && !resolver.IsFakeIP(addr) {
			metadata.DstIP = addr
		}
	}
	observeKernelDirectFlow(metadata, proxy)
}

func destIPFromConn(conn net.Conn) netip.Addr {
	if conn == nil {
		return netip.Addr{}
	}
	remote := conn.RemoteAddr()
	if remote == nil {
		return netip.Addr{}
	}
	var parsed C.Metadata
	if err := parsed.SetRemoteAddr(remote); err != nil {
		return netip.Addr{}
	}
	return parsed.DstIP.Unmap()
}

// isHijackedLocalTCP reports a transparent-inbound TCP SYN whose source is a
// local interface (or loopback) and whose dest is a public address. That is
// Aster's own DIRECT dial being re-captured by auto-redirect. LAN clients
// (192.168.1.0/24 etc.) and all UDP — including ePDG 500/4500 — return false.
func isHijackedLocalTCP(metadata *C.Metadata) bool {
	if metadata == nil || metadata.NetWork != C.TCP {
		return false
	}
	switch metadata.Type {
	case C.REDIR, C.TPROXY, C.TUN:
	default:
		return false
	}
	src := metadata.SourceAddrPort().Addr()
	if !src.IsValid() {
		return false
	}
	dst := metadata.DstIP.Unmap()
	if !dst.IsValid() || !dst.IsGlobalUnicast() || dst.IsPrivate() || dst.IsLoopback() {
		return false
	}
	src = src.Unmap()
	isLocalIP, err := iface.IsLocalIp(src)
	if err != nil {
		if !src.IsLoopback() {
			return false
		}
	} else if !isLocalIP && !src.IsLoopback() {
		return false
	}
	// Only drop the DIRECT self-hijack. Proxy node IPs must still go out;
	// rejecting every public dest here breaks VLESS (konjac-ai, mo2, etc.).
	return Tunnel.ClassifyKernelDirect(*metadata, metadata.Host, dst)
}

func shouldStopRetry(err error) bool {
	if errors.Is(err, resolver.ErrIPNotFound) {
		return true
	}
	if errors.Is(err, resolver.ErrIPVersion) {
		return true
	}
	if errors.Is(err, resolver.ErrIPv6Disabled) {
		return true
	}
	if errors.Is(err, loopback.ErrReject) {
		return true
	}
	return false
}

func retry[T any](ctx context.Context, ft func(context.Context) (T, error), fe func(err error)) (t T, err error) {
	s := slowdown.New()
	for i := 0; i < 10; i++ {
		t, err = ft(ctx)
		if err != nil {
			if fe != nil {
				fe(err)
			}
			if shouldStopRetry(err) {
				return
			}
			if s.Wait(ctx) == nil {
				continue
			} else {
				return
			}
		} else {
			break
		}
	}
	return
}
