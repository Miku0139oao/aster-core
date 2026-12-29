//go:build !no_tsubasa

package tsubasa

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/ecdh"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"testing"
	"time"

	"github.com/metacubex/mlkem"
	"golang.org/x/crypto/hkdf"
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
	msg := make([]byte, 4, 4+len(body))
	binary.BigEndian.PutUint32(msg, uint32(len(body))&0x00ffffff)
	msg[0] = 2 // handshake type: ServerHello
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
	ech := echOuterBody(7, bytes.Repeat([]byte{1}, 32), append(append([]byte(nil), nonce...), sealed...))
	payload, err := echOuterPayload(ech)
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
	if wire[0]&0x1f != 0x01 {
		t.Fatalf("short header reserved/key-phase/PN-length bits not fixed: %#x", wire[0])
	}
	wire2, err := shaper.wrapClient(pkt)
	if err != nil {
		t.Fatal(err)
	}
	if (wire[0]^wire2[0])&0x20 == 0 {
		t.Fatalf("spin bit did not toggle: %#x then %#x", wire[0], wire2[0])
	}
	// A server-to-client wire carries the same masked header without the
	// connection id and starts with its own short-header byte.
	mask := shaper.clientMask(pkt)
	serverWire := make([]byte, quicDataOverheadServer+len(pkt))
	serverWire[0] = quicShortHeaderByte(true)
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

func TestQuicTryFinishPartialStreamNoPanic(t *testing.T) {
	q := &quicLookHandshake{
		psk:       derivePSK("partial-stream-test"),
		x25519Pub: make([]byte, 32),
		crypto:    map[uint64][]byte{0: {2, 0, 0, 16}}, // declares 20 bytes, only 4 present
		hsRaw:     [][]byte{make([]byte, helloTailLen)},
		largest:   -1,
	}
	if keys, err := q.tryFinish(); keys != nil || err != nil {
		t.Fatalf("partial stream: keys=%v err=%v", keys, err)
	}
}

func TestQuicInitialForgedPNWindow(t *testing.T) {
	dcid := []byte{1, 2, 3, 4, 5, 6, 7, 8}
	secrets, err := deriveQuicInitialSecrets(dcid)
	if err != nil {
		t.Fatal(err)
	}
	pkt, err := buildQuicInitialPacket(secrets.server, dcid, nil, nil, 7, 0, []byte("payload"))
	if err != nil {
		t.Fatal(err)
	}
	pkt[len(pkt)-1] ^= 0x80 // corrupt the ciphertext tail/tag outside the HP sample
	largest := int64(-1)
	if _, _, err := openQuicInitialPacket(&secrets.server, pkt, &largest); err == nil {
		t.Fatal("accepted a forged Initial packet")
	}
	if largest != -1 {
		t.Fatalf("failed packet advanced largest to %d", largest)
	}
}

func TestQuicFrameParsing(t *testing.T) {
	// ACK_ECN (0x03) carries three trailing ECN counts before the CRYPTO frame.
	ackECN := []byte{0x03, 0x01, 0x00, 0x00, 0x00, 0x05, 0x06, 0x07, 0x06, 0x00, 0x03, 'a', 'b', 'c'}
	chunks := parseQuicCryptoFrames(ackECN)
	if len(chunks) != 1 || chunks[0].offset != 0 || string(chunks[0].data) != "abc" {
		t.Fatalf("ACK_ECN frames: %+v", chunks)
	}
	// 0x1c transport close has a Frame Type field; 0x1d application close does not.
	for _, tc := range []struct {
		name string
		in   []byte
	}{
		{"transport", []byte{0x1c, 0x0a, 0x1e, 0x03, 'x', 'y', 'z', 0x06, 0x00, 0x02, 'o', 'k'}},
		{"application", []byte{0x1d, 0x0a, 0x02, 'x', 'y', 0x06, 0x00, 0x02, 'o', 'k'}},
	} {
		chunks := parseQuicCryptoFrames(tc.in)
		if len(chunks) != 1 || chunks[0].offset != 0 || string(chunks[0].data) != "ok" {
			t.Fatalf("%s close frames: %+v", tc.name, chunks)
		}
	}
}

