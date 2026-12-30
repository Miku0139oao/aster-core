package tunnel

import (
	"context"
	"errors"
	"math/rand"
	"net/netip"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"

	C "github.com/Miku0139oao/aster-core/constant"
	"github.com/Miku0139oao/aster-core/constant/features"
	"github.com/Miku0139oao/aster-core/log"
	R "github.com/Miku0139oao/aster-core/rules"
	RC "github.com/Miku0139oao/aster-core/rules/common"
	RW "github.com/Miku0139oao/aster-core/rules/wrapper"
)

// referenceMatchWithState is the previous scan: it asks every rule in order and
// leaves the counting to the rules.
func referenceMatchWithState(metadata *C.Metadata, helper C.RuleMatchHelper, state *routingSnapshot) (C.Proxy, C.Rule, error) {
	var rematchChain []string
	for {
		var rematchProxy C.Proxy
		var rematchRule C.Rule
	GetRules:
		for _, rule := range referenceGetRules(metadata, state) {
			if matched, ada := rule.Match(metadata, helper); matched {
				adapter, ok := state.proxies[ada]
				if !ok {
					continue
				}

				for adapter := adapter; adapter != nil; adapter = adapter.Unwrap(metadata, false) {
					if adapter.Type() == C.Pass {
						continue GetRules
					}
					if adapter.Type() == C.Rematch {
						rematchProxy = adapter
						rematchRule = rule
						break GetRules
					}
				}

				if metadata.NetWork == C.UDP && !adapter.SupportUDP() {
					continue
				}

				return adapter, rule, nil
			}
		}
		if rematchProxy != nil {
			if slices.Contains(rematchChain, rematchProxy.Name()) {
				return rematchProxy, rematchRule, nil
			}
			rematchChain = append(rematchChain, rematchProxy.Name())
			conn, err := rematchProxy.DialContext(context.Background(), metadata)
			if conn != nil {
				_ = conn.Close()
			}
			if err != nil {
				return rematchProxy, rematchRule, nil
			}
			continue
		}
		return state.proxies["DIRECT"], nil, nil
	}
}

func referenceGetRules(metadata *C.Metadata, state *routingSnapshot) []C.Rule {
	if sr, ok := state.subRules[metadata.SpecialRules]; ok {
		return sr
	}
	return state.rules
}

type tcpOnlyTestAdapter struct{ groupAdapter }

func (*tcpOnlyTestAdapter) SupportUDP() bool { return false }

type rematchTestAdapter struct {
	groupAdapter
	apply func(metadata *C.Metadata) error
}

func (a *rematchTestAdapter) DialContext(_ context.Context, metadata *C.Metadata) (C.Conn, error) {
	return nil, a.apply(metadata)
}

// ruleScanTargets are the targets of random rules. MISSING has no proxy.
var ruleScanTargets = []string{
	"DIRECT", "DIRECT", "REJECT", "REJECT", "PROXY", "PROXY", "GROUP-DIRECT", "TCP-ONLY", "MISSING",
	"PASS", "PASS-RULE", "GROUP-PASS", "REMATCH-SUB", "REMATCH-MAIN", "REMATCH-FAIL",
}

func newRuleScanProxies() map[string]C.Proxy {
	direct := &benchmarkAdapter{}
	pass := &groupAdapter{name: "PASS", typ: C.Pass}
	rematch := func(name string, apply func(metadata *C.Metadata) error) C.Proxy {
		return &rematchTestAdapter{groupAdapter: groupAdapter{name: name, typ: C.Rematch}, apply: apply}
	}
	proxies := make(map[string]C.Proxy)
	for _, proxy := range []C.Proxy{
		direct,
		pass,
		&kernelDirectRejectAdapter{},
		&groupAdapter{name: "PROXY", typ: C.Vmess},
		&groupAdapter{name: "GROUP-DIRECT", typ: C.Selector, inner: direct},
		&groupAdapter{name: "GROUP-PASS", typ: C.Selector, inner: pass},
		&groupAdapter{name: "PASS-RULE", typ: C.PassRule},
		&tcpOnlyTestAdapter{groupAdapter: groupAdapter{name: "TCP-ONLY", typ: C.Http}},
		rematch("REMATCH-SUB", func(metadata *C.Metadata) error {
			metadata.SpecialRules = "sub"
			return nil
		}),
		rematch("REMATCH-MAIN", func(metadata *C.Metadata) error {
			metadata.SpecialRules = ""
			metadata.RematchName = "main"
			return nil
		}),
		rematch("REMATCH-FAIL", func(*C.Metadata) error { return errors.New("rematch failed") }),
	} {
		proxies[proxy.Name()] = proxy
	}
	return proxies
}

