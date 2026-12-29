package tunnel

import (
	"math/rand"
	"slices"
	"strings"
	"testing"

	C "github.com/Miku0139oao/aster-core/constant"
	RC "github.com/Miku0139oao/aster-core/rules/common"
	RW "github.com/Miku0139oao/aster-core/rules/wrapper"
)

// referenceFirstMatch compares the rules of a run one by one, as a scan did
// before the index.
func referenceFirstMatch(rules []C.Rule, run *domainRun, host string) int {
	metadata := &C.Metadata{Host: host}
	for i := run.start; i < run.end; i++ {
		if matched, _ := unwrapKernelDirectRule(rules[i]).Match(metadata, C.RuleMatchHelper{}); matched {
			return i
		}
	}
	return run.end
}

// hostIsIndexed reports whether the index answers for host by itself.
func hostIsIndexed(host string) bool {
	return len(host) <= maxIndexedHostLength && !strings.ContainsFunc(host, func(r rune) bool { return r >= 0x80 })
}

func TestDomainIndexMatchesReference(t *testing.T) {
	silenceLogs(t)
	const (
		baseSeed = int64(20261228)
		groups   = 1000
		scans    = 20
	)
	// The random groups are only worth something when they reach these cases.
	var runs, hits, disabledHits, misses, fallbacks int
	for group := 0; group < groups; group++ {
		seed := baseSeed + int64(group)
		rng := rand.New(rand.NewSource(seed))
		scan := newRuleScanCase(t, rng, true)
		index := scan.current.ruleIndex
		runs += len(index)
		compareRuleScans(t, seed, rng, scan, scans, func(metadata *C.Metadata) {
			host := metadata.RuleHost()
			for i := range index {
				run := &index[i]
				got, want := run.next(host), referenceFirstMatch(scan.current.rules, run, host)
				if !hostIsIndexed(host) {
					fallbacks++
					want = run.start
				} else if want == run.end {
					misses++
				} else {
					hits++
					if scan.current.rules[want].(*RW.RuleWrapper).IsDisabled() {
						disabledHits++
					}
				}
				if got != want {
					t.Fatalf("seed %d run %d-%d: host %q continues on %d, want %d", seed, run.start, run.end, host, got, want)
				}
			}
		})
	}
	if runs == 0 || hits == 0 || disabledHits == 0 || misses == 0 || fallbacks == 0 {
		t.Errorf("%d runs, %d hits, %d hits on disabled rules, %d misses, %d hosts without a lookup", runs, hits, disabledHits, misses, fallbacks)
	}
}

func TestDomainIndexLookup(t *testing.T) {
	rules := append(newMissRules(8),
		RC.NewDomainSuffix("example.com", "DIRECT"),  // 8
		RC.NewDomain("exact.test", "DIRECT"),         // 9
		RC.NewDomainSuffix(".dotted.test", "DIRECT"), // 10
		RC.NewDomain("example.com", "DIRECT"),        // 11
		RC.NewDomain("a.example.com", "DIRECT"),      // 12
		RC.NewDomainSuffix("exact.test", "DIRECT"),   // 13
		RC.NewDomain("UPPER.test", "DIRECT"),         // 14
		RC.NewDomainSuffix("example.com", "DIRECT"),  // 15
	)
	index := buildDomainIndex(rules)
	if len(index) != 1 || index[0].start != 0 || index[0].end != len(rules) {
		t.Fatalf("index = %+v, want one run over %d rules", index, len(rules))
	}
	run := &index[0]

	for _, test := range []struct {
		host string
		want int
	}{
		{"example.com", 8},
		{"a.example.com", 8},
		{"EXAMPLE.Com", 8},
		{"a.b.c.example.com", 8},
		{"badexample.com", run.end},
		{"example.com.", run.end},
		{"com", run.end},
		{"exact.test", 9},
		{"www.exact.test", 13},
		{".dotted.test", 10},
		{"a..dotted.test", 10},
		{"a.dotted.test", run.end},
		{"upper.test", 14},
		{"Upper.Test", 14},
		{"www.upper.test", run.end},
		{"", run.end},
		{".", run.end},
		{"..", run.end},
		{"é.example.com", run.start},
		{strings.Repeat("a", maxIndexedHostLength-len(".example.com")) + ".example.com", 8},
		{strings.Repeat("a", maxIndexedHostLength+1-len(".example.com")) + ".example.com", run.start},
	} {
		if got := run.next(test.host); got != test.want {
			t.Errorf("next(%q) = %d, want %d", test.host, got, test.want)
		}
		if hostIsIndexed(test.host) {
			if want := referenceFirstMatch(rules, run, test.host); test.want != want {
				t.Errorf("host %q: the rules match on %d, the test expects %d", test.host, want, test.want)
			}
		}
	}
}

