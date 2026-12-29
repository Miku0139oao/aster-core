package outbound

import (
	"context"
	"net"
	"testing"
	"time"

	"github.com/Miku0139oao/aster-core/component/resolver"

	D "github.com/miekg/dns"
)

type dnsClampTestService struct{}

func (dnsClampTestService) ServeMsg(_ context.Context, request *D.Msg) (*D.Msg, error) {
	response := new(D.Msg)
	response.SetReply(request)
	for i := 0; i < 100; i++ {
		response.Answer = append(response.Answer, &D.A{
			Hdr: D.RR_Header{Name: request.Question[0].Name, Rrtype: D.TypeA, Class: D.ClassINET, Ttl: 60},
			A:   net.IPv4(192, 0, 2, byte(i+1)),
		})
	}
	return response, nil
}

// TestDnsPacketConnClampsToUDPPayloadSize guards that the UDP DNS hijack path
// truncates replies to the client's EDNS0 UDP payload size (512 without EDNS).
func TestDnsPacketConnClampsToUDPPayloadSize(t *testing.T) {
	previousService := resolver.DefaultService
	resolver.DefaultService = dnsClampTestService{}
	t.Cleanup(func() { resolver.DefaultService = previousService })

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	pc := &dnsPacketConn{response: make(chan dnsPacket, 1), ctx: ctx, cancel: cancel}
	defer pc.Close()

	request := new(D.Msg)
	request.SetQuestion("example.com.", D.TypeA)
	payload, err := request.Pack()
	if err != nil {
		t.Fatalf("pack DNS query: %v", err)
	}

	addr := &net.UDPAddr{IP: net.IPv4(1, 1, 1, 1), Port: 53}
	if _, err := pc.WriteTo(payload, addr); err != nil {
		t.Fatalf("WriteTo: %v", err)
	}

	buf := make([]byte, resolver.SafeDnsPacketSize)
	n, gotAddr, err := pc.ReadFrom(buf)
	if err != nil {
		t.Fatalf("ReadFrom: %v", err)
	}
	if gotAddr.String() != addr.String() {
		t.Fatalf("reply addr = %v, want %v", gotAddr, addr)
	}
	if n > D.MinMsgSize {
		t.Fatalf("UDP reply length = %d, want <= %d", n, D.MinMsgSize)
	}
	response := new(D.Msg)
	if err := response.Unpack(buf[:n]); err != nil {
		t.Fatalf("unpack reply: %v", err)
	}
	if !response.Truncated {
		t.Fatal("oversized UDP reply was not marked truncated")
	}
}
