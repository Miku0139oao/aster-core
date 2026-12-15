package adapter

import (
	"bufio"
	"context"
	"fmt"
	"net"
	"net/http"
	"testing"

	N "github.com/Miku0139oao/aster-core/common/net"
	C "github.com/Miku0139oao/aster-core/constant"

	"github.com/stretchr/testify/assert"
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
