package constant

import (
	"encoding"
	"maps"
	"slices"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestInvalidEnumErrorListsValues(t *testing.T) {
	dnsMode, filterMode, tunStack := DNSFakeIP, FilterWhiteList, TunMixed
	for _, tt := range []struct {
		target encoding.TextUnmarshaler
		input  string
		want   string
	}{
		{&dnsMode, "fakeip", `invalid enhanced-mode "fakeip", expected normal, fake-ip, redir-host`},
		{&dnsMode, "", `invalid enhanced-mode "", expected normal, fake-ip, redir-host`},
		{&dnsMode, "hosts", `invalid enhanced-mode "hosts", expected normal, fake-ip, redir-host`},
		{&filterMode, "deny", `invalid fake-ip-filter-mode "deny", expected blacklist, whitelist, rule`},
		{&tunStack, "lwip", `invalid tun stack "lwip", expected gvisor, system, mixed, mips`},
	} {
		// Repeated because the order of a map would differ between calls.
		for range 20 {
			require.EqualError(t, tt.target.UnmarshalText([]byte(tt.input)), tt.want)
		}
	}

	require.Equal(t, DNSFakeIP, dnsMode, "a rejected value must not change the target")
	require.Equal(t, FilterWhiteList, filterMode, "a rejected value must not change the target")
	require.Equal(t, TunMixed, tunStack, "a rejected value must not change the target")
}

func TestEnumErrorNamesMatchAcceptedValues(t *testing.T) {
	require.ElementsMatch(t, slices.Collect(maps.Keys(DNSModeMapping)), dnsModeNames)
	require.ElementsMatch(t, slices.Collect(maps.Keys(FilterModeMapping)), filterModeNames)
	require.ElementsMatch(t, slices.Collect(maps.Keys(StackTypeMapping)), tunStackNames)
}

func TestEnumTextIgnoresCase(t *testing.T) {
	var dnsMode DNSMode
	require.NoError(t, dnsMode.UnmarshalText([]byte("Redir-Host")))
	require.Equal(t, DNSMapping, dnsMode)

	var filterMode FilterMode
	require.NoError(t, filterMode.UnmarshalText([]byte("WhiteList")))
	require.Equal(t, FilterWhiteList, filterMode)

	var tunStack TUNStack
	require.NoError(t, tunStack.UnmarshalText([]byte("gVisor")))
	require.Equal(t, TunGvisor, tunStack)
	require.NoError(t, tunStack.UnmarshalText([]byte("SYSTEM")))
	require.Equal(t, TunSystem, tunStack)
}

func TestDNSPreferFallsBackToDualStack(t *testing.T) {
	prefer := IPv6Only
	require.NoError(t, prefer.UnmarshalText([]byte("unknown")))
	require.Equal(t, DualStack, prefer)
}
