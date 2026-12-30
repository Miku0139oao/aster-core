package provider

import (
	"fmt"
	"math/rand"
	"net/netip"
	"slices"
	"strings"
	"testing"

	"github.com/Miku0139oao/aster-core/component/trie"
	C "github.com/Miku0139oao/aster-core/constant"
	"github.com/Miku0139oao/aster-core/rules/common"
)

// referenceClassicalStrategy checks every IP-CIDR rule on its own.
type referenceClassicalStrategy struct {
	rules     []C.Rule
	domainSet *trie.DomainSet
}

func (c *referenceClassicalStrategy) Match(metadata *C.Metadata, helper C.RuleMatchHelper) bool {
	for _, rule := range c.rules {
		if m, _ := rule.Match(metadata, helper); m {
			return true
		}
	}
	return c.domainSet != nil && c.domainSet.Has(metadata.RuleHost())
}

func referenceLoadClassicalStrategy(tb testing.TB, rules []string) *referenceClassicalStrategy {
	tb.Helper()
	strategy := &referenceClassicalStrategy{}
	domains := trie.New[struct{}]()
	for _, rule := range rules {
		tp, payload, target, params := common.ParseRulePayload(rule, false)
		switch tp {
		case "DOMAIN":
			if domains.Insert(payload, struct{}{}) == nil {
				continue
			}
		case "DOMAIN-SUFFIX":
			if domains.Insert("+."+payload, struct{}{}) == nil {
				continue
			}
		}
		parsed, err := benchParseRule(tp, payload, target, params, nil)
		if err != nil {
			tb.Fatalf("parse %q: %v", rule, err)
		}
		strategy.rules = append(strategy.rules, parsed)
	}
	strategy.domainSet = domains.NewDomainSet()
	return strategy
}

// randomCIDRAddr draws from few networks, so that rules and lookups overlap.
func randomCIDRAddr(rng *rand.Rand) netip.Addr {
	v4 := netip.AddrFrom4([4]byte{10, byte(rng.Intn(3)), byte(rng.Intn(4)), byte(rng.Intn(256))})
	switch rng.Intn(6) {
	case 0:
		return netip.AddrFrom16(v4.As16()) // IPv4-mapped IPv6
	case 1, 2:
		v6 := [16]byte{0: 0x20, 1: 0x01, 2: 0x0d, 3: 0xb8}
		v6[7] = byte(rng.Intn(3))
		v6[14] = byte(rng.Intn(4))
		v6[15] = byte(rng.Intn(256))
		return netip.AddrFrom16(v6)
	default:
		return v4
	}
}

// randomCIDRPrefix usually leaves host bits set.
func randomCIDRPrefix(rng *rand.Rand) netip.Prefix {
	addr := randomCIDRAddr(rng)
	if rng.Intn(150) == 0 {
		return netip.PrefixFrom(addr, 0)
	}
	return netip.PrefixFrom(addr, addr.BitLen()-rng.Intn(11))
}

func randomClassicalRules(rng *rand.Rand) (rules []string, prefixes []netip.Prefix) {
	others := []string{
		"DST-PORT,443",
		"DOMAIN-KEYWORD,blocked",
		"DOMAIN,example.com",
		"DOMAIN-SUFFIX,example.org",
		"PROCESS-NAME,curl",
	}
	options := []string{"", ",no-resolve", ",src"}
	for segments := 1 + rng.Intn(6); segments > 0; segments-- {
		if rng.Intn(4) == 0 {
			rules = append(rules, others[rng.Intn(len(others))])
			continue
		}
		mode := rng.Intn(5)
		for length := 1 + rng.Intn(20); length > 0; length-- {
			prefix := randomCIDRPrefix(rng)
			prefixes = append(prefixes, prefix)
			option := mode
			if mode >= len(options) { // mix two or three kinds
				option = rng.Intn(mode - 1)
			}
			rules = append(rules, "IP-CIDR,"+prefix.String()+options[option])
		}
	}
	return rules, prefixes
}

