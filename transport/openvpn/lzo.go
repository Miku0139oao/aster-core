package openvpn

import (
	"bytes"
	"errors"

	"github.com/rasky/go-lzo"
)

const (
	lzoCompressNone = 0xFA // not compressed
	lzoCompressLZO  = 0x66 // LZO compressed
)

const (
	// maxLZOOutput bounds one decompressed packet. OpenVPN decompresses into a
	// buffer for the tunnel MTU of 1500 bytes, so this leaves plenty of margin
	// while a small packet cannot expand without bound.
	maxLZOOutput = 16 * 1024

	// maxUncompressedPacket bounds a packet that was sent uncompressed. No IP
	// packet is larger.
	maxUncompressedPacket = 65535
)

var ErrLZODecompress = errors.New("lzo decompression failed")

// lzo1xState is what the previous LZO1X instruction was. It decides the meaning
// of instructions below 16.
type lzo1xState uint8

const (
	// lzo1xAfterMatch follows a match without trailing literals, and is also the
	// state at the start of a stream. A small instruction is a literal run.
	lzo1xAfterMatch lzo1xState = iota
	// lzo1xAfterRun follows a literal run. A small instruction is a match of 3
	// bytes.
	lzo1xAfterRun
	// lzo1xAfterTrailing follows the 1 to 3 literals that belong to a match. A
	// small instruction is a match of 2 bytes.
	lzo1xAfterTrailing
)

// lzo1xScanner consumes an LZO1X stream. Its methods return false when the input
// is too short or the output would become too large.
type lzo1xScanner struct {
	src  []byte // input that was not consumed yet
	left int    // output that is still allowed
}

func (s *lzo1xScanner) readByte() (b byte, ok bool) {
	if len(s.src) == 0 {
		return 0, false
	}
	b = s.src[0]
	s.src = s.src[1:]
	return b, true
}

// readOffset reads the two offset bytes of a match.
func (s *lzo1xScanner) readOffset() (low, high byte, ok bool) {
	if len(s.src) < 2 {
		return 0, 0, false
	}
	low, high = s.src[0], s.src[1]
	s.src = s.src[2:]
	return low, high, true
}

// readLength reads an extended length and adds base to it. It fails as soon as
// the length exceeds the output that is left, so it cannot overflow.
func (s *lzo1xScanner) readLength(base int) (n int, ok bool) {
	for {
		b, ok := s.readByte()
		if !ok {
			return 0, false
		}
		if b != 0 {
			last := int(b) + base
			if n > s.left-last {
				return 0, false
			}
			return n + last, true
		}
		if n > s.left-255 {
			return 0, false
		}
		n += 255
	}
}

// produce accounts for n bytes of output.
func (s *lzo1xScanner) produce(n int) bool {
	if n > s.left {
		return false
	}
	s.left -= n
	return true
}

// literals skips n bytes of input that are copied to the output.
func (s *lzo1xScanner) literals(n int) bool {
	if n > len(s.src) || !s.produce(n) {
		return false
	}
	s.src = s.src[n:]
	return true
}

// lzo1xOutputSize returns the size src decompresses to, by walking the LZO1X
// instructions without producing any output. src excludes the comp-lzo header.
// It returns ErrLZODecompress when the stream ends before its end marker, or as
// soon as the size exceeds limit.
func lzo1xOutputSize(src []byte, limit int) (int, error) {
	s := lzo1xScanner{src: src, left: limit}
	state := lzo1xAfterMatch

	op, ok := s.readByte()
	if !ok {
		return 0, ErrLZODecompress
	}
	// Only the first instruction can be a short form of a literal run.
	if op > 17 {
		n := int(op) - 17
		if !s.literals(n) {
			return 0, ErrLZODecompress
		}
		state = lzo1xAfterRun
		if n < 4 {
			state = lzo1xAfterTrailing
		}
		if op, ok = s.readByte(); !ok {
			return 0, ErrLZODecompress
		}
	}

	for {
		if op < 16 && state == lzo1xAfterMatch {
			n := int(op) + 3
			if op == 0 {
				if n, ok = s.readLength(15 + 3); !ok {
					return 0, ErrLZODecompress
				}
			}
			if !s.literals(n) {
				return 0, ErrLZODecompress
			}
			state = lzo1xAfterRun
		} else {
			var n int
			// The low bits of the second to last byte of a match are the number
			// of literals that follow it.
			trailing := int(op & 3)
			switch {
			case op >= 64:
				n = int(op>>5) + 1
				_, ok = s.readByte()
			case op >= 16:
				mask := byte(31)
				if op < 32 {
					mask = 7
				}
				n = int(op&mask) + 2
				if op&mask == 0 {
					if n, ok = s.readLength(int(mask) + 2); !ok {
						return 0, ErrLZODecompress
					}
				}
				var low, high byte
				low, high, ok = s.readOffset()
				if ok && op < 32 && op&8 == 0 && low>>2 == 0 && high == 0 {
					return limit - s.left, nil // end marker
				}
				trailing = int(low & 3)
			default:
				n = 2
				if state == lzo1xAfterRun {
					n = 3
				}
				_, ok = s.readByte()
			}
			if !ok || !s.produce(n) || !s.literals(trailing) {
				return 0, ErrLZODecompress
			}
			state = lzo1xAfterMatch
			if trailing > 0 {
				state = lzo1xAfterTrailing
			}
		}
		if op, ok = s.readByte(); !ok {
			return 0, ErrLZODecompress
		}
	}
}

// lzo1xDecompressSafe handles OpenVPN comp-lzo data packets.
// First byte is the compression header, followed by the payload.
// Decompressed packets never exceed maxLZOOutput; larger ones are rejected before
// memory is allocated for them.
func lzo1xDecompressSafe(src []byte) ([]byte, error) {
	if len(src) == 0 {
		return nil, ErrLZODecompress
	}

	header, payload := src[0], src[1:]
	switch header {
	case lzoCompressNone:
		if len(payload) > maxUncompressedPacket {
			return nil, ErrLZODecompress
		}
		if len(payload) == 0 {
			return nil, nil
		}
		return payload, nil
	case lzoCompressLZO:
		size, err := lzo1xOutputSize(payload, maxLZOOutput)
		if err != nil {
			return nil, err
		}
		out, err := lzo.Decompress1X(bytes.NewReader(payload), len(payload), size)
		if err != nil {
			return nil, ErrLZODecompress
		}
		return out, nil
	default:
		return nil, ErrLZODecompress
	}
}

// lzo1xCompressSafe handles OpenVPN comp-lzo data packets.
// Prepend comp-lzo header (0xfa = not compressed) to satisfy servers expecting the framing.
func lzo1xCompressSafe(src []byte) ([]byte, error) {
	lzoPacket := make([]byte, 1+len(src))
	lzoPacket[0] = lzoCompressNone
	copy(lzoPacket[1:], src)
	return lzoPacket, nil
}
