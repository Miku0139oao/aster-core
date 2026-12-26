//go:build !no_tsubasa

package tsubasa

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"time"

	N "github.com/Miku0139oao/aster-core/common/net"

	"golang.org/x/crypto/hkdf"
)

// QUIC initial salts and constants from RFC 9001.
var quicInitialSalt = []byte{
	0x38, 0x76, 0x2c, 0xf7, 0xf5, 0x59, 0x34, 0xb3, 0x4d, 0x17,
	0x9a, 0xe6, 0xa4, 0xc8, 0x0c, 0xad, 0xcc, 0xbb, 0x7f, 0x0a,
}

const (
	quicDatagramSize = 1250
	quicHelloMax     = 8 << 10
	helloTailLen     = 64
)

type quicInitialKeys struct {
	aead cipher.AEAD
	iv   [12]byte
	hp   cipher.Block
}

type quicInitialSecrets struct {
	client quicInitialKeys
	server quicInitialKeys
}

func quicExpandLabel(secret []byte, label string, length int) ([]byte, error) {
	full := "tls13 " + label
	if len(full) > 255 || length > 0xffff {
		return nil, errors.New("tsubasa: QUIC HKDF label out of range")
	}
	info := make([]byte, 0, 2+1+len(full)+1)
	info = binary.BigEndian.AppendUint16(info, uint16(length))
	info = append(info, byte(len(full)))
	info = append(info, full...)
	info = append(info, 0)
	out := make([]byte, length)
	r := hkdf.Expand(sha256.New, secret, info)
	if _, err := io.ReadFull(r, out); err != nil {
		return nil, err
	}
	return out, nil
}

func quicInitialKeysFor(secret []byte, label string) (quicInitialKeys, error) {
	var k quicInitialKeys
	dir, err := quicExpandLabel(secret, label, 32)
	if err != nil {
		return k, err
	}
	key, err := quicExpandLabel(dir, "quic key", 16)
	if err != nil {
		return k, err
	}
	iv, err := quicExpandLabel(dir, "quic iv", 12)
	if err != nil {
		return k, err
	}
	hp, err := quicExpandLabel(dir, "quic hp", 16)
	if err != nil {
		return k, err
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return k, err
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return k, err
	}
	hpBlock, err := aes.NewCipher(hp)
	if err != nil {
		return k, err
	}
	k.aead, k.hp = aead, hpBlock
	copy(k.iv[:], iv)
	return k, nil
}

func deriveQuicInitialSecrets(dcid []byte) (quicInitialSecrets, error) {
	var out quicInitialSecrets
	secret := hkdf.Extract(sha256.New, dcid, quicInitialSalt)
	var err error
	if out.client, err = quicInitialKeysFor(secret, "client in"); err != nil {
		return out, err
	}
	if out.server, err = quicInitialKeysFor(secret, "server in"); err != nil {
		return out, err
	}
	return out, nil
}

func quicNonce(iv *[12]byte, pn uint64) [12]byte {
	n := *iv
	var pb [8]byte
	binary.BigEndian.PutUint64(pb[:], pn)
	for i := range pb {
		n[4+i] ^= pb[i]
	}
	return n
}

func quicHeaderMask(hp cipher.Block, sample []byte) [5]byte {
	var out [16]byte
	hp.Encrypt(out[:], sample[:16])
	var mask [5]byte
	copy(mask[:], out[:5])
	return mask
}

func appendQuicVarint(b []byte, v uint64) []byte {
	switch {
	case v < 1<<6:
		return append(b, byte(v))
	case v < 1<<14:
		return append(b, 0x40|byte(v>>8), byte(v))
	case v < 1<<30:
		return append(b, 0x80|byte(v>>24), byte(v>>16), byte(v>>8), byte(v))
	default:
		return append(b, 0xc0|byte(v>>56), byte(v>>48), byte(v>>40), byte(v>>32), byte(v>>24), byte(v>>16), byte(v>>8), byte(v))
	}
}

func appendQuicVarint2(b []byte, v uint64) []byte {
	return append(b, 0x40|byte(v>>8), byte(v))
}

