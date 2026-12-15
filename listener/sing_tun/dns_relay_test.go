package sing_tun

import (
	"context"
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
	destination M.Socksaddr
}

func (w *nonReleasingPacketWriter) WritePacket(buffer *buf.Buffer, destination M.Socksaddr) error {
	w.written = buffer
	w.writtenLen = buffer.Len()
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