func randomRuleTarget(rng *rand.Rand) string {
	return ruleScanTargets[rng.Intn(len(ruleScanTargets))]
}

// The labels are few enough for random hosts to match random rules, and many
// enough for a scan to pass whole runs without a match.
var ruleScanLabels = []string{"a", "b", "c", "d", "e", "f", "g", "s", "cn", "com", "net", "example"}

func randomRuleDomain(rng *rand.Rand) string {
	labels := make([]string, []int{1, 2, 2, 2, 3, 3}[rng.Intn(6)])
	for i := range labels {
		labels[i] = ruleScanLabels[rng.Intn(len(ruleScanLabels))]
	}
	return strings.Join(labels, ".")
}

func randomDomainRule(rng *rand.Rand) C.Rule {
	domain := randomRuleDomain(rng)
	switch rng.Intn(12) {
	case 0:
		domain = strings.ToUpper(domain)
	case 1:
		domain = "." + domain
	}
	if rng.Intn(2) == 0 {
		return RC.NewDomain(domain, randomRuleTarget(rng))
	}
	return RC.NewDomainSuffix(domain, randomRuleTarget(rng))
}

func parseTestRule(tb testing.TB, tp, payload, target string, params ...string) C.Rule {
	tb.Helper()
	rule, err := R.ParseRule(tp, payload, target, params, nil)
	if err != nil {
		tb.Fatalf("parse %s,%s: %v", tp, payload, err)
	}
	return rule
}

// randomOtherRule returns a rule that never belongs to the domain index.
func randomOtherRule(tb testing.TB, rng *rand.Rand) C.Rule {
	tb.Helper()
	target := randomRuleTarget(rng)
	switch rng.Intn(14) {
	case 0:
		return parseTestRule(tb, "IP-CIDR", "198.51.100.0/25", target)
	case 1:
		return parseTestRule(tb, "IP-CIDR", "198.51.100.128/25", target, "no-resolve")
	case 2:
		return parseTestRule(tb, "PROCESS-NAME", "browser", target)
	case 3:
		return parseTestRule(tb, "DOMAIN-KEYWORD", "a.c", target)
	case 4:
		return parseTestRule(tb, "DOMAIN-WILDCARD", "*.net", target)
	case 5:
		return parseTestRule(tb, "NETWORK", "udp", target)
	case 6:
		return parseTestRule(tb, "DST-PORT", "53", target)
	case 7:
		return parseTestRule(tb, "IN-NAME", "named-tun", target)
	case 8:
		return parseTestRule(tb, "AND", "((DOMAIN-SUFFIX,cn),(NETWORK,udp))", target)
	case 9:
		return parseTestRule(tb, "OR", "((DOMAIN,a.cn),(DOMAIN-SUFFIX,b.com))", target)
	case 10:
		return parseTestRule(tb, "NOT", "((DOMAIN-KEYWORD,e))", target)
	case 11:
		return RC.NewDomain("", target)
	case 12:
		return RC.NewDomainSuffix("", target)
	default:
		// "ſ" folds to "s", so this one also matches the host s.cn.
		return RC.NewDomain("ſ.cn", target)
	}
}