func readQuicVarint(b []byte) (uint64, int) {
	if len(b) == 0 {
		return 0, 0
	}
	n := 1 << (b[0] >> 6)
	if len(b) < n {
		return 0, 0
	}
	v := uint64(b[0] & 0x3f)
	for i := 1; i < n; i++ {
		v = v<<8 | uint64(b[i])
	}
	return v, n
}

// buildQuicInitialPacket seals one Initial packet whose payload is padded to
// fill a 1250-byte datagram.
func buildQuicInitialPacket(keys quicInitialKeys, dcid, scid, token []byte, pn uint64, cryptoOffset uint64, data []byte) ([]byte, error) {
	const pnLen = 1
	hdrLen := 1 + 4 + 1 + len(dcid) + 1 + len(scid) + 1 + 2 + pnLen
	payloadLen := quicDatagramSize - hdrLen - keys.aead.Overhead()
	if len(dcid) > 20 || len(scid) > 20 || payloadLen <= 0 {
		return nil, errors.New("tsubasa: invalid QUIC initial parameters")
	}
	// CRYPTO frame header, then data, then PADDING to the datagram's end.
	frameHead := []byte{0x06}
	frameHead = appendQuicVarint(frameHead, cryptoOffset)
	frameHead = appendQuicVarint(frameHead, uint64(len(data)))
	if len(frameHead)+len(data) > payloadLen {
		return nil, errors.New("tsubasa: QUIC initial chunk too large")
	}
	payload := make([]byte, payloadLen)
	n := copy(payload, frameHead)
	n += copy(payload[n:], data)
	// remaining bytes are PADDING (0x00).
	_ = n

	hdr := []byte{0xc0 | (pnLen - 1), 0, 0, 0, 1}
	hdr = append(hdr, byte(len(dcid)))
	hdr = append(hdr, dcid...)
	hdr = append(hdr, byte(len(scid)))
	hdr = append(hdr, scid...)
	hdr = appendQuicVarint(hdr, uint64(len(token)))
	hdr = append(hdr, token...)
	hdr = appendQuicVarint2(hdr, uint64(pnLen+len(payload)+keys.aead.Overhead()))
	pnOff := len(hdr)
	hdr = append(hdr, byte(pn&0xff))
	nonce := quicNonce(&keys.iv, pn)
	packet := make([]byte, len(hdr), len(hdr)+len(payload)+keys.aead.Overhead())
	copy(packet, hdr)
	packet = keys.aead.Seal(packet, nonce[:], payload, hdr)
	mask := quicHeaderMask(keys.hp, packet[pnOff+4:pnOff+20])
	packet[0] ^= mask[0] & 0x0f
	for i := 0; i < pnLen; i++ {
		packet[pnOff+i] ^= mask[1+i]
	}
	if len(packet) != quicDatagramSize {
		return nil, fmt.Errorf("tsubasa: QUIC initial datagram size %d", len(packet))
	}
	return packet, nil
}

// assembleQuicClientFlight splits hello into CRYPTO frames across 1250-byte
// Initial datagrams.
func assembleQuicClientFlight(keys quicInitialSecrets, dcid, hello []byte, firstPN uint64) ([][]byte, error) {
	const pnLen = 1
	hdrLen := 1 + 4 + 1 + len(dcid) + 1 + 0 + 1 + 2 + pnLen
	payloadLen := quicDatagramSize - hdrLen - keys.client.aead.Overhead()
	var out [][]byte
	pn := firstPN
	for off := 0; off < len(hello); {
		// Worst-case varint widths here are small (offset < 8 KiB, len < 1250).
		maxChunk := payloadLen - 1 - 3 - 3
		if maxChunk <= 0 {
			return nil, errors.New("tsubasa: QUIC initial datagram too small")
		}
		chunk := min(maxChunk, len(hello)-off)
		// Shrink if the actual varint widths make the frame exceed payloadLen.
		for {
			frameLen := 1 + len(appendQuicVarint(nil, uint64(off))) + len(appendQuicVarint(nil, uint64(chunk))) + chunk
			if frameLen <= payloadLen {
				break
			}
			chunk--
			if chunk <= 0 {
				return nil, errors.New("tsubasa: cannot fit ClientHello chunk")
			}
		}
		pkt, err := buildQuicInitialPacket(keys.client, dcid, nil, nil, pn&0xff, uint64(off), hello[off:off+chunk])
		if err != nil {
			return nil, err
		}
		out = append(out, pkt)
		pn++
		off += chunk
	}
	if len(out) == 0 {
		// Always send at least one datagram.
		pkt, err := buildQuicInitialPacket(keys.client, dcid, nil, nil, pn&0xff, 0, hello)
		if err != nil {
			return nil, err
		}
		out = append(out, pkt)
	}
	if len(out) == 1 {
		// A browser's ClientHello needs two datagrams; keep the shape even if a
		// future hello were to fit in one.
		pkt, err := buildQuicInitialPacket(keys.client, dcid, nil, nil, (pn+1)&0xff, uint64(len(hello)), nil)
		if err != nil {
			return nil, err
		}
		out = append(out, pkt)
	}
	return out, nil
}

