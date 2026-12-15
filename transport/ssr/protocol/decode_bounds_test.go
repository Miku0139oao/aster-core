package protocol

import (
	"bytes"
	"crypto/rc4"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"hash/adler32"
	"hash/crc32"
	"testing"

	"github.com/Miku0139oao/aster-core/transport/shadowsocks/core"
	"github.com/Miku0139oao/aster-core/transport/ssr/tools"
)

func newChainTestReceiver(t *testing.T, key, lastHash []byte) *authChainA {
	t.Helper()
	p := newAuthChainA(&Base{Key: key}).(*authChainA)
	c := p.StreamConn(nil, nil).(*Conn).Protocol.(*authChainA)
	c.lastServerHash = append([]byte(nil), lastHash...)
	c.lastClientHash = append([]byte(nil), lastHash...)
	c.initRC4Cipher()
	return c
}

// buildChainFirstFrame builds a server->client frame for a first response chunk
// (recvID == 1) where the mixed random length is forced to randLen by the stub.
func buildChainFirstFrame(p *authChainA, dataLength, randLen int) []byte {
	macKey := make([]byte, len(p.userKey)+4)
	copy(macKey, p.userKey)
	binary.LittleEndian.PutUint32(macKey[len(p.userKey):], p.recvID)

	lengthVal := uint16(dataLength) ^ binary.LittleEndian.Uint16(p.lastServerHash[14:16])
	frame := make([]byte, 0, 2+randLen+dataLength+2)
	frame = binary.LittleEndian.AppendUint16(frame, lengthVal)
	frame = append(frame, bytes.Repeat([]byte{0x7e}, randLen)...)
	frame = append(frame, bytes.Repeat([]byte{0x33}, dataLength)...)
	h := tools.HmacMD5(macKey, frame)
	return append(frame, h[:2]...)
}

func TestAuthChainADecodeFirstChunkTooShort(t *testing.T) {
	key := []byte("chain-test-key-0123456789")
	lastHash := []byte{0, 1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15}

	tests := []struct {
		name       string
		newProto   func(*Base) Protocol
		dataLength int
		randLen    int
	}{
		{"auth_chain_a_zero", newAuthChainA, 0, 1},
		{"auth_chain_a_one", newAuthChainA, 1, 1},
		{"auth_chain_b_zero", newAuthChainB, 0, 1},
		{"auth_chain_b_one", newAuthChainB, 1, 1},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			proto := tc.newProto(&Base{Key: key})
			sc := proto.StreamConn(nil, nil)
			var c *authChainA
			switch v := sc.(*Conn).Protocol.(type) {
			case *authChainA:
				c = v
			case *authChainB:
				c = v.authChainA
			default:
				t.Fatalf("unexpected protocol type %T", v)
			}
			c.lastServerHash = append([]byte(nil), lastHash...)
			c.lastClientHash = append([]byte(nil), lastHash...)
			c.initRC4Cipher()
			c.randDataLength = func(int, []byte, *tools.XorShift128Plus) int { return tc.randLen }
			c.randomServer = tools.XorShift128Plus{}

			frame := buildChainFirstFrame(c, tc.dataLength, tc.randLen)
			var dst bytes.Buffer
			err := c.Decode(&dst, bytes.NewBuffer(frame))
			if !errors.Is(err, errAuthChainLengthError) {
				t.Fatalf("expected errAuthChainLengthError, got %v", err)
			}
			if dst.Len() != 0 {
				t.Fatalf("expected no output, got %d bytes", dst.Len())
			}
			if !c.rawTrans {
				t.Fatal("expected rawTrans to be set after malformed first chunk")
			}
		})
	}
}

func TestAuthChainADecodeFirstChunkExactlyTwoBytes(t *testing.T) {
	key := []byte("chain-test-key-0123456789")
	lastHash := []byte{0, 1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15}
	c := newChainTestReceiver(t, key, lastHash)
	c.randDataLength = func(int, []byte, *tools.XorShift128Plus) int { return 0 }
	c.randomServer = tools.XorShift128Plus{}

	frame := buildChainFirstFrame(c, 2, 0)
	var dst bytes.Buffer
	if err := c.Decode(&dst, bytes.NewBuffer(frame)); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if dst.Len() != 0 {
		t.Fatalf("expected zero payload for 2-byte first chunk, got %d bytes", dst.Len())
	}
	if c.recvID != 2 {
		t.Fatalf("expected recvID 2, got %d", c.recvID)
	}
}