func TestQuicTransportParamsVarint(t *testing.T) {
	b := buildQUICTransportParams()
	params := make(map[uint64][]byte)
	for len(b) > 0 {
		id, n := readQuicVarint(b)
		if n == 0 {
			t.Fatalf("bad parameter id at %x", b)
		}
		b = b[n:]
		l, n := readQuicVarint(b)
		if n == 0 || l > uint64(len(b)-n) {
			t.Fatalf("bad parameter length at %x", b)
		}
		b = b[n:]
		params[id] = append([]byte(nil), b[:l]...)
		b = b[l:]
	}
	if string(params[0x3128]) != "ORIG" {
		t.Fatalf("missing 0x3128 parameter: %x", params)
	}
	if got, ok := params[0x0f]; !ok || len(got) != 0 {
		t.Fatalf("missing or non-empty initial_source_connection_id: %x", params)
	}
	if got := params[0x11]; !bytes.Equal(got, []byte{0, 0, 0, 1, 0, 0, 0, 1}) {
		t.Fatalf("unexpected 0x11 parameter: %x", got)
	}
	if got := params[0x08]; !bytes.Equal(got, []byte{0x40, 0x64}) {
		t.Fatalf("unexpected 0x08 parameter: %x", got)
	}
}

func TestLookTLSReceiveShortSegment(t *testing.T) {
	h := &tlsLookHandshake{}
	if keys, err := h.receive([]byte{0x16, 3, 3, 0}); keys != nil || err != nil {
		t.Fatalf("short segment: keys=%v err=%v", keys, err)
	}
}

