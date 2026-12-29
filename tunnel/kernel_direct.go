package tunnel

import (
	"net/netip"

	C "github.com/Miku0139oao/aster-core/constant"
)

type kernelDirectSafeRule interface {
	KernelDirectMatchSafe() bool
}

// ClassifyKernelDirect evaluates only destination-only rules. Returning false
// is always safe: the flow simply follows the normal Aster userspace path.
func (t tunnel) ClassifyKernelDirect(baseMetadata C.Metadata, host string, addr netip.Addr) bool {
	state := routingState.Load()
	// Mirror resolveMetadata: a listener-configured SpecialProxy overrides the
	// tunnel mode as well as the rules.
	if baseMetadata.SpecialProxy != "" {
		return kernelDirectAdapterIsDirect(state, baseMetadata.SpecialProxy)
	}
	switch state.mode {
	case Direct:
		return true
	case Global:
		return false
	}

	metadata := &baseMetadata
	metadata.Host = host
	metadata.DstIP = addr.Unmap()
	metadata.NetWork = C.TCP
	metadata.Type = C.TUN
	unsafeProxyRuleBefore := false
	// This evaluation is not a connection, so it leaves the statistics alone.
	rules, _, index := getRules(metadata, state)
	for i := 0; i < len(rules); i++ {
		if len(index) != 0 && i == index[0].start {
			// The index only holds DOMAIN and DOMAIN-SUFFIX rules. They are safe, so
			// the ones skipped here could not have set unsafeProxyRuleBefore.
			i = index[0].next(metadata.RuleHost())
			index = index[1:]
			if i == len(rules) {
				break
			}
		}

		wrappedRule := rules[i]
		if wrapper, ok := wrappedRule.(C.RuleWrapper); ok && wrapper.IsDisabled() {
			continue
		}
		rule := unwrapKernelDirectRule(wrappedRule)
		if !kernelDirectRuleSafe(rule) {
			if !kernelDirectAdapterIsDirect(state, rule.Adapter()) {
				unsafeProxyRuleBefore = true
			}
			continue
		}

		matched, adapterName := rule.Match(metadata, C.RuleMatchHelper{})
		if !matched {
			continue
		}
		adapter, found := state.proxies[adapterName]
		if !found {
			continue
		}
		switch adapter.Type() {
		case C.Pass, C.PassRule:
			continue
		case C.Direct:
			return !unsafeProxyRuleBefore
		default:
			return false
		}
	}

	// The regular rule engine falls back to DIRECT when no rule matches.
	return !unsafeProxyRuleBefore
}

func unwrapKernelDirectRule(rule C.Rule) C.Rule {
	for {
		wrapper, ok := rule.(C.RuleWrapper)
		if !ok {
			return rule
		}
		rule = wrapper.Unwrap()
	}
}

func kernelDirectRuleSafe(rule C.Rule) bool {
	if safeRule, ok := rule.(kernelDirectSafeRule); ok {
		return safeRule.KernelDirectMatchSafe()
	}
	switch rule.RuleType() {
	case C.Domain, C.DomainSuffix, C.DomainKeyword, C.DomainRegex, C.DomainWildcard,
		C.GEOSITE, C.GEOIP, C.IPASN, C.IPCIDR, C.IPSuffix, C.InName, C.InType, C.MATCH:
		return true
	default:
		return false
	}
}

func kernelDirectAdapterIsDirect(state *routingSnapshot, name string) bool {
	adapter, found := state.proxies[name]
	return found && adapter.Type() == C.Direct
}