func randomRuleTable(tb testing.TB, rng *rand.Rand) []C.Rule {
	tb.Helper()
	var table []C.Rule
	for segments := 1 + rng.Intn(4); segments > 0; segments-- {
		if rng.Intn(3) == 0 {
			for count := 1 + rng.Intn(3); count > 0; count-- {
				table = append(table, randomOtherRule(tb, rng))
			}
			continue
		}
		for count := 1 + rng.Intn(40); count > 0; count-- {
			table = append(table, randomDomainRule(rng))
		}
	}
	if rng.Intn(2) == 0 {
		table = append(table, RC.NewMatch(randomRuleTarget(rng)))
	}
	return table
}

func wrapTestRules(rules []C.Rule) []C.Rule {
	wrapped := make([]C.Rule, len(rules))
	for i, rule := range rules {
		wrapped[i] = RW.NewRuleWrapper(rule)
	}
	return wrapped
}

// ruleScanCase holds one random rule table twice: in the current form with
// shared statistics, and in the previous form that counts on every rule.
type ruleScanCase struct {
	inner     []C.Rule
	domains   []string // payloads of the domain rules, to derive hosts from
	current   *routingSnapshot
	reference *routingSnapshot
}

func newRuleScanCase(tb testing.TB, rng *rand.Rand, indexed bool) *ruleScanCase {
	tb.Helper()
	inner := randomRuleTable(tb, rng)
	proxies := newRuleScanProxies()
	subRules := map[string][]C.Rule{"sub": randomRuleTable(tb, rng)}

	rules := wrapTestRules(inner)
	scan := &ruleScanCase{
		inner:     inner,
		current:   &routingSnapshot{proxies: proxies, rules: rules, ruleStats: RW.BindStats(rules), subRules: subRules, mode: Rule},
		reference: &routingSnapshot{proxies: proxies, rules: wrapTestRules(inner), subRules: subRules, mode: Rule},
	}
	if scan.current.ruleStats == nil {
		tb.Fatal("random rules did not get shared statistics")
	}
	if indexed {
		scan.current.ruleIndex = buildDomainIndex(rules)
	}
	for _, rule := range inner {
		switch rule.RuleType() {
		case C.Domain, C.DomainSuffix:
			scan.domains = append(scan.domains, rule.Payload())
		}
	}
	return scan
}

func (c *ruleScanCase) toggleRandomRules(rng *rand.Rand) {
	for count := 1 + rng.Intn(4); count > 0; count-- {
		i, disabled := rng.Intn(len(c.inner)), rng.Intn(3) != 0
		c.current.rules[i].(*RW.RuleWrapper).SetDisabled(disabled)
		c.reference.rules[i].(*RW.RuleWrapper).SetDisabled(disabled)
	}
}

func randomScanHost(rng *rand.Rand, domains []string) string {
	host := randomRuleDomain(rng)
	if len(domains) != 0 && rng.Intn(2) == 0 {
		host = domains[rng.Intn(len(domains))]
		switch rng.Intn(4) {
		case 0:
			host = "www." + host
		case 1:
			host = "x" + host // same ending, different label
		case 2:
			host = "." + host
		}
	}
	switch rng.Intn(16) {
	case 0, 1:
		host = strings.ToUpper(host)
	case 2:
		host = strings.ToUpper(host[:len(host)/2]) + host[len(host)/2:]
	case 3:
		host += "."
	case 4:
		host = "é." + host
	case 5:
		host = strings.Replace(host, "s", "ſ", 1)
	case 6:
		// One byte below, at and above the longest host the index looks up.
		if pad := maxIndexedHostLength - 2 + rng.Intn(3) - len(host); pad > 0 {
			host = strings.Repeat("a", pad) + "." + host
		}
	case 7:
		host = ""
	}
	return host
}

func randomScanAddr(rng *rand.Rand) netip.Addr {
	return netip.AddrFrom4([4]byte{198, 51, 100, byte(rng.Intn(256))})
}

