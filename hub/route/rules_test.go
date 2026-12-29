package route

import (
	"encoding/json"
	"math"
	"net/netip"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Miku0139oao/aster-core/component/kerneldirect"
	C "github.com/Miku0139oao/aster-core/constant"
	"github.com/Miku0139oao/aster-core/log"
	RC "github.com/Miku0139oao/aster-core/rules/common"
	RW "github.com/Miku0139oao/aster-core/rules/wrapper"
	"github.com/Miku0139oao/aster-core/tunnel"

	"github.com/metacubex/http/httptest"
	"github.com/stretchr/testify/require"
)

func TestDisableRulesFlushesKernelDirect(t *testing.T) {
	oldRules := tunnel.Rules()
	t.Cleanup(func() {
		tunnel.UpdateRules(oldRules, nil, nil)
	})

	wrapped := RW.NewRuleWrapper(RC.NewDomainSuffix("corp.example", "DIRECT"))
	tunnel.UpdateRules([]C.Rule{wrapped, RC.NewMatch("REJECT")}, nil, nil)

	var published atomic.Pointer[kerneldirect.DecisionSets]
	closer := kerneldirect.Register(func(string, netip.Addr) bool { return true }, func(sets kerneldirect.DecisionSets) {
		published.Store(&sets)
	}, kerneldirect.ControllerOptions{MaxEntries: 8})
	t.Cleanup(func() { _ = closer.Close() })

	addr := netip.MustParseAddr("36.155.199.151")
	kerneldirect.ObserveDNS("corp.example", []kerneldirect.DNSAnswer{{Addr: addr, TTL: time.Minute}})
	sets := published.Load()
	require.NotNil(t, sets)
	require.NotNil(t, sets.Direct)
	require.True(t, sets.Direct.Contains(addr), "learned DIRECT address must be published")

	request := httptest.NewRequest("PATCH", "http://controller/disable", strings.NewReader(`{"0":true}`))
	response := httptest.NewRecorder()
	ruleRouter().ServeHTTP(response, request)
	require.Equal(t, 204, response.Code)
	require.True(t, wrapped.IsDisabled(), "rule 0 should be disabled")

	// Flush publishes synchronously before the handler returns.
	sets = published.Load()
	require.NotNil(t, sets)
	require.NotNil(t, sets.Direct)
	require.False(t, sets.Direct.Contains(addr), "disabled rule must not leave learned DIRECT addresses")
}

func useRules(tb testing.TB, rules []C.Rule) {
	tb.Helper()
	oldRules := tunnel.Rules()
	tb.Cleanup(func() {
		tunnel.UpdateRules(oldRules, nil, nil)
	})
	tunnel.UpdateRules(rules, nil, nil)
}

// newSuffixRules returns wrapped rules for the suffixes 0.example, 1.example and
// so on.
func newSuffixRules(count int) []C.Rule {
	rules := make([]C.Rule, count)
	for i := range rules {
		rules[i] = RW.NewRuleWrapper(RC.NewDomainSuffix(strconv.Itoa(i)+".example", "DIRECT"))
	}
	return rules
}

// scanRules matches host like the tunnel does for rules that share statistics.
func scanRules(rules []C.Rule, stats *RW.PassStats, host string, now time.Time) {
	metadata := &C.Metadata{Host: host}
	stop := len(rules)
	for i, rule := range rules {
		if ok, _ := rule.(*RW.RuleWrapper).MatchScan(metadata, C.RuleMatchHelper{}); ok {
			stop = i
			break
		}
	}
	stats.Record(stop, now.UnixNano())
}

func requestRules(tb testing.TB) []byte {
	tb.Helper()
	response := httptest.NewRecorder()
	ruleRouter().ServeHTTP(response, httptest.NewRequest("GET", "http://controller/", nil))
	require.Equal(tb, 200, response.Code)
	return response.Body.Bytes()
}

func readRules(tb testing.TB) []Rule {
	tb.Helper()
	var body struct {
		Rules []Rule `json:"rules"`
	}
	require.NoError(tb, json.Unmarshal(requestRules(tb), &body))
	return body.Rules
}