type quicLongPacket struct {
	typ   byte // 0 Initial, 1 0-RTT, 2 Handshake, 3 Retry
	dcid  []byte
	scid  []byte
	pnOff int
	end   int
}

func parseQuicLongPacket(b []byte) (quicLongPacket, error) {
	var q quicLongPacket
	if len(b) < 7 || b[0]&0x80 == 0 {
		return q, errors.New("tsubasa: not a QUIC long header")
	}
	if binary.BigEndian.Uint32(b[1:5]) != 1 {
		return q, errors.New("tsubasa: unexpected QUIC version")
	}
	q.typ = (b[0] >> 4) & 0x03
	p := 5
	if p >= len(b) {
		return q, errors.New("tsubasa: short QUIC header")
	}
	dl := int(b[p])
	p++
	if dl > 20 || p+dl > len(b) {
		return q, errors.New("tsubasa: bad QUIC DCID")
	}
	q.dcid = b[p : p+dl]
	p += dl
	if p >= len(b) {
		return q, errors.New("tsubasa: short QUIC header")
	}
	sl := int(b[p])
	p++
	if sl > 20 || p+sl > len(b) {
		return q, errors.New("tsubasa: bad QUIC SCID")
	}
	q.scid = b[p : p+sl]
	p += sl
	if q.typ == 0 || q.typ == 1 {
		tokLen, n := readQuicVarint(b[p:])
		if n == 0 || tokLen > uint64(len(b)-p-n) {
			return q, errors.New("tsubasa: bad QUIC token")
		}
		p += n + int(tokLen)
	}
	if q.typ == 3 { // Retry consumes the rest
		q.end = len(b)
		return q, nil
	}
	length, n := readQuicVarint(b[p:])
	if n == 0 {
		return q, errors.New("tsubasa: bad QUIC length")
	}
	p += n
	q.pnOff = p
	if length > uint64(len(b)-p) || length < 4+16 {
		return q, errors.New("tsubasa: truncated QUIC packet")
	}
	q.end = p + int(length)
	return q, nil
}

func decodeQuicPN(largest int64, truncated uint64, bits int) uint64 {
	expected := uint64(largest + 1)
	win := uint64(1) << bits
	hwin := win / 2
	mask := win - 1
	candidate := (expected &^ mask) | truncated
	if candidate+hwin <= expected && candidate < (1<<62)-win {
		return candidate + win
	}
	if candidate > expected+hwin && candidate >= win {
		return candidate - win
	}
	return candidate
}

