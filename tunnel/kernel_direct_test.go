package tunnel

import (
	"context"
	"math/rand"
	"net"
	"net/netip"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Miku0139oao/aster-core/component/iface"
	"github.com/Miku0139oao/aster-core/component/kerneldirect"
	C "github.com/Miku0139oao/aster-core/constant"
	RC "github.com/Miku0139oao/aster-core/rules/common"
	RW "github.com/Miku0139oao/aster-core/rules/wrapper"
)

type kernelDirectRejectAdapter struct{ benchmarkAdapter }

func (*kernelDirectRejectAdapter) Name() string              { return "REJECT" }
func (*kernelDirectRejectAdapter) Type() C.AdapterType       { return C.Reject }
func (a *kernelDirectRejectAdapter) Adapter() C.ProxyAdapter { return a }

func setupKernelDirectTest(t *testing.T, testRules []C.Rule) {
	t.Helper()
	oldMode := Mode()
	oldProxies, oldProviders := proxies, providers
	oldRules, oldSubRules, oldRuleProviders := rules, subRules, ruleProviders
	t.Cleanup(func() {
		SetMode(oldMode)
		UpdateProxies(oldProxies, oldProviders)
		UpdateRules(oldRules, oldSubRules, oldRuleProviders)
	})

	direct := &benchmarkAdapter{}
	reject := &kernelDirectRejectAdapter{}
	UpdateProxies(map[string]C.Proxy{
		direct.Name(): direct,
		reject.Name(): reject,
	}, nil)
	UpdateRules(testRules, nil, nil)
	SetMode(Rule)
}

type providerRefRule struct {
	C.Rule
	names []string
}

func (r providerRefRule) ProviderNames() []string { return r.names }

func TestRuleProviderReferenced(t *testing.T) {
	oldRules, oldSubRules, oldRuleProviders := rules, subRules, ruleProviders
	t.Cleanup(func() {
		UpdateRules(oldRules, oldSubRules, oldRuleProviders)
	})
	UpdateRules([]C.Rule{
		providerRefRule{names: []string{"active-provider"}},
	}, map[string][]C.Rule{
		"sub": {providerRefRule{names: []string{"nested-provider"}}},
	}, nil)
	if !RuleProviderReferenced("active-provider") {
		t.Fatal("top-level provider reference not detected")
	}
	if !RuleProviderReferenced("nested-provider") {
		t.Fatal("sub-rule provider reference not detected")
	}
	if RuleProviderReferenced("unused-provider") {
		t.Fatal("unreferenced provider reported as referenced")
	}
}

func TestRuleProviderReferencedIncludesExternalConsumers(t *testing.T) {
	oldRules, oldSubRules, oldRuleProviders := rules, subRules, ruleProviders
	previousExternal := externalRuleProviderRefs.Load()
	t.Cleanup(func() {
		UpdateRules(oldRules, oldSubRules, oldRuleProviders)
		externalRuleProviderRefs.Store(previousExternal)
	})
	UpdateRules(nil, nil, nil)

	UpdateExternalRuleProviderReferences([]string{"sniffer-provider"})
	if !RuleProviderReferenced("sniffer-provider") {
		t.Fatal("provider consumed outside tunnel rules not reported as referenced")
	}
	if RuleProviderReferenced("unused-provider") {
		t.Fatal("unreferenced provider reported as referenced")
	}

	UpdateExternalRuleProviderReferences(nil)
	if RuleProviderReferenced("sniffer-provider") {
		t.Fatal("cleared external provider reference still reported as referenced")
	}
}

func TestClassifyKernelDirectDestinationRules(t *testing.T) {
	setupKernelDirectTest(t, []C.Rule{
		RC.NewDomainSuffix("blocked.cn", "REJECT"),
		RC.NewDomainSuffix("cn", "DIRECT"),
		RC.NewMatch("REJECT"),
	})

	ip := netip.MustParseAddr("203.0.113.10")
	if !Tunnel.ClassifyKernelDirect(C.Metadata{}, "example.cn", ip) {
		t.Fatal("destination-only DIRECT rule should use kernel path")
	}
	if Tunnel.ClassifyKernelDirect(C.Metadata{}, "blocked.cn", ip) {
		t.Fatal("earlier proxy rule must win")
	}
	if Tunnel.ClassifyKernelDirect(C.Metadata{}, "example.com", ip) {
		t.Fatal("proxy default must stay in userspace")
	}
}

