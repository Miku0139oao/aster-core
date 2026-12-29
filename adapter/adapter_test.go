package adapter

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"strings"
	"testing"

	N "github.com/Miku0139oao/aster-core/common/net"
	C "github.com/Miku0139oao/aster-core/constant"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// testConn gives a bare net.Conn the C.Connection bookkeeping methods needed to
// satisfy C.Conn.
type testConn struct {
	N.ExtendedConn
}

func (c *testConn) Chains() C.Chain                 { return nil }
func (c *testConn) ProviderChains() C.Chain         { return nil }
func (c *testConn) AppendToChains(_ C.ProxyAdapter) {}
func (c *testConn) RemoteDestination() string       { return "" }

// staticDialAdapter hands URLTest a pre-established connection instead of
// dialing, keeping the whole test round trip in memory.
type staticDialAdapter struct {
	C.ProxyAdapter
	conn net.Conn
}

func (a *staticDialAdapter) DialContext(_ context.Context, _ *C.Metadata) (C.Conn, error) {
	return &testConn{ExtendedConn: N.NewExtendedConn(a.conn)}, nil
}

// TestURLTestSubMillisecondDelayIsNotAFailure guards against reporting a
// successful sub-millisecond test as delay 0, which callers treat as a failure
// (maxDelay for groups, HTTP 503 for the API).
type jsonTestAdapter struct {
	C.ProxyAdapter
	name     string
	udp, uot bool
	info     C.ProxyInfo
}

func (a *jsonTestAdapter) MarshalJSON() ([]byte, error) {
	return []byte(`{"type":"Vless","id":"id-1","addr":"example.com"}`), nil
}

func (a *jsonTestAdapter) Name() string           { return a.name }
func (a *jsonTestAdapter) SupportUDP() bool       { return a.udp }
func (a *jsonTestAdapter) SupportUOT() bool       { return a.uot }
func (a *jsonTestAdapter) ProxyInfo() C.ProxyInfo { return a.info }

func TestProxyMarshalJSONPreservesShapeAndEmptyHistories(t *testing.T) {
	proxy := NewProxy(&jsonTestAdapter{
		name: "node-1", udp: true, uot: false,
		info: C.ProxyInfo{
			XUDP: true, TFO: true, MPTCP: true, SMUX: true,
			Interface: "eth0", RoutingMark: 7, ProviderName: "provider-a", DialerProxy: "dialer",
		},
	})
	data, err := proxy.MarshalJSON()
	require.NoError(t, err)

	var decoded map[string]any
	require.NoError(t, json.Unmarshal(data, &decoded))
	assert.Equal(t, "Vless", decoded["type"])
	assert.Equal(t, "id-1", decoded["id"])
	assert.Equal(t, "example.com", decoded["addr"])
	assert.Equal(t, "node-1", decoded["name"])
	assert.Equal(t, true, decoded["alive"])
	assert.Equal(t, true, decoded["udp"])
	assert.Equal(t, false, decoded["uot"])
	assert.Equal(t, true, decoded["xudp"])
	assert.Equal(t, true, decoded["tfo"])
	assert.Equal(t, true, decoded["mptcp"])
	assert.Equal(t, true, decoded["smux"])
	assert.Equal(t, "eth0", decoded["interface"])
	assert.EqualValues(t, 7, decoded["routing-mark"])
	assert.Equal(t, "provider-a", decoded["provider-name"])
	assert.Equal(t, "dialer", decoded["dialer-proxy"])
	assert.Equal(t, []any{}, decoded["history"], "empty history must still encode as []")
	assert.Equal(t, map[string]any{}, decoded["extra"], "empty extra must still encode as {}")

	// Empty accessors return non-nil empty values so JSON shape stays stable.
	assert.NotNil(t, proxy.DelayHistory())
	assert.NotNil(t, proxy.DelayHistoryForTestUrl("http://example.com"))
	assert.Empty(t, proxy.DelayHistory())
	assert.Empty(t, proxy.ExtraDelayHistories())
}

