package tunnel

import (
	"unicode/utf8"

	C "github.com/Miku0139oao/aster-core/constant"
	"github.com/Miku0139oao/aster-core/constant/features"
	RC "github.com/Miku0139oao/aster-core/rules/common"
	RW "github.com/Miku0139oao/aster-core/rules/wrapper"
)

const (
	// minDomainRunLength is the shortest sequence of domain rules that gets an
	// index. Below it, comparing every rule costs about as much as the lookups.
	minDomainRunLength = 16
	// maxIndexedHostLength is the longest host the index looks up. It covers every
	// valid domain name and bounds the stack buffer of a lookup.
	maxIndexedHostLength = 255
)

// domainRun is the index of the consecutive DOMAIN and DOMAIN-SUFFIX rules
// [start, end) of one rule list. The tables map a domain to the lowest position
// of a rule for it.
//
// The index only finds the position where a scan has to continue. The rule there
// still matches for itself, so its statistics, its disabled state and everything
// that follows a match stay in the scan. A scan that goes on after that rule
// compares the rest of the run rule by rule.
type domainRun struct {
	start, end int
	exact      map[string]int32
	suffix     map[string]int32
}

// newRuleIndex returns the index of a top-level rule list. Lists without shared
// statistics are not indexed, because each of their rules has to count its own
// misses. with_low_memory builds do without the tables.
func newRuleIndex(rules []C.Rule, stats *RW.PassStats) []domainRun {
	if stats == nil || features.WithLowMemory {
		return nil
	}
	return buildDomainIndex(rules)
}

// buildDomainIndex returns the runs of rules in ascending order. Two runs are
// always separated by at least one rule that is not indexed.
func buildDomainIndex(rules []C.Rule) []domainRun {
	var runs []domainRun
	for start := 0; start < len(rules); {
		end, suffixes := start, 0
		for end < len(rules) {
			_, isSuffix, ok := indexedDomain(rules[end])
			if !ok {
				break
			}
			if isSuffix {
				suffixes++
			}
			end++
		}
		if end-start >= minDomainRunLength {
			runs = append(runs, newDomainRun(rules, start, end, suffixes))
		}
		start = end + 1 // rules[end] is not a domain rule, or the list ended
	}
	return runs
}

func newDomainRun(rules []C.Rule, start, end, suffixes int) domainRun {
	run := domainRun{start: start, end: end}
	if exacts := end - start - suffixes; exacts > 0 {
		run.exact = make(map[string]int32, exacts)
	}
	if suffixes > 0 {
		run.suffix = make(map[string]int32, suffixes)
	}
	for i := start; i < end; i++ {
		domain, isSuffix, _ := indexedDomain(rules[i])
		table := run.exact
		if isSuffix {
			table = run.suffix
		}
		if _, exists := table[domain]; !exists {
			table[domain] = int32(i)
		}
	}
	return run
}

// indexedDomain returns the domain of a rule the index can represent.
//
// An empty payload matches hosts no lookup would find. A payload outside ASCII
// can match an ASCII host through Unicode case folding ("ſ" folds to "s"). Rules
// with such a payload stay outside the index. Only the outer wrapper is removed:
// a wrapper below it counts for itself and has to see every evaluation.
func indexedDomain(rule C.Rule) (domain string, isSuffix, ok bool) {
	if wrapper, wrapped := rule.(C.RuleWrapper); wrapped {
		rule = wrapper.Unwrap()
	}
	switch rule := rule.(type) {
	case *RC.Domain:
		domain = rule.Payload()
	case *RC.DomainSuffix:
		domain, isSuffix = rule.Payload(), true
	default:
		return "", false, false
	}
	if domain == "" {
		return "", false, false
	}
	for i := 0; i < len(domain); i++ {
		if domain[i] >= utf8.RuneSelf {
			return "", false, false
		}
	}
	return domain, isSuffix, true
}

// next returns the position a scan has to continue on when it reaches the run:
// the first rule that matches host, or end when no rule of the run does. For a
// host the tables cannot answer it returns start, so the scan compares the run
// rule by rule. It does not allocate.
func (r *domainRun) next(host string) int {
	if host == "" {
		return r.end // no indexed domain is empty
	}
	if len(host) > maxIndexedHostLength {
		return r.start
	}
	// The rules compare without regard to case and store their domain in lower
	// case. For ASCII, lower case alone gives the same result as their comparison.
	var buffer [maxIndexedHostLength]byte
	for i := 0; i < len(host); i++ {
		c := host[i]
		if c >= utf8.RuneSelf {
			return r.start
		}
		if 'A' <= c && c <= 'Z' {
			c += 'a' - 'A'
		}
		buffer[i] = c
	}
	lower := buffer[:len(host)]

	first := r.end
	if position, ok := r.exact[string(lower)]; ok {
		first = int(position)
	}
	if len(r.suffix) == 0 {
		return first
	}
	// A suffix matches the host itself and everything that follows a dot.
	if position, ok := r.suffix[string(lower)]; ok {
		first = min(first, int(position))
	}
	for i, c := range lower {
		if c != '.' {
			continue
		}
		if position, ok := r.suffix[string(lower[i+1:])]; ok {
			first = min(first, int(position))
		}
	}
	return first
}
