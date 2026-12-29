package outboundgroup

import (
	"fmt"
	"net/netip"
	"testing"

	C "github.com/Miku0139oao/aster-core/constant"
)

func TestStickySessionsRefreshesStaleBucketAfterShrink(t *testing.T) {
	strategy := strategyStickySessions("https://example.com")

	proxies := make([]C.Proxy, 0, 12)
	for i := 0; i < 12; i++ {
		proxies = append(proxies, newURLTestProxyStub(fmt.Sprintf("p%d", i), true, 10))
	}

	const flows = 200
	metadatas := make([]*C.Metadata, flows)
	for i := range metadatas {
		metadatas[i] = &C.Metadata{
			DstIP: netip.AddrFrom4([4]byte{10, 0, byte(i >> 8), byte(i)}),
		}
		strategy(proxies, metadatas[i], true)
	}

	// After the proxy list shrinks, entries whose cached bucket is now out of
	// range must be re-hashed once and written back instead of being
	// re-randomised on every request.
	shrunk := proxies[:4]
	for i, metadata := range metadatas {
		first := strategy(shrunk, metadata, true)
		second := strategy(shrunk, metadata, true)
		if first.Name() != second.Name() {
			t.Fatalf("flow %d changed proxy after refresh: first %q, second %q", i, first.Name(), second.Name())
		}
	}
}