func TestAuthChainADecodeRoundTrip(t *testing.T) {
	key := []byte("chain-roundtrip-key-0123456789")
	initialHash := []byte{0x10, 0x11, 0x12, 0x13, 0x14, 0x15, 0x16, 0x17, 0x18, 0x19, 0x1a, 0x1b, 0x1c, 0x1d, 0xee, 0xff}

	sender := &authChainA{
		Base:     &Base{Key: key},
		authData: &authData{},
		userData: &userData{userKey: key},
		packID:   1,
		recvID:   1,
	}
	sender.lastClientHash = append([]byte(nil), initialHash...)
	sender.randDataLength = sender.getRandLength
	sender.initRC4Cipher()

	receiver := newChainTestReceiver(t, key, initialHash)

	var wire bytes.Buffer
	chunk1 := append([]byte{0xde, 0xad}, []byte("first payload")...)
	chunk1Copy := append([]byte(nil), chunk1...)
	sender.packData(&wire, chunk1Copy)
	chunk2 := []byte("second payload")
	chunk2Copy := append([]byte(nil), chunk2...)
	sender.packData(&wire, chunk2Copy)

	var dst bytes.Buffer
	if err := receiver.Decode(&dst, &wire); err != nil {
		t.Fatalf("decode failed: %v", err)
	}
	want := "first payloadsecond payload"
	if dst.String() != want {
		t.Fatalf("round trip mismatch: got %q, want %q", dst.String(), want)
	}
	if receiver.recvID != 3 {
		t.Fatalf("expected recvID 3, got %d", receiver.recvID)
	}
}

func TestAuthChainADecodePacketValid(t *testing.T) {
	key := []byte("chain-udp-key-0123456789")
	userKey := key
	tail := []byte{1, 2, 3, 4, 5, 6, 7}
	md5Data := tools.HmacMD5(key, tail)
	var rs tools.XorShift128Plus
	randLen := udpGetRandLength(md5Data, &rs)

	rc4Key := core.Kdf(base64.StdEncoding.EncodeToString(userKey)+base64.StdEncoding.EncodeToString(md5Data), 16)
	rc4Cipher, err := rc4.NewCipher(rc4Key)
	if err != nil {
		t.Fatalf("rc4.NewCipher: %v", err)
	}

	payload := []byte("udp payload for auth_chain_a")
	b := make([]byte, 0, len(payload)+randLen+8)
	b = append(b, payload...)
	rc4Cipher.XORKeyStream(b, b)
	b = append(b, bytes.Repeat([]byte{0x55}, randLen)...)
	b = append(b, tail...)
	b = append(b, tools.HmacMD5(userKey, b)[0])

	dec := newAuthChainA(&Base{Key: key}).(*authChainA)
	got, err := dec.DecodePacket(b)
	if err != nil {
		t.Fatalf("decode failed: %v", err)
	}
	if !bytes.Equal(got, payload) {
		t.Fatalf("decode mismatch: got %q, want %q", got, payload)
	}
}

func TestAuthChainADecodePacketShortRejected(t *testing.T) {
	key := []byte("chain-udp-key")

	// Find a 7-byte tail whose derived random length exceeds len(b)-8 (== 1).
	var tail []byte
	for i := uint32(0); ; i++ {
		c := make([]byte, 7)
		binary.LittleEndian.PutUint32(c, i)
		md5Data := tools.HmacMD5(key, c)
		var rs tools.XorShift128Plus
		if udpGetRandLength(md5Data, &rs) >= 2 {
			tail = c
			break
		}
	}
	b := make([]byte, 9)
	copy(b[1:8], tail)
	b[8] = tools.HmacMD5(key, b[:8])[0]

	tests := []struct {
		name  string
		proto Protocol
	}{
		{"auth_chain_a", newAuthChainA(&Base{Key: key})},
		{"auth_chain_b", newAuthChainB(&Base{Key: key})},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := tc.proto.DecodePacket(append([]byte(nil), b...))
			if err == nil {
				t.Fatalf("expected error for malformed packet, got %x", got)
			}
		})
	}
}

