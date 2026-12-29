package outbound

import (
	"net"
	"net/netip"
	"testing"
	"time"
)

// socksStalePacketConn returns a canned datagram on every ReadFrom, leaving the
// rest of the caller buffer untouched to mimic a pooled buffer with stale data.
type socksStalePacketConn struct {
	datagram []byte
}

func (c *socksStalePacketConn) ReadFrom(p []byte) (int, net.Addr, error) {
	n := copy(p, c.datagram)
	return n, &net.UDPAddr{IP: net.IPv4(192, 0, 2, 1), Port: 1080}, nil
}

func (c *socksStalePacketConn) WriteTo(p []byte, _ net.Addr) (int, error) {
	return len(p), nil
}

func (c *socksStalePacketConn) Close() error                     { return nil }
func (c *socksStalePacketConn) LocalAddr() net.Addr              { return &net.UDPAddr{} }
func (c *socksStalePacketConn) SetDeadline(time.Time) error      { return nil }
func (c *socksStalePacketConn) SetReadDeadline(time.Time) error  { return nil }
func (c *socksStalePacketConn) SetWriteDeadline(time.Time) error { return nil }

// TestSocksPacketConnReadFromTruncatedHeader ensures ReadFrom only decodes the
// received datagram: a short datagram ending inside the SOCKS5 UDP header must
// be rejected instead of returning a negative length from stale pooled bytes.
func TestSocksPacketConnReadFromTruncatedHeader(t *testing.T) {
	uc := &socksPacketConn{
		PacketConn: &socksStalePacketConn{datagram: []byte{0, 0, 0, 1}},
	}
	b := make([]byte, 1024)
	// Stale bytes from a previous pooled datagram: ATYP IPv4 + 1.2.3.4:80.
	copy(b[4:], []byte{1, 2, 3, 4, 0, 80})

	n, addr, err := uc.ReadFrom(b)
	if err == nil {
		t.Fatalf("ReadFrom accepted a truncated datagram: n=%d addr=%v", n, addr)
	}
	if n != 0 || addr != nil {
		t.Fatalf("ReadFrom = (%d, %v, %v), want (0, nil, err)", n, addr, err)
	}
}

// TestSocksPacketConnReadFromValidDatagram pins the normal path: the payload is
// compacted to the front of the buffer and its exact length is returned.
func TestSocksPacketConnReadFromValidDatagram(t *testing.T) {
	uc := &socksPacketConn{
		PacketConn: &socksStalePacketConn{datagram: []byte{0, 0, 0, 1, 1, 2, 3, 4, 0, 80, 'h', 'i'}},
	}
	b := make([]byte, 1024)
	copy(b[12:], []byte("stale trailing bytes that must be ignored"))

	n, addr, err := uc.ReadFrom(b)
	if err != nil {
		t.Fatalf("ReadFrom: %v", err)
	}
	if n != 2 || string(b[:n]) != "hi" {
		t.Fatalf("ReadFrom payload = (%d, %q), want (2, \"hi\")", n, b[:n])
	}
	udpAddr, ok := addr.(*net.UDPAddr)
	if !ok {
		t.Fatalf("addr = %T, want *net.UDPAddr", addr)
	}
	want := netip.AddrPortFrom(netip.AddrFrom4([4]byte{1, 2, 3, 4}), 80)
	if got := udpAddr.AddrPort(); got != want {
		t.Fatalf("addr = %v, want %v", got, want)
	}
}
