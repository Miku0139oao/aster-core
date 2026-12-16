package dns

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"net/url"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/metacubex/http"
	D "github.com/miekg/dns"
	"github.com/stretchr/testify/require"
)

type dohTestTransport struct {
	closeCalls atomic.Int32
	roundTrip  func(*http.Request) (*http.Response, error)
}

func (t *dohTestTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if t.roundTrip != nil {
		return t.roundTrip(req)
	}
	return nil, errors.New("roundTrip not configured")
}

func (t *dohTestTransport) CloseIdleConnections() {
	t.closeCalls.Add(1)
}

type dohTestTimeoutError struct{}

func (dohTestTimeoutError) Error() string   { return "i/o timeout" }
func (dohTestTimeoutError) Timeout() bool   { return true }
func (dohTestTimeoutError) Temporary() bool { return true }

func newResetTestDoH(t *testing.T) *dnsOverHTTPS {
	t.Helper()
	u, err := url.Parse("http://doh.example.invalid/dns-query")
	require.NoError(t, err)
	return &dnsOverHTTPS{
		url:          u,
		urlPrefix:    dohRequestURLPrefix(u),
		httpVersions: DefaultHTTPVersions,
	}
}

func TestDoHResetClientIgnoresNewerClient(t *testing.T) {
	doh := newResetTestDoH(t)

	oldTransport := &dohTestTransport{}
	oldClient := &http.Client{Transport: oldTransport}
	newTransport := &dohTestTransport{}
	newClient := &http.Client{Transport: newTransport}
	doh.client.Store(newClient)

	got, err := doh.resetClient(oldClient, errors.New("late failure"))
	require.NoError(t, err)
	require.Same(t, newClient, got, "a stale failure must reuse the current client")
	require.Same(t, newClient, doh.client.Load())
	require.Zero(t, oldTransport.closeCalls.Load(), "already-replaced client must not be closed")
	require.Zero(t, newTransport.closeCalls.Load(), "current client must not be closed")
}

func TestDoHResetClientCoalescesConcurrentReset(t *testing.T) {
	doh := newResetTestDoH(t)

	observedTransport := &dohTestTransport{}
	observed := &http.Client{Transport: observedTransport}
	doh.client.Store(observed)

	const workers = 8
	results := make([]*http.Client, workers)
	errs := make([]error, workers)
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			results[i], errs[i] = doh.resetClient(observed, errors.New("timeout"))
		}(i)
	}
	close(start)
	wg.Wait()

	newTransport := results[0].Transport.(*http.Transport)
	t.Cleanup(func() { newTransport.CloseIdleConnections() })

	for i := 0; i < workers; i++ {
		require.NoError(t, errs[i])
		require.Same(t, results[0], results[i], "concurrent resets must coalesce onto one client")
	}
	require.NotSame(t, observed, results[0])
	require.Same(t, results[0], doh.client.Load())
	require.Equal(t, int32(1), observedTransport.closeCalls.Load(),
		"the observed client should be closed exactly once")
}

func TestDoHExchangeReusesClientReplacedByConcurrentQuery(t *testing.T) {
	doh := newResetTestDoH(t)

	entered := make(chan struct{})
	release := make(chan struct{})
	observedTransport := &dohTestTransport{roundTrip: func(*http.Request) (*http.Response, error) {
		close(entered)
		<-release
		return nil, dohTestTimeoutError{}
	}}
	observed := &http.Client{Transport: observedTransport}
	doh.client.Store(observed)

	req := new(D.Msg)
	req.SetQuestion("example.com.", D.TypeA)
	req.Id = 1234

	respMsg := new(D.Msg)
	respMsg.SetReply(req)
	respMsg.Id = 0
	respMsg.Answer = []D.RR{&D.A{
		Hdr: D.RR_Header{Name: "example.com.", Rrtype: D.TypeA, Class: D.ClassINET, Ttl: 60},
		A:   net.IPv4(93, 184, 216, 34).To4(),
	}}
	packed, err := respMsg.Pack()
	require.NoError(t, err)

	newTransport := &dohTestTransport{roundTrip: func(*http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: 200,
			Header:     http.Header{},
			Body:       io.NopCloser(bytes.NewReader(packed)),
		}, nil
	}}
	newClient := &http.Client{Transport: newTransport}

	done := make(chan struct{})
	var gotMsg *D.Msg
	var gotErr error
	go func() {
		gotMsg, gotErr = doh.ExchangeContext(context.Background(), req)
		close(done)
	}()

	<-entered
	// Another query replaced the client while this query was failing.
	doh.client.Store(newClient)
	close(release)
	<-done

	require.NoError(t, gotErr)
	require.NotNil(t, gotMsg)
	require.Len(t, gotMsg.Answer, 1)
	require.Equal(t, uint16(1234), gotMsg.Id)
	require.Same(t, newClient, doh.client.Load(), "healthy replacement must remain active")
	require.Zero(t, newTransport.closeCalls.Load(), "replacement client must not be closed")
	require.Zero(t, observedTransport.closeCalls.Load(), "stale observed client was already replaced")
}
