package dns

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"net/url"
	"strings"
	"testing"

	"github.com/metacubex/http"
	D "github.com/miekg/dns"
	"github.com/stretchr/testify/require"
)

type failingReader struct{ err error }

func (r failingReader) Read([]byte) (int, error) { return 0, r.err }

func TestDoHResponseErrorsDoNotResetSharedClient(t *testing.T) {
	packedResponse := func(id uint16) []byte {
		req := new(D.Msg)
		req.SetQuestion("example.com.", D.TypeA)
		resp := new(D.Msg)
		resp.SetReply(req)
		resp.Id = id
		resp.Answer = []D.RR{&D.A{
			Hdr: D.RR_Header{Name: "example.com.", Rrtype: D.TypeA, Class: D.ClassINET, Ttl: 60},
			A:   net.IPv4(93, 184, 216, 34).To4(),
		}}
		packed, err := resp.Pack()
		require.NoError(t, err)
		return packed
	}

	oversized := bytes.Repeat([]byte("x"), MaxMsgSize+1)

	for _, tc := range []struct {
		name    string
		respond func() (*http.Response, error)
		wantErr error
	}{
		{
			name: "http-status",
			respond: func() (*http.Response, error) {
				return &http.Response{
					StatusCode: http.StatusTooManyRequests,
					Header:     http.Header{},
					Body:       io.NopCloser(bytes.NewReader(nil)),
				}, nil
			},
		},
		{
			name: "http-status-unreadable-body",
			respond: func() (*http.Response, error) {
				return &http.Response{
					StatusCode: http.StatusServiceUnavailable,
					Header:     http.Header{},
					Body:       io.NopCloser(failingReader{err: errors.New("read failed")}),
				}, nil
			},
			wantErr: errDoHResponse,
		},
		{
			name: "http-status-oversized-body",
			respond: func() (*http.Response, error) {
				return &http.Response{
					StatusCode: http.StatusInternalServerError,
					Header:     http.Header{},
					Body:       io.NopCloser(bytes.NewReader(oversized)),
				}, nil
			},
			wantErr: errDoHResponse,
		},
		{
			name: "unpack",
			respond: func() (*http.Response, error) {
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{},
					Body:       io.NopCloser(bytes.NewReader([]byte("not a dns message"))),
				}, nil
			},
		},
		{
			name: "oversized-body",
			respond: func() (*http.Response, error) {
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{},
					Body:       io.NopCloser(bytes.NewReader(oversized)),
				}, nil
			},
			wantErr: errDoHResponse,
		},
		{
			name: "nonzero-id",
			respond: func() (*http.Response, error) {
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{},
					Body:       io.NopCloser(bytes.NewReader(packedResponse(0x4242))),
				}, nil
			},
			wantErr: D.ErrId,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			u, err := url.Parse("http://doh.example.invalid/dns-query")
			require.NoError(t, err)
			transport := &dohTestTransport{roundTrip: func(*http.Request) (*http.Response, error) {
				return tc.respond()
			}}
			client := &http.Client{Transport: transport}
			doh := &dnsOverHTTPS{
				url:          u,
				urlPrefix:    dohRequestURLPrefix(u),
				httpVersions: DefaultHTTPVersions,
			}
			doh.client.Store(client)

			req := new(D.Msg)
			req.SetQuestion("example.com.", D.TypeA)
			req.Id = 0x1234
			_, err = doh.ExchangeContext(context.Background(), req)
			require.Error(t, err)
			if tc.wantErr != nil {
				require.ErrorIs(t, err, tc.wantErr)
			}
			require.Same(t, client, doh.client.Load(), "response error must not replace the shared client")
			require.Zero(t, transport.closeCalls.Load(), "response error must not close the shared client")
		})
	}
}

// TestDoHRequestPackErrorDoesNotResetSharedClient verifies that a query which
// cannot be packed locally is not mistaken for a transport failure of the
// shared HTTP client.
func TestDoHRequestPackErrorDoesNotResetSharedClient(t *testing.T) {
	u, err := url.Parse("http://doh.example.invalid/dns-query")
	require.NoError(t, err)
	transport := &dohTestTransport{roundTrip: func(*http.Request) (*http.Response, error) {
		return nil, errors.New("round trip must not run for an unpackable query")
	}}
	client := &http.Client{Transport: transport}
	doh := &dnsOverHTTPS{
		url:          u,
		urlPrefix:    dohRequestURLPrefix(u),
		httpVersions: DefaultHTTPVersions,
	}
	doh.client.Store(client)

	req := new(D.Msg)
	// A DNS label longer than 63 octets cannot be packed.
	req.SetQuestion(strings.Repeat("a", 64)+".example.", D.TypeA)

	_, err = doh.ExchangeContext(context.Background(), req)
	require.Error(t, err)
	require.ErrorIs(t, err, errDoHResponse)
	require.Same(t, client, doh.client.Load(), "pack error must not replace the shared client")
	require.Zero(t, transport.closeCalls.Load(), "pack error must not close the shared client")
}
