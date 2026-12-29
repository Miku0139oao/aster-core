package wrapper

import (
	"math/rand"
	"slices"
	"strconv"
	"sync"
	"testing"
	"time"

	C "github.com/Miku0139oao/aster-core/constant"

	"github.com/stretchr/testify/require"
)

// bitRule matches when its bit is set in the destination port, so one metadata
// value decides the outcome of every rule of a list.
type bitRule struct{ bit int }

func (r bitRule) RuleType() C.RuleType { return C.DstPort }

func (r bitRule) Match(metadata *C.Metadata, _ C.RuleMatchHelper) (bool, string) {
	return metadata.DstPort>>r.bit&1 == 1, "PROXY"
}

func (r bitRule) Adapter() string { return "PROXY" }

func (r bitRule) Payload() string { return strconv.Itoa(r.bit) }

func (r bitRule) ProviderNames() []string { return nil }

func newBitRules(count int) []C.Rule {
	rules := make([]C.Rule, count)
	for i := range rules {
		rules[i] = NewRuleWrapper(bitRule{bit: i})
	}
	return rules
}

func newBoundRules(t *testing.T, count int) ([]C.Rule, *PassStats) {
	t.Helper()
	rules := newBitRules(count)
	stats := BindStats(rules)
	require.NotNil(t, stats)
	return rules, stats
}

// scanWithStats evaluates rules in order. Bits of matches select the rules that
// match, bits of stops select the matching rules that end the scan. The other
// matches continue, as for a Pass proxy.
func scanWithStats(rules []C.Rule, stats *PassStats, matches, stops uint16, now int64) {
	metadata := &C.Metadata{DstPort: matches}
	stop := len(rules)
	for i, rule := range rules {
		if ok, _ := rule.(*RuleWrapper).MatchScan(metadata, C.RuleMatchHelper{}); ok && stops>>i&1 == 1 {
			stop = i
			break
		}
	}
	stats.Record(stop, now)
}

// scanWithMatch is the same scan on rules that count for themselves.
func scanWithMatch(rules []C.Rule, matches, stops uint16) {
	metadata := &C.Metadata{DstPort: matches}
	for i, rule := range rules {
		if ok, _ := rule.Match(metadata, C.RuleMatchHelper{}); ok && stops>>i&1 == 1 {
			return
		}
	}
}

// referenceRule is the counting every rule did for itself, with an explicit
// clock. continuedAt is the latest hit that did not end the scan: it does not
// move missAt here, but it does in the statistics restored from stop positions.
type referenceRule struct {
	disabled    bool
	hits        uint64
	misses      uint64
	missAt      int64
	continuedAt int64
}

func referenceScan(rules []referenceRule, matches, stops uint16, now int64) (stop int, continued bool) {
	for i := range rules {
		rule := &rules[i]
		if rule.disabled {
			continue
		}
		if matches>>i&1 == 0 {
			rule.misses++
			rule.missAt = now
			continue
		}
		rule.hits++
		if stops>>i&1 == 1 {
			return i, continued
		}
		rule.continuedAt = now
		continued = true
	}
	return len(rules), continued
}