func randomScanMetadata(rng *rand.Rand, domains []string) C.Metadata {
	metadata := C.Metadata{
		NetWork: []C.NetWork{C.TCP, C.UDP}[rng.Intn(2)],
		Type:    C.TUN,
		Host:    randomScanHost(rng, domains),
		DstPort: []uint16{443, 443, 53}[rng.Intn(3)],
	}
	if metadata.Host == "" || rng.Intn(4) == 0 {
		metadata.DstIP = randomScanAddr(rng)
	}
	if rng.Intn(8) == 0 {
		metadata.SniffHost = randomScanHost(rng, domains)
	}
	if rng.Intn(4) == 0 {
		metadata.InName = "named-tun"
	}
	if rng.Intn(8) == 0 {
		metadata.SpecialRules = "sub"
	}
	return metadata
}

// ruleScanEffects counts the lookups the rules of a scan asked for.
type ruleScanEffects struct{ resolves, processes int }

func (e *ruleScanEffects) helper(metadata *C.Metadata) C.RuleMatchHelper {
	return C.RuleMatchHelper{
		ResolveIP: func() {
			e.resolves++
			if !metadata.DstIP.IsValid() {
				metadata.DstIP = netip.MustParseAddr("198.51.100.200")
			}
		},
		FindProcess: func() {
			e.processes++
			if metadata.DstPort == 53 {
				metadata.Process = "browser"
			}
		},
	}
}

// compareRuleScans runs random scans on both forms of one table and compares
// the selected proxy and rule, every side effect and the statistics.
func compareRuleScans(t *testing.T, seed int64, rng *rand.Rand, scan *ruleScanCase, scans int, observe func(metadata *C.Metadata)) {
	t.Helper()
	for step := 0; step < scans; step++ {
		if rng.Intn(4) == 0 {
			scan.toggleRandomRules(rng)
		}
		metadata := randomScanMetadata(rng, scan.domains)
		if observe != nil {
			observe(&metadata)
		}

		got, want := metadata, metadata
		var gotEffects, wantEffects ruleScanEffects
		gotProxy, gotRule, gotErr := matchWithState(&got, gotEffects.helper(&got), scan.current)
		wantProxy, wantRule, wantErr := referenceMatchWithState(&want, wantEffects.helper(&want), scan.reference)
		if gotErr != nil || wantErr != nil {
			t.Fatalf("seed %d step %d: errors %v and %v", seed, step, gotErr, wantErr)
		}
		gotInner, wantInner := unwrapKernelDirectRule(gotRule), unwrapKernelDirectRule(wantRule)
		if gotProxy != wantProxy || gotInner != wantInner {
			t.Fatalf("seed %d step %d: host %q selected %s by rule %d, want %s by rule %d", seed, step, metadata.RuleHost(),
				gotProxy.Name(), slices.Index(scan.inner, gotInner), wantProxy.Name(), slices.Index(scan.inner, wantInner))
		}
		if gotEffects != wantEffects || !reflect.DeepEqual(got, want) {
			t.Fatalf("seed %d step %d: host %q left %+v after %+v, want %+v after %+v", seed, step, metadata.RuleHost(),
				got, gotEffects, want, wantEffects)
		}
	}

	evaluated, lastAt := scan.current.ruleStats.Snapshot()
	for i := range scan.inner {
		got, want := scan.current.rules[i].(*RW.RuleWrapper), scan.reference.rules[i].(*RW.RuleWrapper)
		misses, _ := got.MissStats(evaluated[i], lastAt[i])
		if got.HitCount() != want.HitCount() || misses != want.MissCount() {
			t.Fatalf("seed %d rule %d: %d hits and %d misses, want %d and %d", seed, i,
				got.HitCount(), misses, want.HitCount(), want.MissCount())
		}
	}
}

// silenceLogs keeps tests that provoke thousands of warnings readable.
func silenceLogs(tb testing.TB) {
	tb.Helper()
	oldLevel := log.Level()
	log.SetLevel(log.SILENT)
	tb.Cleanup(func() { log.SetLevel(oldLevel) })
}

