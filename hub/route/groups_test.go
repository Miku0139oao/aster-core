package route

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Miku0139oao/aster-core/adapter"
	"github.com/Miku0139oao/aster-core/adapter/outboundgroup"
	"github.com/Miku0139oao/aster-core/common/utils"
	"github.com/Miku0139oao/aster-core/component/profile"
	"github.com/Miku0139oao/aster-core/component/profile/cachefile"
	C "github.com/Miku0139oao/aster-core/constant"

	"github.com/metacubex/bbolt"
	"github.com/metacubex/http"
	"github.com/metacubex/http/httptest"
	"github.com/stretchr/testify/require"
)

type stubSelectableGroup struct {
	outboundgroup.ProxyGroup
	name      string
	groupType C.AdapterType
	fixed     string
}

func (g *stubSelectableGroup) Name() string        { return g.name }
func (g *stubSelectableGroup) Type() C.AdapterType { return g.groupType }
func (g *stubSelectableGroup) Set(name string) error {
	g.fixed = name
	return nil
}

func (g *stubSelectableGroup) ForceSet(name string) {
	g.fixed = name
}

func (g *stubSelectableGroup) URLTest(ctx context.Context, url string, expectedStatus utils.IntRanges[uint16]) (map[string]uint16, error) {
	return map[string]uint16{"node-a": 25}, nil
}

// useTestCache replaces the database of the process-wide cache for one test, so
// that the cache of the user running the tests is neither read nor written.
func useTestCache(t *testing.T) *cachefile.CacheFile {
	t.Helper()
	dir := t.TempDir()

	// The first use opens a database below the home directory. It stays closed
	// when that directory does not exist.
	home := C.Path.HomeDir()
	C.SetHomeDir(filepath.Join(dir, "missing"))
	cache := cachefile.Cache()
	C.SetHomeDir(home)

	db, err := bbolt.Open(filepath.Join(dir, "cache.db"), 0o600, &bbolt.Options{Timeout: time.Second})
	require.NoError(t, err)
	previousDB, previousStore := cache.DB, profile.StoreSelected.Load()
	cache.DB = db
	profile.StoreSelected.Store(true)
	t.Cleanup(func() {
		cache.DB = previousDB
		profile.StoreSelected.Store(previousStore)
		require.NoError(t, db.Close())
	})
	return cache
}

func TestGroupDelayKeepFixed(t *testing.T) {
	cache := useTestCache(t)

	t.Run("keep-fixed=true preserves fixed selection", func(t *testing.T) {
		cache.SetSelected("auto", "node-a")
		g := &stubSelectableGroup{name: "auto", groupType: C.URLTest, fixed: "node-a"}
		req := httptest.NewRequest(http.MethodGet, "/group/auto/delay?url=https://example.com&timeout=5000&keep-fixed=true", nil)
		rec := serveProxy(getGroupDelay, adapter.NewProxy(g), req)

		if rec.Code != http.StatusOK {
			t.Fatalf("expected status 200, got %d (%s)", rec.Code, rec.Body.String())
		}
		if g.fixed != "node-a" {
			t.Fatalf("expected fixed selection to remain %q, got %q", "node-a", g.fixed)
		}
		if selected := cache.SelectedMap()["auto"]; selected != "node-a" {
			t.Fatalf("expected stored selection to remain %q, got %q", "node-a", selected)
		}
		var delays map[string]uint16
		if err := json.Unmarshal(rec.Body.Bytes(), &delays); err != nil {
			t.Fatalf("unmarshal response: %v", err)
		}
		if delays["node-a"] != 25 {
			t.Fatalf("expected delay 25, got %d", delays["node-a"])
		}
	})

	t.Run("default clears fixed selection on non-Selector group", func(t *testing.T) {
		cache.SetSelected("auto", "node-a")
		g := &stubSelectableGroup{name: "auto", groupType: C.URLTest, fixed: "node-a"}
		req := httptest.NewRequest(http.MethodGet, "/group/auto/delay?url=https://example.com&timeout=5000", nil)
		rec := serveProxy(getGroupDelay, adapter.NewProxy(g), req)

		if rec.Code != http.StatusOK {
			t.Fatalf("expected status 200, got %d (%s)", rec.Code, rec.Body.String())
		}
		if g.fixed != "" {
			t.Fatalf("expected fixed selection to be cleared, got %q", g.fixed)
		}
		if selected := cache.SelectedMap()["auto"]; selected != "" {
			t.Fatalf("expected stored selection to be cleared, got %q", selected)
		}
	})

	t.Run("default keeps the selection of a Selector", func(t *testing.T) {
		cache.SetSelected("manual", "node-a")
		g := &stubSelectableGroup{name: "manual", groupType: C.Selector, fixed: "node-a"}
		req := httptest.NewRequest(http.MethodGet, "/group/manual/delay?url=https://example.com&timeout=5000", nil)
		rec := serveProxy(getGroupDelay, adapter.NewProxy(g), req)

		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		require.Equal(t, "node-a", g.fixed)
		require.Equal(t, "node-a", cache.SelectedMap()["manual"])
	})
}

