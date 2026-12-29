package provider

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestSubscriptionInfoParseValue(t *testing.T) {
	testCases := []struct {
		name     string
		value    string
		expected int64
		ok       bool
	}{
		{name: "integer", value: "123", expected: 123, ok: true},
		{name: "max int64", value: "9223372036854775807", expected: 9223372036854775807, ok: true},
		{name: "scientific notation", value: "1.5e3", expected: 1500, ok: true},
		{name: "out of range", value: "1e30"},
		{name: "int64 overflow", value: "9223372036854775808"},
		{name: "nan", value: "nan"},
		{name: "positive infinity", value: "inf"},
		{name: "negative infinity", value: "-inf"},
		{name: "fraction", value: "1.5"},
		{name: "not a number", value: "abc"},
	}

	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			actual, err := parseValue(testCase.value)
			if testCase.ok {
				require.NoError(t, err)
				require.Equal(t, testCase.expected, actual)
				return
			}
			require.Error(t, err)
		})
	}
}

func TestNewSubscriptionInfoSkipsInvalidValues(t *testing.T) {
	info := NewSubscriptionInfo("upload=1e30; download=100; total=nan; expire=inf")
	require.Zero(t, info.Upload)
	require.Equal(t, int64(100), info.Download)
	require.Zero(t, info.Total)
	require.Zero(t, info.Expire)
}