// randomLookupAddr returns an address inside or next to one of prefixes, in a
// form that may differ from the prefix. It may be invalid.
func randomLookupAddr(rng *rand.Rand, prefixes []netip.Prefix) netip.Addr {
	if len(prefixes) == 0 || rng.Intn(3) == 0 {
		return randomCIDRAddr(rng)
	}
	prefix := prefixes[rng.Intn(len(prefixes))]
	addr := prefix.Addr()
	switch rng.Intn(6) {
	case 0:
		return prefix.Masked().Addr()
	case 1:
		return prefix.Masked().Addr().Prev()
	case 2:
		return addr.Next()
	case 3:
		if addr.Is4() {
			return netip.AddrFrom16(addr.As16())
		}
		return addr.Unmap()
	case 4:
		return addr.WithZone("eth0")
	default:
		return addr
	}
}

type classicalResult struct {
	matched  bool
	resolved bool
	dstIP    netip.Addr
}

func matchClassical(match func(*C.Metadata, C.RuleMatchHelper) bool, metadata C.Metadata, canResolve bool, answer netip.Addr) classicalResult {
	var result classicalResult
	var helper C.RuleMatchHelper
	if canResolve {
		helper.ResolveIP = func() {
			result.resolved = true
			if !metadata.DstIP.IsValid() {
				metadata.DstIP = answer
			}
		}
	}
	result.matched = match(&metadata, helper)
	result.dstIP = metadata.DstIP
	return result
}

func TestClassicalCIDRMergeMatchesReference(t *testing.T) {
	const (
		firstSeed = 20261227
		ruleSets  = 1500
		lookups   = 40
	)
	hosts := []string{"", "example.com", "www.example.org", "blocked.test", "other.test"}
	processes := []string{"", "", "", "curl"}
	var runs, matched, missed, resolved int
	for seed := int64(firstSeed); seed < firstSeed+ruleSets; seed++ {
		rng := rand.New(rand.NewSource(seed))
		rules, prefixes := randomClassicalRules(rng)
		strategy := loadClassicalStrategy(rules)
		reference := referenceLoadClassicalStrategy(t, rules)
		if strategy.Count() != len(rules) {
			t.Fatalf("seed %d: count=%d want %d", seed, strategy.Count(), len(rules))
		}
		for _, rule := range strategy.rules {
			if _, ok := rule.(*cidrRun); ok {
				runs++
			}
		}
		for i := 0; i < lookups; i++ {
			metadata := C.Metadata{
				Host:    hosts[rng.Intn(len(hosts))],
				Process: processes[rng.Intn(len(processes))],
				DstPort: 80,
			}
			if rng.Intn(20) == 0 {
				metadata.DstPort = 443
			}
			if rng.Intn(10) != 0 {
				metadata.SrcIP = randomLookupAddr(rng, prefixes)
			}
			if rng.Intn(2) == 0 {
				metadata.DstIP = randomLookupAddr(rng, prefixes)
			}
			canResolve := rng.Intn(4) != 0
			var answer netip.Addr // stays invalid when the resolution fails
			if rng.Intn(5) != 0 {
				answer = randomLookupAddr(rng, prefixes)
			}

			got := matchClassical(strategy.Match, metadata, canResolve, answer)
			want := matchClassical(reference.Match, metadata, canResolve, answer)
			if got != want {
				t.Fatalf("seed %d lookup %d: got %+v want %+v\nsrc=%s dst=%s host=%q port=%d process=%q canResolve=%v answer=%s\nrules:\n%s",
					seed, i, got, want, metadata.SrcIP, metadata.DstIP, metadata.Host, metadata.DstPort, metadata.Process, canResolve, answer, strings.Join(rules, "\n"))
			}
			if want.matched {
				matched++
			} else {
				missed++
			}
			if want.resolved {
				resolved++
			}
		}
	}
	if runs == 0 || matched == 0 || missed == 0 || resolved == 0 {
		t.Fatalf("the generated cases do not cover the merge: runs=%d matched=%d missed=%d resolved=%d", runs, matched, missed, resolved)
	}
}

