//go:build !no_tsubasa

package convert_test

import (
	"testing"

	"github.com/Miku0139oao/aster-core/common/convert"

	"github.com/stretchr/testify/require"
)

func TestSupportedSchemesTsubasa(t *testing.T) {
	proxy := convertOne(t, "tsubasa://password@example.com:443#node")
	require.Equal(t, "tsubasa", proxy["type"])
	require.Equal(t, "node", proxy["name"])
	requireOutbound(t, proxy)
}

func TestReportListsSkippedTsubasa(t *testing.T) {
	proxies, skipped, err := convert.ConvertsV2RayWithReport([]byte(
		"tsubasa://password@example.com:443?transport=tcp#node\ntsubasa://password@example.com:443#node"))
	require.NoError(t, err)
	require.Len(t, proxies, 1)
	require.Equal(t, "node", proxies[0]["name"])
	require.Equal(t, []convert.Skipped{
		{Line: 1, Scheme: "tsubasa", Reason: "invalid or unsupported link parameters"},
	}, skipped)
}
