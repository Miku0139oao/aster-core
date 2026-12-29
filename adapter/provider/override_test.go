package provider

import (
	"testing"

	"github.com/Miku0139oao/aster-core/common/structure"

	"github.com/dlclark/regexp2"
	"github.com/stretchr/testify/require"
)

func TestOverrideSchemaApplyRejectsNilPattern(t *testing.T) {
	t.Run("missing pattern", func(t *testing.T) {
		override := overrideSchema{ProxyName: []overrideProxyNameSchema{{Target: "x"}}}
		err := override.Apply(map[string]any{"name": "node"})
		require.ErrorContains(t, err, "proxy-name[0] pattern is required")
	})

	t.Run("decoded null entry", func(t *testing.T) {
		decoder := structure.NewDecoder(structure.Option{TagName: "provider", WeaklyTypedInput: true})
		var override overrideSchema
		require.NoError(t, decoder.Decode(map[string]any{
			"proxy-name": []any{nil},
		}, &override))
		err := override.Apply(map[string]any{"name": "node"})
		require.ErrorContains(t, err, "proxy-name[0] pattern is required")
	})

	t.Run("decoded null pattern", func(t *testing.T) {
		decoder := structure.NewDecoder(structure.Option{TagName: "provider", WeaklyTypedInput: true})
		var override overrideSchema
		require.NoError(t, decoder.Decode(map[string]any{
			"proxy-name": []any{map[string]any{"pattern": nil, "target": "x"}},
		}, &override))
		err := override.Apply(map[string]any{"name": "node"})
		require.ErrorContains(t, err, "proxy-name[0] pattern is required")
	})

	t.Run("pattern still applied", func(t *testing.T) {
		override := overrideSchema{ProxyName: []overrideProxyNameSchema{{
			Pattern: regexp2.MustCompile("^HK-", regexp2.None),
			Target:  "Hong Kong-",
		}}}
		mapping := map[string]any{"name": "HK-01"}
		require.NoError(t, override.Apply(mapping))
		require.Equal(t, "Hong Kong-01", mapping["name"])
	})
}