// cidrRules returns count rules for 10.<network>.0.0/24, 10.<network>.1.0/24 and
// so on.
func cidrRules(count, network int, option string) []string {
	rules := make([]string, 0, count)
	for i := 0; i < count; i++ {
		rules = append(rules, fmt.Sprintf("IP-CIDR,10.%d.%d.0/24%s", network, i, option))
	}
	return rules
}

func TestClassicalCIDRRunBoundaries(t *testing.T) {
	const (
		resolve   = ""
		noResolve = ",no-resolve"
		src       = ",src"
	)
	tests := []struct {
		name  string
		rules []string
		want  int // matchers left
	}{
		{"below the minimum", cidrRules(minCIDRRun-1, 1, resolve), minCIDRRun - 1},
		{"the minimum", cidrRules(minCIDRRun, 1, resolve), 1},
		{"no-resolve", cidrRules(minCIDRRun, 1, noResolve), 1},
		{"source", cidrRules(minCIDRRun, 1, src), 1},
		{"no-resolve before resolve", slices.Concat(cidrRules(8, 1, noResolve), cidrRules(8, 2, resolve)), 2},
		{"resolve before no-resolve", slices.Concat(cidrRules(8, 1, resolve), cidrRules(8, 2, noResolve)), 1},
		{"short no-resolve before resolve", slices.Concat(cidrRules(7, 1, noResolve), cidrRules(8, 2, resolve)), 8},
		{"source before no-resolve", slices.Concat(cidrRules(8, 1, src), cidrRules(8, 2, noResolve)), 2},
		{"another rule splits a run", slices.Concat(cidrRules(7, 1, resolve), []string{"DST-PORT,443"}, cidrRules(7, 2, resolve)), 15},
		{"a domain does not split a run", slices.Concat(cidrRules(4, 1, resolve), []string{"DOMAIN,example.com"}, cidrRules(4, 2, resolve)), 1},
		{"rules around runs stay", slices.Concat([]string{"DST-PORT,443"}, cidrRules(8, 1, resolve), []string{"DST-PORT,444"}, cidrRules(3, 2, resolve)), 6},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			strategy := loadClassicalStrategy(tc.rules)
			if len(strategy.rules) != tc.want {
				t.Fatalf("matchers=%d want %d", len(strategy.rules), tc.want)
			}
			if strategy.Count() != len(tc.rules) {
				t.Fatalf("count=%d want %d", strategy.Count(), len(tc.rules))
			}
		})
	}
}

func TestClassicalCIDRRunKeepsResolutionOrder(t *testing.T) {
	noResolve := cidrRules(minCIDRRun, 1, ",no-resolve")
	resolve := cidrRules(minCIDRRun, 2, "")
	lookup := func(rules []string) (matched bool, resolutions int) {
		metadata := &C.Metadata{Host: "example.com"}
		helper := C.RuleMatchHelper{ResolveIP: func() {
			resolutions++
			metadata.DstIP = netip.MustParseAddr("10.1.3.4")
		}}
		matched = loadClassicalStrategy(rules).Match(metadata, helper)
		return matched, resolutions
	}

	// The no-resolve rules come first and must not see the later answer.
	if matched, resolutions := lookup(slices.Concat(noResolve, resolve)); matched || resolutions != 1 {
		t.Fatalf("no-resolve first: matched=%v resolutions=%d want false, 1", matched, resolutions)
	}
	if matched, resolutions := lookup(slices.Concat(resolve, noResolve)); !matched || resolutions != 1 {
		t.Fatalf("no-resolve last: matched=%v resolutions=%d want true, 1", matched, resolutions)
	}
	if matched, resolutions := lookup(noResolve); matched || resolutions != 0 {
		t.Fatalf("no-resolve only: matched=%v resolutions=%d want false, 0", matched, resolutions)
	}
}

