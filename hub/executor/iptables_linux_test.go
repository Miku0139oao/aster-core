package executor

import (
	"errors"
	"testing"

	"github.com/Miku0139oao/aster-core/component/dialer"
	"github.com/Miku0139oao/aster-core/config"
	C "github.com/Miku0139oao/aster-core/constant"
	"github.com/Miku0139oao/aster-core/tunnel"

	"github.com/stretchr/testify/require"
)

type iptablesCall struct {
	Name        string
	Interface   string
	Bypass      []string
	TProxyPort  uint16
	DNSRedirect bool
	DNSPort     uint16
	RoutingMark int32
}

// recordIPTablesCalls replaces the functions that change the firewall. Setting
// the rules returns setErr.
func recordIPTablesCalls(t *testing.T, setErr error) *[]iptablesCall {
	t.Helper()
	previousSet, previousCleanup := setTProxyIPTables, cleanupTProxyIPTables
	previousMark := dialer.DefaultRoutingMark.Load()
	t.Cleanup(func() {
		setTProxyIPTables, cleanupTProxyIPTables = previousSet, previousCleanup
		dialer.DefaultRoutingMark.Store(previousMark)
	})

	calls := &[]iptablesCall{}
	setTProxyIPTables = func(ifname string, bypass []string, tport uint16, dnsredir bool, dport uint16) error {
		*calls = append(*calls, iptablesCall{
			Name:        "set",
			Interface:   ifname,
			Bypass:      bypass,
			TProxyPort:  tport,
			DNSRedirect: dnsredir,
			DNSPort:     dport,
			RoutingMark: dialer.DefaultRoutingMark.Load(),
		})
		return setErr
	}
	cleanupTProxyIPTables = func() {
		*calls = append(*calls, iptablesCall{Name: "cleanup"})
	}
	return calls
}

func iptablesCallNames(calls []iptablesCall) []string {
	names := make([]string, 0, len(calls))
	for _, call := range calls {
		names = append(names, call.Name)
	}
	return names
}

func newIPTablesTestConfig() *config.Config {
	return &config.Config{
		General: &config.General{Inbound: config.Inbound{TProxyPort: 7893}},
		DNS:     &config.DNS{Enable: true, Listen: "0.0.0.0:1053"},
		IPTables: &config.IPTables{
			Enable:      true,
			Bypass:      []string{"192.0.2.0/24"},
			DnsRedirect: true,
		},
	}
}

func TestIPTablesFailureIsReturned(t *testing.T) {
	home := t.TempDir()
	originalHome := C.Path.HomeDir()
	C.SetHomeDir(home)
	t.Cleanup(func() { C.SetHomeDir(originalHome) })

	previousMode := tunnel.Mode()
	previousProxies := tunnel.Proxies()
	previousProviders := tunnel.Providers()
	previousRules := tunnel.Rules()
	previousRuleProviders := tunnel.RuleProviders()
	t.Cleanup(func() {
		tunnel.UpdateProxies(previousProxies, previousProviders)
		tunnel.UpdateRules(previousRules, nil, previousRuleProviders)
		tunnel.SetMode(previousMode)
	})

	failure := errors.New("simulated iptables failure")
	calls := recordIPTablesCalls(t, failure)

	cfg, err := ParseWithBytes([]byte(`mode: rule
log-level: warning
tproxy-port: 7893
profile:
  store-selected: false
dns:
  enable: false
iptables:
  enable: true
  dns-redirect: false
rules:
  - MATCH,DIRECT
`))
	require.NoError(t, err)

	// Without force the listeners are left alone, so no port is opened here.
	err = ApplyConfig(cfg, false)
	require.ErrorIs(t, err, failure)
	require.ErrorContains(t, err, "no iptables rules are active")

	require.Equal(t, []string{"cleanup", "set", "cleanup"}, iptablesCallNames(*calls), "a failure must remove the rules that were already installed")
	require.Equal(t, int32(iptablesRoutingMark), (*calls)[1].RoutingMark)
	require.Zero(t, dialer.DefaultRoutingMark.Load(), "the routing mark must be released after a failure")
	require.Equal(t, tunnel.Running, tunnel.Status(), "the core must keep running")
	require.Len(t, tunnel.Rules(), 1, "the rest of the configuration must still be applied")
}

func TestIPTablesFailureKeepsConfiguredRoutingMark(t *testing.T) {
	failure := errors.New("simulated iptables failure")
	calls := recordIPTablesCalls(t, failure)
	dialer.DefaultRoutingMark.Store(100)

	require.ErrorIs(t, updateIPTables(newIPTablesTestConfig()), failure)
	require.Equal(t, []string{"cleanup", "set", "cleanup"}, iptablesCallNames(*calls))
	require.Equal(t, int32(100), (*calls)[1].RoutingMark)
	require.Equal(t, int32(100), dialer.DefaultRoutingMark.Load())
}

func TestInvalidIPTablesSettingsAreNotApplied(t *testing.T) {
	calls := recordIPTablesCalls(t, nil)
	dialer.DefaultRoutingMark.Store(0)

	cfg := newIPTablesTestConfig()
	cfg.General.TProxyPort = 0
	require.ErrorContains(t, updateIPTables(cfg), "set tproxy-port")
	require.Equal(t, []string{"cleanup"}, iptablesCallNames(*calls))
	require.Zero(t, dialer.DefaultRoutingMark.Load())
}

func TestIPTablesSettingsArePassedOn(t *testing.T) {
	calls := recordIPTablesCalls(t, nil)
	dialer.DefaultRoutingMark.Store(0)

	require.NoError(t, updateIPTables(newIPTablesTestConfig()))
	require.Equal(t, []iptablesCall{
		{Name: "cleanup"},
		{
			Name:        "set",
			Interface:   "lo",
			Bypass:      []string{"192.0.2.0/24"},
			TProxyPort:  7893,
			DNSRedirect: true,
			DNSPort:     1053,
			RoutingMark: iptablesRoutingMark,
		},
	}, *calls)
	require.Equal(t, int32(iptablesRoutingMark), dialer.DefaultRoutingMark.Load(), "the mark stays in use while the rules are active")

	*calls = nil
	cfg := newIPTablesTestConfig()
	cfg.IPTables.Enable = false
	require.NoError(t, updateIPTables(cfg))
	require.Equal(t, []string{"cleanup"}, iptablesCallNames(*calls), "disabling the section only removes the old rules")
}
