package tproxy

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestValidateInterfaceName(t *testing.T) {
	for _, name := range []string{
		"lo",
		"eth0",
		"eth0.2",
		"br-lan",
		"pppoe-wan",
		"wg_0",
		"網路0",
		strings.Repeat("a", 15),
	} {
		t.Run("valid "+name, func(t *testing.T) {
			require.NoError(t, ValidateInterfaceName(name))
		})
	}

	for _, test := range []struct {
		title string
		name  string
	}{
		{title: "empty", name: ""},
		{title: "16 characters", name: strings.Repeat("a", 16)},
		{title: "extra arguments", name: "eth0 -j DROP"},
		{title: "trailing space", name: "eth0 "},
		{title: "tab", name: "eth0\t"},
		{title: "newline", name: "eth0\n"},
		{title: "no-break space", name: "eth\u00a00"},
		{title: "control character", name: "eth\x000"},
		{title: "delete character", name: "eth0\x7f"},
		{title: "slash", name: "eth0/1"},
		{title: "option", name: "-i"},
		{title: "current directory", name: "."},
		{title: "parent directory", name: ".."},
	} {
		t.Run("invalid "+test.title, func(t *testing.T) {
			require.Error(t, ValidateInterfaceName(test.name))
		})
	}
}

func TestSetTProxyIPTablesChecksInterfaceNameFirst(t *testing.T) {
	// Without any command in PATH, running one before the check would report
	// that iptables is missing instead of the invalid name.
	t.Setenv("PATH", t.TempDir())
	previousName, previousPort := interfaceName, tProxyPort
	t.Cleanup(func() { interfaceName, tProxyPort = previousName, previousPort })
	interfaceName, tProxyPort = "", 0

	for _, name := range []string{"", "eth0 -j DROP", "-i"} {
		err := SetTProxyIPTables(name, nil, 7893, false, 0)
		require.ErrorContains(t, err, "interface name")
		require.Empty(t, interfaceName, "a rejected name must not be remembered for the cleanup")
		require.Zero(t, tProxyPort)
	}

	require.ErrorContains(t, SetTProxyIPTables("lo", nil, 7893, false, 0), "iptables")
	require.Empty(t, interfaceName)
}