func TestClassifyKernelDirectRejectsContextDependentPrecedence(t *testing.T) {
	processRule, err := RC.NewProcess("browser", "REJECT", C.ProcessName)
	if err != nil {
		t.Fatal(err)
	}
	setupKernelDirectTest(t, []C.Rule{
		processRule,
		RC.NewDomainSuffix("cn", "DIRECT"),
		RC.NewMatch("REJECT"),
	})

	if Tunnel.ClassifyKernelDirect(C.Metadata{}, "example.cn", netip.MustParseAddr("203.0.113.11")) {
		t.Fatal("process-dependent proxy precedence cannot be bypassed by an address-only set")
	}
}

func TestClassifyKernelDirectSkipsDisabledRule(t *testing.T) {
	wrapped := RW.NewRuleWrapper(RC.NewDomainSuffix("corp.example", "DIRECT"))
	setupKernelDirectTest(t, []C.Rule{wrapped, RC.NewMatch("REJECT")})
	ip := netip.MustParseAddr("203.0.113.15")

	if !Tunnel.ClassifyKernelDirect(C.Metadata{}, "corp.example", ip) {
		t.Fatal("enabled DIRECT rule should use kernel path")
	}
	wrapped.SetDisabled(true)
	if Tunnel.ClassifyKernelDirect(C.Metadata{}, "corp.example", ip) {
		t.Fatal("disabled DIRECT rule must not bypass later proxy rule")
	}
}

func TestClassifyKernelDirectSpecialProxyBeforeMode(t *testing.T) {
	setupKernelDirectTest(t, []C.Rule{RC.NewMatch("REJECT")})
	ip := netip.MustParseAddr("203.0.113.16")

	SetMode(Direct)
	if Tunnel.ClassifyKernelDirect(C.Metadata{SpecialProxy: "REJECT"}, "example.com", ip) {
		t.Fatal("special proxy REJECT must win over direct mode")
	}
	SetMode(Global)
	if !Tunnel.ClassifyKernelDirect(C.Metadata{SpecialProxy: "DIRECT"}, "example.com", ip) {
		t.Fatal("special proxy DIRECT should use kernel path in global mode")
	}
}

func TestClassifyKernelDirectModes(t *testing.T) {
	setupKernelDirectTest(t, []C.Rule{RC.NewMatch("REJECT")})
	ip := netip.MustParseAddr("203.0.113.12")

	SetMode(Direct)
	if !Tunnel.ClassifyKernelDirect(C.Metadata{}, "example.com", ip) {
		t.Fatal("direct mode should bypass")
	}
	SetMode(Global)
	if Tunnel.ClassifyKernelDirect(C.Metadata{}, "example.com", ip) {
		t.Fatal("global mode must not bypass")
	}
}

func TestClassifyKernelDirectUsesInboundContext(t *testing.T) {
	inNameRule, err := RC.NewInName("named-tun", "DIRECT")
	if err != nil {
		t.Fatal(err)
	}
	setupKernelDirectTest(t, []C.Rule{inNameRule, RC.NewMatch("REJECT")})
	ip := netip.MustParseAddr("203.0.113.13")

	if !Tunnel.ClassifyKernelDirect(C.Metadata{InName: "named-tun"}, "example.com", ip) {
		t.Fatal("fixed named TUN metadata was not applied")
	}
	if Tunnel.ClassifyKernelDirect(C.Metadata{InName: "other-tun"}, "example.com", ip) {
		t.Fatal("another inbound must not reuse the named TUN decision")
	}
	if Tunnel.ClassifyKernelDirect(C.Metadata{SpecialProxy: "REJECT"}, "example.com", ip) {
		t.Fatal("special proxy must override normal rules")
	}
	if !Tunnel.ClassifyKernelDirect(C.Metadata{SpecialProxy: "DIRECT"}, "example.com", ip) {
		t.Fatal("explicit DIRECT special proxy should bypass")
	}
}

func TestClassifyKernelDirectUsesSpecialRules(t *testing.T) {
	setupKernelDirectTest(t, []C.Rule{RC.NewMatch("REJECT")})
	UpdateRules([]C.Rule{RC.NewMatch("REJECT")}, map[string][]C.Rule{
		"named-direct": {
			RC.NewDomainSuffix("cn", "DIRECT"),
			RC.NewMatch("REJECT"),
		},
	}, nil)

	metadata := C.Metadata{SpecialRules: "named-direct"}
	if !Tunnel.ClassifyKernelDirect(metadata, "example.cn", netip.MustParseAddr("203.0.113.14")) {
		t.Fatal("named TUN special rules were not used")
	}
}

