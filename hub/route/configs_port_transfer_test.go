package route

import (
	"fmt"
	"testing"

	"github.com/Miku0139oao/aster-core/listener"
	"github.com/Miku0139oao/aster-core/tunnel"

	"github.com/metacubex/http"
	"github.com/stretchr/testify/require"
)

func TestPatchMovesPortToAnotherSetting(t *testing.T) {
	useConfigFile(t, plainTestConfig)
	t.Cleanup(func() { _ = listener.ReCreateMixed(0, tunnel.Tunnel) })
	port := reserveLoopbackPort(t)

	response := patchConfigsWith("?strict=true", fmt.Sprintf(`{"mixed-port":%d}`, port))
	require.Equal(t, http.StatusNoContent, response.Code, response.Body.String())
	require.Equal(t, port, listener.GetPorts().MixedPort)

	response = patchConfigsWith("?strict=true", fmt.Sprintf(`{"mixed-port":0,"port":%d}`, port))
	require.Equal(t, http.StatusNoContent, response.Code, response.Body.String())
	require.Empty(t, response.Header().Values(headerWarning))
	require.Equal(t, port, listener.GetPorts().Port)
	require.Zero(t, listener.GetPorts().MixedPort)
	requireLoopbackPortOpen(t, port)
}