func TestRuleScanStatsMatchesReference(t *testing.T) {
	silenceLogs(t)
	const (
		baseSeed = int64(20261227)
		groups   = 1000
		scans    = 20
	)
	// The random groups are only worth something when they reach these cases.
	hitTargets := make(map[string]int)
	subRuleScans, fullScans := 0, uint64(0)
	for group := 0; group < groups; group++ {
		seed := baseSeed + int64(group)
		rng := rand.New(rand.NewSource(seed))
		scan := newRuleScanCase(t, rng, false)
		compareRuleScans(t, seed, rng, scan, scans, func(metadata *C.Metadata) {
			if metadata.SpecialRules != "" {
				subRuleScans++
			}
		})
		for i, rule := range scan.inner {
			if scan.reference.rules[i].(*RW.RuleWrapper).HitCount() != 0 {
				hitTargets[rule.Adapter()]++
			}
		}
		fullScans += scan.reference.rules[len(scan.inner)-1].(*RW.RuleWrapper).MissCount()
	}
	for _, target := range ruleScanTargets {
		if hitTargets[target] == 0 {
			t.Errorf("no rule for %s matched", target)
		}
	}
	if subRuleScans == 0 || fullScans == 0 {
		t.Errorf("%d scans of sub-rules, %d scans without a match", subRuleScans, fullScans)
	}
}

// restoreRoutingAfterTest puts back the routing state a test replaces.
func restoreRoutingAfterTest(tb testing.TB) {
	tb.Helper()
	oldMode := Mode()
	oldProxies, oldProviders := proxies, providers
	oldRules, oldSubRules, oldRuleProviders := rules, subRules, ruleProviders
	tb.Cleanup(func() {
		SetMode(oldMode)
		UpdateProxies(oldProxies, oldProviders)
		UpdateRules(oldRules, oldSubRules, oldRuleProviders)
	})
}

// newMissRules returns count domain rules that do not match www.example.com.
func newMissRules(count int) []C.Rule {
	rules := make([]C.Rule, count)
	for i := range rules {
		domain := "host-" + strconv.Itoa(i) + ".example.net"
		if i%2 == 0 {
			rules[i] = RC.NewDomainSuffix(domain, "PROXY")
		} else {
			rules[i] = RC.NewDomain(domain, "PROXY")
		}
	}
	return rules
}

func TestRuleStatsAndIndexSurviveRoutingUpdates(t *testing.T) {
	restoreRoutingAfterTest(t)
	const domains = 20
	list := wrapTestRules(append(newMissRules(domains), RC.NewMatch("REJECT")))
	stats := RW.BindStats(list)
	wantRuns := 1
	if features.WithLowMemory {
		wantRuns = 0
	}

	scan := func(host string, want C.Rule) {
		t.Helper()
		_, rule, err := match(&C.Metadata{NetWork: C.TCP, Host: host, DstPort: 443}, C.RuleMatchHelper{})
		if err != nil || rule != want {
			t.Fatalf("host %s matched %v (%v), want %v", host, rule, err, want)
		}
	}
	check := func(what string, scans uint64) {
		t.Helper()
		state := routingState.Load()
		if state.ruleStats != stats || len(state.ruleIndex) != wantRuns {
			t.Fatalf("%s: statistics kept %t, %d indexed runs, want %d", what, state.ruleStats == stats, len(state.ruleIndex), wantRuns)
		}
		scan("a.host-4.example.net", list[4])
		scan("www.example.com", list[domains])
		first, fifth, last := list[0].(C.RuleWrapper), list[4].(C.RuleWrapper), list[domains].(C.RuleWrapper)
		if first.MissCount() != 2*scans || fifth.HitCount() != scans || fifth.MissCount() != scans || last.HitCount() != scans || last.MissCount() != 0 {
			t.Fatalf("%s: counts are %d, %d/%d and %d/%d after %d rounds", what, first.MissCount(),
				fifth.HitCount(), fifth.MissCount(), last.HitCount(), last.MissCount(), scans)
		}
	}

	UpdateProxies(newRuleScanProxies(), nil)
	SetMode(Rule)
	UpdateRules(list, nil, nil)
	check("after UpdateRules", 1)
	SetMode(Global)
	SetMode(Rule)
	check("after SetMode", 2)
	UpdateProxies(newRuleScanProxies(), nil)
	check("after UpdateProxies", 3)

	// Rules without shared statistics keep counting for themselves.
	unbound := wrapTestRules(newMissRules(domains))
	UpdateRules(unbound, nil, nil)
	if state := routingState.Load(); state.ruleStats != nil || state.ruleIndex != nil {
		t.Fatal("statistics or index of the previous list are still in use")
	}
	scan("www.example.com", nil)
	if got := unbound[0].(C.RuleWrapper).MissCount(); got != 1 {
		t.Fatalf("unbound rule counted %d misses, want 1", got)
	}
}

