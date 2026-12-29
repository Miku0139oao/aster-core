//go:build !no_tsubasa

package tsubasa

import (
	"bytes"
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
	"slices"
	"sync/atomic"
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

// quicExpandLabel 依 RFC 8446 §7.1 的 HKDF-Expand-Label 展開：前綴 "tls13 "、
// 空 context，info = length u16 || label<7..255> || 0。
func quicExpandLabel(base []byte, name string, n int) ([]byte, error) {
	const prefix = "tls13 "
	if len(prefix)+len(name) > 255 || n > 0xffff {
		return nil, errors.New("tsubasa: QUIC HKDF label out of range")
	}
	info := make([]byte, 2+1+len(prefix)+len(name)+1)
	info[0] = byte(n >> 8)
	info[1] = byte(n)
	info[2] = byte(len(prefix) + len(name))
	at := 3 + copy(info[3:], prefix)
	copy(info[at:], name)
	// info 最後一 byte 是空的 context，保持零值。
	out := make([]byte, n)
	if _, err := io.ReadFull(hkdf.Expand(sha256.New, base, info), out); err != nil {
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
	nonce := *iv
	var tail [8]byte
	binary.BigEndian.PutUint64(tail[:], pn)
	for i, b := range tail {
		nonce[4+i] ^= b
	}
	return nonce
}

func quicHeaderMask(hp cipher.Block, sample []byte) [5]byte {
	block := [16]byte{}
	hp.Encrypt(block[:], sample[:16])
	return [5]byte(block[:5])
}

// appendQuicVarint 依 RFC 9000 §16 編碼：前兩 bit 標示長度，剩餘位元放值。
func appendQuicVarint(dst []byte, v uint64) []byte {
	size, prefix := 8, byte(0xc0)
	if v < 1<<6 {
		size, prefix = 1, 0x00
	} else if v < 1<<14 {
		size, prefix = 2, 0x40
	} else if v < 1<<30 {
		size, prefix = 4, 0x80
	}
	var buf [8]byte
	binary.BigEndian.PutUint64(buf[:], v)
	buf[8-size] |= prefix
	return append(dst, buf[8-size:]...)
}

func appendQuicVarint2(dst []byte, v uint64) []byte {
	var two [2]byte
	binary.BigEndian.PutUint16(two[:], uint16(v)|0x4000)
	return append(dst, two[:]...)
}

// readQuicVarint 依 RFC 9000 §16 讀 QUIC varint：首 byte 高兩位元決定長度。
func readQuicVarint(data []byte) (uint64, int) {
	if len(data) == 0 {
		return 0, 0
	}
	switch data[0] >> 6 {
	case 0:
		return uint64(data[0]), 1
	case 1:
		if len(data) < 2 {
			return 0, 0
		}
		return uint64(binary.BigEndian.Uint16(data)) & 0x3fff, 2
	case 2:
		if len(data) < 4 {
			return 0, 0
		}
		return uint64(binary.BigEndian.Uint32(data)) & 0x3fffffff, 4
	default:
		if len(data) < 8 {
			return 0, 0
		}
		return binary.BigEndian.Uint64(data) & 0x3fffffffffffffff, 8
	}
}

// quicInitialHeader 組出 QUIC v1 Initial 長標頭（尚未遮蔽）：first byte、
// 版本、DCID/SCID、token、length 與 1-byte packet number。
func quicInitialHeader(dcid, scid, token []byte, pn uint64, length int) []byte {
	// 各欄位依 RFC 9000 §17 的順序排好再一次接起來。
	fields := [][]byte{
		{0xc0, 0, 0, 0, 1}, // 長標頭 | Initial | 版本 1
		{byte(len(dcid))},
		dcid,
		{byte(len(scid))},
		scid,
		appendQuicVarint(nil, uint64(len(token))), token,
		appendQuicVarint2(nil, uint64(length)),
		{byte(pn)},
	}
	total := 0
	for _, f := range fields {
		total += len(f)
	}
	out := make([]byte, 0, total)
	for _, f := range fields {
		out = append(out, f...)
	}
	return out
}

// buildQuicInitialPacket seals one Initial packet whose payload is padded to
// fill a 1250-byte datagram.
func buildQuicInitialPacket(keys quicInitialKeys, dcid, scid, token []byte, pn uint64, cryptoOffset uint64, data []byte) ([]byte, error) {
	const pnLen = 1
	hdrLen := 5 + 1 + len(dcid) + 1 + len(scid) + 1 + 2 + pnLen
	payloadLen := quicDatagramSize - hdrLen - keys.aead.Overhead()
	if len(dcid) > 20 || len(scid) > 20 || payloadLen <= 0 {
		return nil, errors.New("tsubasa: invalid QUIC initial parameters")
	}
	// CRYPTO frame header, then data, then PADDING to the datagram's end.
	head := appendQuicVarint(appendQuicVarint([]byte{0x06}, cryptoOffset), uint64(len(data)))
	if len(head)+len(data) > payloadLen {
		return nil, errors.New("tsubasa: QUIC initial chunk too large")
	}
	payload := make([]byte, payloadLen)
	copy(payload, head)
	copy(payload[len(head):], data)

	hdr := quicInitialHeader(dcid, scid, token, pn, pnLen+len(payload)+keys.aead.Overhead())
	pnOff := len(hdr) - pnLen
	nonce := quicNonce(&keys.iv, pn)
	packet := make([]byte, len(hdr)+len(payload)+keys.aead.Overhead())
	copy(packet, hdr)
	packet = packet[:len(hdr)]
	packet = keys.aead.Seal(packet, nonce[:], payload, hdr)
	mask := quicHeaderMask(keys.hp, packet[pnOff+4:pnOff+20])
	packet[0] ^= mask[0] & 0x0f
	packet[pnOff] ^= mask[1]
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

// quicHeaderCursor 逐欄位走過 QUIC 封包標頭。
type quicHeaderCursor struct {
	raw []byte
	at  int
}

func (c *quicHeaderCursor) bytes(n int) ([]byte, bool) {
	if n < 0 || n > len(c.raw)-c.at {
		return nil, false
	}
	part := c.raw[c.at : c.at+n]
	c.at += n
	return part, true
}

// lenByte 讀一個長度前綴的 u8，再取出其後最多 max 個 byte 的內容。
func (c *quicHeaderCursor) lenByte(max int) ([]byte, bool) {
	l, ok := c.bytes(1)
	if !ok || int(l[0]) > max {
		return nil, false
	}
	return c.bytes(int(l[0]))
}

func (c *quicHeaderCursor) varint() (uint64, bool) {
	v, n := readQuicVarint(c.raw[c.at:])
	if n == 0 {
		return 0, false
	}
	c.at += n
	return v, true
}

func parseQuicLongPacket(raw []byte) (quicLongPacket, error) {
	var q quicLongPacket
	c := quicHeaderCursor{raw: raw}
	first, ok := c.bytes(1)
	if !ok || first[0]&0x80 == 0 {
		return q, errors.New("tsubasa: not a QUIC long header")
	}
	version, ok := c.bytes(4)
	if !ok || binary.BigEndian.Uint32(version) != 1 {
		return q, errors.New("tsubasa: unexpected QUIC version")
	}
	q.typ = (first[0] >> 4) & 0x03
	var okDCID bool
	if q.dcid, okDCID = c.lenByte(20); !okDCID {
		return q, errors.New("tsubasa: bad QUIC DCID")
	}
	var okSCID bool
	if q.scid, okSCID = c.lenByte(20); !okSCID {
		return q, errors.New("tsubasa: bad QUIC SCID")
	}
	if q.typ == 0 || q.typ == 1 {
		tokenLen, ok := c.varint()
		if !ok || tokenLen > uint64(len(raw)-c.at) {
			return q, errors.New("tsubasa: bad QUIC token")
		}
		c.at += int(tokenLen)
	}
	if q.typ == 3 { // Retry consumes the rest
		q.end = len(raw)
		return q, nil
	}
	length, ok := c.varint()
	if !ok {
		return q, errors.New("tsubasa: bad QUIC length")
	}
	q.pnOff = c.at
	if length > uint64(len(raw)-c.at) || length < 20 {
		return q, errors.New("tsubasa: truncated QUIC packet")
	}
	q.end = c.at + int(length)
	return q, nil
}

// decodeQuicPN 依 RFC 9000 Appendix A.3 把截短的 packet number 還原成最接近
// largest+1 的完整包號。
func decodeQuicPN(largest int64, truncated uint64, bits int) uint64 {
	next := uint64(largest + 1)
	radius := uint64(1) << bits
	half := radius >> 1
	candidate := next&^(radius-1) | truncated
	if candidate+half <= next {
		// 候選落在半窗之前：補一個窗，但不得越過 2^62。
		if candidate < (1<<62)-radius {
			return candidate + radius
		}
	} else if candidate > next+half && candidate >= radius {
		return candidate - radius
	}
	return candidate
}

func openQuicInitialPacket(keys *quicInitialKeys, raw []byte, largest *int64) (payload []byte, info quicLongPacket, err error) {
	info, err = parseQuicLongPacket(raw)
	if err != nil || info.typ != 0 {
		return nil, info, errors.New("tsubasa: not an Initial packet")
	}
	if len(raw)-info.pnOff < 20 {
		return nil, info, errors.New("tsubasa: short Initial packet")
	}
	mask := quicHeaderMask(keys.hp, raw[info.pnOff+4:info.pnOff+20])
	first := raw[0] ^ (mask[0] & 0x0f)
	pnLen := 1 + int(first&0x03)
	if pnLen > info.end-info.pnOff {
		return nil, info, errors.New("tsubasa: bad Initial packet number")
	}
	// 先還原未被遮蔽的標頭，解密時作為 AAD。
	header := make([]byte, info.pnOff+pnLen)
	copy(header, raw[:info.pnOff])
	header[0] = first
	var low uint64
	for j := 0; j < pnLen; j++ {
		plain := raw[info.pnOff+j] ^ mask[1+j]
		header[info.pnOff+j] = plain
		low = low<<8 | uint64(plain)
	}
	pn := decodeQuicPN(*largest, low, pnLen*8)
	nonce := quicNonce(&keys.iv, pn)
	payload, err = keys.aead.Open(nil, nonce[:], raw[info.pnOff+pnLen:info.end], header)
	if err != nil {
		return nil, info, errors.New("tsubasa: QUIC Initial decryption failed")
	}
	// 只在認證通過後推進包號，偽造封包不能移動窗口。
	if int64(pn) > *largest {
		*largest = int64(pn)
	}
	return payload, info, nil
}

type quicCryptoChunk struct {
	offset uint64
	data   []byte
}

// quicFrameScan 是掃描 QUIC frame 的游標。
type quicFrameScan struct {
	payload []byte
	at      int
}

func (s *quicFrameScan) more() bool { return s.at < len(s.payload) }

func (s *quicFrameScan) varint() (uint64, bool) {
	v, n := readQuicVarint(s.payload[s.at:])
	if n == 0 {
		return 0, false
	}
	s.at += n
	return v, true
}

// skipVarintBytes 讀一個 varint 長度，跳過其後那麼多 byte 的內容。
func (s *quicFrameScan) skipVarintBytes() bool {
	n, ok := s.varint()
	if !ok || n > uint64(len(s.payload)-s.at) {
		return false
	}
	s.at += int(n)
	return true
}

// skipAck 跳過 ACK/ACK_ECN：largest、delay、range 數、首個 range，之後每
// 個 range 兩欄；ACK_ECN 再多三個計數器。
func (s *quicFrameScan) skipAck(ecn bool) bool {
	var ranges uint64
	// largest_acked、ack_delay、ack_range_count
	for i := 0; i < 3; i++ {
		v, ok := s.varint()
		if !ok {
			return false
		}
		if i == 2 {
			if v > 1024 {
				return false
			}
			ranges = v
		}
	}
	// first_ack_range 加每段 range 的 gap/range 兩欄
	for i := uint64(0); i < 1+2*ranges; i++ {
		if _, ok := s.varint(); !ok {
			return false
		}
	}
	if ecn {
		for i := 0; i < 3; i++ {
			if _, ok := s.varint(); !ok {
				return false
			}
		}
	}
	return true
}

// parseQuicCryptoFrames extracts CRYPTO frames from a QUIC Initial payload.
// Unknown or non-Initial frames end the scan without discarding earlier data.
func parseQuicCryptoFrames(payload []byte) []quicCryptoChunk {
	var out []quicCryptoChunk
	scan := quicFrameScan{payload: payload}
	for scan.more() {
		kind, ok := scan.varint()
		if !ok {
			break
		}
		switch kind {
		case 0x00, 0x01: // PADDING, PING
			continue
		case 0x02, 0x03: // ACK / ACK_ECN
			if !scan.skipAck(kind == 0x03) {
				return out
			}
		case 0x06: // CRYPTO
			offset, ok1 := scan.varint()
			length, ok2 := scan.varint()
			if !ok1 || !ok2 || length > uint64(len(payload)-scan.at) {
				return out
			}
			chunk := append([]byte(nil), payload[scan.at:scan.at+int(length)]...)
			out = append(out, quicCryptoChunk{offset: offset, data: chunk})
			scan.at += int(length)
		case 0x07: // NEW_TOKEN
			if !scan.skipVarintBytes() {
				return out
			}
		case 0x1c, 0x1d: // CONNECTION_CLOSE
			if _, ok := scan.varint(); !ok { // error code
				return out
			}
			if kind == 0x1c {
				if _, ok := scan.varint(); !ok { // frame type
					return out
				}
			}
			if !scan.skipVarintBytes() { // reason phrase
				return out
			}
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
	if err != nil || info.typ != 2 || info.end != len(raw) {
		return nil, false
	}
	sampleAt := info.pnOff + 4
	if sampleAt+16 > len(raw) {
		return nil, false
	}
	mask := quicHeaderMask(hp, raw[sampleAt:sampleAt+16])
	// first byte 與 4-byte packet number 一起還原：長標頭只遮蔽 first byte
	// 的低 4 bits，packet number 各 byte 依序對應 mask[1..4]。
	var plain [5]byte
	plain[0] = raw[0] ^ (mask[0] & 0x0f)
	for j := 0; j < 4; j++ {
		plain[j+1] = raw[info.pnOff+j] ^ mask[j+1]
	}
	// 低 2 bits 為 3 表示 4-byte PN；回覆端固定以 PN 0 送出。
	if plain[0]&0x03 != 3 || binary.BigEndian.Uint32(plain[1:]) != 0 {
		return nil, false
	}
	return raw[sampleAt:info.end], true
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
	echPayload := echOuterBody(cfgID[0], encKey[:], payload)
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

// appendUniquePacket 回傳加入 pkt 後的 list：內容已存在時不變；超過 limit
// 筆時從頭裁掉多餘項目，新項目一律存拷貝。
func appendUniquePacket(list [][]byte, pkt []byte, limit int) [][]byte {
	if slices.ContainsFunc(list, func(prev []byte) bool { return bytes.Equal(prev, pkt) }) {
		return list
	}
	next := append(list, bytes.Clone(pkt))
	if over := len(next) - limit; over > 0 {
		if over > len(next) {
			over = len(next)
		}
		next = slices.Delete(next, 0, over)
	}
	return next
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

// tryFinish 依序呼叫 consumeInitials、cryptoStream，取到 TLS 訊息後組出
// 候選 ServerHello，交給 parseLookServerHello 與 openServerReply；成功回傳
// sessionKeys，資料不足時回傳 (nil, nil)。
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
		tailMask = make([]byte, helloTailLen)
		label := append([]byte("tsubasa hello tail|"), q.x25519Pub...)
		if _, err := io.ReadFull(hkdf.Expand(sha256.New, q.psk, label), tailMask); err != nil {
			return nil, err
		}
	}
	for _, hsRaw := range q.hsRaw {
		hello := q.assembleServerHello(stream, hsRaw, tailMask, need)
		if hello == nil {
			continue
		}
		_, keyShare, err := parseLookServerHello(hello, q.hello)
		if err != nil || len(keyShare) != kemCipherLen+32 {
			continue
		}
		sess, err := q.openServerReply(keyShare)
		if err != nil {
			return nil, err
		}
		if sess != nil {
			return sess, nil
		}
	}
	return nil, nil
}

// assembleServerHello 組合候選的 ServerHello：前段取 crypto stream，長度
// 不足 need 的部分從 Handshake 封包尾端的 helloTailLen 位元組補上、再與
// tailMask 尾端逐 byte XOR。stream 已達 need 時直接拷貝即可。
func (q *quicLookHandshake) assembleServerHello(stream, hsRaw, tailMask []byte, need int) []byte {
	if need <= len(stream) {
		return bytes.Clone(stream[:need])
	}
	missing := need - len(stream)
	if len(hsRaw) < helloTailLen {
		return nil
	}
	hello := make([]byte, need)
	copy(hello, stream)
	src := hsRaw[len(hsRaw)-missing:]
	mask := tailMask[helloTailLen-missing:]
	for j := 0; j < missing; j++ {
		hello[len(stream)+j] = src[j] ^ mask[j]
	}
	return hello
}

// openServerReply 用 ServerHello 的 hybrid key share 算出 reply 的標頭保護
// 金鑰，逐一嘗試已收到的 Handshake 封包，解開並認證 hybrid reply。
func (q *quicLookHandshake) openServerReply(keyShare []byte) (*sessionKeys, error) {
	ct, ephS := keyShare[:kemCipherLen], keyShare[kemCipherLen:]
	hpInfo := append(append([]byte("tsubasa handshake hp|"), q.x25519Pub...), ephS...)
	hpKey := make([]byte, 16)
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
		reply := body[:len(body)-helloTailLen]
		sess, _, err := q.hybrid.finish(ephS, ct, reply[:echNonceLen], reply[echNonceLen:])
		if err != nil {
			if errors.Is(err, errHybridAuth) {
				continue
			}
			// The reply authenticated but the server rejected the session
			// (no streams, version mismatch, ...): retrying cannot succeed.
			return nil, err
		}
		return sess, nil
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
	spin     atomic.Uint32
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

// quicShortHeaderByte 組出 QUIC short header 的第一個位元組：固定位 0x40，
// 保留位（0x18）與 key phase（0x04）保持 0，PN 長度欄位固定表示 2-byte
// packet number（0x01）；spin 位（0x20）由呼叫端決定。
func quicShortHeaderByte(spin bool) byte {
	b := byte(0x40 | 0x01)
	if spin {
		b |= 0x20
	}
	return b
}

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
	out[0] = quicShortHeaderByte(l.spin.Add(1)&1 != 0)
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