func TestDomainIndexRuns(t *testing.T) {
	type bounds struct{ start, end int }
	other := RC.NewMatch("DIRECT")
	join := func(parts ...[]C.Rule) []C.Rule { return slices.Concat(parts...) }

	for _, test := range []struct {
		name  string
		rules []C.Rule
		want  []bounds
	}{
		{"empty", nil, nil},
		{"too short", newMissRules(minDomainRunLength - 1), nil},
		{"shortest", newMissRules(minDomainRunLength), []bounds{{0, 16}}},
		{"wrapped", wrapTestRules(newMissRules(20)), []bounds{{0, 20}}},
		{"counted twice", wrapTestRules(wrapTestRules(newMissRules(20))), nil},
		{"between other rules", join([]C.Rule{other}, newMissRules(16), []C.Rule{other}, newMissRules(15), []C.Rule{other}, newMissRules(17), []C.Rule{other}), []bounds{{1, 17}, {34, 51}}},
		{"empty domain", join(newMissRules(16), []C.Rule{RC.NewDomain("", "DIRECT")}, newMissRules(16)), []bounds{{0, 16}, {17, 33}}},
		{"empty suffix", join(newMissRules(16), []C.Rule{RC.NewDomainSuffix("", "DIRECT")}, newMissRules(16)), []bounds{{0, 16}, {17, 33}}},
		{"domain outside ASCII", join(newMissRules(8), []C.Rule{RC.NewDomain("ſ.cn", "DIRECT")}, newMissRules(8)), nil},
	} {
		t.Run(test.name, func(t *testing.T) {
			var got []bounds
			for _, run := range buildDomainIndex(test.rules) {
				got = append(got, bounds{run.start, run.end})
				for _, rule := range test.rules[run.start:run.end] {
					// The kernel DIRECT classifier skips whole runs.
					if !kernelDirectRuleSafe(unwrapKernelDirectRule(rule)) {
						t.Errorf("indexed rule %s,%s is not safe for the kernel path", rule.RuleType(), rule.Payload())
					}
				}
			}
			if !slices.Equal(got, test.want) {
				t.Fatalf("runs = %v, want %v", got, test.want)
			}
		})
	}
}

// BenchmarkDomainRules scans domain rules that do not match, in lists below and
// above the length that gets an index: the previous scan that counts on every
// rule (old), the current scan without the index (linear) and with it (new).
func BenchmarkDomainRules(b *testing.B) {
	metadata := &C.Metadata{NetWork: C.TCP, Type: C.TUN, Host: "www.example.com", DstPort: 443}
	for _, variant := range []struct {
		name    string
		newScan func(rules []C.Rule) func()
	}{
		{"old", func(rules []C.Rule) func() {
			state := &routingSnapshot{proxies: newRuleScanProxies(), rules: rules, mode: Rule}
			return func() { _, _, _ = referenceMatchWithState(metadata, C.RuleMatchHelper{}, state) }
		}},
		{"linear", func(rules []C.Rule) func() {
			state := &routingSnapshot{proxies: newRuleScanProxies(), rules: rules, ruleStats: RW.BindStats(rules), mode: Rule}
			return func() { _, _, _ = matchWithState(metadata, C.RuleMatchHelper{}, state) }
		}},
		{"new", func(rules []C.Rule) func() {
			state := &routingSnapshot{proxies: newRuleScanProxies(), rules: rules, ruleStats: RW.BindStats(rules), ruleIndex: buildDomainIndex(rules), mode: Rule}
			return func() { _, _, _ = matchWithState(metadata, C.RuleMatchHelper{}, state) }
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
				scan := variant.newScan(wrapTestRules(newMissRules(size.count)))
				b.Run(size.name, func(b *testing.B) {
					b.ReportAllocs()
					for i := 0; i < b.N; i++ {
						scan()
					}
				})
			}
		})
	}
}

// BenchmarkBuildDomainIndex reports the memory of the index as B/op. The tables
// are allocated at their final size, so nothing of it is temporary.
func BenchmarkBuildDomainIndex(b *testing.B) {
	for _, size := range ruleScanBenchmarkSizes {
		rules := wrapTestRules(newMissRules(size.count))
		b.Run(size.name, func(b *testing.B) {
			b.ReportAllocs()
			for i := 0; i < b.N; i++ {
				if len(buildDomainIndex(rules)) != 1 {
					b.Fatal("the rules did not form one run")
				}
			}
		})
	}
}