// referenceClassifyKernelDirect is the previous classifier, which looked at
// every rule in order.
func referenceClassifyKernelDirect(state *routingSnapshot, baseMetadata C.Metadata, host string, addr netip.Addr) bool {
	if baseMetadata.SpecialProxy != "" {
		return kernelDirectAdapterIsDirect(state, baseMetadata.SpecialProxy)
	}
	switch state.mode {
	case Direct:
		return true
	case Global:
		return false
	}

	metadata := &baseMetadata
	metadata.Host = host
	metadata.DstIP = addr.Unmap()
	metadata.NetWork = C.TCP
	metadata.Type = C.TUN
	unsafeProxyRuleBefore := false
	for _, wrappedRule := range referenceGetRules(metadata, state) {
		if wrapper, ok := wrappedRule.(C.RuleWrapper); ok && wrapper.IsDisabled() {
			continue
		}
		rule := unwrapKernelDirectRule(wrappedRule)
		if !kernelDirectRuleSafe(rule) {
			if !kernelDirectAdapterIsDirect(state, rule.Adapter()) {
				unsafeProxyRuleBefore = true
			}
			continue
		}

		matched, adapterName := rule.Match(metadata, C.RuleMatchHelper{})
		if !matched {
			continue
		}
		adapter, found := state.proxies[adapterName]
		if !found {
			continue
		}
		switch adapter.Type() {
		case C.Pass, C.PassRule:
			continue
		case C.Direct:
			return !unsafeProxyRuleBefore
		default:
			return false
		}
	}
	return !unsafeProxyRuleBefore
}

func TestKernelDirectClassifyMatchesReference(t *testing.T) {
	const (
		baseSeed = int64(20261229)
		groups   = 1000
		queries  = 20
	)
	t.Cleanup(func() {
		configMux.Lock()
		publishRoutingState()
		configMux.Unlock()
	})

	// The random groups are only worth something when they reach these cases.
	var direct, proxied, jumps, unsafeBeforeRun int
	for group := 0; group < groups; group++ {
		seed := baseSeed + int64(group)
		rng := rand.New(rand.NewSource(seed))
		scan := newRuleScanCase(t, rng, true)
		state := scan.current
		switch rng.Intn(20) {
		case 0:
			state.mode = Direct
		case 1:
			state.mode = Global
		}
		routingState.Store(state)
		if len(state.ruleIndex) != 0 {
			for _, rule := range state.rules[:state.ruleIndex[0].start] {
				if !kernelDirectRuleSafe(unwrapKernelDirectRule(rule)) {
					unsafeBeforeRun++
					break
				}
			}
		}

		for query := 0; query < queries; query++ {
			if rng.Intn(4) == 0 {
				scan.toggleRandomRules(rng)
			}
			metadata := randomScanMetadata(rng, scan.domains)
			if rng.Intn(20) == 0 {
				metadata.SpecialProxy = randomRuleTarget(rng)
			}
			host, addr := randomScanHost(rng, scan.domains), randomScanAddr(rng)

			got := Tunnel.ClassifyKernelDirect(metadata, host, addr)
			want := referenceClassifyKernelDirect(state, metadata, host, addr)
			if got != want {
				t.Fatalf("seed %d query %d: host %q (sniffed %q) address %s classified as direct=%t, want %t",
					seed, query, host, metadata.SniffHost, addr, got, want)
			}
			if got {
				direct++
			} else {
				proxied++
			}
			for i := range state.ruleIndex {
				if run := &state.ruleIndex[i]; run.next(host) != run.start {
					jumps++
				}
			}
		}

		// Classifying an address is not a connection.
		evaluated, _ := state.ruleStats.Snapshot()
		if evaluated[0] != 0 {
			t.Fatalf("seed %d: classification recorded %d scans", seed, evaluated[0])
		}
		for i, rule := range state.rules {
			if hits := rule.(C.RuleWrapper).HitCount(); hits != 0 {
				t.Fatalf("seed %d: classification counted %d hits on rule %d", seed, hits, i)
			}
		}
	}
	if direct == 0 || proxied == 0 || jumps == 0 || unsafeBeforeRun == 0 {
		t.Errorf("%d direct, %d not direct, %d jumps, %d unsafe rules before a run", direct, proxied, jumps, unsafeBeforeRun)
	}
}

