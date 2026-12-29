package sing_tun

import (
	"testing"

	LC "github.com/Miku0139oao/aster-core/listener/config"

	"github.com/metacubex/sing/common/ranges"
	"github.com/stretchr/testify/require"
)

func TestParseRangeBounds(t *testing.T) {
	t.Run("valid port range", func(t *testing.T) {
		got, err := parseRange([]ranges.Range[uint16]{}, []string{"1024:65535"}, 16)
		require.NoError(t, err)
		require.Equal(t, []ranges.Range[uint16]{ranges.New(uint16(1024), uint16(65535))}, got)
	})

	t.Run("valid uid range", func(t *testing.T) {
		got, err := parseRange([]ranges.Range[uint32]{}, []string{"70000:70010"}, 32)
		require.NoError(t, err)
		require.Equal(t, []ranges.Range[uint32]{ranges.New(uint32(70000), uint32(70010))}, got)
	})

	uint16Cases := []struct {
		name  string
		input string
	}{
		{"start exceeds uint16", "70000:70010"},
		{"end exceeds uint16", "1024:65536"},
		{"start in range end exceeds uint16", "65535:65536"},
		{"start greater than end", "2000:1000"},
	}
	for _, tc := range uint16Cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := parseRange([]ranges.Range[uint16]{}, []string{tc.input}, 16)
			require.Error(t, err)
			require.Nil(t, got)
		})
	}

	uint32Cases := []struct {
		name  string
		input string
	}{
		{"start greater than end", "70010:70000"},
		{"end exceeds uint32", "1:4294967296"},
	}
	for _, tc := range uint32Cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := parseRange([]ranges.Range[uint32]{}, []string{tc.input}, 32)
			require.Error(t, err)
			require.Nil(t, got)
		})
	}
}

func TestValidateGSOMaxSize(t *testing.T) {
	require.NoError(t, validateGSOMaxSize(0))
	require.NoError(t, validateGSOMaxSize(65536))
	require.Error(t, validateGSOMaxSize(32768))
	require.Error(t, validateGSOMaxSize(65535))
	require.Error(t, validateGSOMaxSize(131072))
}

func TestNewRejectsUnsupportedGSOMaxSize(t *testing.T) {
	// A nil tunnel would panic at the type assertion if validation ran after
	// listener initialization. sing-tun fixes its GSO size at 65536, so any
	// other configured value must be rejected rather than silently ignored.
	listener, err := New(LC.Tun{GSOMaxSize: 32768}, nil)
	require.Nil(t, listener)
	require.ErrorContains(t, err, "gso-max-size")
}