func TestRuleScanDoesNotAllocate(t *testing.T) {
	list := wrapTestRules(append(newMissRules(100), RC.NewMatch("DIRECT")))
	state := &routingSnapshot{proxies: newRuleScanProxies(), rules: list, ruleStats: RW.BindStats(list), mode: Rule}
	for _, index := range [][]domainRun{nil, buildDomainIndex(list)} {
		state.ruleIndex = index
		for _, host := range []string{"www.example.com", "WWW.Host-50.Example.NET", strings.Repeat("a.", 200) + "com"} {
			metadata := &C.Metadata{NetWork: C.TCP, Host: host, DstPort: 443}
			allocs := testing.AllocsPerRun(200, func() {
				_, _, _ = matchWithState(metadata, C.RuleMatchHelper{}, state)
			})
			if allocs != 0 {
				t.Errorf("a scan with %d indexed runs allocates %v times for a host of %d bytes", len(index), allocs, len(host))
			}
		}
	}
}

var ruleScanBenchmarkSizes = []struct {
	name  string
	count int
}{
	{"1k", 1000},
	{"10k", 10000},
}

// BenchmarkRuleScanStats scans domain rules that do not match, without the
// domain index: counting on every rule (old), recording only the stop position
// (new), and rules without a wrapper (bare), which is the lower bound.
func BenchmarkRuleScanStats(b *testing.B) {
	metadata := &C.Metadata{NetWork: C.TCP, Type: C.TUN, Host: "www.example.com", DstPort: 443}
	for _, variant := range []struct {
		name    string
		newScan func(rules []C.Rule) func()
	}{
		{"old", func(rules []C.Rule) func() {
			state := &routingSnapshot{proxies: newRuleScanProxies(), rules: wrapTestRules(rules), mode: Rule}
			return func() { _, _, _ = referenceMatchWithState(metadata, C.RuleMatchHelper{}, state) }
		}},
		{"new", func(rules []C.Rule) func() {
			wrapped := wrapTestRules(rules)
			state := &routingSnapshot{proxies: newRuleScanProxies(), rules: wrapped, ruleStats: RW.BindStats(wrapped), mode: Rule}
			return func() { _, _, _ = matchWithState(metadata, C.RuleMatchHelper{}, state) }
		}},
		{"bare", func(rules []C.Rule) func() {
			state := &routingSnapshot{proxies: newRuleScanProxies(), rules: rules, mode: Rule}
			return func() { _, _, _ = referenceMatchWithState(metadata, C.RuleMatchHelper{}, state) }
		}},
	} {
		b.Run(variant.name, func(b *testing.B) {
			for _, size := range ruleScanBenchmarkSizes {
				scan := variant.newScan(newMissRules(size.count))
				b.Run(size.name, func(b *testing.B) {
					b.ReportAllocs()
					for i := 0; i < b.N; i++ {
						scan()
					}
				})
				b.Run(size.name+"-parallel", func(b *testing.B) {
					b.ReportAllocs()
					b.RunParallel(func(pb *testing.PB) {
						for pb.Next() {
							scan()
						}
					})
				})
			}
		})
	}
}
