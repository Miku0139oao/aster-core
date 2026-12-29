package inbound

import (
	"net"
	"net/netip"
	"slices"
	"sync/atomic"

	C "github.com/Miku0139oao/aster-core/constant"
)

// lanAllowedIPs and lanDisAllowedIPs are read by listener accept loops while
// configuration reloads and PATCH requests update them, so they are published
// atomically as immutable slices.
var (
	lanAllowedIPs    atomic.Pointer[[]netip.Prefix]
	lanDisAllowedIPs atomic.Pointer[[]netip.Prefix]
)

func SetAllowedIPs(prefixes []netip.Prefix) {
	prefixes = slices.Clone(prefixes)
	lanAllowedIPs.Store(&prefixes)
}

func SetDisAllowedIPs(prefixes []netip.Prefix) {
	prefixes = slices.Clone(prefixes)
	lanDisAllowedIPs.Store(&prefixes)
}

func AllowedIPs() []netip.Prefix {
	if prefixes := lanAllowedIPs.Load(); prefixes != nil {
		return *prefixes
	}
	return nil
}

func DisAllowedIPs() []netip.Prefix {
	if prefixes := lanDisAllowedIPs.Load(); prefixes != nil {
		return *prefixes
	}
	return nil
}

func IsRemoteAddrDisAllowed(addr net.Addr) bool {
	m := C.Metadata{}
	if err := m.SetRemoteAddr(addr); err != nil {
		return false
	}
	ipAddr := m.AddrPort().Addr()
	if ipAddr.IsValid() {
		return isAllowed(ipAddr) && !isDisAllowed(ipAddr)
	}
	return false
}

func isAllowed(addr netip.Addr) bool {
	prefixes := lanAllowedIPs.Load()
	if prefixes == nil {
		return false
	}
	return prefixesContains(*prefixes, addr)
}

func isDisAllowed(addr netip.Addr) bool {
	prefixes := lanDisAllowedIPs.Load()
	if prefixes == nil {
		return false
	}
	return prefixesContains(*prefixes, addr)
}
