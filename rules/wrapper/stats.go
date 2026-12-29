package wrapper

import (
	"sync/atomic"
	"time"

	C "github.com/Miku0139oao/aster-core/constant"
)

// PassStats records where each scan of one ordered rule list stopped.
//
// A scan that stops at index k has evaluated every enabled rule in 0..k, so one
// write per scan is enough to restore the per-rule counters when they are read.
// The cost of a scan therefore does not grow with the number of rules, and
// concurrent scans do not write to every rule they pass.
//
// The scanning side decides who counts. It asks StatsOf once per rule list:
//   - non-nil: call RuleWrapper.MatchScan for each rule and Record once per scan;
//   - nil: call Match, which keeps counting on the rule itself.
//
// Binding alone changes nothing, so a caller that never records loses no counts.
//
// The restored values equal the ones Match counts, with one exception. When a
// rule matches but the scan goes on, for example because its proxy is a Pass
// proxy, is missing or does not support UDP, the evaluation is a hit and not a
// miss as before, yet MissAt moves to the time of that scan.
//
// Values read, or rules disabled and enabled, while scans are running can be off
// by the scans in flight at that moment.
type PassStats struct {
	// stops has one cell per rule plus a last cell for scans that reached the
	// end of the list without stopping.
	stops []stopCell
}

type stopCell struct {
	count atomic.Uint64
	at    atomic.Int64 // unix nanoseconds of the latest scan that stopped here
}

// Record adds one scan. stop is the index of the rule the scan ended on, or the
// length of the rule list when no rule ended it. It does not allocate and is
// safe for concurrent use.
func (s *PassStats) Record(stop int, nowUnixNano int64) {
	cell := &s.stops[stop]
	cell.count.Add(1)
	cell.at.Store(nowUnixNano)
}

// Snapshot restores the per-rule view in one O(N) pass. Both slices have one
// element per rule: evaluated[i] is the number of scans that stopped at i or
// later, lastAt[i] is the time in unix nanoseconds of the latest scan that
// passed rule i without stopping on it, or 0 when there was none.
//
// Callers that need more than one rule must take a single snapshot and pass its
// values to MissStats and SetDisabledAt.
func (s *PassStats) Snapshot() (evaluated []uint64, lastAt []int64) {
	end := len(s.stops) - 1
	evaluated = make([]uint64, end)
	lastAt = make([]int64, end)
	count := s.stops[end].count.Load()
	latest := s.stops[end].at.Load()
	for i := end - 1; i >= 0; i-- {
		count += s.stops[i].count.Load()
		evaluated[i] = count
		lastAt[i] = latest
		latest = max(latest, s.stops[i].at.Load())
	}
	return evaluated, lastAt
}

// totals returns the elements of Snapshot for a single rule without allocating.
func (s *PassStats) totals(index int) (evaluated uint64, lastAt int64) {
	for i := len(s.stops) - 1; i > index; i-- {
		evaluated += s.stops[i].count.Load()
		lastAt = max(lastAt, s.stops[i].at.Load())
	}
	evaluated += s.stops[index].count.Load()
	return evaluated, lastAt
}

// BindStats creates the statistics of a top-level rule list and binds every
// rule to its position. It must be called once, before the list is published.
// It binds nothing and returns nil when the list is empty or holds a rule that
// is not a *RuleWrapper.
func BindStats(rules []C.Rule) *PassStats {
	if len(rules) == 0 {
		return nil
	}
	for _, rule := range rules {
		if _, ok := rule.(*RuleWrapper); !ok {
			return nil
		}
	}
	stats := &PassStats{stops: make([]stopCell, len(rules)+1)}
	for i, rule := range rules {
		wrapped := rule.(*RuleWrapper)
		wrapped.stats = stats
		wrapped.index = i
	}
	return stats
}

// StatsOf returns the statistics shared by rules. It returns nil unless every
// rule is a *RuleWrapper bound to the same PassStats at its current position and
// the list has the length it was bound with.
func StatsOf(rules []C.Rule) *PassStats {
	var stats *PassStats
	for i, rule := range rules {
		wrapped, ok := rule.(*RuleWrapper)
		if !ok || wrapped.stats == nil || wrapped.index != i {
			return nil
		}
		if i == 0 {
			stats = wrapped.stats
			if len(stats.stops) != len(rules)+1 {
				return nil
			}
		}
		if wrapped.stats != stats {
			return nil
		}
	}
	return stats
}

// MatchScan is Match for a scan that reports its stop position to the bound
// PassStats. A hit is still counted on the rule, a miss writes nothing.
func (r *RuleWrapper) MatchScan(metadata *C.Metadata, helper C.RuleMatchHelper) (bool, string) {
	if r.disabled.Load() {
		return false, ""
	}
	ok, adapter := r.Rule.Match(metadata, helper)
	if ok {
		r.scanHits.Add(1)
		r.hitAt.Store(time.Now())
	}
	return ok, adapter
}

// MissStats returns the values of MissCount and MissAt computed from this rule's
// elements of one Snapshot, without scanning the statistics again.
func (r *RuleWrapper) MissStats(evaluated uint64, lastAt int64) (count uint64, at time.Time) {
	r.pauseMu.Lock()
	evaluated, lastAt = r.correctLocked(evaluated, lastAt)
	r.pauseMu.Unlock()

	count = r.missCount.Load()
	// A hit is counted before its scan is recorded, so hits can be ahead.
	if hits := r.scanHits.Load(); evaluated > hits {
		count += evaluated - hits
	}
	return count, time.Unix(0, max(lastAt, r.missAt.i.Load()))
}

// SetDisabledAt is SetDisabled for callers that already hold a Snapshot.
// evaluated and lastAt are this rule's elements of that snapshot. Scans that
// pass a disabled rule are not counted as misses of that rule.
func (r *RuleWrapper) SetDisabledAt(v bool, evaluated uint64, lastAt int64) {
	r.pauseMu.Lock()
	defer r.pauseMu.Unlock()
	if r.disabled.Load() == v {
		return
	}
	// A concurrent caller may have applied a newer snapshot already. The marks
	// never move back, so no scan is skipped twice.
	evaluated = max(evaluated, r.markedEvaluated)
	if v {
		_, r.frozenAt = r.correctLocked(evaluated, lastAt)
	} else {
		r.skipped += evaluated - r.markedEvaluated
	}
	r.markedEvaluated = evaluated
	r.markedAt = max(r.markedAt, lastAt)
	r.disabled.Store(v)
}

// correctLocked removes the scans that passed the rule while it was disabled
// from its elements of a Snapshot. The caller holds pauseMu.
func (r *RuleWrapper) correctLocked(evaluated uint64, lastAt int64) (uint64, int64) {
	if r.disabled.Load() {
		return r.markedEvaluated - r.skipped, r.frozenAt
	}
	// A pass that is not newer than the latest state change happened while the
	// rule was disabled, or before that and is covered by frozenAt.
	if lastAt <= r.markedAt {
		lastAt = r.frozenAt
	}
	// The snapshot can be older than the latest state change.
	return max(evaluated, r.markedEvaluated) - r.skipped, lastAt
}

// passTotals returns this rule's elements of a Snapshot, or zeros when the rule
// is not bound.
func (r *RuleWrapper) passTotals() (evaluated uint64, lastAt int64) {
	if r.stats == nil {
		return 0, 0
	}
	return r.stats.totals(r.index)
}
