package trojan

import (
	"bytes"
	"encoding/binary"
	"net"
	"testing"

	"github.com/Miku0139oao/aster-core/transport/socks5"
)

func encodeTestUDPPacket(socksAddr, payload []byte) []byte {
	buf := make([]byte, 0, len(socksAddr)+4+len(payload))
	buf = append(buf, socksAddr...)
	buf = binary.BigEndian.AppendUint16(buf, uint16(len(payload)))
	buf = append(buf, crlf...)
	buf = append(buf, payload...)
	return buf
}

func TestReadPacketDomainAddr(t *testing.T) {
	socksAddr := socks5.ParseAddr("example.com:443")
	payload := []byte("hello")
	packet := encodeTestUDPPacket(socksAddr, payload)

	addr, n, remain, err := ReadPacket(bytes.NewReader(packet), make([]byte, 1500))
	if err != nil {
		t.Fatalf("ReadPacket: %v", err)
	}
	if n != len(payload) || remain != 0 {
		t.Fatalf("n=%d remain=%d, want n=%d remain=0", n, remain, len(payload))
	}
	if got := socks5.ParseAddrToSocksAddr(addr); !bytes.Equal(got, socksAddr) {
		t.Fatalf("round-trip addr = %x, want %x", got, socksAddr)
	}
}

func TestWaitReadFromDomainAddr(t *testing.T) {
	socksAddr := socks5.ParseAddr("example.com:443")
	payload := []byte("hello")
	packet := encodeTestUDPPacket(socksAddr, payload)

	client, server := net.Pipe()
	defer client.Close()
	defer server.Close()
	go func() {
		_, _ = server.Write(packet)
		_ = server.Close()
	}()

	pc := NewPacketConn(client)
	data, put, addr, err := pc.WaitReadFrom()
	if err != nil {
		t.Fatalf("WaitReadFrom: %v", err)
	}
	if string(data) != string(payload) {
		put()
		t.Fatalf("data = %q, want %q", data, payload)
	}
	put()
	if got := socks5.ParseAddrToSocksAddr(addr); !bytes.Equal(got, socksAddr) {
		t.Fatalf("round-trip addr = %x, want %x", got, socksAddr)
	}
}
