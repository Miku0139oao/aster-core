package inbound

import (
	"net"
	"net/netip"
	"slices"
	"sync/atomic"

	C "github.com/Miku0139oao/aster-core/constant"
)

// skipAuthPrefixes is read by listener accept loops while configuration
// reloads and PATCH requests update it, so it is published atomically as an
// immutable slice.
var skipAuthPrefixes atomic.Pointer[[]netip.Prefix]

func SetSkipAuthPrefixes(prefixes []netip.Prefix) {
	prefixes = slices.Clone(prefixes)
	skipAuthPrefixes.Store(&prefixes)
}

func SkipAuthPrefixes() []netip.Prefix {
	if prefixes := skipAuthPrefixes.Load(); prefixes != nil {
		return *prefixes
	}
	return nil
}

func SkipAuthRemoteAddr(addr net.Addr) bool {
	m := C.Metadata{}
	if err := m.SetRemoteAddr(addr); err != nil {
		return false
	}
	return skipAuth(m.AddrPort().Addr())
}

func SkipAuthRemoteAddress(addr string) bool {
	m := C.Metadata{}
	if err := m.SetRemoteAddress(addr); err != nil {
		return false
	}
	return skipAuth(m.AddrPort().Addr())
}

func skipAuth(addr netip.Addr) bool {
	prefixes := skipAuthPrefixes.Load()
	if prefixes == nil {
		return false
	}
	return prefixesContains(*prefixes, addr)
}
