package sing_tun

import (
	"context"
	"net"
	"testing"

	"github.com/Miku0139oao/aster-core/component/resolver"

	"github.com/metacubex/sing/common/buf"
	M "github.com/metacubex/sing/common/metadata"
	"github.com/metacubex/sing/common/network"
	D "github.com/miekg/dns"
)

// nonReleasingPacketWriter mirrors sing-tun's systemUDPPacketWriter4/6, which
// do not release the buffer passed to WritePacket.
type nonReleasingPacketWriter struct {
	written     *buf.Buffer
	writtenLen  int
	data        []byte
	destination M.Socksaddr
}

func (w *nonReleasingPacketWriter) WritePacket(buffer *buf.Buffer, destination M.Socksaddr) error {
	w.written = buffer
	w.writtenLen = buffer.Len()
	w.data = append(w.data[:0], buffer.Bytes()...)
	w.destination = destination
	return nil
}

func TestRelayDnsPacketReleasesWriteBuffer(t *testing.T) {
	request := new(D.Msg)
	request.SetQuestion("example.com.", D.TypeA)
	payload, err := request.Pack()
	if err != nil {
		t.Fatalf("pack DNS query: %v", err)
	}

	readBuff := buf.As(payload).ToOwned()
	dest := M.ParseSocksaddr("1.1.1.1:53")
	writer := &nonReleasingPacketWriter{}
	var packetWriter network.PacketWriter = writer
	rwOptions := network.ReadWaitOptions{
		FrontHeadroom: 0,
		RearHeadroom:  0,
		MTU:           resolver.SafeDnsPacketSize,
	}

	relayDnsPacket(context.Background(), readBuff, rwOptions, dest, nil, &packetWriter)

	if writer.written == nil {
		t.Fatal("relayDnsPacket did not write a reply")
	}
	if writer.writtenLen == 0 {
		t.Fatal("relayDnsPacket wrote an empty packet")
	}
	if writer.destination != dest {
		t.Fatalf("destination = %v, want %v", writer.destination, dest)
	}
	if gotCap := writer.written.Cap(); gotCap != 0 {
		t.Fatalf("write buffer was not released after WritePacket: Cap() = %d", gotCap)
	}
}

type largeAnswerService struct{}

func (largeAnswerService) ServeMsg(_ context.Context, request *D.Msg) (*D.Msg, error) {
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

func TestRelayDnsPacketClampsToUDPPayloadSize(t *testing.T) {
	previousService := resolver.DefaultService
	resolver.DefaultService = largeAnswerService{}
	t.Cleanup(func() { resolver.DefaultService = previousService })

	// No EDNS record: the UDP reply must be truncated to 512 bytes.
	request := new(D.Msg)
	request.SetQuestion("example.com.", D.TypeA)
	payload, err := request.Pack()
	if err != nil {
		t.Fatalf("pack DNS query: %v", err)
	}

	readBuff := buf.As(payload).ToOwned()
	dest := M.ParseSocksaddr("1.1.1.1:53")
	writer := &nonReleasingPacketWriter{}
	var packetWriter network.PacketWriter = writer
	rwOptions := network.ReadWaitOptions{
		FrontHeadroom: 0,
		RearHeadroom:  0,
		MTU:           resolver.SafeDnsPacketSize,
	}

	relayDnsPacket(context.Background(), readBuff, rwOptions, dest, nil, &packetWriter)

	if len(writer.data) == 0 {
		t.Fatal("relayDnsPacket did not write a reply")
	}
	if len(writer.data) > D.MinMsgSize {
		t.Fatalf("UDP reply length = %d, want <= %d", len(writer.data), D.MinMsgSize)
	}
	response := new(D.Msg)
	if err := response.Unpack(writer.data); err != nil {
		t.Fatalf("unpack reply: %v", err)
	}
	if !response.Truncated {
		t.Fatal("oversized UDP reply was not marked truncated")
	}
}
