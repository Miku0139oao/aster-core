package logic

import (
	"fmt"
	"sort"
	"strings"
	"sync"

	C "github.com/Miku0139oao/aster-core/constant"
	P "github.com/Miku0139oao/aster-core/constant/provider"
	"github.com/Miku0139oao/aster-core/rules/common"
)

type Logic struct {
	common.Base
	payload  string
	adapter  string
	ruleType C.RuleType
	rules    []C.Rule
	subRules map[string][]C.Rule

	payloadOnce sync.Once
}

func NewSubRule(payload, adapter string, subRules map[string][]C.Rule, parseRule common.ParseRuleFunc) (*Logic, error) {
	logic := &Logic{Base: common.Base{}, payload: payload, adapter: adapter, ruleType: C.SubRules, subRules: subRules}
	err := logic.parsePayload(fmt.Sprintf("(%s)", payload), parseRule)
	if err != nil {
		return nil, err
	}

	if len(logic.rules) != 1 {
		return nil, fmt.Errorf("Sub-Rule rule must contain one rule")
	}
	return logic, nil
}

func NewNOT(payload string, adapter string, parseRule common.ParseRuleFunc) (*Logic, error) {
	logic := &Logic{Base: common.Base{}, payload: payload, adapter: adapter, ruleType: C.NOT}
	err := logic.parsePayload(payload, parseRule)
	if err != nil {
		return nil, err
	}

	if len(logic.rules) != 1 {
		return nil, fmt.Errorf("not rule must contain one rule")
	}
	return logic, nil
}

func NewOR(payload string, adapter string, parseRule common.ParseRuleFunc) (*Logic, error) {
	logic := &Logic{Base: common.Base{}, payload: payload, adapter: adapter, ruleType: C.OR}
	err := logic.parsePayload(payload, parseRule)
	if err != nil {
		return nil, err
	}
	return logic, nil
}

func NewAND(payload string, adapter string, parseRule common.ParseRuleFunc) (*Logic, error) {
	logic := &Logic{Base: common.Base{}, payload: payload, adapter: adapter, ruleType: C.AND}
	err := logic.parsePayload(payload, parseRule)
	if err != nil {
		return nil, err
	}
	return logic, nil
}

// BindRuleProviders recursively pins the RULE-SET rules in this rule's own
// expression to the provider generation that was validated with it, the same
// rules ProviderNames reports. It must not walk subRules: that map is shared by
// every SUB-RULE rule, including the ones inside it, so the recursion would not
// end. Whoever parses the sub-rules binds each of them.
func (logic *Logic) BindRuleProviders(providers map[string]P.RuleProvider) {
	for _, rule := range logic.rules {
		if binder, ok := rule.(interface {
			BindRuleProviders(map[string]P.RuleProvider)
		}); ok {
			binder.BindRuleProviders(providers)
		}
	}
}

type Range struct {
	start int
	end   int
}

func (r Range) containRange(preStart, preEnd int) bool {
	return preStart < r.start && preEnd > r.end
}

// regexPayloadRuleTypes are the rule types whose payload is passed through
// verbatim as a regular expression (ParseRulePayload joins all commas for
// them). Parentheses in those payloads are regexp syntax or literals, not
// boolean grouping.
var regexPayloadRuleTypes = map[string]struct{}{
	"DOMAIN-REGEX":       {},
	"PROCESS-NAME-REGEX": {},
	"PROCESS-PATH-REGEX": {},
}

// startsRegexSubRule reports whether the '(' at payload[start] opens a subrule
// with a regex payload. The rule type is the text between '(' and the first ','.
func startsRegexSubRule(payload string, start int) bool {
	for i := start + 1; i < len(payload); i++ {
		switch payload[i] {
		case ',':
			tp := strings.ToUpper(strings.TrimSpace(payload[start+1 : i]))
			_, ok := regexPayloadRuleTypes[tp]
			return ok
		case '(', ')':
			return false
		}
	}
	return false
}

