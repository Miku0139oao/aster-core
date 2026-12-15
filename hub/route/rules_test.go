package route

import (
	"net/netip"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Miku0139oao/aster-core/component/kerneldirect"
	C "github.com/Miku0139oao/aster-core/constant"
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
