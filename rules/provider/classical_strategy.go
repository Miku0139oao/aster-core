package provider

import (
	"fmt"
	"strings"

	"github.com/Miku0139oao/aster-core/component/cidr"
	"github.com/Miku0139oao/aster-core/component/trie"
	C "github.com/Miku0139oao/aster-core/constant"
	P "github.com/Miku0139oao/aster-core/constant/provider"
	"github.com/Miku0139oao/aster-core/log"
	"github.com/Miku0139oao/aster-core/rules/common"
)

// minCIDRRun is the shortest run of IP-CIDR rules merged into one set. Shorter
// runs gain little from a set lookup and stay as they are.
const minCIDRRun = 8

// ruleMatcher is the part of C.Rule a classical rule-set needs.
type ruleMatcher interface {
	Match(metadata *C.Metadata, helper C.RuleMatchHelper) (bool, string)
}

type classicalStrategy struct {
	rules      []ruleMatcher
	count      int
	parse      common.ParseRuleFunc
	domainTrie *trie.DomainSetBuilder
	domainSet  *trie.DomainSet
}

func (c *classicalStrategy) Behavior() P.RuleBehavior {
	return P.Classical
}

func (c *classicalStrategy) Match(metadata *C.Metadata, helper C.RuleMatchHelper) bool {
	// Leftover rules run first so PROCESS/IP helpers still fire when a DOMAIN
	// entry would also match. Domain-only sets keep rules empty.
	for _, rule := range c.rules {
		if m, _ := rule.Match(metadata, helper); m {
			return true
		}
	}
	return c.domainSet != nil && c.domainSet.Has(metadata.RuleHost())
}

func (c *classicalStrategy) Count() int {
	return c.count
}

func (c *classicalStrategy) Reset() {
	c.rules = nil
	c.count = 0
	c.domainTrie = nil
	c.domainSet = nil
}

func (c *classicalStrategy) Insert(rule string) {
	tp, payload, target, params := common.ParseRulePayload(rule, false)
	switch tp {
	case "MATCH", "RULE-SET", "SUB-RULE":
		log.Warnln("parse classical rule [%s] error: %s", rule, fmt.Errorf("unsupported rule type on classical rule-set: %s", tp))
		return
	case "DOMAIN":
		if trieLiteralPayload(payload) && c.insertDomain(payload) {
			c.count++
			return
		}
	case "DOMAIN-SUFFIX":
		if trieLiteralPayload(payload) && c.insertDomainSuffix(payload) {
			c.count++
			return
		}
	}
	r, err := c.parse(tp, payload, target, params, nil)
	if err != nil {
		log.Warnln("parse classical rule [%s] error: %s", rule, err.Error())
	} else {
		c.rules = append(c.rules, r)
		c.count++
	}
}

// trieLiteralPayload reports whether a DOMAIN or DOMAIN-SUFFIX payload has no
// DomainTrie pattern syntax (wildcard labels, leading '+' subdomain wildcard,
// leading '.' dot wildcard). Payloads using that syntax fall through to the
// literal domain rules to keep upstream matching semantics.
func trieLiteralPayload(payload string) bool {
	return !strings.Contains(payload, "*") &&
		!strings.HasPrefix(payload, "+") &&
		!strings.HasPrefix(payload, ".")
}

func (c *classicalStrategy) insertDomain(domain string) bool {
	if c.domainTrie == nil {
		c.domainTrie = &trie.DomainSetBuilder{}
	}
	return c.domainTrie.Insert(domain) == nil
}

func (c *classicalStrategy) insertDomainSuffix(suffix string) bool {
	return c.insertDomain("+." + suffix)
}

func (c *classicalStrategy) payloadToRule(rule string) (C.Rule, error) {
	tp, payload, target, params := common.ParseRulePayload(rule, false)
	switch tp {
	case "MATCH", "RULE-SET", "SUB-RULE":
		return nil, fmt.Errorf("unsupported rule type on classical rule-set: %s", tp)
	}
	return c.parse(tp, payload, target, params, nil)
}

func (c *classicalStrategy) FinishInsert() {
	if c.domainTrie != nil {
		c.domainSet = c.domainTrie.Build() // nil when every domain was rejected
		c.domainTrie = nil
	}
	c.rules = mergeCIDRRuns(c.rules)
}

func NewClassicalStrategy(parse common.ParseRuleFunc) *classicalStrategy {
	return &classicalStrategy{rules: []ruleMatcher{}, parse: parse}
}

// cidrRun matches like the consecutive IP-CIDR rules it was built from.
type cidrRun struct {
	set     *cidr.IpCidrSet
	src     bool
	resolve bool
}

func (r *cidrRun) Match(metadata *C.Metadata, helper C.RuleMatchHelper) (bool, string) {
	if r.resolve && helper.ResolveIP != nil {
		helper.ResolveIP()
	}
	ip := metadata.DstIP
	if r.src {
		ip = metadata.SrcIP
	}
	return r.set.IsContain(ip), ""
}

// newCIDRRun merges rules, which must all be *common.IPCIDR.
func newCIDRRun(rules []ruleMatcher) (*cidrRun, error) {
	first := rules[0].(*common.IPCIDR)
	set := cidr.NewIpCidrSet()
	for _, rule := range rules {
		if err := set.AddIpCidr(rule.(*common.IPCIDR).Prefix()); err != nil {
			return nil, err
		}
	}
	if err := set.Merge(); err != nil {
		return nil, err
	}
	return &cidrRun{set: set, src: isSourceCIDR(first), resolve: resolvesDestination(first)}, nil
}

// mergeCIDRRuns replaces long runs of IP-CIDR rules with set lookups. The rules
// around a run keep their order: a no-resolve rule must not see an address that
// only a later rule asks to resolve.
func mergeCIDRRuns(rules []ruleMatcher) []ruleMatcher {
	var merged []ruleMatcher
	done := 0 // merged covers rules[:done]
	for start, end := 0, 0; start < len(rules); start = end {
		end = cidrRunEnd(rules, start)
		if end-start < minCIDRRun {
			continue
		}
		run, err := newCIDRRun(rules[start:end])
		if err != nil {
			log.Warnln("merge IP-CIDR rules of classical rule-set error: %s", err.Error())
			continue
		}
		merged = append(merged, rules[done:start]...)
		merged = append(merged, run)
		done = end
	}
	if done == 0 {
		return rules
	}
	// A new slice lets the merged rules be collected.
	return append(merged, rules[done:]...)
}

// cidrRunEnd returns the end of the run of mergeable rules beginning at start.
// It is start+1 when that rule cannot be merged with the next one.
func cidrRunEnd(rules []ruleMatcher, start int) int {
	end := start + 1
	first, ok := rules[start].(*common.IPCIDR)
	if !ok {
		return end
	}
	for ; end < len(rules); end++ {
		next, ok := rules[end].(*common.IPCIDR)
		if !ok || isSourceCIDR(next) != isSourceCIDR(first) {
			break
		}
		// Once the first rule has asked for resolution, the others see the
		// resolved address whether or not they ask too.
		if resolvesDestination(next) && !resolvesDestination(first) {
			break
		}
	}
	return end
}

func isSourceCIDR(rule *common.IPCIDR) bool {
	return rule.RuleType() == C.SrcIPCIDR
}

// resolvesDestination reports whether matching rule triggers DNS resolution.
func resolvesDestination(rule *common.IPCIDR) bool {
	return !isSourceCIDR(rule) && !rule.NoResolve()
}
