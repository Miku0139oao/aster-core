//go:build linux && !no_tsubasa

package tsubasa

import (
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
	if isn>>16 == 0 {
		// A zero nonce is allowed in principle, but random 16 bits should not
		// be zero in repeated games; do not fail on it, just ensure no panic.
	}
	if isn == 0 {
		t.Fatal("unexpected zero ISN")
	}
}