func TestProxyMarshalJSONIncludesDelayHistories(t *testing.T) {
	proxy := NewProxy(&jsonTestAdapter{name: "node-2", udp: true})
	proxy.history.Put(C.DelayHistory{Delay: 12})
	state := proxy.extra.loadOrStore("http://example.com")
	state.history.Put(C.DelayHistory{Delay: 34})

	data, err := proxy.MarshalJSON()
	require.NoError(t, err)
	var decoded struct {
		History []C.DelayHistory        `json:"history"`
		Extra   map[string]C.ProxyState `json:"extra"`
		Name    string                  `json:"name"`
	}
	require.NoError(t, json.Unmarshal(data, &decoded))
	require.Len(t, decoded.History, 1)
	assert.EqualValues(t, 12, decoded.History[0].Delay)
	require.Contains(t, decoded.Extra, "http://example.com")
	require.Len(t, decoded.Extra["http://example.com"].History, 1)
	assert.EqualValues(t, 34, decoded.Extra["http://example.com"].History[0].Delay)
	assert.Equal(t, "node-2", decoded.Name)
	assert.Equal(t, 1, len(decoded.History))
}

func TestURLTestSubMillisecondDelayIsNotAFailure(t *testing.T) {
	const iterations = 20
	for i := 0; i < iterations; i++ {
		clientConn, serverConn := net.Pipe()
		go func() {
			defer serverConn.Close()
			req, err := http.ReadRequest(bufio.NewReader(serverConn))
			if err != nil {
				return
			}
			_ = req.Body.Close()
			_, _ = serverConn.Write([]byte("HTTP/1.1 204 No Content\r\nContent-Length: 0\r\n\r\n"))
		}()

		proxy := NewProxy(&staticDialAdapter{conn: clientConn})
		delay, err := proxy.URLTest(context.Background(), "http://example.com", nil)
		if !assert.NoError(t, err, "iteration %d", i) {
			continue
		}
		assert.GreaterOrEqual(t, delay, uint16(1), "iteration %d: a successful test must not report a zero delay", i)
		assert.True(t, proxy.AliveForTestUrl("http://example.com"))
	}
}

func TestExtraDelayHistoriesRemainBounded(t *testing.T) {
	proxy := NewProxy(&staticDialAdapter{})
	for i := 0; i < 50; i++ {
		// Invalid URLs fail before dialing but still record per-URL state,
		// which is exactly the path a dashboard probing arbitrary URLs hits.
		_, _ = proxy.URLTest(context.Background(), fmt.Sprintf("://url-%d", i), nil)
	}
	histories := proxy.ExtraDelayHistories()
	assert.Len(t, histories, maxExtraHistories)
	_, newest := histories["://url-49"]
	assert.True(t, newest)
	_, oldest := histories["://url-0"]
	assert.False(t, oldest)

	// Touching an entry keeps it recent; the next distinct URL evicts a
	// different entry rather than the one just used by a group health check.
	assert.False(t, proxy.AliveForTestUrl("://url-49"))
	_, _ = proxy.URLTest(context.Background(), "://url-50", nil)
	histories = proxy.ExtraDelayHistories()
	assert.Len(t, histories, maxExtraHistories)
	_, kept := histories["://url-49"]
	assert.True(t, kept)
	_, evicted := histories["://url-42"]
	assert.False(t, evicted)
}

func TestPinnedTestUrlsSurviveLRUEviction(t *testing.T) {
	proxy := NewProxy(&jsonTestAdapter{name: "pinned"})

	pinnedURLs := make([]string, 0, maxExtraHistories+2)
	for i := 0; i < maxExtraHistories+2; i++ {
		u := fmt.Sprintf("://pinned-url-%d", i)
		RegisterTestURL(u)
		pinnedURLs = append(pinnedURLs, u)
		_, _ = proxy.URLTest(context.Background(), u, nil)
	}
	// Give the first pinned URL its own alive state while the base alive flag
	// is overwritten by every later failing probe.
	proxy.extra.loadOrStore(pinnedURLs[0]).alive.Store(true)

	for i := 0; i < maxExtraHistories*2; i++ {
		_, _ = proxy.URLTest(context.Background(), fmt.Sprintf("://adhoc-url-%d", i), nil)
	}

	histories := proxy.ExtraDelayHistories()
	for _, u := range pinnedURLs {
		assert.Contains(t, histories, u, "pinned test URL must not be evicted")
	}
	adhocCount := 0
	for u := range histories {
		if strings.HasPrefix(u, "://adhoc-url-") {
			adhocCount++
		}
	}
	assert.Equal(t, maxExtraHistories, adhocCount, "ad-hoc probes must stay bounded by the LRU")

	// A pinned URL must report its own state, not the unrelated base alive
	// flag left behind by the last ad-hoc probe.
	assert.False(t, proxy.alive.Load())
	assert.True(t, proxy.AliveForTestUrl(pinnedURLs[0]))
	assert.False(t, proxy.AliveForTestUrl(pinnedURLs[1]))
}