// publishKernelDirectMissState publishes a routing state with count domain rules
// that do not match www.example.com, followed by MATCH,DIRECT. It builds the
// index directly, so low memory builds measure it as well. The previous routing
// state returns when tb ends.
func publishKernelDirectMissState(tb testing.TB, count int) *routingSnapshot {
	tb.Helper()
	testRules := wrapTestRules(append(newMissRules(count), RC.NewMatch("DIRECT")))
	state := &routingSnapshot{
		proxies:   newRuleScanProxies(),
		rules:     testRules,
		ruleStats: RW.BindStats(testRules),
		ruleIndex: buildDomainIndex(testRules),
		mode:      Rule,
	}
	if indexed := len(state.ruleIndex) != 0; indexed != (count >= minDomainRunLength) {
		tb.Fatalf("%d domain rules: indexed = %t", count, indexed)
	}
	tb.Cleanup(func() {
		configMux.Lock()
		publishRoutingState()
		configMux.Unlock()
	})
	routingState.Store(state)
	return state
}

func TestKernelDirectClassifyDoesNotAddAllocations(t *testing.T) {
	const host = "www.example.com"
	addr := netip.MustParseAddr("203.0.113.10")
	for _, count := range []int{minDomainRunLength - 1, 1000} {
		state := publishKernelDirectMissState(t, count)
		oldDirect, newDirect := true, true
		oldAllocs := testing.AllocsPerRun(200, func() {
			oldDirect = referenceClassifyKernelDirect(state, C.Metadata{}, host, addr) && oldDirect
		})
		newAllocs := testing.AllocsPerRun(200, func() {
			newDirect = Tunnel.ClassifyKernelDirect(C.Metadata{}, host, addr) && newDirect
		})
		if !oldDirect || !newDirect {
			t.Fatalf("%d domain rules: classified as direct=%t, reference %t, want both true", count, newDirect, oldDirect)
		}
		if newAllocs > oldAllocs {
			t.Errorf("%d domain rules: %.0f allocations per classification, the reference needs %.0f", count, newAllocs, oldAllocs)
		}
	}
}

// BenchmarkKernelDirectClassify classifies an address whose host matches none of
// the domain rules, in lists below and above the length that gets an index: the
// previous classifier that looks at every rule (old) and the current one (new).
func BenchmarkKernelDirectClassify(b *testing.B) {
	const host = "www.example.com"
	addr := netip.MustParseAddr("203.0.113.10")
	for _, variant := range []struct {
		name     string
		classify func(state *routingSnapshot) bool
	}{
		{"old", func(state *routingSnapshot) bool {
			return referenceClassifyKernelDirect(state, C.Metadata{}, host, addr)
		}},
		{"new", func(*routingSnapshot) bool {
			return Tunnel.ClassifyKernelDirect(C.Metadata{}, host, addr)
		}},
	} {
		b.Run(variant.name, func(b *testing.B) {
			for _, size := range []struct {
				name  string
				count int
			}{
				{"15", minDomainRunLength - 1},
				{"1k", 1000},
				{"10k", 10000},
			} {
				state := publishKernelDirectMissState(b, size.count)
				b.Run(size.name, func(b *testing.B) {
					b.ReportAllocs()
					for i := 0; i < b.N; i++ {
						if !variant.classify(state) {
							b.Fatal("the address was not classified as direct")
						}
					}
				})
			}
		})
	}
}

func hijackedSmobaMetadata(src netip.Addr, network C.NetWork, inbound C.Type) *C.Metadata {
	return &C.Metadata{
		NetWork: network,
		Type:    inbound,
		SrcIP:   src,
		SrcPort: 54321,
		DstIP:   netip.MustParseAddr("36.155.199.151"),
		DstPort: 6651,
	}
}

func TestKernelDirectRejectsHijackedLocalOutbound(t *testing.T) {
	metadata := hijackedSmobaMetadata(netip.MustParseAddr("127.0.0.1"), C.TCP, C.REDIR)
	if !isHijackedLocalTCP(metadata) {
		t.Fatal("REDIR TCP sourced from a local address to a public dest must be rejected")
	}
	metadata.Type = C.TUN
	if !isHijackedLocalTCP(metadata) {
		t.Fatal("TUN TCP sourced from a local address to a public dest must be rejected")
	}
}