func TestClassicalCIDRMergeFailureKeepsRules(t *testing.T) {
	strategy := NewClassicalStrategy(func(tp, payload, target string, params []string, subRules map[string][]C.Rule) (C.Rule, error) {
		if payload == "no-prefix" {
			return &common.IPCIDR{}, nil
		}
		return benchParseRule(tp, payload, target, params, subRules)
	})
	strategy.Reset()
	rules := slices.Concat(cidrRules(5, 1, ""), []string{"IP-CIDR,no-prefix"}, cidrRules(5, 2, ""))
	for _, rule := range rules {
		strategy.Insert(rule)
	}
	strategy.FinishInsert()

	if len(strategy.rules) != len(rules) {
		t.Fatalf("matchers=%d want the %d original rules", len(strategy.rules), len(rules))
	}
	for address, want := range map[string]bool{"10.1.4.1": true, "10.2.0.1": true, "10.3.0.1": false} {
		metadata := &C.Metadata{DstIP: netip.MustParseAddr(address)}
		if got := strategy.Match(metadata, C.RuleMatchHelper{}); got != want {
			t.Errorf("%s: match=%v want %v", address, got, want)
		}
	}
}

func TestClassicalCIDRReloadDropsOldSet(t *testing.T) {
	strategy := loadClassicalStrategy(cidrRules(20, 1, ""))
	metadata := &C.Metadata{DstIP: netip.MustParseAddr("10.1.3.4")}
	if !strategy.Match(metadata, C.RuleMatchHelper{}) {
		t.Fatal("expected a hit before the reload")
	}
	strategy.Reset()
	for _, rule := range cidrRules(20, 2, "") {
		strategy.Insert(rule)
	}
	strategy.FinishInsert()
	if strategy.Match(metadata, C.RuleMatchHelper{}) {
		t.Fatal("the previous rules still match after the reload")
	}
	if strategy.Count() != 20 {
		t.Fatalf("count=%d want 20", strategy.Count())
	}
}

func TestClassicalCIDRMatchDoesNotAllocate(t *testing.T) {
	strategy := loadClassicalStrategy(slices.Concat(
		cidrRules(50, 1, ""),
		cidrRules(50, 2, ",src"),
		[]string{"IP-CIDR6,2001:db8::/32"},
		cidrRules(50, 3, ",no-resolve"),
	))
	if len(strategy.rules) != 3 {
		t.Fatalf("matchers=%d want 3", len(strategy.rules))
	}
	helper := C.RuleMatchHelper{ResolveIP: func() {}}
	tests := []struct {
		name     string
		metadata *C.Metadata
		want     bool
	}{
		{"IPv4 hit", &C.Metadata{DstIP: netip.MustParseAddr("10.1.49.1")}, true},
		{"IPv6 hit", &C.Metadata{DstIP: netip.MustParseAddr("2001:db8::1")}, true},
		{"source hit", &C.Metadata{SrcIP: netip.MustParseAddr("10.2.0.1")}, true},
		{"zone", &C.Metadata{DstIP: netip.MustParseAddr("fe80::1%eth0")}, false},
		{"miss", &C.Metadata{DstIP: netip.MustParseAddr("192.0.2.1"), SrcIP: netip.MustParseAddr("192.0.2.2")}, false},
		{"unresolved", &C.Metadata{Host: "example.com"}, false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var got bool
			allocs := testing.AllocsPerRun(1000, func() {
				got = strategy.Match(tc.metadata, helper)
			})
			if got != tc.want {
				t.Fatalf("match=%v want %v", got, tc.want)
			}
			if allocs != 0 {
				t.Fatalf("allocations=%v want 0", allocs)
			}
		})
	}
}