func TestAuthSHA1V4DecodeRejectsOutOfRangeOffset(t *testing.T) {
	key := []byte("sha1v4-key")

	build := func(length int, offset byte) []byte {
		b := make([]byte, length)
		binary.BigEndian.PutUint16(b[0:2], uint16(length))
		binary.LittleEndian.PutUint16(b[2:4], uint16(crc32.ChecksumIEEE(b[0:2])&0xffff))
		b[4] = offset
		binary.LittleEndian.PutUint32(b[length-4:length], adler32.Checksum(b[:length-4]))
		return b
	}

	tests := []struct {
		name string
		b    []byte
	}{
		{"nine_byte_offset_2", build(9, 0x02)},
		{"sixteen_byte_offset_250", build(16, 0xfa)},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			p := newAuthSHA1V4(&Base{Key: key}).(*authSHA1V4)
			var dst bytes.Buffer
			err := p.Decode(&dst, bytes.NewBuffer(append([]byte(nil), tc.b...)))
			if !errors.Is(err, errAuthSHA1V4LengthError) {
				t.Fatalf("expected errAuthSHA1V4LengthError, got %v", err)
			}
			if dst.Len() != 0 {
				t.Fatalf("expected no output, got %d bytes", dst.Len())
			}
		})
	}
}

func TestAuthSHA1V4EncodeDecodeRoundTrip(t *testing.T) {
	key := []byte("sha1v4-roundtrip-key")
	sender := newAuthSHA1V4(&Base{Key: key}).(*authSHA1V4)
	receiver := newAuthSHA1V4(&Base{Key: key}).(*authSHA1V4)

	p1 := []byte("first auth_sha1_v4 payload")
	p2 := []byte("second auth_sha1_v4 payload")
	var wire bytes.Buffer
	sender.packData(&wire, append([]byte(nil), p1...))
	sender.packData(&wire, append([]byte(nil), p2...))

	var dst bytes.Buffer
	if err := receiver.Decode(&dst, &wire); err != nil {
		t.Fatalf("decode failed: %v", err)
	}
	want := append(append([]byte(nil), p1...), p2...)
	if !bytes.Equal(dst.Bytes(), want) {
		t.Fatalf("round trip mismatch: got %q, want %q", dst.Bytes(), want)
	}
}

func TestAuthAES128DecodeRejectsOutOfRangeOffset(t *testing.T) {
	for _, tc := range []struct {
		name     string
		newProto func(*Base) Protocol
	}{
		{"auth_aes128_sha1", newAuthAES128SHA1},
		{"auth_aes128_md5", newAuthAES128MD5},
	} {
		t.Run(tc.name, func(t *testing.T) {
			key := []byte("aes128-key")
			proto := tc.newProto(&Base{Key: key})
			p := proto.StreamConn(nil, nil).(*Conn).Protocol.(*authAES128)
			if p.recvID != 1 {
				t.Fatalf("expected recvID 1, got %d", p.recvID)
			}

			macKey := make([]byte, len(p.userKey)+4)
			copy(macKey, p.userKey)
			binary.LittleEndian.PutUint32(macKey[len(p.userKey):], p.recvID)

			b := make([]byte, 9)
			b[0] = 0x09
			b[1] = 0x00
			copy(b[2:4], p.hmac(macKey, b[:2])[:2])
			b[4] = 0x05
			copy(b[5:9], p.hmac(macKey, b[:5])[:4])

			var dst bytes.Buffer
			err := p.Decode(&dst, bytes.NewBuffer(b))
			if !errors.Is(err, errAuthAES128LengthError) {
				t.Fatalf("expected errAuthAES128LengthError, got %v", err)
			}
			if dst.Len() != 0 {
				t.Fatalf("expected no output, got %d bytes", dst.Len())
			}
		})
	}
}

func TestAuthAES128PackDecodeRoundTrip(t *testing.T) {
	key := []byte("aes128-roundtrip-key")
	for _, tc := range []struct {
		name     string
		newProto func(*Base) Protocol
	}{
		{"auth_aes128_sha1", newAuthAES128SHA1},
		{"auth_aes128_md5", newAuthAES128MD5},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sender := tc.newProto(&Base{Key: key}).(*authAES128)
			sender.packID = 1

			p1 := []byte("first auth_aes128 payload")
			p2 := []byte("second auth_aes128 payload")
			var wire bytes.Buffer
			sender.packData(&wire, append([]byte(nil), p1...), len(p1))
			sender.packData(&wire, append([]byte(nil), p2...), len(p2))

			receiver := tc.newProto(&Base{Key: key}).StreamConn(nil, nil).(*Conn).Protocol.(*authAES128)
			var dst bytes.Buffer
			if err := receiver.Decode(&dst, &wire); err != nil {
				t.Fatalf("decode failed: %v", err)
			}
			want := append(append([]byte(nil), p1...), p2...)
			if !bytes.Equal(dst.Bytes(), want) {
				t.Fatalf("round trip mismatch: got %q, want %q", dst.Bytes(), want)
			}
		})
	}
}
