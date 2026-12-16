package sing_tun

import (
	"net/netip"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Miku0139oao/aster-core/component/kerneldirect"

	"github.com/metacubex/sing-tun"
	"github.com/stretchr/testify/require"
	"go4.org/netipx"
)

type countingAutoRedirect struct {
	updates atomic.Int64
}

func (*countingAutoRedirect) Start() error { return nil }
func (*countingAutoRedirect) Close() error { return nil }
func (c *countingAutoRedirect) UpdateRouteAddressSet() {
	c.updates.Add(1)
}

func ipSetForTest(t *testing.T, addrs ...netip.Addr) *netipx.IPSet {
	t.Helper()
	var builder netipx.IPSetBuilder
	for _, addr := range addrs {
		builder.Add(addr)
	}
	set, err := builder.IPSet()
	require.NoError(t, err)
	return set
}

func ipPrefixSetForTest(t *testing.T, prefixes ...string) *netipx.IPSet {
	t.Helper()
	var builder netipx.IPSetBuilder
	for _, prefix := range prefixes {
		builder.AddPrefix(netip.MustParsePrefix(prefix))
	}
	set, err := builder.IPSet()
	require.NoError(t, err)
	return set
}

func TestUpdateKernelDirectSetSkipsProxyOnlyUpdates(t *testing.T) {
	originalDebounce := kernelDirectUpdateDebounce
	kernelDirectUpdateDebounce = time.Millisecond
	t.Cleanup(func() { kernelDirectUpdateDebounce = originalDebounce })

	redirect := &countingAutoRedirect{}
	listener := &Listener{
		autoRedirect:           redirect,
		routeExcludeAddressMap: map[string]*netipx.IPSet{kernelDirectRuleSetName: ipSetForTest(t)},
	}
	t.Cleanup(func() { _ = listener.Close() })
	listener.routeExcludeAddressSet = []*netipx.IPSet{listener.routeExcludeAddressMap[kernelDirectRuleSetName]}

	directAddr := netip.MustParseAddr("203.0.113.10")
	proxyAddr := netip.MustParseAddr("203.0.113.20")
	proxyOnly := kerneldirect.DecisionSets{
		Direct: ipSetForTest(t),
		Proxy:  ipSetForTest(t, proxyAddr),
	}
	// The initial route-exclude set is already empty; a PROXY-only answer
	// must not rebuild the nftables set.
	listener.updateKernelDirectSet(proxyOnly)
	require.Zero(t, redirect.updates.Load())

	withDirect := kerneldirect.DecisionSets{
		Direct: ipSetForTest(t, directAddr),
		Proxy:  ipSetForTest(t, proxyAddr),
	}
	listener.updateKernelDirectSet(withDirect)
	require.True(t, listener.routeExcludeAddressMap[kernelDirectRuleSetName].Contains(directAddr))
	require.Eventually(t, func() bool { return redirect.updates.Load() == 1 }, time.Second, time.Millisecond)

	// A new PROXY decision keeps the same DIRECT set and must not flush nftables.
	proxyOnly2 := kerneldirect.DecisionSets{
		Direct: ipSetForTest(t, directAddr),
		Proxy:  ipSetForTest(t, proxyAddr, netip.MustParseAddr("203.0.113.21")),
	}
	listener.updateKernelDirectSet(proxyOnly2)
	require.Equal(t, int64(1), redirect.updates.Load())

	// Multiple DIRECT additions are coalesced into one pending rewrite.
	directAddr2 := netip.MustParseAddr("203.0.113.11")
	listener.updateKernelDirectSet(kerneldirect.DecisionSets{
		Direct: ipSetForTest(t, directAddr, directAddr2),
		Proxy:  ipSetForTest(t, proxyAddr),
	})
	require.Eventually(t, func() bool { return redirect.updates.Load() == 2 }, time.Second, time.Millisecond)

	// A DIRECT flush clears the kernel set synchronously.
	flushed := kerneldirect.DecisionSets{
		Direct: ipSetForTest(t),
		Proxy:  ipSetForTest(t),
	}
	listener.updateKernelDirectSet(flushed)
	require.Equal(t, int64(3), redirect.updates.Load())
	require.False(t, listener.routeExcludeAddressMap[kernelDirectRuleSetName].Contains(directAddr))
}