func TestPassStatsMatchesReference(t *testing.T) {
	const (
		baseSeed = int64(20261227)
		groups   = 1000
		steps    = 40
	)
	// The random groups are only worth something when they reach these cases.
	var continuedScans, fullScans, earlyStops, repeatedDisables, enabledAgain int

	for group := 0; group < groups; group++ {
		seed := baseSeed + int64(group)
		rng := rand.New(rand.NewSource(seed))
		count := 1 + rng.Intn(16)
		rules, stats := newBoundRules(t, count)
		legacy := newBitRules(count)
		reference := make([]referenceRule, count)

		setDisabled := func(i int, disabled bool) {
			switch {
			case disabled && reference[i].disabled:
				repeatedDisables++
			case !disabled && reference[i].disabled:
				enabledAgain++
			}
			reference[i].disabled = disabled
			legacy[i].(*RuleWrapper).SetDisabled(disabled)
		}

		now := int64(0)
		for step := 0; step < steps; step++ {
			now += 1 + rng.Int63n(1000)
			switch action := rng.Intn(10); {
			case action < 7:
				matches := uint16(rng.Uint32() & rng.Uint32())
				if rng.Intn(4) == 0 {
					matches = 0
				}
				stops := uint16(rng.Uint32())
				stop, continued := referenceScan(reference, matches, stops, now)
				scanWithStats(rules, stats, matches, stops, now)
				scanWithMatch(legacy, matches, stops)
				if continued {
					continuedScans++
				}
				if stop == count {
					fullScans++
				} else if stop < count-1 {
					earlyStops++
				}
			case action < 9:
				i, disabled := rng.Intn(count), rng.Intn(2) == 0
				rules[i].(*RuleWrapper).SetDisabled(disabled)
				setDisabled(i, disabled)
			default:
				evaluated, lastAt := stats.Snapshot()
				for i, rule := range rules {
					disabled := rng.Intn(2) == 0
					rule.(*RuleWrapper).SetDisabledAt(disabled, evaluated[i], lastAt[i])
					setDisabled(i, disabled)
				}
			}

			evaluated, lastAt := stats.Snapshot()
			for i, rule := range rules {
				wrapped, want := rule.(*RuleWrapper), reference[i]
				wantMissAt := time.Unix(0, max(want.missAt, want.continuedAt))

				if got := wrapped.IsDisabled(); got != want.disabled {
					t.Fatalf("seed %d step %d rule %d: disabled %v, want %v", seed, step, i, got, want.disabled)
				}
				if got := wrapped.HitCount(); got != want.hits {
					t.Fatalf("seed %d step %d rule %d: hit count %d, want %d", seed, step, i, got, want.hits)
				}
				if never := wrapped.HitAt().Equal(time.Unix(0, 0)); never != (want.hits == 0) {
					t.Fatalf("seed %d step %d rule %d: hit at %v after %d hits", seed, step, i, wrapped.HitAt(), want.hits)
				}
				misses, missAt := wrapped.MissStats(evaluated[i], lastAt[i])
				if misses != want.misses || !missAt.Equal(wantMissAt) {
					t.Fatalf("seed %d step %d rule %d: miss stats %d at %v, want %d at %v", seed, step, i, misses, missAt, want.misses, wantMissAt)
				}
				if got := wrapped.MissCount(); got != want.misses {
					t.Fatalf("seed %d step %d rule %d: miss count %d, want %d", seed, step, i, got, want.misses)
				}
				if got := wrapped.MissAt(); !got.Equal(wantMissAt) {
					t.Fatalf("seed %d step %d rule %d: miss at %v, want %v", seed, step, i, got, wantMissAt)
				}

				// The reference itself has to agree with the counting of Match.
				own := legacy[i].(*RuleWrapper)
				if own.HitCount() != want.hits || own.MissCount() != want.misses {
					t.Fatalf("seed %d step %d rule %d: Match counted %d hits and %d misses, want %d and %d", seed, step, i, own.HitCount(), own.MissCount(), want.hits, want.misses)
				}
			}
		}
	}

	require.NotZero(t, continuedScans, "no scan continued after a hit")
	require.NotZero(t, fullScans, "no scan reached the end")
	require.NotZero(t, earlyStops, "no scan stopped before the last rule")
	require.NotZero(t, repeatedDisables, "no rule was disabled twice in a row")
	require.NotZero(t, enabledAgain, "no rule was enabled again")
}

