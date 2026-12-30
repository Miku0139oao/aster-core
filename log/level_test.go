package log

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestWarnAlias(t *testing.T) {
	for _, text := range []string{"warn", "WARN", "warning", "Warning"} {
		level := DEBUG
		require.NoError(t, level.UnmarshalText([]byte(text)), text)
		require.Equal(t, WARNING, level, text)
		require.Equal(t, "warning", level.String())

		marshaled, err := level.MarshalText()
		require.NoError(t, err)
		require.Equal(t, "warning", string(marshaled))
		encoded, err := json.Marshal(level)
		require.NoError(t, err)
		require.Equal(t, `"warning"`, string(encoded))
	}

	// Callers that look the level up themselves accept the alias too.
	require.Equal(t, WARNING, LogLevelMapping["warn"])
}

func TestInvalidLogLevelListsValues(t *testing.T) {
	level := ERROR
	// Repeated because the order of a map would differ between calls.
	for range 20 {
		require.EqualError(t, level.UnmarshalText([]byte("verbose")),
			`invalid log-level "verbose", expected silent, error, warning, info, debug`)
	}
	require.Equal(t, ERROR, level, "a rejected value must not change the target")

	for _, name := range logLevelNames {
		require.Contains(t, LogLevelMapping, name)
	}
	for _, level := range LogLevelMapping {
		require.Contains(t, logLevelNames, level.String())
	}
}