func openQuicInitialPacket(keys *quicInitialKeys, raw []byte, largest *int64) (payload []byte, info quicLongPacket, err error) {
	info, err = parseQuicLongPacket(raw)
	if err != nil || info.typ != 0 {
		return nil, info, errors.New("tsubasa: not an Initial packet")
	}
	if info.pnOff+4+16 > len(raw) {
		return nil, info, errors.New("tsubasa: short Initial packet")
	}
	mask := quicHeaderMask(keys.hp, raw[info.pnOff+4:info.pnOff+20])
	first := raw[0] ^ (mask[0] & 0x0f)
	pnLen := int(first&0x03) + 1
	if info.pnOff+pnLen > info.end {
		return nil, info, errors.New("tsubasa: bad Initial packet number")
	}
	hdr := make([]byte, info.pnOff+pnLen)
	copy(hdr, raw[:info.pnOff+pnLen])
	hdr[0] = first
	var truncated uint64
	for i := 0; i < pnLen; i++ {
		b := raw[info.pnOff+i] ^ mask[1+i]
		hdr[info.pnOff+i] = b
		truncated = truncated<<8 | uint64(b)
	}
	pn := decodeQuicPN(*largest, truncated, pnLen*8)
	nonce := quicNonce(&keys.iv, pn)
	payload, err = keys.aead.Open(nil, nonce[:], raw[info.pnOff+pnLen:info.end], hdr)
	if err != nil {
		return nil, info, errors.New("tsubasa: QUIC Initial decryption failed")
	}
	// Only advance after authentication so forged packets cannot move the PN window.
	if int64(pn) > *largest {
		*largest = int64(pn)
	}
	return payload, info, nil
}

type quicCryptoChunk struct {
	offset uint64
	data   []byte
}

// parseQuicCryptoFrames extracts CRYPTO frames from a QUIC Initial payload.
// Unknown or non-Initial frames end the scan without discarding earlier data.
func parseQuicCryptoFrames(payload []byte) []quicCryptoChunk {
	var out []quicCryptoChunk
	p := 0
	next := func() (uint64, bool) {
		v, n := readQuicVarint(payload[p:])
		if n == 0 {
			return 0, false
		}
		p += n
		return v, true
	}
	for p < len(payload) {
		typ, ok := next()
		if !ok {
			break
		}
		switch typ {
		case 0x00: // PADDING
			continue
		case 0x01: // PING
			continue
		case 0x02, 0x03: // ACK / ACK_ECN
			if _, ok = next(); !ok {
				return out
			}
			if _, ok = next(); !ok {
				return out
			}
			rangeCount, ok2 := next()
			if !ok2 || rangeCount > 1024 {
				return out
			}
			if _, ok = next(); !ok {
				return out
			}
			for i := uint64(0); i < rangeCount; i++ {
				if _, ok = next(); !ok {
					return out
				}
				if _, ok = next(); !ok {
					return out
				}
			}
			if typ == 0x03 { // ECT0 Count, ECT1 Count, ECN-CE Count
				for i := 0; i < 3; i++ {
					if _, ok = next(); !ok {
						return out
					}
				}
			}
		case 0x06: // CRYPTO
			off, ok1 := next()
			l, ok2 := next()
			if !ok1 || !ok2 || l > uint64(len(payload)-p) {
				return out
			}
			out = append(out, quicCryptoChunk{offset: off, data: append([]byte(nil), payload[p:p+int(l)]...)})
			p += int(l)
		case 0x07: // NEW_TOKEN
			l, ok := next()
			if !ok || l > uint64(len(payload)-p) {
				return out
			}
			p += int(l)
		case 0x1c, 0x1d: // CONNECTION_CLOSE
			if _, ok = next(); !ok {
				return out
			}
			if typ == 0x1c {
				if _, ok = next(); !ok {
					return out
				}
			}
			l, ok := next()
			if !ok || l > uint64(len(payload)-p) {
				return out
			}
			p += int(l)
		default:
			return out
		}
	}
	return out
}

// parseServerHandshakePacket unprotects the header of a Handshake packet
// carrying the sealed hybrid reply. The payload is not QUIC-encrypted; it is
// nonce || sealed || 64-byte masked ServerHello tail.
func parseServerHandshakePacket(hp cipher.Block, raw []byte) (payload []byte, ok bool) {
	info, err := parseQuicLongPacket(raw)
	if err != nil || info.typ != 2 || info.end != len(raw) || info.pnOff+20 > len(raw) {
		return nil, false
	}
	mask := quicHeaderMask(hp, raw[info.pnOff+4:info.pnOff+20])
	first := raw[0] ^ (mask[0] & 0x0f)
	if (first & 0x03) != 3 { // reply packets use a four-byte packet number
		return nil, false
	}
	var pn [4]byte
	for i := range pn {
		pn[i] = raw[info.pnOff+i] ^ mask[1+i]
	}
	if binary.BigEndian.Uint32(pn[:]) != 0 {
		return nil, false
	}
	return raw[info.pnOff+4 : info.end], true
}

