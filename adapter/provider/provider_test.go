package provider

import (
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/Miku0139oao/aster-core/component/resource"

	"github.com/dlclark/regexp2"
	"github.com/stretchr/testify/require"
)

func TestNewProxiesParserMultiFilterAppliesOverrideOnce(t *testing.T) {
	prefix := "US-"
	parser, err := NewProxiesParser("provider", nil, "HK`US", "", "", "", overrideSchema{AdditionalPrefix: &prefix}, "")
	require.NoError(t, err)

	proxies, err := parser([]byte(`
proxies:
  - {name: HK-01, type: direct}
  - {name: JP-01, type: direct}
`))
	require.NoError(t, err)
	require.Len(t, proxies, 1)
	require.Equal(t, "US-HK-01", proxies[0].Name())
}

func TestNewProxiesParserDeduplicatesRenamedProxies(t *testing.T) {
	parser, err := NewProxiesParser("provider", nil, "", "", "", "", overrideSchema{
		ProxyName: []overrideProxyNameSchema{{
			Pattern: regexp2.MustCompile("HK|JP", regexp2.None),
			Target:  "node",
		}},
	}, "")
	require.NoError(t, err)

	proxies, err := parser([]byte(`
proxies:
  - {name: HK-01, type: direct}
  - {name: JP-01, type: direct}
`))
	require.NoError(t, err)
	require.Len(t, proxies, 1)
	require.Equal(t, "node-01", proxies[0].Name())
}

func TestNewProxiesParserMultiFilterOrder(t *testing.T) {
	parser, err := NewProxiesParser("provider", nil, "US`HK", "", "", "", overrideSchema{}, "")
	require.NoError(t, err)

	proxies, err := parser([]byte(`
proxies:
  - {name: JP-01, type: direct}
  - {name: HK-01, type: direct}
  - {name: US-01, type: direct}
`))
	require.NoError(t, err)
	names := make([]string, 0, len(proxies))
	for _, proxy := range proxies {
		names = append(names, proxy.Name())
	}
	require.Equal(t, []string{"US-01", "HK-01"}, names)
}

func TestInlineProviderMarshalJSONConcurrentUpdate(t *testing.T) {
	parser, err := NewProxiesParser("inline", nil, "", "", "", "", overrideSchema{}, "")
	require.NoError(t, err)
	hc := NewHealthCheck(nil, "", 0, 0, true, nil)
	inlineProvider, err := NewInlineProvider("inline", []map[string]any{{"name": "node", "type": "direct"}}, parser, hc)
	require.NoError(t, err)
	defer inlineProvider.Close()

	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		for i := 0; i < 100; i++ {
			if err := inlineProvider.Update(); err != nil {
				t.Errorf("update: %v", err)
				return
			}
		}
	}()
	go func() {
		defer wg.Done()
		for i := 0; i < 100; i++ {
			if _, err := inlineProvider.MarshalJSON(); err != nil {
				t.Errorf("marshal: %v", err)
				return
			}
		}
	}()
	wg.Wait()
}

func TestProxySetProviderMarshalJSONConcurrentSubscriptionInfo(t *testing.T) {
	parser, err := NewProxiesParser("subscription", nil, "", "", "", "", overrideSchema{}, "")
	require.NoError(t, err)
	path := filepath.Join(t.TempDir(), "proxies.yaml")
	require.NoError(t, os.WriteFile(path, []byte("proxies:\n  - {name: node, type: direct}\n"), 0o600))
	hc := NewHealthCheck(nil, "", 0, 0, true, nil)
	proxySetProvider, err := NewProxySetProvider("subscription", time.Hour, nil, parser, resource.NewFileVehicle(path), hc)
	require.NoError(t, err)
	defer proxySetProvider.Close()

	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		for i := 0; i < 100; i++ {
			proxySetProvider.setSubscriptionInfo(NewSubscriptionInfo("upload=1; total=2"))
		}
	}()
	go func() {
		defer wg.Done()
		for i := 0; i < 100; i++ {
			if _, err := proxySetProvider.MarshalJSON(); err != nil {
				t.Errorf("marshal: %v", err)
				return
			}
		}
	}()
	wg.Wait()
}