func patchDisabledRules(tb testing.TB, payload map[int]bool) *httptest.ResponseRecorder {
	tb.Helper()
	body, err := json.Marshal(payload)
	require.NoError(tb, err)
	response := httptest.NewRecorder()
	ruleRouter().ServeHTTP(response, httptest.NewRequest("PATCH", "http://controller/disable", strings.NewReader(string(body))))
	require.Equal(tb, 204, response.Code)
	require.Zero(tb, response.Body.Len())
	return response
}

func TestRulesReportSharedStatistics(t *testing.T) {
	rules := append(newSuffixRules(2), RW.NewRuleWrapper(RC.NewMatch("REJECT")))
	stats := RW.BindStats(rules)
	require.NotNil(t, stats)
	useRules(t, rules)

	never := time.Unix(0, 0)
	start := time.Unix(1_800_000_000, 0)
	scanRules(rules, stats, "www.0.example", start)
	scanRules(rules, stats, "other.test", start.Add(time.Second))
	scanRules(rules, stats, "other.test", start.Add(2*time.Second))
	scanRules(rules, stats, "1.example", start.Add(3*time.Second))

	got := readRules(t)
	require.Len(t, got, 3)
	for i, want := range []struct {
		kind, payload, proxy string
		hits, misses         uint64
		missAt               time.Time
	}{
		{"DomainSuffix", "0.example", "DIRECT", 1, 3, start.Add(3 * time.Second)},
		{"DomainSuffix", "1.example", "DIRECT", 1, 2, start.Add(2 * time.Second)},
		{"Match", "", "REJECT", 2, 0, never},
	} {
		rule := got[i]
		require.Equal(t, i, rule.Index)
		require.Equal(t, want.kind, rule.Type)
		require.Equal(t, want.payload, rule.Payload)
		require.Equal(t, want.proxy, rule.Proxy)
		require.Equal(t, -1, rule.Size)
		require.NotNil(t, rule.Extra)
		require.False(t, rule.Extra.Disabled)
		require.Equal(t, want.hits, rule.Extra.HitCount, "hits of rule %d", i)
		require.False(t, rule.Extra.HitAt.Equal(never), "hit time of rule %d", i)
		require.Equal(t, want.misses, rule.Extra.MissCount, "misses of rule %d", i)
		require.True(t, rule.Extra.MissAt.Equal(want.missAt), "miss time of rule %d: %v", i, rule.Extra.MissAt)
	}
}

func TestRulesKeepJSONFields(t *testing.T) {
	// The unwrapped rule keeps this list from sharing statistics, so the
	// wrapped one reports what it counted for itself.
	wrapped := RW.NewRuleWrapper(RC.NewDomainSuffix("corp.example", "DIRECT"))
	useRules(t, []C.Rule{wrapped, RC.NewMatch("REJECT")})
	wrapped.Match(&C.Metadata{Host: "corp.example"}, C.RuleMatchHelper{})
	wrapped.Match(&C.Metadata{Host: "other.test"}, C.RuleMatchHelper{})
	wrapped.Match(&C.Metadata{Host: "other.test"}, C.RuleMatchHelper{})

	var body map[string][]map[string]any
	require.NoError(t, json.Unmarshal(requestRules(t), &body))
	require.Len(t, body, 1)
	require.Len(t, body["rules"], 2)

	first := body["rules"][0]
	extra, ok := first["extra"].(map[string]any)
	require.True(t, ok)
	delete(first, "extra")
	require.Equal(t, map[string]any{
		"index": 0.0, "type": "DomainSuffix", "payload": "corp.example", "proxy": "DIRECT", "size": -1.0,
	}, first)
	for _, key := range []string{"hitAt", "missAt"} {
		text, ok := extra[key].(string)
		require.True(t, ok, key)
		at, err := time.Parse(time.RFC3339Nano, text)
		require.NoError(t, err, key)
		require.False(t, at.Equal(time.Unix(0, 0)), key)
		delete(extra, key)
	}
	require.Equal(t, map[string]any{"disabled": false, "hitCount": 1.0, "missCount": 2.0}, extra)

	require.Equal(t, map[string]any{
		"index": 1.0, "type": "Match", "payload": "", "proxy": "REJECT", "size": -1.0,
	}, body["rules"][1])
}