func TestUpdateKernelDirectSetCoalescesBursts(t *testing.T) {
	originalDebounce := kernelDirectUpdateDebounce
	kernelDirectUpdateDebounce = 20 * time.Millisecond
	t.Cleanup(func() { kernelDirectUpdateDebounce = originalDebounce })

	redirect := &countingAutoRedirect{}
	listener := &Listener{
		autoRedirect:           redirect,
		routeExcludeAddressMap: map[string]*netipx.IPSet{kernelDirectRuleSetName: ipSetForTest(t)},
	}
	t.Cleanup(func() { _ = listener.Close() })
	listener.routeExcludeAddressSet = []*netipx.IPSet{listener.routeExcludeAddressMap[kernelDirectRuleSetName]}

	var addrs []netip.Addr
	for i := 0; i < 16; i++ {
		addrs = append(addrs, netip.AddrFrom4([4]byte{203, 0, 113, byte(100 + i)}))
		listener.updateKernelDirectSet(kerneldirect.DecisionSets{
			Direct: ipSetForTest(t, addrs...),
			Proxy:  ipSetForTest(t),
		})
	}
	require.Eventually(t, func() bool { return redirect.updates.Load() == 1 }, time.Second, time.Millisecond)
	time.Sleep(3 * kernelDirectUpdateDebounce)
	require.Equal(t, int64(1), redirect.updates.Load())
	require.True(t, listener.routeExcludeAddressMap[kernelDirectRuleSetName].Contains(addrs[len(addrs)-1]))
}

func TestUpdateKernelDirectSetAppliesRemovalsSynchronously(t *testing.T) {
	originalDebounce := kernelDirectUpdateDebounce
	kernelDirectUpdateDebounce = 20 * time.Millisecond
	t.Cleanup(func() { kernelDirectUpdateDebounce = originalDebounce })

	redirect := &countingAutoRedirect{}
	listener := &Listener{
		autoRedirect:           redirect,
		routeExcludeAddressMap: map[string]*netipx.IPSet{kernelDirectRuleSetName: ipSetForTest(t)},
	}
	t.Cleanup(func() { _ = listener.Close() })
	listener.routeExcludeAddressSet = []*netipx.IPSet{listener.routeExcludeAddressMap[kernelDirectRuleSetName]}

	addrA := netip.MustParseAddr("203.0.113.10")
	addrB := netip.MustParseAddr("203.0.113.11")
	addrC := netip.MustParseAddr("203.0.113.12")
	// Seed a published DIRECT set through the normal debounced addition path.
	listener.updateKernelDirectSet(kerneldirect.DecisionSets{
		Direct: ipSetForTest(t, addrA, addrB),
		Proxy:  ipSetForTest(t),
	})
	require.Eventually(t, func() bool { return redirect.updates.Load() == 1 }, time.Second, time.Millisecond)

	// From here on, any coalesced timer would outlive the test's assertions:
	// only synchronous removal paths may update the set.
	kernelDirectUpdateDebounce = time.Hour

	// Removing one address (proxy-wins revocation) must not wait for the
	// debounce window.
	listener.updateKernelDirectSet(kerneldirect.DecisionSets{
		Direct: ipSetForTest(t, addrA),
		Proxy:  ipSetForTest(t, addrB),
	})
	require.Equal(t, int64(2), redirect.updates.Load())
	require.False(t, listener.routeExcludeAddressMap[kernelDirectRuleSetName].Contains(addrB))
	require.True(t, listener.routeExcludeAddressMap[kernelDirectRuleSetName].Contains(addrA))

	// A mixed add+remove also applies synchronously.
	listener.updateKernelDirectSet(kerneldirect.DecisionSets{
		Direct: ipSetForTest(t, addrC),
		Proxy:  ipSetForTest(t),
	})
	require.Equal(t, int64(3), redirect.updates.Load())
	require.True(t, listener.routeExcludeAddressMap[kernelDirectRuleSetName].Contains(addrC))
	require.False(t, listener.routeExcludeAddressMap[kernelDirectRuleSetName].Contains(addrA))

	// Replacing addrC with its containing /29 prefix adds addresses only, so
	// it stays on the debounced path rather than forcing a synchronous write.
	kernelDirectUpdateDebounce = 20 * time.Millisecond
	listener.updateKernelDirectSet(kerneldirect.DecisionSets{
		Direct: ipPrefixSetForTest(t, "203.0.113.8/29"),
		Proxy:  ipSetForTest(t),
	})
	require.Eventually(t, func() bool { return redirect.updates.Load() == 4 }, time.Second, time.Millisecond)
	require.True(t, listener.routeExcludeAddressMap[kernelDirectRuleSetName].Contains(addrC))
}

