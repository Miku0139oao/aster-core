package wrapper

import (
	"sync"
	"sync/atomic"
	"time"

	C "github.com/Miku0139oao/aster-core/constant"
)

type RuleWrapper struct {
	C.Rule

	// stats and index are written once by BindStats, before the rule list is
	// published. Rules outside a bound list keep the zero values.
	stats *PassStats
	index int

	disabled atomic.Bool

	// Match counts every evaluation here.
	hitCount  atomic.Uint64
	hitAt     atomicTime
	missCount atomic.Uint64
	missAt    atomicTime

	// scanHits counts the hits of MatchScan, whose misses are derived from
	// stats. It is separate from hitCount because only these hits are part of
	// the evaluations recorded in stats.
	scanHits atomic.Uint64

	// pauseMu guards the correction for the scans that passed this rule while
	// it was disabled. It is only taken to change the disabled state and to
	// read the statistics, never to match.
	pauseMu         sync.Mutex
	skipped         uint64 // evaluations recorded while the rule was disabled
	markedEvaluated uint64 // evaluations recorded at the latest state change
	markedAt        int64  // latest pass recorded at the latest state change
	frozenAt        int64  // latest pass before the rule was last disabled
}

func (r *RuleWrapper) IsDisabled() bool {
	return r.disabled.Load()
}

// SetDisabled walks the shared statistics of the rule list. Callers that change
// many rules take one Snapshot and use SetDisabledAt.
func (r *RuleWrapper) SetDisabled(v bool) {
	evaluated, lastAt := r.passTotals()
	r.SetDisabledAt(v, evaluated, lastAt)
}

func (r *RuleWrapper) HitCount() uint64 {
	return r.hitCount.Load() + r.scanHits.Load()
}

func (r *RuleWrapper) HitAt() time.Time {
	return r.hitAt.Load()
}

// MissCount walks the shared statistics of the rule list. Callers that read many
// rules take one Snapshot and use MissStats.
func (r *RuleWrapper) MissCount() uint64 {
	count, _ := r.MissStats(r.passTotals())
	return count
}

// MissAt has the same cost as MissCount.
func (r *RuleWrapper) MissAt() time.Time {
	_, at := r.MissStats(r.passTotals())
	return at
}

func (r *RuleWrapper) Unwrap() C.Rule {
	return r.Rule
}

func (r *RuleWrapper) Hit() {
	r.hitCount.Add(1)
	r.hitAt.Store(time.Now())
}

func (r *RuleWrapper) Miss() {
	r.missCount.Add(1)
	r.missAt.Store(time.Now())
}

func (r *RuleWrapper) Match(metadata *C.Metadata, helper C.RuleMatchHelper) (bool, string) {
	if r.disabled.Load() {
		return false, ""
	}
	ok, adapter := r.Rule.Match(metadata, helper)
	if ok {
		r.Hit()
	} else {
		r.Miss()
	}
	return ok, adapter
}

func NewRuleWrapper(rule C.Rule) C.RuleWrapper {
	return &RuleWrapper{Rule: rule}
}

// atomicTime is a wrapper of [atomic.Int64] to provide atomic time storage.
// it only saves unix nanosecond export from time.Time.
// unlike atomic.TypedValue[time.Time] always escapes a new time.Time to heap when storing.
// that will lead to higher GC pressure during high frequency writes.
// be careful, it discards monotime so should not be used for internal time comparisons.
type atomicTime struct {
	i atomic.Int64
}

func (t *atomicTime) Load() time.Time {
	return time.Unix(0, t.i.Load())
}

func (t *atomicTime) Store(v time.Time) {
	t.i.Store(v.UnixNano())
}

func (t *atomicTime) Swap(v time.Time) time.Time {
	return time.Unix(0, t.i.Swap(v.UnixNano()))
}

func (t *atomicTime) CompareAndSwap(old, new time.Time) bool {
	return t.i.CompareAndSwap(old.UnixNano(), new.UnixNano())
}

func (t *atomicTime) MarshalText() ([]byte, error) {
	return t.Load().MarshalText()
}

func (t *atomicTime) UnmarshalText(text []byte) error {
	var v time.Time
	if err := v.UnmarshalText(text); err != nil {
		return err
	}
	t.Store(v)
	return nil
}
