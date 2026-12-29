package route

import (
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/Miku0139oao/aster-core/component/kerneldirect"
	"github.com/Miku0139oao/aster-core/constant"
	"github.com/Miku0139oao/aster-core/log"
	RW "github.com/Miku0139oao/aster-core/rules/wrapper"
	"github.com/Miku0139oao/aster-core/tunnel"

	"github.com/metacubex/chi"
	"github.com/metacubex/chi/render"
	"github.com/metacubex/http"
)

// maxListedIndexes bounds how many ignored rule indexes a warning spells out. It
// also keeps the warning header far below its limit of 512 bytes.
const maxListedIndexes = 10

func ruleRouter() http.Handler {
	r := chi.NewRouter()
	r.Get("/", getRules)
	if !embedMode { // disallow update/patch rules in embed mode
		r.Patch("/disable", disableRules)
	}
	return r
}

type Rule struct {
	Index   int    `json:"index"`
	Type    string `json:"type"`
	Payload string `json:"payload"`
	Proxy   string `json:"proxy"`
	Size    int    `json:"size"`

	// Extra contains information from RuleWrapper
	Extra *RuleExtra `json:"extra,omitempty"`
}

type RuleExtra struct {
	Disabled  bool      `json:"disabled"`
	HitCount  uint64    `json:"hitCount"`
	HitAt     time.Time `json:"hitAt"`
	MissCount uint64    `json:"missCount"`
	MissAt    time.Time `json:"missAt"`
}

// ruleStatsSnapshot is one snapshot of the statistics a rule list shares. The
// numbers of a single rule are restored by walking the whole list, so a request
// takes one snapshot instead of asking every rule. It is empty when the rules
// share no statistics and count for themselves.
type ruleStatsSnapshot struct {
	evaluated []uint64
	lastAt    []int64
}

func snapshotRuleStats(rules []constant.Rule) (s ruleStatsSnapshot) {
	if stats := RW.StatsOf(rules); stats != nil {
		s.evaluated, s.lastAt = stats.Snapshot()
	}
	return s
}

// boundRule returns the rule in the form that accepts elements of the snapshot,
// or nil when it has to be asked directly.
func (s ruleStatsSnapshot) boundRule(rule constant.RuleWrapper) *RW.RuleWrapper {
	if s.evaluated == nil {
		return nil
	}
	bound, _ := rule.(*RW.RuleWrapper)
	return bound
}

func (s ruleStatsSnapshot) missStats(index int, rule constant.RuleWrapper) (uint64, time.Time) {
	if bound := s.boundRule(rule); bound != nil {
		return bound.MissStats(s.evaluated[index], s.lastAt[index])
	}
	return rule.MissCount(), rule.MissAt()
}

func (s ruleStatsSnapshot) setDisabled(index int, rule constant.RuleWrapper, disabled bool) {
	if bound := s.boundRule(rule); bound != nil {
		bound.SetDisabledAt(disabled, s.evaluated[index], s.lastAt[index])
		return
	}
	rule.SetDisabled(disabled)
}

func getRules(w http.ResponseWriter, r *http.Request) {
	rawRules := tunnel.Rules()
	stats := snapshotRuleStats(rawRules)
	rules := make([]Rule, 0, len(rawRules))
	for index, rule := range rawRules {
		r := Rule{
			Index:   index,
			Type:    rule.RuleType().String(),
			Payload: rule.Payload(),
			Proxy:   rule.Adapter(),
			Size:    -1,
		}
		if ruleWrapper, ok := rule.(constant.RuleWrapper); ok {
			missCount, missAt := stats.missStats(index, ruleWrapper)
			r.Extra = &RuleExtra{
				Disabled:  ruleWrapper.IsDisabled(),
				HitCount:  ruleWrapper.HitCount(),
				HitAt:     ruleWrapper.HitAt(),
				MissCount: missCount,
				MissAt:    missAt,
			}
			rule = ruleWrapper.Unwrap() // unwrap RuleWrapper
		}
		if rule.RuleType() == constant.GEOIP || rule.RuleType() == constant.GEOSITE {
			r.Size = rule.(constant.RuleGroup).GetRecodeSize()
		}
		rules = append(rules, r)

	}

	render.JSON(w, r, render.M{
		"rules": rules,
	})
}

// disableRules disable or enable rules by their indexes. Indexes outside the
// rule list are ignored and reported in the warning header.
func disableRules(w http.ResponseWriter, r *http.Request) {
	// key: rule index, value: disabled
	var payload map[int]bool
	if err := decodeRequestJSON(w, r, &payload); err != nil {
		writeDecodeJSONError(w, r, err)
		return
	}

	if len(payload) != 0 {
		rules := tunnel.Rules()
		stats := snapshotRuleStats(rules)
		var ignored []int
		for index, disabled := range payload {
			if index < 0 || index >= len(rules) {
				ignored = append(ignored, index)
				continue
			}
			if ruleWrapper, ok := rules[index].(constant.RuleWrapper); ok {
				stats.setDisabled(index, ruleWrapper, disabled)
			}
		}
		// Disabling a rule changes classification; drop DIRECT/PROXY entries
		// learned under the previous rule set, like UpdateRules does.
		kerneldirect.Flush()

		if len(ignored) != 0 {
			warning := ignoredIndexesWarning(ignored, len(rules))
			log.Warnln("[Rule] %s", warning)
			w.Header().Set(headerWarning, warning)
		}
	}

	render.NoContent(w, r)
}

// ignoredIndexesWarning lists the smallest ignored indexes and their total
// number. It sorts ignored in place.
func ignoredIndexesWarning(ignored []int, ruleCount int) string {
	slices.Sort(ignored)
	listed := make([]string, 0, maxListedIndexes)
	for _, index := range ignored[:min(len(ignored), maxListedIndexes)] {
		listed = append(listed, strconv.Itoa(index))
	}
	return fmt.Sprintf("ignored rule indexes out of range: %s (%d in total, %d rules loaded)",
		strings.Join(listed, ", "), len(ignored), ruleCount)
}
