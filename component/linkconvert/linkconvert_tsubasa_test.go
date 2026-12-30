//go:build !no_tsubasa

package linkconvert_test

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestRunConvertsTsubasa(t *testing.T) {
	proxy := convertOne(t, "tsubasa://password@example.com:443#node")
	require.Equal(t, "tsubasa", proxy["type"])
	require.Equal(t, "node", proxy["name"])
	require.Equal(t, "example.com", proxy["server"])
	require.Equal(t, 443, proxy["port"])
	require.Equal(t, "password", proxy["password"])
	require.NotContains(t, proxy, "obfs-prefix")
}
