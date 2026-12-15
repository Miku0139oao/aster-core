package sing_tun

import (
	LC "github.com/Miku0139oao/aster-core/listener/config"

	E "github.com/metacubex/sing/common/exceptions"
)

// kernelDirectBackendError reports whether the backend required by kernel-direct
// is usable on goos.
//
// Without kernel-direct-ebpf, learned DIRECT addresses are published only through
// sing-tun's auto-redirect nftables route-exclude address set. sing-tun silently
// falls back to iptables when nftables initialization fails (and always uses
// iptables on Android), where UpdateRouteAddressSet is a no-op that discards
// every learned DIRECT address. Reject that configuration instead of accepting
// kernel-direct and silently doing nothing.
func kernelDirectBackendError(goos string, options LC.Tun, nftablesProbe func() bool) error {
	if !options.KernelDirect || options.KernelDirectEBPF {
		return nil
	}
	if goos == "android" {
		return E.New("kernel-direct requires nftables, which is unavailable on Android; enable kernel-direct-ebpf or disable kernel-direct")
	}
	if nftablesProbe == nil || !nftablesProbe() {
		return E.New("kernel-direct requires nftables, but nftables is unavailable")
	}
	return nil
}
