package faketcp

import (
	"encoding/binary"
	"net/netip"
	"slices"
)

const (
	tcpHeaderLen = 20 // header length without options
	tcpProtocol  = 6  // IP protocol number, part of the pseudo header

	tcpFlagSYN = 0x02
	tcpFlagPSH = 0x08
	tcpFlagACK = 0x10
)

// tcpSegment holds the TCP header fields needed to track a flow
type tcpSegment struct {
	SrcPort, DstPort uint16
	Seq, Ack         uint32
	SYN, ACK, PSH    bool
	Payload          []byte
}

// parseTCPSegment decodes a TCP segment without its IP header. Payload refers to b and is not copied.
//
// Options are skipped without being looked at, so a segment with malformed options is still accepted.
// A segment whose data offset is shorter than the fixed header or points past the end of b is rejected as
// a whole. This is a deliberate change: such a segment used to update the sequence numbers of its flow even
// though the start of its payload is unknown.
func parseTCPSegment(b []byte) (tcpSegment, bool) {
	if len(b) < tcpHeaderLen {
		return tcpSegment{}, false
	}
	headerLen := int(b[12]>>4) * 4
	if headerLen < tcpHeaderLen || headerLen > len(b) {
		return tcpSegment{}, false
	}
	flags := b[13]
	return tcpSegment{
		SrcPort: binary.BigEndian.Uint16(b[0:]),
		DstPort: binary.BigEndian.Uint16(b[2:]),
		Seq:     binary.BigEndian.Uint32(b[4:]),
		Ack:     binary.BigEndian.Uint32(b[8:]),
		SYN:     flags&tcpFlagSYN != 0,
		ACK:     flags&tcpFlagACK != 0,
		PSH:     flags&tcpFlagPSH != 0,
		Payload: b[headerLen:],
	}, true
}

// appendTCPSegment appends a PSH|ACK segment without options to dst and returns the extended buffer.
// The addresses are only used for the checksum. Nothing is allocated when dst has enough capacity.
func appendTCPSegment(dst []byte, src, dstIP netip.Addr, srcPort, dstPort uint16, seq, ack uint32, window uint16, payload []byte) []byte {
	start := len(dst)
	dst = slices.Grow(dst, tcpHeaderLen+len(payload))
	dst = binary.BigEndian.AppendUint16(dst, srcPort)
	dst = binary.BigEndian.AppendUint16(dst, dstPort)
	dst = binary.BigEndian.AppendUint32(dst, seq)
	dst = binary.BigEndian.AppendUint32(dst, ack)
	dst = append(dst, tcpHeaderLen/4<<4, tcpFlagPSH|tcpFlagACK)
	dst = binary.BigEndian.AppendUint16(dst, window)
	dst = append(dst, 0, 0, 0, 0) // checksum, filled in below, and urgent pointer
	dst = append(dst, payload...)

	segment := dst[start:]
	binary.BigEndian.PutUint16(segment[16:], tcpChecksum(src.Unmap(), dstIP.Unmap(), segment))
	return dst
}

// tcpChecksum computes the checksum of segment, whose checksum field must be zero, including the IPv4
// (RFC 9293) or IPv6 (RFC 8200) pseudo header.
func tcpChecksum(src, dst netip.Addr, segment []byte) uint16 {
	// The remaining pseudo header fields. The length does not have to be split into 16-bit words, because
	// folding the carries at the end gives the same result.
	sum := uint64(tcpProtocol) + uint64(len(segment))
	if src.Is4() && dst.Is4() {
		srcBytes, dstBytes := src.As4(), dst.As4()
		sum = addChecksum(sum, srcBytes[:])
		sum = addChecksum(sum, dstBytes[:])
	} else {
		srcBytes, dstBytes := src.As16(), dst.As16()
		sum = addChecksum(sum, srcBytes[:])
		sum = addChecksum(sum, dstBytes[:])
	}
	sum = addChecksum(sum, segment)
	for sum > 0xffff {
		sum = (sum >> 16) + (sum & 0xffff)
	}
	return ^uint16(sum)
}

// addChecksum adds b to a one's complement sum (RFC 1071) that has not been folded yet. The sum may be
// taken over 32-bit words, and 64 bits leave more than enough room for the carries of any IP packet.
// Except for the last part of a packet, b must have an even length.
func addChecksum(sum uint64, b []byte) uint64 {
	for len(b) >= 4 {
		sum += uint64(binary.BigEndian.Uint32(b))
		b = b[4:]
	}
	if len(b) >= 2 {
		sum += uint64(binary.BigEndian.Uint16(b))
		b = b[2:]
	}
	if len(b) == 1 {
		sum += uint64(b[0]) << 8 // an odd trailing byte is padded with zero
	}
	return sum
}