func TestGroupDelayKeepsFixedOnBadRequest(t *testing.T) {
	cache := useTestCache(t)
	cache.SetSelected("auto", "node-a")

	for _, query := range []string{
		"url=https://example.com",
		"url=https://example.com&timeout=bad",
		"url=https://example.com&timeout=0",
		"url=https://example.com&timeout=5000&expected=bad",
	} {
		g := &stubSelectableGroup{name: "auto", groupType: C.URLTest, fixed: "node-a"}
		req := httptest.NewRequest(http.MethodGet, "/group/auto/delay?"+query, nil)
		rec := serveProxy(getGroupDelay, adapter.NewProxy(g), req)

		require.Equal(t, http.StatusBadRequest, rec.Code, query)
		require.Equal(t, "node-a", g.fixed, query)
		require.Equal(t, "node-a", cache.SelectedMap()["auto"], query)
	}
}

func TestUnfixedProxy(t *testing.T) {
	cache := useTestCache(t)
	cache.SetSelected("auto", "node-a")
	cache.SetSelected("manual", "node-a")

	selector := &stubSelectableGroup{name: "manual", groupType: C.Selector, fixed: "node-a"}
	rec := serveProxy(unfixedProxy, adapter.NewProxy(selector), httptest.NewRequest(http.MethodDelete, "/proxies/manual", nil))
	require.Equal(t, http.StatusBadRequest, rec.Code)
	decoded := decodeHTTPError(t, rec)
	require.Equal(t, ErrBadRequest.Message, decoded.Message)
	require.Contains(t, decoded.Detail, "Selector")
	require.Equal(t, "node-a", selector.fixed)
	require.Equal(t, "node-a", cache.SelectedMap()["manual"])

	auto := &stubSelectableGroup{name: "auto", groupType: C.URLTest, fixed: "node-a"}
	rec = serveProxy(unfixedProxy, adapter.NewProxy(auto), httptest.NewRequest(http.MethodDelete, "/proxies/auto", nil))
	require.Equal(t, http.StatusNoContent, rec.Code)
	require.Empty(t, auto.fixed)
	require.Empty(t, cache.SelectedMap()["auto"])
}

func TestUpdateProxyBodyErrorDetail(t *testing.T) {
	selector := &stubSelectableGroup{name: "manual", groupType: C.Selector, fixed: "node-a"}
	req := httptest.NewRequest(http.MethodPut, "/proxies/manual", strings.NewReader(`{"name":12345678}`))
	rec := serveProxy(updateProxy, adapter.NewProxy(selector), req)

	require.Equal(t, http.StatusBadRequest, rec.Code)
	require.Equal(t, HTTPError{Message: ErrBadRequest.Message, Detail: `field "name" must be of type string`}, decodeHTTPError(t, rec))
	require.Equal(t, "node-a", selector.fixed)
}