func TestKernelDirectRemovesAddresses(t *testing.T) {
	removes := kernelDirectRemovesAddresses
	require.False(t, removes(ipSetForTest(t), ipSetForTest(t)))
	require.True(t, removes(ipSetForTest(t, netip.MustParseAddr("203.0.113.10")), ipSetForTest(t)))
	require.False(t, removes(ipSetForTest(t, netip.MustParseAddr("203.0.113.10")), ipSetForTest(t, netip.MustParseAddr("203.0.113.10"), netip.MustParseAddr("203.0.113.11"))))
	require.True(t, removes(ipSetForTest(t, netip.MustParseAddr("203.0.113.10")), ipSetForTest(t, netip.MustParseAddr("203.0.113.11"))))
	// A larger containing prefix still covers the previous address.
	require.False(t, removes(ipSetForTest(t, netip.MustParseAddr("203.0.113.10")), ipPrefixSetForTest(t, "203.0.113.8/29")))
	require.True(t, removes(ipPrefixSetForTest(t, "203.0.113.8/29"), ipSetForTest(t, netip.MustParseAddr("203.0.113.10"))))
}

func TestKernelDirectRemovesRangesHandlesGaps(t *testing.T) {
	previous := ipPrefixSetForTest(t, "203.0.113.8/29").Ranges()
	current := ipSetForTest(t, netip.MustParseAddr("203.0.113.8"), netip.MustParseAddr("203.0.113.10")).Ranges()
	require.True(t, kernelDirectRemovesRanges(previous, current),
		"a hole inside a previous range is a removal even when both endpoints remain")
	require.False(t, kernelDirectRemovesRanges(ipSetForTest(t).Ranges(), previous))
	require.True(t, kernelDirectRemovesRanges(previous, nil))
}

func TestUpdateKernelDirectSetCachesPreviousRanges(t *testing.T) {
	originalDebounce := kernelDirectUpdateDebounce
	kernelDirectUpdateDebounce = time.Hour
	t.Cleanup(func() { kernelDirectUpdateDebounce = originalDebounce })

	redirect := &countingAutoRedirect{}
	listener := &Listener{
		autoRedirect:           redirect,
		routeExcludeAddressMap: map[string]*netipx.IPSet{kernelDirectRuleSetName: ipSetForTest(t)},
	}
	t.Cleanup(func() { _ = listener.Close() })
	listener.routeExcludeAddressSet = []*netipx.IPSet{listener.routeExcludeAddressMap[kernelDirectRuleSetName]}

	addrA := netip.MustParseAddr("203.0.113.10")
	addrB := netip.MustParseAddr("203.0.113.11")
	first := kerneldirect.DecisionSets{
		Direct: ipSetForTest(t, addrA, addrB),
		Proxy:  ipSetForTest(t),
	}
	listener.updateKernelDirectSet(first)
	require.Equal(t, first.Direct.Ranges(), listener.kernelDirectDirectRanges)
	require.Zero(t, redirect.updates.Load(), "pure additions stay debounced")

	// Removing addrB must apply synchronously using the cached previous ranges.
	second := kerneldirect.DecisionSets{
		Direct: ipSetForTest(t, addrA),
		Proxy:  ipSetForTest(t),
	}
	listener.updateKernelDirectSet(second)
	require.Equal(t, second.Direct.Ranges(), listener.kernelDirectDirectRanges)
	require.Equal(t, int64(1), redirect.updates.Load())
}

var _ tun.AutoRedirect = (*countingAutoRedirect)(nil)