func TestHybridRejectsServerWithoutStreams(t *testing.T) {
	psk := derivePSK("hybrid-caps-test")
	hi, err := newHybridInitiator(psk, clientCaps, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := hi.init(176 - echNonceLen); err != nil {
		t.Fatal(err)
	}
	ek, err := mlkem.NewEncapsulationKey768(hi.ek)
	if err != nil {
		t.Fatal(err)
	}
	_, ct := ek.Encapsulate()
	ephSPriv, err := ecdh.X25519().GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	ephS := ephSPriv.PublicKey().Bytes()
	ephC := hi.x25519.PublicKey().Bytes()
	reply := make([]byte, 12)
	binary.BigEndian.PutUint64(reply, uint64(time.Now().Unix()))
	binary.BigEndian.PutUint32(reply[8:], 42)
	reply = appendField(reply, fieldVersions, []byte{wireVersion})
	var capsRaw [8]byte
	binary.LittleEndian.PutUint64(capsRaw[:], capPQ|capKEM|capDatagrams)
	reply = appendField(reply, fieldCaps, capsRaw[:])
	aead, err := packetAEAD(psk, "tsubasa-handshake-v1|"+hybridLabel+"reply|", append(append([]byte(nil), ephC...), ephS...))
	if err != nil {
		t.Fatal(err)
	}
	nonce := make([]byte, 12)
	sealed := aead.Seal(nil, nonce, reply, append(append([]byte(nil), ephS...), ct...))
	if _, _, err := hi.finish(ephS, ct, nonce, sealed); !errors.Is(err, errNoStreams) {
		t.Fatalf("expected errNoStreams, got %v", err)
	}
}

func TestHandshakeFirstPathFailover(t *testing.T) {
	c1, p1 := net.Pipe()
	c2, p2 := net.Pipe()
	c3, p3 := net.Pipe()
	defer c1.Close()
	defer c2.Close()
	defer c3.Close()
	defer p1.Close()
	defer p2.Close()
	defer p3.Close()
	want := &sessionKeys{id: 7}
	paths, keys, err := handshakeFirstPath(context.Background(), []net.Conn{c1, c2, c3}, func(_ context.Context, conn net.Conn) (*sessionKeys, error) {
		if conn == c1 {
			return nil, errors.New("silent path")
		}
		return want, nil
	})
	if err != nil || keys != want || len(paths) != 2 || paths[0] != c2 || paths[1] != c3 {
		t.Fatalf("failover: paths=%d keys_ok=%v err=%v", len(paths), keys == want, err)
	}
	if _, err := c1.Write([]byte{1}); err == nil {
		t.Fatal("failed path was not closed")
	}
}

// hybridReplyWithoutStreams seals a hybrid reply for hi that authenticates but
// does not advertise capStreams. It returns the ServerHello key share
// (ML-KEM ciphertext || X25519 key), the reply nonce and the sealed reply.
func hybridReplyWithoutStreams(t *testing.T, hi *hybridInitiator, psk []byte) (keyShare, nonce, sealed []byte) {
	t.Helper()
	ek, err := mlkem.NewEncapsulationKey768(hi.ek)
	if err != nil {
		t.Fatal(err)
	}
	_, ct := ek.Encapsulate()
	ephSPriv, err := ecdh.X25519().GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	ephS := ephSPriv.PublicKey().Bytes()
	reply := make([]byte, 12)
	binary.BigEndian.PutUint64(reply, uint64(time.Now().Unix()))
	binary.BigEndian.PutUint32(reply[8:], 42)
	reply = appendField(reply, fieldVersions, []byte{wireVersion})
	var capsRaw [8]byte
	binary.LittleEndian.PutUint64(capsRaw[:], capPQ|capKEM|capDatagrams)
	reply = appendField(reply, fieldCaps, capsRaw[:])
	ephC := hi.x25519.PublicKey().Bytes()
	aead, err := packetAEAD(psk, "tsubasa-handshake-v1|"+hybridLabel+"reply|", append(append([]byte(nil), ephC...), ephS...))
	if err != nil {
		t.Fatal(err)
	}
	nonce = make([]byte, echNonceLen)
	sealed = aead.Seal(nil, nonce, reply, append(append([]byte(nil), ephS...), ct...))
	keyShare = append(append([]byte(nil), ct...), ephS...)
	return keyShare, nonce, sealed
}

func TestLookTLSReceiveSurfacesHybridError(t *testing.T) {
	psk := derivePSK("tls-look-reject-test")
	h, err := startTLSLookHandshake(psk, "www.example.org", nil, clientCaps)
	if err != nil {
		t.Fatal(err)
	}
	keyShare, nonce, sealed := hybridReplyWithoutStreams(t, h.hybrid, psk)
	sh := appendTLSRecord(nil, tlsRecHandshake, 0x0301, testServerHello(t, h.hello.sessionID, tlsSuiteAES128GCM, keyShare))
	tampered := append(append([]byte(nil), nonce...), sealed...)
	tampered[len(tampered)-1] ^= 1
	seg := append(append([]byte(nil), sh...), appendTLSRecord(nil, tlsRecAppData, 0x0303, tampered)...)
	// An unauthenticated candidate is not a semantic rejection: keep waiting.
	if sess, err := h.receive(seg); sess != nil || err != nil {
		t.Fatalf("tampered reply: sess=%v err=%v", sess, err)
	}
	seg = append(append([]byte(nil), sh...), appendTLSRecord(nil, tlsRecAppData, 0x0303, append(append([]byte(nil), nonce...), sealed...))...)
	if sess, err := h.receive(seg); sess != nil || !errors.Is(err, errNoStreams) {
		t.Fatalf("authenticated reply: sess=%v err=%v", sess, err)
	}
}

// buildLookHandshakePacket wraps payload in a QUIC Handshake long packet with
// header protection under hpBlock, matching parseServerHandshakePacket.
func buildLookHandshakePacket(hpBlock cipher.Block, payload []byte) []byte {
	const pnLen = 4
	length := appendQuicVarint(nil, uint64(pnLen+len(payload)))
	pkt := make([]byte, 0, 7+len(length)+pnLen+len(payload))
	pkt = append(pkt, 0xe3, 0, 0, 0, 1, 0, 0) // Handshake long header, empty DCID/SCID
	pkt = append(pkt, length...)
	pnOff := len(pkt)
	pkt = append(pkt, 0, 0, 0, 0)
	pkt = append(pkt, payload...)
	mask := quicHeaderMask(hpBlock, pkt[pnOff+4:pnOff+20])
	pkt[0] ^= mask[0] & 0x0f
	for j := 0; j < pnLen; j++ {
		pkt[pnOff+j] ^= mask[j+1]
	}
	return pkt
}

func TestQuicOpenServerReplySurfacesHybridError(t *testing.T) {
	psk := derivePSK("quic-look-reject-test")
	q, err := startQuicLookHandshake(psk, "www.example.org", nil, clientCaps)
	if err != nil {
		t.Fatal(err)
	}
	keyShare, nonce, sealed := hybridReplyWithoutStreams(t, q.hybrid, psk)
	ephS := keyShare[kemCipherLen:]
	hpKey := make([]byte, 16)
	hpInfo := append(append([]byte("tsubasa handshake hp|"), q.x25519Pub...), ephS...)
	if _, err := io.ReadFull(hkdf.Expand(sha256.New, psk, hpInfo), hpKey); err != nil {
		t.Fatal(err)
	}
	hpBlock, err := aes.NewCipher(hpKey)
	if err != nil {
		t.Fatal(err)
	}
	body := append(append(append([]byte(nil), nonce...), sealed...), make([]byte, helloTailLen)...)
	tampered := append([]byte(nil), body...)
	tampered[echNonceLen+len(sealed)-1] ^= 1
	q.hsRaw = [][]byte{buildLookHandshakePacket(hpBlock, tampered)}
	// An unauthenticated candidate is not a semantic rejection: keep waiting.
	if sess, err := q.openServerReply(keyShare); sess != nil || err != nil {
		t.Fatalf("tampered reply: sess=%v err=%v", sess, err)
	}
	q.hsRaw = [][]byte{buildLookHandshakePacket(hpBlock, body)}
	if sess, err := q.openServerReply(keyShare); sess != nil || !errors.Is(err, errNoStreams) {
		t.Fatalf("authenticated reply: sess=%v err=%v", sess, err)
	}
}
