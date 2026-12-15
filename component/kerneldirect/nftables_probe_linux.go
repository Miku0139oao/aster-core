//go:build linux

package kerneldirect

import "github.com/metacubex/nftables"

// NFTablesAvailable mirrors sing-tun's initializeNFTables probe: create a
// netlink connection and list the IPv4 tables. It returns false when
// sing-tun's auto-redirect would fall back to iptables (or cannot initialize
// nftables at all). Non-eBPF kernel-direct relies on the nftables backend to
// publish learned DIRECT addresses.
func NFTablesAvailable() bool {
	nft, err := nftables.New()
	if err != nil {
		return false
	}
	defer nft.CloseLasting()
	if _, err := nft.ListTablesOfFamily(nftables.TableFamilyIPv4); err != nil {
		return false
	}
	return true
}
