package snell

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"net"
	"net/netip"
	"strings"
	"testing"

	"github.com/Miku0139oao/aster-core/transport/socks5"
)

// staticFrameReader returns the same frame from every Read, including empty
// ones, without an error of its own.
type staticFrameReader []byte

func (r staticFrameReader) Read(p []byte) (int, error) {
	return copy(p, r), nil
}

func domainSocksAddr(host string, port uint16) []byte {
	addr := append([]byte{socks5.AtypDomainName, byte(len(host))}, host...)
	return binary.BigEndian.AppendUint16(addr, port)
}

func TestReadRejectsInvalidHeader(t *testing.T) {
	ipv6 := netip.MustParseAddr("2001:db8::1")

	t.Run("write_packet", func(t *testing.T) {
		for name, addr := range map[string][]byte{
			"ipv4":        {socks5.AtypIPv4, 192, 0, 2, 1, 0, 53},
			"ipv6":        append(append([]byte{socks5.AtypIPv6}, ipv6.AsSlice()...), 0, 53),
			"domain":      domainSocksAddr("example.com", 53),
			"long_domain": domainSocksAddr(strings.Repeat("a", 255), 53),
		} {
			for length := range addr {
				var out bytes.Buffer
				if _, err := WritePacket(&out, addr[:length], []byte("payload")); err == nil {
					t.Fatalf("%s address truncated to %d of %d bytes was accepted", name, length, len(addr))
				}
				if out.Len() != 0 {
					t.Fatalf("%s address truncated to %d bytes wrote %d bytes", name, length, out.Len())
				}
			}
			var out bytes.Buffer
			if n, err := WritePacket(&out, addr, []byte("payload")); err != nil || n != len("payload") {
				t.Fatalf("%s address: WritePacket = %d, %v", name, n, err)
			}
		}
		if _, err := WritePacket(&bytes.Buffer{}, []byte{0x7f, 192, 0, 2, 1, 0, 53}, nil); err == nil {
			t.Fatal("an unknown address type was accepted")
		}
	})

	t.Run("parse_udp_request", func(t *testing.T) {
		for name, header := range map[string][]byte{
			"ipv4":   {CommondUDPForward, 0, 0x04, 192, 0, 2, 1, 0, 53},
			"ipv6":   append(append([]byte{CommondUDPForward, 0, 0x06}, ipv6.AsSlice()...), 0, 53),
			"domain": append([]byte{CommondUDPForward}, domainSocksAddr("example.com", 53)[1:]...),
		} {
			for length := range header {
				if _, err := ParseUDPRequest(header[:length]); err == nil {
					t.Fatalf("%s request truncated to %d of %d bytes was accepted", name, length, len(header))
				}
			}
			request, err := ParseUDPRequest(append(bytes.Clone(header), "payload"...))
			if err != nil {
				t.Fatalf("%s request: %v", name, err)
			}
			if request.Port != 53 || string(request.Payload) != "payload" {
				t.Fatalf("%s request = port %d, payload %q", name, request.Port, request.Payload)
			}
		}
		if _, err := ParseUDPRequest([]byte{CommondUDPForward, 0, 0x05, 192, 0, 2, 1, 0, 53, 1}); err == nil {
			t.Fatal("an unknown address type was accepted")
		}
		if _, err := ParseUDPRequest([]byte{CommondUDPForward + 1, 0, 0x04, 192, 0, 2, 1, 0, 53, 1}); err == nil {
			t.Fatal("an unknown command was accepted")
		}
	})

	t.Run("read_packet", func(t *testing.T) {
		for name, test := range map[string]struct {
			header []byte
			ip     net.IP
		}{
			"ipv4": {[]byte{0x04, 192, 0, 2, 1, 0, 53}, net.IPv4(192, 0, 2, 1)},
			"ipv6": {append(append([]byte{0x06}, ipv6.AsSlice()...), 0, 53), ipv6.AsSlice()},
		} {
			payload := make([]byte, 64)
			for length := range test.header {
				if _, _, err := ReadPacket(staticFrameReader(test.header[:length]), payload); err == nil {
					t.Fatalf("%s response truncated to %d of %d bytes was accepted", name, length, len(test.header))
				}
			}
			frame := append(bytes.Clone(test.header), "payload"...)
			addr, n, err := ReadPacket(staticFrameReader(frame), payload)
			if err != nil {
				t.Fatalf("%s response: %v", name, err)
			}
			udpAddr, ok := addr.(*net.UDPAddr)
			if !ok || !udpAddr.IP.Equal(test.ip) || udpAddr.Port != 53 {
				t.Fatalf("%s response address = %v, want %v port 53", name, addr, test.ip)
			}
			if string(payload[:n]) != "payload" {
				t.Fatalf("%s response payload = %q", name, payload[:n])
			}
		}
		if _, _, err := ReadPacket(staticFrameReader{0x05, 192, 0, 2, 1, 0, 53}, nil); err == nil {
			t.Fatal("an unknown address type was accepted")
		}
	})

	for _, hostLen := range []int{1, 251, 252, 253, 254, 255} {
		t.Run(fmt.Sprintf("domain_length_%d", hostLen), func(t *testing.T) {
			host := strings.Repeat("a", hostLen)
			payload := []byte("payload")

			var out bytes.Buffer
			n, err := WritePacket(&out, domainSocksAddr(host, 5353), payload)
			if err != nil {
				t.Fatalf("WritePacket: %v", err)
			}
			if n != len(payload) {
				t.Fatalf("WritePacket = %d, want %d", n, len(payload))
			}
			request, err := ParseUDPRequest(out.Bytes())
			if err != nil {
				t.Fatalf("ParseUDPRequest: %v", err)
			}
			if request.Host != host || request.Port != 5353 || !bytes.Equal(request.Payload, payload) {
				t.Fatalf("request = %d-byte host, port %d, payload %q", len(request.Host), request.Port, request.Payload)
			}
		})
	}
}