type quicLookHandshake struct {
	psk       []byte
	dcid      []byte
	hello     *lookClientHello
	hybrid    *hybridInitiator
	x25519Pub []byte
	nextPN    uint64
	server    quicInitialKeys

	initRaw [][]byte
	hsRaw   [][]byte
	crypto  map[uint64][]byte
	largest int64
}

// startQuicLookHandshake builds the first flight and returns the state needed
// to consume the server's answer and resend the flight.
func startQuicLookHandshake(psk []byte, serverName string, path *pathJoin, announce uint64) (*quicLookHandshake, error) {
	hi, err := newHybridInitiator(psk, announce, path)
	if err != nil {
		return nil, err
	}
	const payloadLen = 176
	nonce, sealed, err := hi.init(payloadLen - echNonceLen)
	if err != nil {
		return nil, err
	}
	payload := append(append([]byte(nil), nonce...), sealed...)
	var encKey [32]byte
	var cfgID [1]byte
	if _, err := rand.Read(encKey[:]); err != nil {
		return nil, err
	}
	if _, err := rand.Read(cfgID[:]); err != nil {
		return nil, err
	}
	echPayload := buildECHBody(cfgID[0], encKey[:], payload)
	hybridKey := append(append([]byte(nil), hi.ek...), hi.x25519.PublicKey().Bytes()...)
	ch, err := buildLookClientHello(nil, serverName, hybridKey, hi.x25519.PublicKey().Bytes(), echPayload, buildQUICTransportParams())
	if err != nil {
		return nil, err
	}
	var dcid [8]byte
	if _, err := rand.Read(dcid[:]); err != nil {
		return nil, err
	}
	secrets, err := deriveQuicInitialSecrets(dcid[:])
	if err != nil {
		return nil, err
	}
	return &quicLookHandshake{
		psk: psk, dcid: dcid[:], hello: ch, hybrid: hi,
		x25519Pub: hi.x25519.PublicKey().Bytes(), nextPN: 1,
		server: secrets.server, crypto: make(map[uint64][]byte), largest: -1,
	}, nil
}

func (q *quicLookHandshake) resend() ([][]byte, error) {
	secrets, err := deriveQuicInitialSecrets(q.dcid)
	if err != nil {
		return nil, err
	}
	flight, err := assembleQuicClientFlight(secrets, q.dcid, q.hello.raw, q.nextPN)
	if err != nil {
		return nil, err
	}
	q.nextPN += uint64(len(flight))
	return flight, nil
}

func appendUniquePacket(list [][]byte, pkt []byte, limit int) [][]byte {
	for _, old := range list {
		if string(old) == string(pkt) {
			return list
		}
	}
	if len(list) >= limit {
		list = list[1:]
	}
	return append(list, append([]byte(nil), pkt...))
}

func (q *quicLookHandshake) receiveDatagram(d []byte) {
	for len(d) > 0 {
		if d[0]&0x80 == 0 {
			break // short header packets are not part of the handshake answer
		}
		info, err := parseQuicLongPacket(d)
		if err != nil {
			break
		}
		pkt := d[:info.end]
		switch info.typ {
		case 0:
			q.initRaw = appendUniquePacket(q.initRaw, pkt, 8)
		case 2:
			q.hsRaw = appendUniquePacket(q.hsRaw, pkt, 16)
		}
		d = d[info.end:]
	}
}

func (q *quicLookHandshake) cryptoStream() []byte {
	var out []byte
	var off uint64
	for {
		c, ok := q.crypto[off]
		if !ok || len(c) == 0 {
			break
		}
		out = append(out, c...)
		off += uint64(len(c))
		if off > quicHelloMax {
			break
		}
	}
	return out
}

