package outbound

import (
	"context"
	"errors"
	"net/netip"
	"testing"

	"github.com/Miku0139oao/aster-core/component/resolver"
	C "github.com/Miku0139oao/aster-core/constant"
)

// TestDirectIPv6LiteralHonorsIPv6Disabled covers the pre-resolved DstIP fast
// path: dialer.DialContextTo skips parseAddr, so Direct must keep applying the
// ipv6-disabled guard to IPv6 literals itself.
func TestDirectIPv6LiteralHonorsIPv6Disabled(t *testing.T) {
	previous := resolver.DisableIPv6()
	resolver.SetDisableIPv6(true)
	defer resolver.SetDisableIPv6(previous)

	// A canceled context keeps the check offline: the buggy fast path fails
	// with context.Canceled instead of the IPv6 version error.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	d := NewDirect()
	_, err := d.DialContext(ctx, &C.Metadata{
		NetWork: C.TCP,
		DstIP:   netip.MustParseAddr("2001:db8::1"),
		DstPort: 443,
	})
	if err == nil {
		t.Fatal("IPv6 literal dial succeeded with IPv6 disabled")
	}
	if !errors.Is(err, resolver.ErrIPVersion) {
		t.Fatalf("error = %v, want resolver.ErrIPVersion", err)
	}
}