func TestKernelDirectAllowsLANClientToPublicDest(t *testing.T) {
	src := netip.MustParseAddr("192.168.1.128")
	if ok, err := iface.IsLocalIp(src); err != nil {
		t.Fatalf("IsLocalIp: %v", err)
	} else if ok {
		t.Skip("192.168.1.128 is a local interface on this host")
	}
	metadata := hijackedSmobaMetadata(src, C.TCP, C.REDIR)
	if isHijackedLocalTCP(metadata) {
		t.Fatal("LAN 192.168.1.0/24 client to a public dest must pass")
	}
}

func TestKernelDirectDoesNotRejectUDP(t *testing.T) {
	for _, port := range []uint16{500, 4500, 6651} {
		metadata := hijackedSmobaMetadata(netip.MustParseAddr("127.0.0.1"), C.UDP, C.TUN)
		metadata.DstPort = port
		if isHijackedLocalTCP(metadata) {
			t.Fatalf("UDP dest %d must not be rejected as a TCP self-hijack", port)
		}
	}
}

func TestKernelDirectDoesNotRejectSOCKSLocalhost(t *testing.T) {
	metadata := hijackedSmobaMetadata(netip.MustParseAddr("127.0.0.1"), C.TCP, C.SOCKS5)
	if isHijackedLocalTCP(metadata) {
		t.Fatal("explicit SOCKS from localhost is not a Redir/TUN self-hijack")
	}
}

func TestKernelDirectAllowsLocalOutboundToProxyDest(t *testing.T) {
	setupKernelDirectTest(t, []C.Rule{RC.NewMatch("REJECT")})
	metadata := hijackedSmobaMetadata(netip.MustParseAddr("127.0.0.1"), C.TCP, C.REDIR)
	if isHijackedLocalTCP(metadata) {
		t.Fatal("local outbound to a PROXY/REJECT dest must not be dropped as a DIRECT self-hijack")
	}
}

func TestKernelDirectDoesNotRejectPrivateDest(t *testing.T) {
	metadata := hijackedSmobaMetadata(netip.MustParseAddr("127.0.0.1"), C.TCP, C.REDIR)
	metadata.DstIP = netip.MustParseAddr("192.168.1.50")
	if isHijackedLocalTCP(metadata) {
		t.Fatal("local source to a private dest must pass")
	}
}

type stubRemoteAddr struct{ s string }

func (a stubRemoteAddr) Network() string { return "tcp" }
func (a stubRemoteAddr) String() string  { return a.s }

type stubRemoteConn struct {
	net.Conn
	remote net.Addr
}

func (c stubRemoteConn) RemoteAddr() net.Addr { return c.remote }

type groupAdapter struct {
	benchmarkAdapter
	name  string
	typ   C.AdapterType
	inner C.Proxy
}

func (g *groupAdapter) Name() string                     { return g.name }
func (g *groupAdapter) Type() C.AdapterType              { return g.typ }
func (g *groupAdapter) Unwrap(*C.Metadata, bool) C.Proxy { return g.inner }
func (g *groupAdapter) Adapter() C.ProxyAdapter          { return g }

func TestKernelDirectProxyIsDirectUnwrapsGroup(t *testing.T) {
	direct := &benchmarkAdapter{}
	group := &groupAdapter{name: "漏網之魚", typ: C.Selector, inner: direct}
	if !kernelDirectProxyIsDirect(&C.Metadata{}, group) {
		t.Fatal("selector currently on DIRECT must be treated as DIRECT")
	}

	nested := &groupAdapter{name: "節點選擇", typ: C.Selector, inner: group}
	if !kernelDirectProxyIsDirect(&C.Metadata{}, nested) {
		t.Fatal("nested selector on DIRECT must unwrap")
	}

	reject := &kernelDirectRejectAdapter{}
	proxied := &groupAdapter{name: "漏網之魚", typ: C.Selector, inner: reject}
	if kernelDirectProxyIsDirect(&C.Metadata{}, proxied) {
		t.Fatal("selector on REJECT must not be treated as DIRECT")
	}
}