type formatFrame struct {
	start int
	// regex marks a subrule whose payload is a regular expression; while such
	// a frame is on top of the stack, escaped bytes and [...] classes are
	// skipped and parentheses balance as regexp groups.
	regex      bool
	groupDepth int
	inClass    bool
	classFirst bool
}

func (logic *Logic) payloadToRule(subPayload string, parseRule common.ParseRuleFunc) (C.Rule, error) {
	tp, payload, target, param := common.ParseRulePayload(subPayload, false)
	switch tp {
	case "MATCH", "SUB-RULE":
		return nil, fmt.Errorf("unsupported rule type [%s] on logic rule", tp)
	case "":
		return nil, fmt.Errorf("[%s] format is error", subPayload)
	}
	return parseRule(tp, payload, target, param, nil)
}

func (logic *Logic) format(payload string) ([]Range, error) {
	stack := make([]formatFrame, 0)
	subRanges := make([]Range, 0)
	for i := 0; i < len(payload); i++ {
		c := payload[i]
		if n := len(stack); n > 0 && stack[n-1].regex {
			top := &stack[n-1]
			if c == '\\' {
				i++ // skip the escaped byte
				if top.inClass {
					top.classFirst = false
				}
				continue
			}
			if top.inClass {
				switch {
				case c == ']' && !top.classFirst:
					top.inClass = false
				case c == '^' && top.classFirst:
					// leading '^' negates the class; a ']' right after it is literal
				default:
					top.classFirst = false
				}
				continue
			}
			switch c {
			case '[':
				top.inClass = true
				top.classFirst = true
				continue
			case '(':
				top.groupDepth++
				continue
			case ')':
				if top.groupDepth > 0 {
					top.groupDepth--
					continue
				}
				// groupDepth is 0: this ')' closes the subrule frame.
			default:
				continue
			}
		}
		if c == ')' {
			if len(stack) == 0 {
				return nil, fmt.Errorf("missing '('")
			}

			back := len(stack) - 1
			start := stack[back].start // back
			stack = stack[:back]       // pop
			subRanges = append(subRanges, Range{
				start: start,
				end:   i,
			})
			continue
		}
		if c == '(' {
			stack = append(stack, formatFrame{
				start: i,
				regex: startsRegexSubRule(payload, i),
			})
		}
	}

	if len(stack) != 0 {
		return nil, fmt.Errorf("format error is missing )")
	}

	sort.Slice(subRanges, func(i, j int) bool {
		return subRanges[i].start < subRanges[j].start
	})

	return subRanges, nil
}

func (logic *Logic) findSubRuleRange(payload string, ruleRanges []Range) []Range {
	payloadLen := len(payload)
	subRuleRange := make([]Range, 0)
	for _, rr := range ruleRanges {
		if rr.start == 0 && rr.end == payloadLen-1 {
			// 最大范围跳过
			continue
		}

		containInSub := false
		for _, r := range subRuleRange {
			if rr.containRange(r.start, r.end) {
				// The subRuleRange contains a range of rr, which is the next level node of the tree
				containInSub = true
				break
			}
		}

		if !containInSub {
			subRuleRange = append(subRuleRange, rr)
		}
	}

	return subRuleRange
}

func (logic *Logic) parsePayload(payload string, parseRule common.ParseRuleFunc) error {
	if !strings.HasPrefix(payload, "(") || !strings.HasSuffix(payload, ")") { // the payload must be "(xxx)" format
		return fmt.Errorf("payload format error")
	}

	subAllRanges, err := logic.format(payload)
	if err != nil {
		return err
	}

	rules := make([]C.Rule, 0, len(subAllRanges))

	subRanges := logic.findSubRuleRange(payload, subAllRanges)
	for _, subRange := range subRanges {
		subPayload := payload[subRange.start+1 : subRange.end]

		rule, err := logic.payloadToRule(subPayload, parseRule)
		if err != nil {
			return err
		}

		rules = append(rules, rule)
	}

	logic.rules = rules

	return nil
}