func TestDisableManyRulesKeepsStatistics(t *testing.T) {
	const count = 10000
	rules := newSuffixRules(count)
	stats := RW.BindStats(rules)
	require.NotNil(t, stats)
	useRules(t, rules)

	all := func(disabled bool) map[int]bool {
		payload := make(map[int]bool, count)
		for i := 0; i < count; i++ {
			payload[i] = disabled
		}
		return payload
	}
	requireMisses := func(disabled bool, misses uint64, missAt time.Time) {
		t.Helper()
		got := readRules(t)
		require.Len(t, got, count)
		for i, rule := range got {
			if rule.Extra.Disabled != disabled || rule.Extra.MissCount != misses || !rule.Extra.MissAt.Equal(missAt) {
				t.Fatalf("rule %d: disabled %v with %d misses at %v, want %v with %d at %v", i,
					rule.Extra.Disabled, rule.Extra.MissCount, rule.Extra.MissAt, disabled, misses, missAt)
			}
		}
	}

	start := time.Unix(1_800_000_000, 0)
	scanRules(rules, stats, "other.test", start)
	scanRules(rules, stats, "other.test", start.Add(time.Second))

	response := patchDisabledRules(t, all(true))
	require.Empty(t, response.Header().Values(headerWarning))
	scanRules(rules, stats, "other.test", start.Add(2*time.Second))
	requireMisses(true, 2, start.Add(time.Second))

	patchDisabledRules(t, all(false))
	requireMisses(false, 2, start.Add(time.Second))
	scanRules(rules, stats, "other.test", start.Add(3*time.Second))
	requireMisses(false, 3, start.Add(3*time.Second))
}

func TestDisableRulesReportsIgnoredIndexes(t *testing.T) {
	previousLevel := log.Level()
	log.SetLevel(log.INFO)
	t.Cleanup(func() { log.SetLevel(previousLevel) })

	rules := newSuffixRules(2)
	useRules(t, rules)

	response := patchDisabledRules(t, map[int]bool{7: false, 1: true, 2: true, -1: true})
	warning := response.Header().Get(headerWarning)
	require.Equal(t, "ignored rule indexes out of range: -1, 2, 7 (3 in total, 2 rules loaded)", warning)
	require.False(t, rules[0].(*RW.RuleWrapper).IsDisabled())
	require.True(t, rules[1].(*RW.RuleWrapper).IsDisabled(), "valid indexes must still be applied")

	logged := false
	for _, entry := range log.Recent() {
		logged = logged || entry.Level == log.WARNING && strings.Contains(entry.Message, warning)
	}
	require.True(t, logged, "the warning must be logged")

	response = patchDisabledRules(t, map[int]bool{0: true, 1: false})
	require.Empty(t, response.Header().Values(headerWarning))
	require.True(t, rules[0].(*RW.RuleWrapper).IsDisabled())
	require.False(t, rules[1].(*RW.RuleWrapper).IsDisabled())
}

func TestDisableRulesWarningIsBounded(t *testing.T) {
	useRules(t, newSuffixRules(1))

	payload := make(map[int]bool)
	var smallest []string
	for i := 0; i < 1000; i++ {
		payload[math.MinInt+i] = true
		payload[math.MaxInt-i] = true
		if i < 10 {
			smallest = append(smallest, strconv.Itoa(math.MinInt+i))
		}
	}
	warning := patchDisabledRules(t, payload).Header().Get(headerWarning)
	require.Equal(t, "ignored rule indexes out of range: "+strings.Join(smallest, ", ")+" (2000 in total, 1 rules loaded)", warning)
	require.LessOrEqual(t, len(warning), 512)
}

func BenchmarkDisableRules(b *testing.B) {
	for _, count := range []int{1000, 10000} {
		b.Run(strconv.Itoa(count), func(b *testing.B) {
			rules := newSuffixRules(count)
			require.NotNil(b, RW.BindStats(rules))
			useRules(b, rules)
			payloads := make([]string, 2)
			for i := range payloads {
				payload := make(map[int]bool, count)
				for index := range rules {
					payload[index] = i == 0
				}
				body, err := json.Marshal(payload)
				require.NoError(b, err)
				payloads[i] = string(body)
			}
			router := ruleRouter()
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				response := httptest.NewRecorder()
				router.ServeHTTP(response, httptest.NewRequest("PATCH", "http://controller/disable", strings.NewReader(payloads[i%2])))
				if response.Code != 204 {
					b.Fatalf("unexpected status %d", response.Code)
				}
			}
		})
	}
}
