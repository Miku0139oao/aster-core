package dns

import (
	"context"
	"encoding/base64"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	D "github.com/miekg/dns"
	"github.com/stretchr/testify/require"
)

// TestDoHResetClosesConnections checks that a reset also closes a connection
// that is still waiting for an answer, instead of only the idle ones.
func TestDoHResetClosesConnections(t *testing.T) {
	t.Run("http1", func(t *testing.T) { testDoHResetClosesConnections(t, 1) })
	t.Run("http2", func(t *testing.T) { testDoHResetClosesConnections(t, 2) })
}

func testDoHResetClosesConnections(t *testing.T, protoMajor int) {
	const (
		answeredName = "answered.example."
		blockedName  = "blocked.example."
	)

	blocked := make(chan int, 8)           // protocol version of requests left waiting
	disconnected := make(chan struct{}, 8) // the client went away during such a request
	release := make(chan struct{})         // ends such requests when the test is over

	handler := func(w http.ResponseWriter, r *http.Request) {
		wire, err := base64.RawURLEncoding.DecodeString(r.URL.Query().Get("dns"))
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		query := new(D.Msg)
		if err = query.Unpack(wire); err != nil || len(query.Question) != 1 {
			http.Error(w, "invalid query", http.StatusBadRequest)
			return
		}
		if query.Question[0].Name == blockedName {
			blocked <- r.ProtoMajor
			select {
			case <-r.Context().Done():
				disconnected <- struct{}{}
			case <-release:
			}
			return
		}
		resp := new(D.Msg)
		resp.SetReply(query)
		packed, err := resp.Pack()
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/dns-message")
		_, _ = w.Write(packed)
	}

	server := httptest.NewUnstartedServer(http.HandlerFunc(handler))
	if protoMajor == 2 {
		server.EnableHTTP2 = true
		server.StartTLS()
	} else {
		server.Start()
	}
	t.Cleanup(server.Close)

	client := newDoHClient(server.URL+"/dns-query", nil, false, map[string]string{"skip-cert-verify": "true"}, nil, "")
	doh, ok := client.(*dnsOverHTTPS)
	require.True(t, ok)
	t.Cleanup(func() {
		close(release)
		_ = doh.Close()
	})

	exchange := func(name string) error {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		query := new(D.Msg)
		query.SetQuestion(name, D.TypeA)
		_, err := doh.ExchangeContext(ctx, query)
		return err
	}
	require.NoError(t, exchange(answeredName))

	finished := make(chan struct{})
	go func() {
		defer close(finished)
		_ = exchange(blockedName) // fails once the connection is closed
	}()
	select {
	case got := <-blocked:
		require.Equal(t, protoMajor, got)
	case <-time.After(3 * time.Second):
		t.Fatal("the query did not reach the server")
	}

	doh.ResetConnection()
	select {
	case <-disconnected:
	case <-time.After(DefaultTimeout / 2): // the request would time out by itself after DefaultTimeout
		t.Fatal("the connection in use stayed open after the reset")
	}
	select {
	case <-finished:
	case <-time.After(3 * time.Second):
		t.Fatal("the query kept waiting after its connection was closed")
	}

	require.NoError(t, exchange(answeredName), "later queries use a new connection")
}