func TestPassStatsConcurrent(t *testing.T) {
	const (
		ruleCount = 8
		workers   = 8
		scans     = 2000
		total     = workers * scans
		// toggled is disabled and enabled during the scans. It never ends a
		// scan, so the other rules still have exact expected values.
		toggled = 3
	)
	rules, stats := newBoundRules(t, ruleCount)

	expected := make([][]referenceRule, workers)
	var scanners sync.WaitGroup
	for worker := 0; worker < workers; worker++ {
		expected[worker] = make([]referenceRule, ruleCount)
		scanners.Add(1)
		go func() {
			defer scanners.Done()
			rng := rand.New(rand.NewSource(int64(worker)))
			for scan := 0; scan < scans; scan++ {
				matches := uint16(rng.Uint32() & rng.Uint32())
				stops := uint16(rng.Uint32()) &^ (1 << toggled)
				scanWithStats(rules, stats, matches, stops, time.Now().UnixNano())
				referenceScan(expected[worker], matches, stops, 1)
			}
		}()
	}

	done := make(chan struct{})
	var observers sync.WaitGroup
	observers.Add(2)
	go func() {
		defer observers.Done()
		wrapped := rules[toggled].(*RuleWrapper)
		for {
			select {
			case <-done:
				wrapped.SetDisabled(false)
				return
			default:
				wrapped.SetDisabled(true)
				evaluated, lastAt := stats.Snapshot()
				wrapped.SetDisabledAt(false, evaluated[toggled], lastAt[toggled])
			}
		}
	}()
	go func() {
		defer observers.Done()
		for {
			select {
			case <-done:
				return
			default:
				evaluated, lastAt := stats.Snapshot()
				for i, rule := range rules {
					// An underflow would show up as a huge number.
					if misses, _ := rule.(*RuleWrapper).MissStats(evaluated[i], lastAt[i]); misses > total {
						t.Errorf("rule %d: %d misses out of %d scans", i, misses, total)
						return
					}
				}
			}
		}
	}()

	scanners.Wait()
	close(done)
	observers.Wait()

	evaluated, lastAt := stats.Snapshot()
	require.EqualValues(t, total, evaluated[0])
	for i, rule := range rules {
		wrapped := rule.(*RuleWrapper)
		var hits, misses uint64
		for _, worker := range expected {
			hits += worker[i].hits
			misses += worker[i].misses
		}
		gotMisses, _ := wrapped.MissStats(evaluated[i], lastAt[i])
		if i == toggled {
			require.LessOrEqual(t, wrapped.HitCount(), hits)
			require.LessOrEqual(t, wrapped.HitCount()+gotMisses, hits+misses)
			continue
		}
		require.Equal(t, hits, wrapped.HitCount(), "hits of rule %d", i)
		require.Equal(t, misses, gotMisses, "misses of rule %d", i)
	}
}

func TestDisabledRuleKeepsItsStatistics(t *testing.T) {
	rules, stats := newBoundRules(t, 2)
	first := rules[0].(*RuleWrapper)
	require.Zero(t, first.MissCount())
	require.True(t, first.MissAt().Equal(time.Unix(0, 0)))
	require.True(t, first.HitAt().Equal(time.Unix(0, 0)))

	scanWithStats(rules, stats, 0, 0, 100)
	scanWithStats(rules, stats, 0, 0, 200)

	first.SetDisabled(true)
	matched, adapter := first.MatchScan(&C.Metadata{DstPort: 1}, C.RuleMatchHelper{})
	require.False(t, matched)
	require.Empty(t, adapter)
	scanWithStats(rules, stats, 0, 0, 300)
	first.SetDisabled(true)
	scanWithStats(rules, stats, 0, 0, 400)
	require.EqualValues(t, 2, first.MissCount())
	require.True(t, first.MissAt().Equal(time.Unix(0, 200)))

	// Nothing happened to the rule since it was enabled again.
	first.SetDisabled(false)
	require.EqualValues(t, 2, first.MissCount())
	require.True(t, first.MissAt().Equal(time.Unix(0, 200)))
	require.Zero(t, first.HitCount())

	scanWithStats(rules, stats, 0, 0, 500)
	require.EqualValues(t, 3, first.MissCount())
	require.True(t, first.MissAt().Equal(time.Unix(0, 500)))
	require.EqualValues(t, 5, rules[1].(*RuleWrapper).MissCount())
}

