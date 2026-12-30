package adapter

import (
	"testing"

	"github.com/Miku0139oao/aster-core/adapter/outbound"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// closeCountingAdapter stands in for an outbound that holds process-wide state
// until it is closed.
type closeCountingAdapter struct {
	outbound.ProxyAdapter
	closed int
}

func (a *closeCountingAdapter) Close() error {
	a.closed++
	return nil
}

func TestParseProxyClosesOnMuxError(t *testing.T) {
	tests := []struct {
		name string
		smux map[string]any
	}{
		{
			name: "option cannot be decoded",
			smux: map[string]any{"enabled": true, "max-connections": "many"},
		},
		{
			name: "multiplexer cannot be created",
			smux: map[string]any{"enabled": true, "protocol": "unknown"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			proxy := &closeCountingAdapter{}
			wrapped, err := applySingMux(proxy, map[string]any{"smux": tt.smux}, nil)
			require.Error(t, err)
			assert.Nil(t, wrapped)
			assert.Equal(t, 1, proxy.closed, "the outbound must be closed exactly once")

			parsed, parseErr := ParseProxy(map[string]any{"name": "node", "type": "direct", "smux": tt.smux})
			require.Error(t, parseErr)
			assert.Nil(t, parsed)
			assert.Equal(t, err.Error(), parseErr.Error())
		})
	}
}

func TestApplySingMuxKeepsProxyOpen(t *testing.T) {
	unwrapped := map[string]map[string]any{
		"missing":   {},
		"not a map": {"smux": true},
		"disabled":  {"smux": map[string]any{"enabled": false, "protocol": "unknown"}},
	}
	for name, mapping := range unwrapped {
		t.Run(name, func(t *testing.T) {
			proxy := &closeCountingAdapter{}
			result, err := applySingMux(proxy, mapping, nil)
			require.NoError(t, err)
			assert.Same(t, proxy, result)
			assert.Zero(t, proxy.closed)
		})
	}

	t.Run("enabled", func(t *testing.T) {
		proxy := &closeCountingAdapter{}
		result, err := applySingMux(proxy, map[string]any{"smux": map[string]any{"enabled": true, "protocol": "smux"}}, nil)
		require.NoError(t, err)
		assert.IsType(t, &outbound.SingMux{}, result)
		assert.Zero(t, proxy.closed)

		require.NoError(t, result.Close())
		assert.Equal(t, 1, proxy.closed, "closing the multiplexer must close the outbound")
	})
}

func TestParseProxyReportsUnusedMuxKeys(t *testing.T) {
	type unusedKey struct{ path, key string }
	var reported []unusedKey
	proxy, err := ParseProxy(map[string]any{
		"name": "node",
		"type": "direct",
		"smux": map[string]any{
			"enabled":        true,
			"max-connection": 4,
			"brutal-opts":    map[string]any{"upload": "10 Mbps"},
		},
	}, WithUnusedKeyReporter(func(path, key string, known []string) {
		reported = append(reported, unusedKey{path: path, key: key})
		assert.NotEmpty(t, known)
	}))
	require.NoError(t, err)
	t.Cleanup(func() { _ = proxy.Close() })

	assert.ElementsMatch(t, []unusedKey{
		{path: "smux", key: "max-connection"},
		{path: "smux.brutal-opts", key: "upload"},
	}, reported)
}
