package wrapper

import (
	"strconv"
	"testing"
	"time"

	C "github.com/Miku0139oao/aster-core/constant"
	"github.com/Miku0139oao/aster-core/rules/common"
)

func BenchmarkWrapperDomainSuffixChain32(b *testing.B) {
	suffixes := []string{
		"google.com", "googleapis.com", "gstatic.com", "youtube.com",
		"facebook.com", "fbcdn.net", "twitter.com", "x.com",
		"github.com", "githubusercontent.com", "cloudflare.com", "cloudfront.net",
		"amazon.com", "amazonaws.com", "apple.com", "icloud.com",
		"microsoft.com", "live.com", "office.com", "windows.net",
		"netflix.com", "nflxvideo.net", "spotify.com", "reddit.com",
		"wikipedia.org", "wikimedia.org", "baidu.com", "qq.com",
		"tiktok.com", "bytedance.com", "example.org", "example.com",
	}
	rules := make([]C.Rule, 0, len(suffixes))
	for _, suffix := range suffixes {
		rules = append(rules, NewRuleWrapper(common.NewDomainSuffix(suffix, "PROXY")))
	}
	meta := &C.Metadata{Host: "www.example.com"}
	helper := C.RuleMatchHelper{}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		for _, rule := range rules {
			if ok, _ := rule.Match(meta, helper); ok {
				break
			}
		}
	}
}

func BenchmarkWrapperMiss(b *testing.B) {
	rule := NewRuleWrapper(common.NewDomain("www.example.com", "DIRECT"))
	meta := &C.Metadata{Host: "cdn.example.net"}
	helper := C.RuleMatchHelper{}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_, _ = rule.Match(meta, helper)
	}
}

var benchmarkListSizes = []struct {
	name  string
	count int
}{
	{"1k", 1000},
	{"10k", 10000},
}

// newBenchmarkRules returns suffix rules that never match www.example.com,
// followed by a final MATCH rule.
func newBenchmarkRules(count int) []C.Rule {
	rules := make([]C.Rule, 0, count)
	for i := 0; i < count-1; i++ {
		rules = append(rules, common.NewDomainSuffix("host-"+strconv.Itoa(i)+".example.net", "PROXY"))
	}
	return append(rules, common.NewMatch("DIRECT"))
}

func wrapBenchmarkRules(rules []C.Rule) []C.Rule {
	wrapped := make([]C.Rule, 0, len(rules))
	for _, rule := range rules {
		wrapped = append(wrapped, NewRuleWrapper(rule))
	}
	return wrapped
}

// BenchmarkPassStats compares one full scan that counts on every rule (old),
// one that only records its stop position (new), and one without any statistics
// (bare), which is the lower bound.
func BenchmarkPassStats(b *testing.B) {
	meta := &C.Metadata{Host: "www.example.com"}
	helper := C.RuleMatchHelper{}
	scanMatch := func(rules []C.Rule) {
		for _, rule := range rules {
			if ok, _ := rule.Match(meta, helper); ok {
				break
			}
		}
	}

	for _, variant := range []struct {
		name    string
		newScan func(count int) func()
	}{
		{"old", func(count int) func() {
			rules := wrapBenchmarkRules(newBenchmarkRules(count))
			return func() { scanMatch(rules) }
		}},
		{"new", func(count int) func() {
			rules := wrapBenchmarkRules(newBenchmarkRules(count))
			stats := BindStats(rules)
			return func() {
				stop := len(rules)
				for i, rule := range rules {
					if ok, _ := rule.(*RuleWrapper).MatchScan(meta, helper); ok {
						stop = i
						break
					}
				}
				stats.Record(stop, time.Now().UnixNano())
			}
		}},
		{"bare", func(count int) func() {
			rules := newBenchmarkRules(count)
			return func() { scanMatch(rules) }
		}},
	} {
		b.Run(variant.name, func(b *testing.B) {
			for _, size := range benchmarkListSizes {
				scan := variant.newScan(size.count)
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

// BenchmarkSetDisabledAll toggles every rule of a list, once by asking each rule
// to walk the shared statistics (old) and once with a single snapshot (new).
func BenchmarkSetDisabledAll(b *testing.B) {
	for _, variant := range []struct {
		name   string
		setAll func(rules []C.Rule, stats *PassStats, disabled bool)
	}{
		{"old", func(rules []C.Rule, _ *PassStats, disabled bool) {
			for _, rule := range rules {
				rule.(*RuleWrapper).SetDisabled(disabled)
			}
		}},
		{"new", func(rules []C.Rule, stats *PassStats, disabled bool) {
			evaluated, lastAt := stats.Snapshot()
			for i, rule := range rules {
				rule.(*RuleWrapper).SetDisabledAt(disabled, evaluated[i], lastAt[i])
			}
		}},
	} {
		b.Run(variant.name, func(b *testing.B) {
			for _, size := range benchmarkListSizes {
				b.Run(size.name, func(b *testing.B) {
					rules := wrapBenchmarkRules(newBenchmarkRules(size.count))
					stats := BindStats(rules)
					stats.Record(len(rules)-1, 1)
					b.ReportAllocs()
					b.ResetTimer()
					for i := 0; i < b.N; i++ {
						variant.setAll(rules, stats, i%2 == 0)
					}
				})
			}
		})
	}
}
