package config

import (
	"errors"
	"fmt"
	"net/netip"
	"runtime"

	"github.com/Miku0139oao/aster-core/listener/tproxy"
)

func parseIPTables(cfg *RawConfig) (*IPTables, error) {
	return &IPTables{
		Enable:           cfg.IPTables.Enable,
		InboundInterface: cfg.IPTables.InboundInterface,
		Bypass:           cfg.IPTables.Bypass,
		DnsRedirect:      cfg.IPTables.DnsRedirect,
	}, nil
}

// ValidateIPTables rejects iptables settings that cannot be applied together
// with the rest of cfg, so that they fail while parsing instead of after the old
// rules were removed. General, DNS and IPTables must already be filled in. The
// section is ignored on systems other than Linux and while it is disabled.
func ValidateIPTables(cfg *Config) error {
	return validateIPTables(cfg, runtime.GOOS)
}

func validateIPTables(cfg *Config, goos string) error {
	iptables := cfg.IPTables
	if goos != "linux" || !iptables.Enable {
		return nil
	}

	if cfg.General.Tun.Enable {
		return errors.New("iptables and tun cannot be enabled together, set iptables.enable: false or tun.enable: false")
	}

	if cfg.General.TProxyPort == 0 {
		return errors.New("iptables redirects traffic to the tproxy port, set tproxy-port to a non-zero port or set iptables.enable: false")
	}

	if iptables.DnsRedirect {
		if !cfg.DNS.Enable {
			return errors.New("iptables.dns-redirect needs the DNS server, set dns.enable: true or set iptables.dns-redirect: false")
		}
		if _, err := netip.ParseAddrPort(cfg.DNS.Listen); err != nil {
			return fmt.Errorf("iptables.dns-redirect needs dns.listen as IP:port (%w), set dns.listen to an address such as 0.0.0.0:1053 or set iptables.dns-redirect: false", err)
		}
	}

	// An empty name selects lo.
	if iptables.InboundInterface != "" {
		if err := tproxy.ValidateInterfaceName(iptables.InboundInterface); err != nil {
			return fmt.Errorf("set iptables.inbound-interface to the name of a network interface such as lo or br-lan: %w", err)
		}
	}
	return nil
}
