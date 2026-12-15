package shadowaead

import (
	"bytes"
	"errors"
	"net"
	"testing"
	"time"
)

// stubEnhancePacketConn feeds canned datagrams to PacketConn without a socket.
type stubEnhancePacketConn struct {
	waitData []byte
	packet   []byte
	addr     net.Addr
	putCalls int
}

func (c *stubEnhancePacketConn) ReadFrom(p []byte) (int, net.Addr, error) {
	n := copy(p, c.packet)
	return n, c.addr, nil
}

func (c *stubEnhancePacketConn) WriteTo(p []byte, _ net.Addr) (int, error) {
	return len(p), nil
}

func (c *stubEnhancePacketConn) Close() error                     { return nil }
func (c *stubEnhancePacketConn) LocalAddr() net.Addr              { return c.addr }
func (c *stubEnhancePacketConn) SetDeadline(time.Time) error      { return nil }
func (c *stubEnhancePacketConn) SetReadDeadline(time.Time) error  { return nil }
func (c *stubEnhancePacketConn) SetWriteDeadline(time.Time) error { return nil }

func (c *stubEnhancePacketConn) WaitReadFrom() ([]byte, func(), net.Addr, error) {
	return c.waitData, func() { c.putCalls++ }, c.addr, nil
}

func shadowaeadTestCiphers(t *testing.T) []struct {
	name string
	ciph Cipher
} {
	t.Helper()
	chachaPSK := bytes.Repeat([]byte{0x42}, 32)
	chacha, err := Chacha20Poly1305(chachaPSK)
	if err != nil {
		t.Fatal(err)
	}
	return []struct {
		name string
		ciph Cipher
	}{
		{"aes-128-gcm", newAES128GCM(t)},
		{"chacha20-poly1305", chacha},
	}
}

func TestPacketConnWaitReadFromShortPacket(t *testing.T) {
	addr := &net.UDPAddr{IP: net.IPv4(192, 0, 2, 1), Port: 53}
	for _, tc := range shadowaeadTestCiphers(t) {
		t.Run(tc.name, func(t *testing.T) {
			ciph := tc.ciph
			saltSize := ciph.SaltSize()
			aead, err := ciph.Encrypter(make([]byte, saltSize))
			if err != nil {
				t.Fatal(err)
			}
			overhead := aead.Overhead()
			for _, n := range []int{0, 1, 15, saltSize - 1, saltSize, saltSize + overhead - 1} {
				data := make([]byte, n)
				for i := range data {
					data[i] = byte(i + 1)
				}
				stub := &stubEnhancePacketConn{waitData: data, addr: addr}
				pc := NewPacketConn(stub, ciph)

				got, put, gotAddr, err := pc.WaitReadFrom()
				if !errors.Is(err, ErrShortPacket) {
					t.Fatalf("len=%d: err = %v, want ErrShortPacket", n, err)
				}
				if got != nil {
					t.Fatalf("len=%d: data=%v, want nil", n, got)
				}
				if put != nil {
					t.Fatalf("len=%d: put is non-nil, want nil", n)
				}
				if gotAddr == nil || gotAddr.String() != addr.String() {
					t.Fatalf("len=%d: addr = %v, want %v", n, gotAddr, addr)
				}
				if stub.putCalls != 1 {
					t.Fatalf("len=%d: put called %d times, want 1", n, stub.putCalls)
				}
			}
		})
	}
}