func (q *quicLookHandshake) consumeInitials() {
	for _, raw := range q.initRaw {
		payload, _, err := openQuicInitialPacket(&q.server, raw, &q.largest)
		if err != nil {
			continue
		}
		for _, c := range parseQuicCryptoFrames(payload) {
			if c.offset > quicHelloMax {
				continue
			}
			if _, exists := q.crypto[c.offset]; !exists {
				q.crypto[c.offset] = c.data
			}
		}
	}
}

// tryFinish returns a session once both the ServerHello and reply have
// arrived and authenticate. Nil,nil means more packets are needed.
func (q *quicLookHandshake) tryFinish() (*sessionKeys, error) {
	q.consumeInitials()
	stream := q.cryptoStream()
	if len(stream) < 4 || stream[0] != 2 {
		return nil, nil
	}
	need := tlsHandshakeMessageLen(stream)
	if need < 4 || need > quicHelloMax {
		return nil, nil
	}
	missing := need - len(stream)
	if missing > helloTailLen {
		return nil, nil
	}
	if missing < 0 {
		missing = 0
	}
	var tailMask []byte
	if missing > 0 {
		mask := make([]byte, helloTailLen)
		info := append([]byte("tsubasa hello tail|"), q.x25519Pub...)
		if _, err := io.ReadFull(hkdf.Expand(sha256.New, q.psk, info), mask); err != nil {
			return nil, err
		}
		tailMask = mask
	}
	for _, hsRaw := range q.hsRaw {
		if missing > 0 && len(hsRaw) < helloTailLen {
			continue
		}
		var hello []byte
		if missing == 0 {
			hello = append([]byte(nil), stream[:need]...)
		} else {
			hello = append([]byte(nil), stream...)
			for i := helloTailLen - missing; i < helloTailLen; i++ {
				hello = append(hello, hsRaw[len(hsRaw)-helloTailLen+i]^tailMask[i])
			}
		}
		if len(hello) != need {
			continue
		}
		_, keyShare, err := parseLookServerHello(hello, q.hello)
		if err != nil || len(keyShare) != kemCipherLen+32 {
			continue
		}
		ct, ephS := keyShare[:kemCipherLen], keyShare[kemCipherLen:]
		hpKey := make([]byte, 16)
		hpInfo := append(append([]byte("tsubasa handshake hp|"), q.x25519Pub...), ephS...)
		if _, err := io.ReadFull(hkdf.Expand(sha256.New, q.psk, hpInfo), hpKey); err != nil {
			return nil, err
		}
		hpBlock, err := aes.NewCipher(hpKey)
		if err != nil {
			return nil, err
		}
		for _, hs := range q.hsRaw {
			body, ok := parseServerHandshakePacket(hpBlock, hs)
			if !ok || len(body) < echNonceLen+28+helloTailLen {
				continue
			}
			body = body[:len(body)-helloTailLen]
			sess, _, err := q.hybrid.finish(ephS, ct, body[:echNonceLen], body[echNonceLen:])
			if err != nil {
				continue
			}
			return sess, nil
		}
	}
	return nil, nil
}

// lookQuicHandshake runs the QUIC look handshake over conn and returns the
// session keys. path, when non-nil, opens a further path of session sid.
func lookQuicHandshake(ctx context.Context, conn net.Conn, psk []byte, serverName string, path *pathJoin) (*sessionKeys, error) {
	return lookQuicHandshakeCaps(ctx, conn, psk, serverName, path, clientCaps)
}