func (logic *Logic) RuleType() C.RuleType {
	return logic.ruleType
}

// KernelDirectMatchSafe permits destination-only boolean expressions in the
// kernel DIRECT classifier. Sub-rules and context-dependent expressions stay
// on the normal userspace path.
func (logic *Logic) KernelDirectMatchSafe() bool {
	if logic.ruleType == C.SubRules {
		return false
	}
	for _, rule := range logic.rules {
		if safeRule, ok := rule.(interface{ KernelDirectMatchSafe() bool }); ok {
			if !safeRule.KernelDirectMatchSafe() {
				return false
			}
			continue
		}
		switch rule.RuleType() {
		case C.Domain, C.DomainSuffix, C.DomainKeyword, C.DomainRegex, C.DomainWildcard,
			C.GEOSITE, C.GEOIP, C.IPASN, C.IPCIDR, C.IPSuffix:
		default:
			return false
		}
	}
	return true
}

func matchSubRules(metadata *C.Metadata, name string, subRules map[string][]C.Rule, helper C.RuleMatchHelper) (bool, string) {
	for _, rule := range subRules[name] {
		if m, a := rule.Match(metadata, helper); m {
			if rule.RuleType() == C.SubRules {
				m, a = matchSubRules(metadata, rule.Adapter(), subRules, helper)
			}
			if m && (a == "PASS-RULE" || (helper.CheckPassRule != nil && helper.CheckPassRule(a))) {
				continue
			}
			return m, a
		}
	}
	return false, ""
}

func (logic *Logic) Match(metadata *C.Metadata, helper C.RuleMatchHelper) (bool, string) {
	switch logic.ruleType {
	case C.SubRules:
		if m, _ := logic.rules[0].Match(metadata, helper); m {
			return matchSubRules(metadata, logic.adapter, logic.subRules, helper)
		}
		return false, ""
	case C.NOT:
		if m, _ := logic.rules[0].Match(metadata, helper); !m {
			return true, logic.adapter
		}
		return false, ""
	case C.OR:
		for _, rule := range logic.rules {
			if m, _ := rule.Match(metadata, helper); m {
				return true, logic.adapter
			}
		}
		return false, ""
	case C.AND:
		for _, rule := range logic.rules {
			if m, _ := rule.Match(metadata, helper); !m {
				return false, logic.adapter
			}
		}
		return true, logic.adapter
	default:
		return false, ""
	}
}

func (logic *Logic) Adapter() string {
	return logic.adapter
}

func (logic *Logic) Payload() string {
	logic.payloadOnce.Do(func() { // a little bit expensive, so only computed once
		switch logic.ruleType {
		case C.NOT:
			logic.payload = fmt.Sprintf("(!(%s,%s))", logic.rules[0].RuleType(), logic.rules[0].Payload())
		case C.OR:
			payloads := make([]string, 0, len(logic.rules))
			for _, rule := range logic.rules {
				payloads = append(payloads, fmt.Sprintf("(%s,%s)", rule.RuleType().String(), rule.Payload()))
			}
			logic.payload = fmt.Sprintf("(%s)", strings.Join(payloads, " || "))
		case C.AND:
			payloads := make([]string, 0, len(logic.rules))
			for _, rule := range logic.rules {
				payloads = append(payloads, fmt.Sprintf("(%s,%s)", rule.RuleType().String(), rule.Payload()))
			}
			logic.payload = fmt.Sprintf("(%s)", strings.Join(payloads, " && "))
		default:
		}
	})
	return logic.payload
}

func (logic *Logic) ProviderNames() (names []string) {
	for _, rule := range logic.rules {
		names = append(names, rule.ProviderNames()...)
	}
	return
}

var _ C.Rule = (*Logic)(nil)
