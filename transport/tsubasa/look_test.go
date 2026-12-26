//go:build !no_tsubasa

package tsubasa

import (
	"bytes"
	"crypto/rand"
	"encoding/binary"
	"testing"
)

func testServerHello(t *testing.T, sessionID []byte, suite uint16, keyShare []byte) []byte {
	t.Helper()
	ext := make([]byte, 0, 128)
	ext = binary.BigEndian.AppendUint16(ext, tlsExtSupportedVersions)
	ext = binary.BigEndian.AppendUint16(ext, 2)
	ext = binary.BigEndian.AppendUint16(ext, tlsVersion13)
	ext = binary.BigEndian.AppendUint16(ext, tlsExtKeyShare)
	ext = appendVec16(ext, buildKeyShareEntry(tlsGroupX25519MLKEM768, keyShare))
	body := make([]byte, 0, 64+len(ext))
	body = binary.BigEndian.AppendUint16(body, tlsVersion12)
	var random [32]byte
	_, _ = rand.Read(random[:])
	body = append(body, random[:]...)
	body = appendVec8(body, sessionID)
	body = binary.BigEndian.AppendUint16(body, suite)
	body = append(body, 0)
	body = appendVec16(body, ext)
	msg := []byte{2, byte(len(body) >> 16), byte(len(body) >> 8), byte(len(body))}
	return append(msg, body...)
}

func TestLookClientHelloAndServerHello(t *testing.T) {
	psk := derivePSK("look-test-password")
	hi, err := newHybridInitiator(psk, clientCaps, nil)
	if err != nil {
		t.Fatal(err)
	}
	nonce, sealed, err := hi.init(176 - echNonceLen)
	if err != nil {
		t.Fatal(err)
	}
	ech := buildECHBody(7, bytes.Repeat([]byte{1}, 32), append(append([]byte(nil), nonce...), sealed...))
	payload, err := parseECHBody(ech)
	if err != nil || len(payload) != 176 || !bytes.Equal(payload[:12], nonce) || !bytes.Equal(payload[12:], sealed) {
		t.Fatalf("ECH body round trip failed: len=%d err=%v", len(payload), err)
	}
	sessionID := make([]byte, 32)
	_, _ = rand.Read(sessionID)
	hybridKey := append(append([]byte(nil), hi.ek...), hi.x25519.PublicKey().Bytes()...)
	ch, err := buildLookClientHello(sessionID, "www.example.org", hybridKey, hi.x25519.PublicKey().Bytes(), ech, buildQUICTransportParams())
	if err != nil {
		t.Fatal(err)
	}
	keyShare := make([]byte, hybridReplySz)
	_, _ = rand.Read(keyShare)
	sh := testServerHello(t, sessionID, tlsSuiteAES128GCM, keyShare)
	suite, gotShare, err := parseLookServerHello(sh, ch)
	if err != nil || suite != tlsSuiteAES128GCM || !bytes.Equal(gotShare, keyShare) {
		t.Fatalf("server hello: suite=%#x share_ok=%v err=%v", suite, bytes.Equal(gotShare, keyShare), err)
	}
	// A session id that is not echoed must be rejected.
	bad := append([]byte(nil), sh...)
	bad[4+2+32] ^= 1
	if _, _, err := parseLookServerHello(bad, ch); err == nil {
		t.Fatal("accepted a mismatched session id")
	}
	// A truncated message must not panic or pass.
	if _, _, err := parseLookServerHello(sh[:len(sh)-5], ch); err == nil {
		t.Fatal("accepted a truncated ServerHello")
	}
}

func TestQuicInitialFlightRoundTrip(t *testing.T) {
	dcid := []byte{1, 2, 3, 4, 5, 6, 7, 8}
	secrets, err := deriveQuicInitialSecrets(dcid)
	if err != nil {
		t.Fatal(err)
	}
	hello := make([]byte, 2000)
	_, _ = rand.Read(hello)
	flight, err := assembleQuicClientFlight(secrets, dcid, hello, 1)
	if err != nil {
		t.Fatal(err)
	}
	if len(flight) < 2 {
		t.Fatalf("expected at least two datagrams, got %d", len(flight))
	}
	var crypto []byte
	largest := int64(-1)
	for _, d := range flight {
		if len(d) != quicDatagramSize {
			t.Fatalf("datagram size %d", len(d))
		}
		payload, info, err := openQuicInitialPacket(&secrets.client, d, &largest)
		if err != nil {
			t.Fatalf("open initial: %v", err)
		}
		if !bytes.Equal(info.dcid, dcid) || info.typ != 0 {
			t.Fatalf("unexpected header dcid=%x typ=%d", info.dcid, info.typ)
		}
		for _, c := range parseQuicCryptoFrames(payload) {
			if c.offset != uint64(len(crypto)) {
				t.Fatalf("non-contiguous crypto offset %d at %d", c.offset, len(crypto))
			}
			crypto = append(crypto, c.data...)
		}
	}
	if !bytes.Equal(crypto, hello) {
		t.Fatalf("reassembled hello mismatch: %d vs %d", len(crypto), len(hello))
	}
}

