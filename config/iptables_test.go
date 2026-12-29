package config

import (
	"runtime"
	"testing"

	"github.com/stretchr/testify/require"
)

func newIPTablesTestConfig() *Config {
	return &Config{
		General: &General{Inbound: Inbound{TProxyPort: 7893}},
		DNS:     &DNS{Enable: true, Listen: "0.0.0.0:1053"},
		IPTables: &IPTables{
			Enable:           true,
			InboundInterface: "lo",
			DnsRedirect:      true,
		},
	}
}

func TestValidateIPTables(t *testing.T) {
	for _, test := range []struct {
		name   string
		change func(cfg *Config)
		// hints are the settings the message has to mention; none means valid.
		hints []string
	}{
		{name: "valid", change: func(*Config) {}},
		{name: "IPv6 listen address", change: func(cfg *Config) { cfg.DNS.Listen = "[::]:1053" }},
		{name: "empty interface", change: func(cfg *Config) { cfg.IPTables.InboundInterface = "" }},
		{
			name: "DNS server is not needed without dns-redirect",
			change: func(cfg *Config) {
				cfg.DNS = &DNS{}
				cfg.IPTables.DnsRedirect = false
			},
		},
		{
			name:   "tun enabled",
			change: func(cfg *Config) { cfg.General.Tun.Enable = true },
			hints:  []string{"tun.enable: false", "iptables.enable: false"},
		},
		{
			name:   "no tproxy port",
			change: func(cfg *Config) { cfg.General.TProxyPort = 0 },
			hints:  []string{"set tproxy-port"},
		},
		{
			name:   "DNS server disabled",
			change: func(cfg *Config) { cfg.DNS.Enable = false },
			hints:  []string{"set dns.enable: true", "set iptables.dns-redirect: false"},
		},
		{
			name:   "no DNS listen address",
			change: func(cfg *Config) { cfg.DNS.Listen = "" },
			hints:  []string{"set dns.listen", "set iptables.dns-redirect: false"},
		},
		{
			name:   "DNS listen address without IP",
			change: func(cfg *Config) { cfg.DNS.Listen = ":1053" },
			hints:  []string{"set dns.listen", "set iptables.dns-redirect: false"},
		},
		{
			name:   "DNS listen address with host name",
			change: func(cfg *Config) { cfg.DNS.Listen = "localhost:1053" },
			hints:  []string{"set dns.listen", "set iptables.dns-redirect: false"},
		},
		{
			name:   "DNS listen address without port",
			change: func(cfg *Config) { cfg.DNS.Listen = "127.0.0.1" },
			hints:  []string{"set dns.listen", "set iptables.dns-redirect: false"},
		},
		{
			name:   "invalid interface",
			change: func(cfg *Config) { cfg.IPTables.InboundInterface = "eth0 -j DROP" },
			hints:  []string{"set iptables.inbound-interface"},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			cfg := newIPTablesTestConfig()
			test.change(cfg)

			err := validateIPTables(cfg, "linux")
			if len(test.hints) == 0 {
				require.NoError(t, err)
			} else {
				require.Error(t, err)
				for _, hint := range test.hints {
					require.ErrorContains(t, err, hint)
				}
			}

			for _, goos := range []string{"windows", "darwin", "android", "freebsd"} {
				require.NoError(t, validateIPTables(cfg, goos), "the section is ignored on %s", goos)
			}

			cfg.IPTables.Enable = false
			require.NoError(t, validateIPTables(cfg, "linux"), "a disabled section is not checked")
		})
	}
}

func TestValidateIPTablesUsesCurrentSystem(t *testing.T) {
	cfg := newIPTablesTestConfig()
	cfg.General.TProxyPort = 0
	if runtime.GOOS == "linux" {
		require.ErrorContains(t, ValidateIPTables(cfg), "set tproxy-port")
	} else {
		require.NoError(t, ValidateIPTables(cfg))
	}
}

func TestIPTablesInterfaceName(t *testing.T) {
	validate := func(t *testing.T, name string) error {
		rawCfg := DefaultRawConfig()
		rawCfg.IPTables.Enable = true
		rawCfg.IPTables.InboundInterface = name
		iptables, err := parseIPTables(rawCfg)
		require.NoError(t, err)
		require.Equal(t, name, iptables.InboundInterface)

		cfg := newIPTablesTestConfig()
		cfg.IPTables = iptables
		return validateIPTables(cfg, "linux")
	}

	for _, name := range []string{"", "lo", "eth0.2", "br-lan", "pppoe-wan", "abcdefghijklmno"} {
		t.Run("valid "+name, func(t *testing.T) {
			require.NoError(t, validate(t, name))
		})
	}
	for _, name := range []string{"eth0 -j DROP", " ", "-i", "abcdefghijklmnop", "eth0/1", ".."} {
		t.Run("invalid "+name, func(t *testing.T) {
			require.ErrorContains(t, validate(t, name), "iptables.inbound-interface")
		})
	}
}