func TestObserveFlowLearnsGroupSelectedDirect(t *testing.T) {
	var current kerneldirect.DecisionSets
	closer := kerneldirect.Register(func(string, netip.Addr) bool { return true }, func(sets kerneldirect.DecisionSets) {
		current = sets
	}, kerneldirect.ControllerOptions{MaxEntries: 8})
	t.Cleanup(func() { _ = closer.Close() })

	addr := netip.MustParseAddr("36.155.199.151")
	group := &groupAdapter{name: "漏網之魚", typ: C.Selector, inner: &benchmarkAdapter{}}
	observeKernelDirectFlow(&C.Metadata{Host: "iwx.smoba.qq.com", DstIP: addr, DstPort: 6651}, group)
	if current.Direct == nil || !current.Direct.Contains(addr) {
		t.Fatal("group selected DIRECT must enter the kernel-direct set")
	}
}

func TestObserveFlowSkipsGroupSelectedProxy(t *testing.T) {
	var current kerneldirect.DecisionSets
	closer := kerneldirect.Register(func(string, netip.Addr) bool { return true }, func(sets kerneldirect.DecisionSets) {
		current = sets
	}, kerneldirect.ControllerOptions{MaxEntries: 8})
	t.Cleanup(func() { _ = closer.Close() })

	addr := netip.MustParseAddr("36.155.199.151")
	group := &groupAdapter{name: "漏網之魚", typ: C.Selector, inner: &kernelDirectRejectAdapter{}}
	observeKernelDirectFlow(&C.Metadata{Host: "iwx.smoba.qq.com", DstIP: addr, DstPort: 6651}, group)
	if current.Direct != nil && current.Direct.Contains(addr) {
		t.Fatal("group selected PROXY must not be learned as DIRECT")
	}
}

type udpListenAdapter struct {
	benchmarkAdapter
	pc C.PacketConn
}

func (a *udpListenAdapter) ListenPacketContext(context.Context, *C.Metadata) (C.PacketConn, error) {
	return a.pc, nil
}

type stubUDPPacketConn struct{}

func (stubUDPPacketConn) ReadFrom([]byte) (int, net.Addr, error) { return 0, nil, net.ErrClosed }
func (stubUDPPacketConn) WriteTo(b []byte, _ net.Addr) (int, error) {
	return len(b), nil
}
func (stubUDPPacketConn) Close() error                     { return nil }
func (stubUDPPacketConn) LocalAddr() net.Addr              { return &net.UDPAddr{} }
func (stubUDPPacketConn) SetDeadline(time.Time) error      { return nil }
func (stubUDPPacketConn) SetReadDeadline(time.Time) error  { return nil }
func (stubUDPPacketConn) SetWriteDeadline(time.Time) error { return nil }
func (stubUDPPacketConn) WaitReadFrom() ([]byte, func(), net.Addr, error) {
	return nil, nil, nil, net.ErrClosed
}
func (stubUDPPacketConn) ResolveUDP(context.Context, *C.Metadata) error { return nil }
func (stubUDPPacketConn) Chains() C.Chain                               { return C.Chain{"DIRECT"} }
func (stubUDPPacketConn) ProviderChains() C.Chain                       { return nil }
func (stubUDPPacketConn) AppendToChains(C.ProxyAdapter)                 {}
func (stubUDPPacketConn) RemoteDestination() string                     { return "" }

type testUDPPacket struct {
	data  []byte
	local net.Addr
}

func (p *testUDPPacket) Data() []byte                            { return p.data }
func (p *testUDPPacket) WriteBack([]byte, net.Addr) (int, error) { return 0, nil }
func (p *testUDPPacket) Drop()                                   {}
func (p *testUDPPacket) LocalAddr() net.Addr                     { return p.local }

func restoreTunnelStatus(status TunnelStatus) {
	switch status {
	case Inner:
		OnInnerLoading()
	case Running:
		OnRunning()
	default:
		OnSuspend()
	}
}