func TestPacketConnReadFromShortPacket(t *testing.T) {
	addr := &net.UDPAddr{IP: net.IPv4(192, 0, 2, 1), Port: 53}
	for _, tc := range shadowaeadTestCiphers(t) {
		t.Run(tc.name, func(t *testing.T) {
			ciph := tc.ciph
			saltSize := ciph.SaltSize()
			aead, err := ciph.Encrypter(make([]byte, saltSize))
			if err != nil {
				t.Fatal(err)
			}
			overhead := aead.Overhead()
			for _, n := range []int{0, 1, 15, saltSize - 1, saltSize, saltSize + overhead - 1} {
				stub := &stubEnhancePacketConn{packet: make([]byte, n), addr: addr}
				pc := NewPacketConn(stub, ciph)
				buf := make([]byte, 4096)

				gotN, gotAddr, err := pc.ReadFrom(buf)
				if !errors.Is(err, ErrShortPacket) {
					t.Fatalf("len=%d: err = %v, want ErrShortPacket", n, err)
				}
				if n < saltSize && gotN != 0 {
					t.Fatalf("len=%d: n = %d, want 0", n, gotN)
				}
				if gotAddr == nil || gotAddr.String() != addr.String() {
					t.Fatalf("len=%d: addr = %v, want %v", n, gotAddr, addr)
				}
			}
		})
	}
}

func TestPacketConnValidRoundTripRightSizedCap(t *testing.T) {
	addr := &net.UDPAddr{IP: net.IPv4(192, 0, 2, 1), Port: 53}
	plain := bytes.Repeat([]byte("shadowaead-payload"), 4)
	for _, tc := range shadowaeadTestCiphers(t) {
		t.Run(tc.name, func(t *testing.T) {
			ciph := tc.ciph
			saltSize := ciph.SaltSize()
			tight := make([]byte, saltSize+len(plain)+32)
			packed, err := Pack(tight, plain, ciph)
			if err != nil {
				t.Fatal(err)
			}
			// Tight buffer: cap == len, as produced by pool.Get(n) for an exact class.
			tightPacket := make([]byte, len(packed))
			copy(tightPacket, packed)
			if cap(tightPacket) != len(tightPacket) {
				t.Fatalf("tight packet cap=%d len=%d, want equal", cap(tightPacket), len(tightPacket))
			}

			stub := &stubEnhancePacketConn{waitData: tightPacket, addr: addr}
			pc := NewPacketConn(stub, ciph)
			data, put, gotAddr, err := pc.WaitReadFrom()
			if err != nil {
				t.Fatalf("WaitReadFrom: %v", err)
			}
			if !bytes.Equal(data, plain) {
				t.Fatalf("WaitReadFrom payload = %q, want %q", data, plain)
			}
			if put == nil {
				t.Fatal("WaitReadFrom returned nil put")
			}
			if gotAddr == nil || gotAddr.String() != addr.String() {
				t.Fatalf("WaitReadFrom addr = %v, want %v", gotAddr, addr)
			}
			put()
			if stub.putCalls != 1 {
				t.Fatalf("WaitReadFrom put called %d times, want 1", stub.putCalls)
			}

			// Right-sized class buffer with cap > len (2048 class).
			padded := make([]byte, len(packed), 2048)
			copy(padded, packed)
			stubPadded := &stubEnhancePacketConn{waitData: padded, addr: addr}
			pcPadded := NewPacketConn(stubPadded, ciph)
			data, put, _, err = pcPadded.WaitReadFrom()
			if err != nil {
				t.Fatalf("WaitReadFrom padded: %v", err)
			}
			if !bytes.Equal(data, plain) {
				t.Fatalf("WaitReadFrom padded payload = %q, want %q", data, plain)
			}
			put()
			if stubPadded.putCalls != 1 {
				t.Fatalf("WaitReadFrom padded put called %d times, want 1", stubPadded.putCalls)
			}

			// ReadFrom path.
			stubRead := &stubEnhancePacketConn{packet: packed, addr: addr}
			pcRead := NewPacketConn(stubRead, ciph)
			buf := make([]byte, 4096)
			n, gotAddr, err := pcRead.ReadFrom(buf)
			if err != nil {
				t.Fatalf("ReadFrom: %v", err)
			}
			if n != len(plain) || !bytes.Equal(buf[:n], plain) {
				t.Fatalf("ReadFrom payload = %q, want %q", buf[:n], plain)
			}
			if gotAddr == nil || gotAddr.String() != addr.String() {
				t.Fatalf("ReadFrom addr = %v, want %v", gotAddr, addr)
			}
		})
	}
}
