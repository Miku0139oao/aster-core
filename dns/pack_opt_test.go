package dns

import (
	"context"
	"net"
	"sync"
	"testing"

	D "github.com/miekg/dns"
)

func newEDNSQuery() *D.Msg {
	m := new(D.Msg)
	m.SetQuestion("example.com.", D.TypeA)
	m.Extra = []D.RR{&D.OPT{
		Hdr: D.RR_Header{Name: ".", Rrtype: D.TypeOPT, Class: 1232, Ttl: 0xAB000000},
	}}
	return m
}

// TestPackDNSQueryID0DoesNotMutateOPTHeader guards against PackBuffer rewriting
// the caller's OPT RR header (extended RCODE) in place, which is a data race
// when batchExchange shares one query across concurrent upstreams.
func TestPackDNSQueryID0DoesNotMutateOPTHeader(t *testing.T) {
	m := newEDNSQuery()
	buf := make([]byte, 512)
	if _, _, err := packDNSQueryID0(m, buf); err != nil {
		t.Fatal(err)
	}
	opt := m.Extra[0].(*D.OPT)
	if opt.Hdr.Ttl != 0xAB000000 {
		t.Fatalf("OPT header TTL mutated to %#x", opt.Hdr.Ttl)
	}
}

func TestPackDNSQueryID0ConcurrentSharedOPT(t *testing.T) {
	m := newEDNSQuery()
	const (
		workers    = 8
		iterations = 100
	)
	var wg sync.WaitGroup
	errCh := make(chan error, workers)
	wg.Add(workers)
	for i := 0; i < workers; i++ {
		go func() {
			defer wg.Done()
			buf := make([]byte, 512)
			for j := 0; j < iterations; j++ {
				if _, _, err := packDNSQueryID0(m, buf); err != nil {
					errCh <- err
					return
				}
				if _, err := packMsg(m, buf); err != nil {
					errCh <- err
					return
				}
			}
		}()
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatal(err)
	}
	if opt := m.Extra[0].(*D.OPT); opt.Hdr.Ttl != 0xAB000000 {
		t.Fatalf("OPT header TTL mutated to %#x", opt.Hdr.Ttl)
	}
}

// startLoopbackUDPServer serves an empty NOERROR reply for every query and
// returns its loopback address.
func startLoopbackUDPServer(t *testing.T) string {
	t.Helper()
	pc, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 0})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = pc.Close() })
	go func() {
		buf := make([]byte, 65535)
		for {
			n, addr, err := pc.ReadFromUDP(buf)
			if err != nil {
				return
			}
			req := new(D.Msg)
			if err := req.Unpack(buf[:n]); err != nil {
				continue
			}
			resp := new(D.Msg)
			resp.SetReply(req)
			out, err := resp.Pack()
			if err != nil {
				continue
			}
			_, _ = pc.WriteToUDP(out, addr)
		}
	}()
	return pc.LocalAddr().String()
}

// packOnlyDNSClient packs the query with packMsg like the DoH/DoQ/DoT
// clients do.
type packOnlyDNSClient struct {
	addr string
}

func (c packOnlyDNSClient) Address() string  { return c.addr }
func (c packOnlyDNSClient) ResetConnection() {}
func (c packOnlyDNSClient) ExchangeContext(_ context.Context, m *D.Msg) (*D.Msg, error) {
	buf := make([]byte, 512)
	if _, err := packMsg(m, buf); err != nil {
		return nil, err
	}
	resp := new(D.Msg)
	resp.SetReply(m)
	return resp, nil
}

// TestBatchExchangeSharedOPTQueryDoesNotRace guards against a mutable *D.Msg
// with an OPT RR being shared across upstreams in batchExchange. The plain
// udp/tcp client packs via miekg/dns Msg.Pack, which rewrites OPT.Hdr.Ttl in
// place; that raced with sibling plain clients and with the packMsg readers.
func TestBatchExchangeSharedOPTQueryDoesNotRace(t *testing.T) {
	addr := startLoopbackUDPServer(t)
	clients := []dnsClient{
		newClient(addr, nil, "udp", nil, nil, ""),
		newClient(addr, nil, "udp", nil, nil, ""),
		packOnlyDNSClient{addr: "pack://loopback"},
	}
	m := newEDNSQuery()
	for i := 0; i < 50; i++ {
		msg, _, err := batchExchange(context.Background(), clients, m)
		if err != nil {
			t.Fatalf("batchExchange: %v", err)
		}
		if msg == nil {
			t.Fatal("batchExchange returned nil msg")
		}
	}
	if opt := m.Extra[0].(*D.OPT); opt.Hdr.Ttl != 0xAB000000 {
		t.Fatalf("shared OPT header TTL mutated to %#x", opt.Hdr.Ttl)
	}
}