func lookQuicHandshakeCaps(ctx context.Context, conn net.Conn, psk []byte, serverName string, path *pathJoin, announce uint64) (_ *sessionKeys, err error) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	defer N.SetupContextForConn(ctx, conn)(&err)

	state, err := startQuicLookHandshake(psk, serverName, path, announce)
	if err != nil {
		return nil, err
	}
	flight, err := state.resend()
	if err != nil {
		return nil, err
	}
	buf := make([]byte, 65535)
	wait := 300 * time.Millisecond
	for {
		for _, datagram := range flight {
			if _, err := conn.Write(datagram); err != nil {
				return nil, err
			}
		}
		deadline := time.Now().Add(wait)
		if d, ok := ctx.Deadline(); ok && d.Before(deadline) {
			deadline = d
		}
		if err := conn.SetReadDeadline(deadline); err != nil {
			return nil, err
		}
		for {
			n, err := conn.Read(buf)
			if err != nil {
				if ne, ok := err.(net.Error); ok && ne.Timeout() {
					break
				}
				if ctx.Err() != nil {
					return nil, ctx.Err()
				}
				if errors.Is(err, os.ErrDeadlineExceeded) {
					break
				}
				return nil, err
			}
			state.receiveDatagram(buf[:n])
			if sess, err := state.tryFinish(); err != nil {
				return nil, err
			} else if sess != nil {
				_ = conn.SetReadDeadline(time.Time{})
				return sess, nil
			}
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		wait *= 2
		if wait > 5*time.Second {
			wait = 5 * time.Second
		}
		flight, err = state.resend()
		if err != nil {
			return nil, err
		}
	}
}

// lookQuicShaper wraps and unwraps data packets in the QUIC short-header look.
type lookQuicShaper struct {
	hpBlock  cipher.Block
	cidBlock cipher.Block
	sid      uint32
}

func newLookQuicShaper(psk []byte, sid uint32) (*lookQuicShaper, error) {
	hpKey := make([]byte, 16)
	if _, err := io.ReadFull(hkdf.Expand(sha256.New, psk, []byte("tsubasa quic data hp v1")), hpKey); err != nil {
		return nil, err
	}
	cidKey := make([]byte, 16)
	if _, err := io.ReadFull(hkdf.Expand(sha256.New, psk, []byte("tsubasa quic data cid v1")), cidKey); err != nil {
		return nil, err
	}
	hp, err := aes.NewCipher(hpKey)
	if err != nil {
		return nil, err
	}
	cid, err := aes.NewCipher(cidKey)
	if err != nil {
		return nil, err
	}
	return &lookQuicShaper{hpBlock: hp, cidBlock: cid, sid: sid}, nil
}

const (
	quicDataOverheadClient = 9 // first byte + 8-byte connection id
	quicDataOverheadServer = 1
)

func (l *lookQuicShaper) connID(pathByte byte) [8]byte {
	var in, out [16]byte
	binary.BigEndian.PutUint32(in[:4], l.sid)
	in[4] = pathByte & 0x7f
	l.cidBlock.Encrypt(out[:], in[:])
	var id [8]byte
	copy(id[:], out[:8])
	return id
}

func (l *lookQuicShaper) clientMask(pkt []byte) [16]byte {
	var out [16]byte
	l.hpBlock.Encrypt(out[:], pkt[12:28])
	return out
}

func (l *lookQuicShaper) wrapClient(pkt []byte) ([]byte, error) {
	if len(pkt) < 12+16 {
		return nil, errors.New("tsubasa: short session packet for QUIC look")
	}
	mask := l.clientMask(pkt)
	out := make([]byte, quicDataOverheadClient+len(pkt))
	pathByte := byte(0)
	if len(pkt) > 4 {
		pathByte = pkt[4]
	}
	id := l.connID(pathByte)
	copy(out[1:9], id[:])
	copy(out[9:21], pkt[:12])
	for i := 0; i < 12; i++ {
		out[9+i] ^= mask[i]
	}
	copy(out[21:], pkt[12:])
	out[0] = 0x40 | (mask[12] & 0x3f)
	return out, nil
}

func (l *lookQuicShaper) unwrapServer(wire []byte) ([]byte, error) {
	if len(wire) < quicDataOverheadServer+12+16 || wire[0]&0xc0 != 0x40 {
		return nil, errors.New("tsubasa: not a QUIC look data packet")
	}
	var out [16]byte
	l.hpBlock.Encrypt(out[:], wire[1+12:1+12+16])
	pkt := make([]byte, 12+len(wire)-(1+12))
	for i := 0; i < 12; i++ {
		pkt[i] = wire[1+i] ^ out[i]
	}
	copy(pkt[12:], wire[1+12:])
	return pkt, nil
}