func TestLookQuicShaperRoundTrip(t *testing.T) {
	psk := derivePSK("quic-look-test")
	shaper, err := newLookQuicShaper(psk, 0x11223344)
	if err != nil {
		t.Fatal(err)
	}
	pkt := make([]byte, 12+40)
	binary.BigEndian.PutUint32(pkt[:4], 0x11223344)
	pkt[4] = 1
	_, _ = rand.Read(pkt[12:])
	wire, err := shaper.wrapClient(pkt)
	if err != nil {
		t.Fatal(err)
	}
	if len(wire) != quicDataOverheadClient+len(pkt) || wire[0]&0xc0 != 0x40 {
		t.Fatalf("bad client wire len=%d first=%#x", len(wire), wire[0])
	}
	// A server-to-client wire carries the same masked header without the
	// connection id and starts with its own short-header byte.
	mask := shaper.clientMask(pkt)
	serverWire := make([]byte, quicDataOverheadServer+len(pkt))
	serverWire[0] = 0x40 | (mask[12] & 0x3f)
	for i := 0; i < 12; i++ {
		serverWire[1+i] = pkt[i] ^ mask[i]
	}
	copy(serverWire[13:], pkt[12:])
	got, err := shaper.unwrapServer(serverWire)
	if err != nil || !bytes.Equal(got, pkt) {
		t.Fatalf("unwrap server: %v", err)
	}
}

func TestLookTLSRecordRoundTrip(t *testing.T) {
	state, err := newLookTLSState(derivePSK("tls-look-test"), 1)
	if err != nil {
		t.Fatal(err)
	}
	pkt := make([]byte, 12+40)
	_, _ = rand.Read(pkt)
	wire, err := state.wrapClient(pkt)
	if err != nil {
		t.Fatal(err)
	}
	if len(wire) != 5+len(pkt) || wire[0] != 0x17 || wire[1] != 3 || wire[2] != 3 || int(binary.BigEndian.Uint16(wire[3:5])) != len(pkt) {
		t.Fatalf("bad TLS look record: %x", wire[:5])
	}
	got, err := state.unwrapServer(wire)
	if err != nil || !bytes.Equal(got, pkt) {
		t.Fatalf("unwrap TLS record: %v", err)
	}
}

func TestViaOuterFrameParsing(t *testing.T) {
	outer := &viaOuter{recv: make(chan []byte, 4)}
	payload := []byte("inner-packet")
	// Bare STREAM frame with fields appended (FlagFields + length suffix).
	body := make([]byte, 7+len(payload))
	body[0] = 0x8f // STREAM with FlagFields
	binary.BigEndian.PutUint16(body[1:3], uint16(len(payload)))
	binary.BigEndian.PutUint32(body[3:7], viaChannel)
	copy(body[7:], payload)
	fields := []byte{0, 2, 1, 2}
	body = append(body, fields...)
	body = binary.BigEndian.AppendUint16(body, uint16(len(fields)))
	outer.handleFrame(body)
	if got := <-outer.recv; !bytes.Equal(got, payload) {
		t.Fatalf("bare stream frame: %q", got)
	}
	// FECDATA wrapping a channel-prefixed DATA frame.
	inner := make([]byte, 9+len(payload))
	inner[0] = 0x01
	binary.BigEndian.PutUint16(inner[1:3], uint16(2+len(payload)))
	binary.BigEndian.PutUint32(inner[3:7], 9)
	binary.BigEndian.PutUint16(inner[7:9], viaChannel)
	copy(inner[9:], payload)
	fec := make([]byte, 7+len(inner))
	fec[0] = 0x07
	copy(fec[7:], inner)
	outer.handleFrame(fec)
	if got := <-outer.recv; !bytes.Equal(got, payload) {
		t.Fatalf("FECDATA frame: %q", got)
	}
	// Another channel's payload must be ignored.
	other := make([]byte, 7+1)
	other[0] = 0x0f
	binary.BigEndian.PutUint16(other[1:3], 1)
	binary.BigEndian.PutUint32(other[3:7], viaChannel+1)
	other[7] = 'x'
	outer.handleFrame(other)
	select {
	case got := <-outer.recv:
		t.Fatalf("delivered wrong channel: %q", got)
	default:
	}
}
