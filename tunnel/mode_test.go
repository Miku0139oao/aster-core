package tunnel

import (
	"maps"
	"slices"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestInvalidModeErrorListsValues(t *testing.T) {
	for _, tt := range []struct {
		input string
		want  string
	}{
		{"", `invalid mode "", expected rule, global, direct`},
		{"script", `invalid mode "script", expected rule, global, direct`},
		// The value is shown as written, not in the lower case used for lookup.
		{"Script", `invalid mode "Script", expected rule, global, direct`},
	} {
		// Direct is not the zero value, so a reset would be noticed too.
		target := Direct
		// Repeated because the order of a map would differ between calls.
		for range 20 {
			require.EqualError(t, target.UnmarshalText([]byte(tt.input)), tt.want)
			require.Equal(t, Direct, target, "a rejected value must not change the target")
		}
	}
}

func TestModeErrorNamesMatchAcceptedValues(t *testing.T) {
	require.ElementsMatch(t, slices.Collect(maps.Keys(ModeMapping)), tunnelModeNames)
}

func TestModeTextIgnoresCase(t *testing.T) {
	for _, tt := range []struct {
		input string
		want  TunnelMode
	}{
		{"rule", Rule},
		{"Rule", Rule},
		{"global", Global},
		{"GLOBAL", Global},
		{"direct", Direct},
		{"Direct", Direct},
	} {
		// Start from a value no input maps to, so every case has to assign.
		target := TunnelMode(-1)
		require.NoError(t, target.UnmarshalText([]byte(tt.input)), tt.input)
		require.Equal(t, tt.want, target, tt.input)
	}
}
