package openvpn

import (
	"errors"
)

const (
	lzoCompressNone = 0xFA // not compressed
	lzoCompressLZO  = 0x66 // LZO compressed

	// maxLZODecompressedSize bounds a single decompressed data packet.
	// OpenVPN decompresses into a fixed frame buffer sized for the tunnel MTU
	// (1500 bytes); the cap leaves plenty of margin while preventing a small
	// compressed payload from expanding without bound.
	maxLZODecompressedSize = 16 * 1024

	lzoM2MaxOffset = 0x0800
)

var ErrLZODecompress = errors.New("lzo decompression failed")

// lzo1xDecompressSafe handles OpenVPN comp-lzo data packets.
// First byte is the compression header, followed by the payload.
func lzo1xDecompressSafe(src []byte) ([]byte, error) {
	if len(src) == 0 {
		return nil, ErrLZODecompress
	}

	switch src[0] {
	case lzoCompressNone:
		if len(src) > 1 {
			return src[1:], nil
		}
		return nil, nil
	case lzoCompressLZO:
		if len(src) > 1 {
			return lzo1xDecompressBounded(src[1:], maxLZODecompressedSize)
		}
		return nil, nil
	default:
		return nil, ErrLZODecompress
	}
}

// lzo1xDecompressBounded decodes an LZO1X stream, rejecting output larger than
// maxOut. The standard go-lzo decoder grows its output slice without limit
// (its outLen argument is only a preallocation hint), which lets a crafted
// payload expand into a decompression bomb; OpenVPN decompresses into a fixed
// destination buffer and drops packets that do not fit.
func lzo1xDecompressBounded(src []byte, maxOut int) ([]byte, error) {
	if maxOut < 0 {
		return nil, ErrLZODecompress
	}
	capacity := len(src)
	if capacity > maxOut {
		capacity = maxOut
	}
	out := make([]byte, 0, capacity)
	pos := 0
	var ip byte
	var t, mPos, v16 int
	var last2 byte
	var ok bool

	readU8 := func() (byte, bool) {
		if pos >= len(src) {
			return 0, false
		}
		b := src[pos]
		pos++
		return b, true
	}
	readU16 := func() (int, bool) {
		b0, ok := readU8()
		if !ok {
			return 0, false
		}
		b1, ok := readU8()
		if !ok {
			return 0, false
		}
		return int(b0) + int(b1)<<8, true
	}
	readMulti := func(base int) (int, bool) {
		total := 0
		for {
			b, ok := readU8()
			if !ok {
				return 0, false
			}
			if b == 0 {
				total += 255
				if total > maxOut {
					return 0, false
				}
				continue
			}
			total += int(b) + base
			if total > maxOut {
				return 0, false
			}
			return total, true
		}
	}
	appendLiteral := func(n int) bool {
		if n < 0 || n > len(src)-pos || len(out)+n > maxOut {
			return false
		}
		out = append(out, src[pos:pos+n]...)
		pos += n
		return true
	}
	copyMatch := func(matchPos, n int) bool {
		if matchPos < 0 || matchPos >= len(out) || n < 0 || len(out)+n > maxOut {
			return false
		}
		for i := 0; i < n; i++ {
			out = append(out, out[matchPos])
			matchPos++
		}
		return true
	}

	ip, ok = readU8()
	if !ok {
		return nil, ErrLZODecompress
	}
	if ip > 17 {
		t = int(ip) - 17
		if t < 4 {
			goto matchNext
		}
		if !appendLiteral(t) {
			return nil, ErrLZODecompress
		}
		goto firstLiteralRun
	}

beginLoop:
	t = int(ip)
	if t >= 16 {
		goto match
	}
	if t == 0 {
		t, ok = readMulti(15)
		if !ok {
			return nil, ErrLZODecompress
		}
	}
	if !appendLiteral(t + 3) {
		return nil, ErrLZODecompress
	}

firstLiteralRun:
	ip, ok = readU8()
	if !ok {
		return nil, ErrLZODecompress
	}
	last2 = ip
	t = int(ip)
	if t >= 16 {
		goto match
	}
	mPos = len(out) - (1 + lzoM2MaxOffset)
	mPos -= t >> 2
	ip, ok = readU8()
	if !ok {
		return nil, ErrLZODecompress
	}
	mPos -= int(ip) << 2
	if mPos < 0 {
		return nil, ErrLZODecompress
	}
	if !copyMatch(mPos, 3) {
		return nil, ErrLZODecompress
	}
	goto matchDone

match:
	t = int(ip)
	last2 = ip
	if t >= 64 {
		mPos = len(out) - 1
		mPos -= (t >> 2) & 7
		ip, ok = readU8()
		if !ok {
			return nil, ErrLZODecompress
		}
		mPos -= int(ip) << 3
		t = (t >> 5) - 1
		goto copyMatchOp
	} else if t >= 32 {
		t &= 31
		if t == 0 {
			t, ok = readMulti(31)
			if !ok {
				return nil, ErrLZODecompress
			}
		}
		mPos = len(out) - 1
		v16, ok = readU16()
		if !ok {
			return nil, ErrLZODecompress
		}
		mPos -= v16 >> 2
		last2 = byte(v16 & 0xFF)
	} else if t >= 16 {
		mPos = len(out)
		mPos -= (t & 8) << 11
		t &= 7
		if t == 0 {
			t, ok = readMulti(7)
			if !ok {
				return nil, ErrLZODecompress
			}
		}
		v16, ok = readU16()
		if !ok {
			return nil, ErrLZODecompress
		}
		mPos -= v16 >> 2
		if mPos == len(out) {
			return out, nil
		}
		mPos -= 0x4000
		last2 = byte(v16 & 0xFF)
	} else {
		mPos = len(out) - 1
		mPos -= t >> 2
		ip, ok = readU8()
		if !ok {
			return nil, ErrLZODecompress
		}
		mPos -= int(ip) << 2
		if mPos < 0 {
			return nil, ErrLZODecompress
		}
		if !copyMatch(mPos, 2) {
			return nil, ErrLZODecompress
		}
		goto matchDone
	}

copyMatchOp:
	if mPos < 0 {
		return nil, ErrLZODecompress
	}
	if !copyMatch(mPos, t+2) {
		return nil, ErrLZODecompress
	}

matchDone:
	t = int(last2 & 3)
	if t == 0 {
		goto matchEnd
	}
matchNext:
	if !appendLiteral(t) {
		return nil, ErrLZODecompress
	}
	ip, ok = readU8()
	if !ok {
		return nil, ErrLZODecompress
	}
	goto match

matchEnd:
	ip, ok = readU8()
	if !ok {
		return nil, ErrLZODecompress
	}
	goto beginLoop
}

// lzo1xCompressSafe handles OpenVPN comp-lzo data packets.
// Prepend comp-lzo header (0xfa = not compressed) to satisfy servers expecting the framing.
func lzo1xCompressSafe(src []byte) ([]byte, error) {
	lzoPacket := make([]byte, 1+len(src))
	lzoPacket[0] = lzoCompressNone
	copy(lzoPacket[1:], src)
	return lzoPacket, nil
}
