//go:build linux && !no_tsubasa

package tsubasa

import (
	"bytes"
	"net/netip"
	"testing"
)

func TestFakeTCPPacketRoundTrip(t *testing.T) {
	for _, pair := range [][2]string{{"192.0.2.1", "192.0.2.2"}, {"2001:db8::1", "2001:db8::2"}} {
		src, dst := netip.MustParseAddr(pair[0]), netip.MustParseAddr(pair[1])
		payload := []byte("fake-tcp-payload")
		pkt := buildFakeTCPPacket(src, dst, 40000, 15300, 1234, 5678, fakeTCPFlagACK|fakeTCPFlagPSH, nil, payload, 9, 65535)
		if pkt == nil {
			t.Fatalf("%s: build returned nil", pair)
		}
		seg, ok := parseFakeTCPPacket(pkt)
		if !ok || seg.srcIP != src || seg.dstIP != dst || seg.srcPort != 40000 || seg.dstPort != 15300 ||
			seg.seq != 1234 || seg.ack != 5678 || seg.flags != fakeTCPFlagACK|fakeTCPFlagPSH || string(seg.payload) != string(payload) {
			t.Fatalf("%s: parse mismatch: ok=%v %+v", pair, ok, seg)
		}
		pkt[len(pkt)-1] ^= 1
		if _, ok := parseFakeTCPPacket(pkt); ok {
			t.Fatalf("%s: accepted a corrupt checksum", pair)
		}
	}
}

func TestFakeTCPSynISNToken(t *testing.T) {
	psk := derivePSK("faketcp-syn-test")
	isn, err := fakeTCPSynISN(psk)
	if err != nil {
		t.Fatal(err)
	}
	if isn == 0 {
		t.Fatal("unexpected zero ISN")
	}
}

func TestFakeTCPSeqAfterWraps(t *testing.T) {
	if !fakeTCPSeqAfter(0x00000010, 0xffffff00) {
		t.Fatal("sequence crossing 2^32 was not treated as newer")
	}
	if fakeTCPSeqAfter(0xffffff00, 0x00000010) {
		t.Fatal("pre-wrap sequence was treated as newer")
	}
	if !fakeTCPSeqAfter(5, 4) || fakeTCPSeqAfter(4, 5) || fakeTCPSeqAfter(4, 4) {
		t.Fatal("basic sequence comparison failed")
	}
}

func TestFakeTCPReadSmallBufferKeepsTail(t *testing.T) {
	record := append([]byte{0x17, 3, 3, 0, 4}, []byte("abcd")...)
	c := &fakeTCPConn{pending: record}
	var got []byte
	for len(got) < len(record) {
		buf := make([]byte, 3)
		n, err := c.Read(buf)
		if err != nil || n == 0 {
			t.Fatalf("read: n=%d err=%v", n, err)
		}
		got = append(got, buf[:n]...)
	}
	if !bytes.Equal(got, record) || len(c.pending) != 0 {
		t.Fatalf("got %x pending %d, want %x", got, len(c.pending), record)
	}
}

func TestFakeTCPChecksumMixedFamily(t *testing.T) {
	src := netip.MustParseAddr("192.0.2.1")
	dst := netip.MustParseAddr("2001:db8::1")
	if got := fakeTCPChecksum(src, dst, []byte{1, 2, 3, 4}); got == 0 {
		t.Fatal("mixed-family checksum unexpectedly zero")
	}
}
