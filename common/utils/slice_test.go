package utils

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestToStringSliceNil(t *testing.T) {
	var untypedNil any
	for _, value := range []any{untypedNil, (*string)(nil)} {
		got, err := ToStringSlice(value)
		require.Error(t, err)
		assert.Nil(t, got)
	}
}

func TestToStringSlice(t *testing.T) {
	got, err := ToStringSlice("example.com")
	require.NoError(t, err)
	assert.Equal(t, []string{"example.com"}, got)

	got, err = ToStringSlice([]any{"1.1.1.1", 2, true})
	require.NoError(t, err)
	assert.Equal(t, []string{"1.1.1.1", "2", "true"}, got)

	got, err = ToStringSlice([]string{"a", "b"})
	require.NoError(t, err)
	assert.Equal(t, []string{"a", "b"}, got)

	got, err = ToStringSlice(42)
	require.Error(t, err)
	assert.Nil(t, got)
}
