package dns

import (
	"context"
	"testing"

	D "github.com/miekg/dns"
)

func TestRCodeClientDoesNotMutateRequest(t *testing.T) {
	client := newRCodeClient("refused")
	req := new(D.Msg)
	req.SetQuestion("example.com.", D.TypeA)
	req.RecursionDesired = true

	resp, err := client.ExchangeContext(context.Background(), req)
	if err != nil {
		t.Fatalf("ExchangeContext: %v", err)
	}
	if req.Response {
		t.Fatal("request was mutated to a response")
	}
	if req.Rcode != D.RcodeSuccess {
		t.Fatalf("request Rcode mutated to %d", req.Rcode)
	}
	if resp == req {
		t.Fatal("rcode client returned the request pointer")
	}
	if !resp.Response {
		t.Fatal("response is not marked as a response")
	}
	if resp.Rcode != D.RcodeRefused {
		t.Fatalf("response Rcode = %d, want refused", resp.Rcode)
	}
	if len(resp.Question) != 1 || resp.Question[0] != req.Question[0] {
		t.Fatalf("response question = %v, want copy of request", resp.Question)
	}
}

func TestWrappedRCodeClientStillReturnsConfiguredRcode(t *testing.T) {
	for _, tc := range []struct {
		name      string
		params    map[string]string
		qtype     uint16
		wantRcode int
	}{
		{
			name:      "ecs",
			params:    map[string]string{"ecs": "1.2.3.0/24"},
			qtype:     D.TypeA,
			wantRcode: D.RcodeRefused,
		},
		{
			name:      "disable-ipv6",
			params:    map[string]string{"disable-ipv6": "true"},
			qtype:     D.TypeA,
			wantRcode: D.RcodeRefused,
		},
		{
			// The disabled-types filter must still apply to rcode:// upstreams.
			name:      "disable-ipv4-filters-query",
			params:    map[string]string{"disable-ipv4": "true"},
			qtype:     D.TypeA,
			wantRcode: D.RcodeSuccess,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			clients := transform([]NameServer{{Net: "rcode", Addr: "refused", Params: tc.params}}, nil)
			if len(clients) != 1 {
				t.Fatalf("transform returned %d clients", len(clients))
			}
			if !isRCodeClient(clients[0]) {
				t.Fatalf("wrapped rcode client %T was not recognized", clients[0])
			}

			req := new(D.Msg)
			req.SetQuestion("example.com.", tc.qtype)
			msg, cache, err := batchExchange(context.Background(), clients, req)
			if err != nil {
				t.Fatalf("batchExchange: %v", err)
			}
			if msg == nil {
				t.Fatal("batchExchange returned nil msg")
			}
			if msg.Rcode != tc.wantRcode {
				t.Fatalf("Rcode = %d, want %d", msg.Rcode, tc.wantRcode)
			}
			if cache {
				t.Fatal("rcode client replies must not be cached")
			}
		})
	}
}