func TestHandleUDPConnObservesDirectDest(t *testing.T) {
	oldStatus := Status()
	OnRunning()
	t.Cleanup(func() { restoreTunnelStatus(oldStatus) })

	direct := &udpListenAdapter{pc: stubUDPPacketConn{}}
	oldMode := Mode()
	oldProxies, oldProviders := proxies, providers
	oldRules, oldSubRules, oldRuleProviders := rules, subRules, ruleProviders
	t.Cleanup(func() {
		SetMode(oldMode)
		UpdateProxies(oldProxies, oldProviders)
		UpdateRules(oldRules, oldSubRules, oldRuleProviders)
	})
	UpdateProxies(map[string]C.Proxy{direct.Name(): direct}, nil)
	UpdateRules(nil, nil, nil)
	SetMode(Direct)

	var current atomic.Pointer[kerneldirect.DecisionSets]
	closer := kerneldirect.Register(func(string, netip.Addr) bool { return true }, func(sets kerneldirect.DecisionSets) {
		current.Store(&sets)
	}, kerneldirect.ControllerOptions{MaxEntries: 8})
	t.Cleanup(func() { _ = closer.Close() })

	addr := netip.MustParseAddr("36.155.199.151")
	metadata := &C.Metadata{
		NetWork: C.UDP,
		Type:    C.TUN,
		SrcIP:   netip.MustParseAddr("192.168.1.128"),
		SrcPort: 54321,
		DstIP:   addr,
		DstPort: 6651,
	}
	handleUDPConn(C.NewPacketAdapter(&testUDPPacket{
		data:  []byte{1},
		local: net.UDPAddrFromAddrPort(netip.MustParseAddrPort("192.168.1.128:54321")),
	}, metadata))

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if sets := current.Load(); sets != nil && sets.Direct != nil && sets.Direct.Contains(addr) {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("UDP DIRECT dest must be learned by ObserveFlow")
}

// kernelDirectUnwrapProbe is a non-DIRECT adapter that records how many times
// the classifier walked its Unwrap chain.
type kernelDirectUnwrapProbe struct {
	benchmarkAdapter
	unwraps atomic.Int32
}

func (*kernelDirectUnwrapProbe) Type() C.AdapterType { return C.Vmess }

func (a *kernelDirectUnwrapProbe) Unwrap(*C.Metadata, bool) C.Proxy {
	a.unwraps.Add(1)
	return nil
}

func TestObserveKernelDirectFlowSkipsWithoutConsumers(t *testing.T) {
	if kerneldirect.HasConsumers() {
		t.Fatal("observation test requires no active kernel-direct controllers")
	}
	proxy := &kernelDirectUnwrapProbe{}
	metadata := &C.Metadata{Host: "example.com", DstIP: netip.MustParseAddr("203.0.113.20")}

	observeKernelDirectFlow(metadata, proxy)
	if got := proxy.unwraps.Load(); got != 0 {
		t.Fatalf("observeKernelDirectFlow walked the proxy chain %d times without consumers", got)
	}

	closer := kerneldirect.Register(func(string, netip.Addr) bool { return true }, func(kerneldirect.DecisionSets) {})
	t.Cleanup(func() { _ = closer.Close() })
	observeKernelDirectFlow(metadata, proxy)
	if got := proxy.unwraps.Load(); got == 0 {
		t.Fatal("observeKernelDirectFlow did not classify with an active consumer")
	}
}

func TestKernelDirectObservesAfterDialWhenDstIPMissing(t *testing.T) {
	var current atomic.Pointer[kerneldirect.DecisionSets]
	closer := kerneldirect.Register(func(string, netip.Addr) bool { return true }, func(sets kerneldirect.DecisionSets) {
		current.Store(&sets)
	}, kerneldirect.ControllerOptions{MaxEntries: 8})
	t.Cleanup(func() { _ = closer.Close() })

	proxy := &benchmarkAdapter{}
	addr := netip.MustParseAddr("36.155.199.151")
	metadata := &C.Metadata{
		Host:    "iwx.smoba.qq.com",
		DstPort: 6651,
	}
	observeKernelDirectFlow(metadata, proxy)
	if sets := current.Load(); sets != nil && sets.Direct != nil && sets.Direct.Contains(addr) {
		t.Fatal("must not observe a DIRECT dest before the address is known")
	}

	remote := stubRemoteConn{remote: stubRemoteAddr{s: net.JoinHostPort(addr.String(), "6651")}}
	observeKernelDirectFlowAfterDial(metadata, proxy, remote)
	sets := current.Load()
	if sets == nil || sets.Direct == nil || !sets.Direct.Contains(addr) {
		t.Fatal("successful DIRECT dial must observe the dest once the IP is known")
	}
	if metadata.DstIP != addr {
		t.Fatalf("metadata.DstIP = %s, want %s", metadata.DstIP, addr)
	}
}
