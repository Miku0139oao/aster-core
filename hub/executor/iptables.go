package executor

import (
	"fmt"
	"net/netip"
	"runtime"

	"github.com/Miku0139oao/aster-core/component/dialer"
	"github.com/Miku0139oao/aster-core/config"
	"github.com/Miku0139oao/aster-core/listener/tproxy"
	"github.com/Miku0139oao/aster-core/log"
)

// iptablesRoutingMark marks the traffic of the core itself, so the rules let it
// pass, when no routing-mark is configured. tproxy.CleanupTProxyIPTables removes
// the same value again.
const iptablesRoutingMark = 2158

// setTProxyIPTables and cleanupTProxyIPTables are test seams, so a failure can be
// simulated without touching the firewall of the machine running the tests.
var (
	setTProxyIPTables     = tproxy.SetTProxyIPTables
	cleanupTProxyIPTables = tproxy.CleanupTProxyIPTables
)

// updateIPTables removes the rules of the previous configuration and installs
// those of cfg. After an error the core keeps running without iptables rules.
func updateIPTables(cfg *config.Config) error {
	cleanupTProxyIPTables()

	if runtime.GOOS != "linux" || !cfg.IPTables.Enable {
		return nil
	}

	if err := applyIPTables(cfg); err != nil {
		return fmt.Errorf("set iptables, no iptables rules are active now: %w", err)
	}
	log.Infoln("[IPTABLES] Setting iptables completed")
	return nil
}

func applyIPTables(cfg *config.Config) error {
	if err := config.ValidateIPTables(cfg); err != nil {
		return err
	}

	iptables := cfg.IPTables
	var dnsPort uint16
	if iptables.DnsRedirect {
		listen, err := netip.ParseAddrPort(cfg.DNS.Listen)
		if err != nil {
			return fmt.Errorf("parse dns.listen: %w", err)
		}
		dnsPort = listen.Port()
	}

	inboundInterface := "lo"
	if iptables.InboundInterface != "" {
		inboundInterface = iptables.InboundInterface
	}

	claimedMark := dialer.DefaultRoutingMark.CompareAndSwap(0, iptablesRoutingMark)
	if err := setTProxyIPTables(inboundInterface, iptables.Bypass, uint16(cfg.General.TProxyPort), iptables.DnsRedirect, dnsPort); err != nil {
		cleanupTProxyIPTables()
		// The cleanup skips the mark when no rule was installed.
		if claimedMark {
			dialer.DefaultRoutingMark.CompareAndSwap(iptablesRoutingMark, 0)
		}
		return err
	}
	return nil
}