func TestOutdatedSnapshotSkipsNothingTwice(t *testing.T) {
	rules, stats := newBoundRules(t, 1)
	rule := rules[0].(*RuleWrapper)
	scanWithStats(rules, stats, 0, 0, 100)
	oldEvaluated, oldLastAt := stats.Snapshot()
	scanWithStats(rules, stats, 0, 0, 200)

	rule.SetDisabled(true)
	rule.SetDisabledAt(false, oldEvaluated[0], oldLastAt[0])
	misses, missAt := rule.MissStats(oldEvaluated[0], oldLastAt[0])
	require.EqualValues(t, 2, misses)
	require.True(t, missAt.Equal(time.Unix(0, 200)))

	scanWithStats(rules, stats, 0, 0, 300)
	require.EqualValues(t, 3, rule.MissCount())
	require.True(t, rule.MissAt().Equal(time.Unix(0, 300)))
}

func TestBoundRulesStillCountMatch(t *testing.T) {
	rules, stats := newBoundRules(t, 2)
	scanWithMatch(rules, 0b10, 0b10)
	first, second := rules[0].(*RuleWrapper), rules[1].(*RuleWrapper)
	require.EqualValues(t, 1, first.MissCount())
	require.EqualValues(t, 1, second.HitCount())
	require.False(t, first.MissAt().Equal(time.Unix(0, 0)))

	// Both ways of counting add up.
	scanWithStats(rules, stats, 0b10, 0b10, time.Now().UnixNano())
	require.EqualValues(t, 2, first.MissCount())
	require.EqualValues(t, 2, second.HitCount())
	require.Zero(t, second.MissCount())
}

func TestStatsOfRequiresConsistentList(t *testing.T) {
	rules, stats := newBoundRules(t, 4)
	other, _ := newBoundRules(t, 4)
	require.Same(t, stats, StatsOf(rules))
	require.Same(t, stats, StatsOf(slices.Clone(rules)))

	swapped := slices.Clone(rules)
	swapped[1], swapped[2] = swapped[2], swapped[1]
	mixed := slices.Clone(rules)
	mixed[3] = other[3]
	unwrapped := slices.Clone(rules)
	unwrapped[0] = bitRule{}

	for name, list := range map[string][]C.Rule{
		"empty":          nil,
		"unbound":        newBitRules(4),
		"shorter":        rules[:3],
		"tail":           rules[1:],
		"longer":         append(slices.Clone(rules), NewRuleWrapper(bitRule{})),
		"reordered":      swapped,
		"two statistics": mixed,
		"without wrap":   unwrapped,
	} {
		require.Nil(t, StatsOf(list), name)
	}
}

func TestBindStatsRejectsUnwrappedRules(t *testing.T) {
	require.Nil(t, BindStats(nil))

	wrapped := NewRuleWrapper(bitRule{}).(*RuleWrapper)
	require.Nil(t, BindStats([]C.Rule{wrapped, bitRule{bit: 1}}))
	require.Nil(t, wrapped.stats, "a rejected list must stay unbound")
}

func TestPassStatsDoesNotAllocate(t *testing.T) {
	rules, stats := newBoundRules(t, 8)
	metadata := &C.Metadata{}

	require.Zero(t, testing.AllocsPerRun(1000, func() {
		stats.Record(3, 1)
	}), "Record")
	require.Zero(t, testing.AllocsPerRun(1000, func() {
		for _, rule := range rules {
			rule.(*RuleWrapper).MatchScan(metadata, C.RuleMatchHelper{})
		}
		stats.Record(len(rules), 1)
	}), "scan")
	require.Zero(t, testing.AllocsPerRun(1000, func() {
		rules[0].(*RuleWrapper).MissCount()
	}), "MissCount")
}
