package sing_tun

import (
	"net/netip"
	"sync"
	"testing"
	"time"

	"github.com/Miku0139oao/aster-core/component/kerneldirect"
	C "github.com/Miku0139oao/aster-core/constant"
	P "github.com/Miku0139oao/aster-core/constant/provider"
	LC "github.com/Miku0139oao/aster-core/listener/config"
	"github.com/Miku0139oao/aster-core/tunnel"

	"github.com/stretchr/testify/require"
)

type guardProviderRefRule struct {
	C.Rule
	names []string
}

func (r guardProviderRefRule) ProviderNames() []string { return r.names }

func TestRuleUpdateCallbackGatesKernelDirectFlush(t *testing.T) {
	// The production tunnel must satisfy the guard's method assertion;
	// otherwise unreferenced provider updates flush all learned state.
	_, ok := any(tunnel.Tunnel).(interface{ RuleProviderReferenced(string) bool })
	require.True(t, ok, "production tunnel must expose RuleProviderReferenced")

	oldRules := tunnel.Rules()
	oldProviders := tunnel.RuleProviders()
	t.Cleanup(func() {
		tunnel.UpdateRules(oldRules, nil, oldProviders)
	})

	active := &stubRuleProvider{name: "active-provider"}
	inactive := &stubRuleProvider{name: "inactive-provider"}
	tunnel.UpdateRules(
		[]C.Rule{guardProviderRefRule{names: []string{"active-provider"}}},
		nil,
		map[string]P.RuleProvider{
			"active-provider":   active,
			"inactive-provider": inactive,
		},
	)
	require.True(t, tunnel.Tunnel.RuleProviderReferenced("active-provider"))
	require.False(t, tunnel.Tunnel.RuleProviderReferenced("inactive-provider"))

	var mu sync.Mutex
	var current kerneldirect.DecisionSets
	updates := 0
	closer := kerneldirect.Register(func(string, netip.Addr) bool { return true }, func(sets kerneldirect.DecisionSets) {
		mu.Lock()
		updates++
		current = sets
		mu.Unlock()
	}, kerneldirect.ControllerOptions{MaxEntries: 8})
	t.Cleanup(func() { _ = closer.Close() })

	addr := netip.MustParseAddr("203.0.113.70")
	kerneldirect.ObserveDNS("guarded.example", []kerneldirect.DNSAnswer{{Addr: addr, TTL: time.Minute}})
	mu.Lock()
	require.Equal(t, 1, updates)
	require.True(t, current.Direct.Contains(addr))
	mu.Unlock()

	listener := &Listener{
		ruleProviderTunnel: tunnel.Tunnel,
		options:            LC.Tun{KernelDirect: true},
	}

	// An active but unreferenced provider update must not flush learned state.
	listener.ruleUpdateCallback(inactive)
	mu.Lock()
	require.Equal(t, 1, updates, "unreferenced provider update flushed kernel-direct state")
	require.True(t, current.Direct.Contains(addr))
	mu.Unlock()

	// A provider referenced by an active rule can change routing decisions and
	// must still flush learned state.
	listener.ruleUpdateCallback(active)
	mu.Lock()
	require.Equal(t, 2, updates, "referenced provider update did not flush kernel-direct state")
	require.False(t, current.Direct.Contains(addr))
	mu.Unlock()
}
