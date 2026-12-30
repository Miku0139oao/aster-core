package faketcp

import (
	"bytes"
	"fmt"
	"math/rand"
	"net/netip"
	"testing"
)

// referenceTCPChecksum lays out the whole pseudo header in memory and adds one 16-bit word at a time,
// folding the carry after every step. The checksum field of segment must be zero.
func referenceTCPChecksum(src, dst netip.Addr, segment []byte) uint16 {
	length := uint32(len(segment))
	var data []byte
	data = append(data, src.AsSlice()...)
	data = append(data, dst.AsSlice()...)
	if src.Is4() {
		data = append(data, 0, 6, byte(length>>8), byte(length))
	} else {
		data = append(data, byte(length>>24), byte(length>>16), byte(length>>8), byte(length))
		data = append(data, 0, 0, 0, 6)
	}
	data = append(data, segment...)

	sum := uint32(0)
	for i := 0; i < len(data); i += 2 {
		word := uint32(data[i]) * 256
		if i+1 < len(data) {
			word += uint32(data[i+1])
		}
		sum += word
		if sum > 0xffff {
			sum -= 0xffff
		}
	}
	return uint16(0xffff - sum)
}

func referenceTCPSegment(src, dst netip.Addr, srcPort, dstPort uint16, seq, ack uint32, window uint16, payload []byte) []byte {
	segment := []byte{
		byte(srcPort >> 8), byte(srcPort),
		byte(dstPort >> 8), byte(dstPort),
		byte(seq >> 24), byte(seq >> 16), byte(seq >> 8), byte(seq),
		byte(ack >> 24), byte(ack >> 16), byte(ack >> 8), byte(ack),
		0x50, // five 32-bit words
		0x18, // PSH|ACK
		byte(window >> 8), byte(window),
		0, 0, // checksum
		0, 0, // urgent pointer
	}
	segment = append(segment, payload...)
	checksum := referenceTCPChecksum(src, dst, segment)
	segment[16] = byte(checksum >> 8)
	segment[17] = byte(checksum)
	return segment
}

// newTestSegment builds a segment with the given flags and raw options, the length of options must be a
// multiple of four. The checksum is left empty because parseTCPSegment does not look at it.
func newTestSegment(flags byte, options, payload []byte) []byte {
	segment := []byte{
		0x9c, 0x40, // source port 40000
		0x01, 0xbb, // destination port 443
		0x01, 0x02, 0x03, 0x04, // sequence number
		0x05, 0x06, 0x07, 0x08, // acknowledgment number
		byte((20 + len(options)) / 4 << 4), flags,
		0x80, 0x01, // window
		0, 0, // checksum
		0, 0, // urgent pointer
	}
	segment = append(segment, options...)
	return append(segment, payload...)
}

func checkTestSegment(t *testing.T, got tcpSegment, payload []byte) {
	t.Helper()
	if got.SrcPort != 40000 || got.DstPort != 443 {
		t.Errorf("ports = %d, %d, want 40000, 443", got.SrcPort, got.DstPort)
	}
	if got.Seq != 0x01020304 || got.Ack != 0x05060708 {
		t.Errorf("seq, ack = %#x, %#x, want 0x1020304, 0x5060708", got.Seq, got.Ack)
	}
	if !bytes.Equal(got.Payload, payload) {
		t.Errorf("payload = %x, want %x", got.Payload, payload)
	}
}

func TestTCPSegmentVectors(t *testing.T) {
	families := []struct {
		name     string
		src, dst netip.Addr
	}{
		{"IPv4", netip.MustParseAddr("192.0.2.1"), netip.MustParseAddr("198.51.100.2")},
		{"IPv6", netip.MustParseAddr("2001:db8:1::a"), netip.MustParseAddr("2001:db8:2::b")},
	}
	for _, family := range families {
		for _, size := range []int{0, 1, 777, 1400} {
			t.Run(fmt.Sprintf("%s/%d", family.name, size), func(t *testing.T) {
				payload := make([]byte, size)
				for i := range payload {
					payload[i] = byte(i*7 + 0x91)
				}
				got := appendTCPSegment(nil, family.src, family.dst, 40000, 443, 0xfffffffe, 0x80000001, 0xc3a5, payload)
				want := referenceTCPSegment(family.src, family.dst, 40000, 443, 0xfffffffe, 0x80000001, 0xc3a5, payload)
				if !bytes.Equal(got, want) {
					t.Fatalf("segment = %x, want %x", got, want)
				}
			})
		}
	}

	// The checksums below were added up by hand, all numbers are hexadecimal.
	fixed := []struct {
		name             string
		src, dst         netip.Addr
		srcPort, dstPort uint16
		seq, ack         uint32
		window           uint16
		payload          []byte
		want             []byte
	}{
		{
			// source address       c000 + 0201                             =  c201
			// destination address  c201 + c633 + 6402                      = 1ec36
			// protocol, length 25  1ec36 + 0006 + 0019                     = 1ec55
			// ports                9c40 + 01bb                             =  9dfb
			// sequence number      9dfb + 0102 + 0304                      =  a201
			// acknowledgment       a201 + 0506 + 0708                      =  ae0f
			// offset and flags     ae0f + 5018                             =  fe27
			// window               fe27 + 8001                             = 17e28
			// "hello" and padding  6865 + 6c6c + 6f00                      = 143d1
			// total                1ec55 + 17e28 + 143d1                   = 4ae4e
			// fold the carry       ae4e + 4                                =  ae52
			// complement           ffff - ae52                             =  51ad
			name:    "IPv4/fixed",
			src:     netip.MustParseAddr("192.0.2.1"),
			dst:     netip.MustParseAddr("198.51.100.2"),
			srcPort: 40000,
			dstPort: 443,
			seq:     0x01020304,
			ack:     0x05060708,
			window:  0x8001,
			payload: []byte("hello"),
			want: []byte{
				0x9c, 0x40, 0x01, 0xbb,
				0x01, 0x02, 0x03, 0x04,
				0x05, 0x06, 0x07, 0x08,
				0x50, 0x18, 0x80, 0x01,
				0x51, 0xad, 0x00, 0x00,
				0x68, 0x65, 0x6c, 0x6c, 0x6f,
			},
		},
		{
			// source address       2001 + 0db8 + 0001 + 000a               =  2dc4
			// destination address  2001 + 0db8 + 0002 + 000b               =  2dc6
			// length 24, protocol  2dc4 + 2dc6 + 0018 + 0006               =  5ba8
			// ports                3039 + 20fb                             =  5134
			// sequence number      5134 + dead + beef                      = 1eed0
			// acknowledgment       1eed0 + ffff + ffff                     = 3eece
			// offset and flags     3eece + 5018                            = 43ee6
			// window               43ee6 + ffff                            = 53ee5
			// payload              0102 + 0304                             =  0406
			// total                5ba8 + 53ee5 + 0406                     = 59e93
			// fold the carry       9e93 + 5                                =  9e98
			// complement           ffff - 9e98                             =  6167
			name:    "IPv6/fixed",
			src:     netip.MustParseAddr("2001:db8:1::a"),
			dst:     netip.MustParseAddr("2001:db8:2::b"),
			srcPort: 12345,
			dstPort: 8443,
			seq:     0xdeadbeef,
			ack:     0xffffffff,
			window:  0xffff,
			payload: []byte{0x01, 0x02, 0x03, 0x04},
			want: []byte{
				0x30, 0x39, 0x20, 0xfb,
				0xde, 0xad, 0xbe, 0xef,
				0xff, 0xff, 0xff, 0xff,
				0x50, 0x18, 0xff, 0xff,
				0x61, 0x67, 0x00, 0x00,
				0x01, 0x02, 0x03, 0x04,
			},
		},
	}
	for _, test := range fixed {
		t.Run(test.name, func(t *testing.T) {
			got := appendTCPSegment(nil, test.src, test.dst, test.srcPort, test.dstPort, test.seq, test.ack, test.window, test.payload)
			if !bytes.Equal(got, test.want) {
				t.Errorf("segment = %x, want %x", got, test.want)
			}
			reference := referenceTCPSegment(test.src, test.dst, test.srcPort, test.dstPort, test.seq, test.ack, test.window, test.payload)
			if !bytes.Equal(reference, test.want) {
				t.Errorf("reference segment = %x, want %x", reference, test.want)
			}
		})
	}
}

func TestAppendTCPSegmentMatchesReference(t *testing.T) {
	const seed = 20261227
	random := rand.New(rand.NewSource(seed))
	var buf []byte // reused, so every segment is written over the previous one
	for i := 0; i < 2000; i++ {
		var src, dst netip.Addr
		if i%2 == 0 {
			var a, b [4]byte
			random.Read(a[:])
			random.Read(b[:])
			src, dst = netip.AddrFrom4(a), netip.AddrFrom4(b)
		} else {
			var a, b [16]byte
			random.Read(a[:])
			random.Read(b[:])
			a[0], b[0] = 0x20, 0x20 // global unicast, never an IPv4-mapped address
			src, dst = netip.AddrFrom16(a), netip.AddrFrom16(b)
		}
		payload := make([]byte, random.Intn(1500))
		if i%5 == 0 {
			for j := range payload {
				payload[j] = 0xff // as many carries as possible
			}
		} else {
			random.Read(payload)
		}
		srcPort, dstPort := uint16(random.Uint32()), uint16(random.Uint32())
		seq, ack := random.Uint32(), random.Uint32()
		window := uint16(random.Uint32()) | 0x8000

		buf = appendTCPSegment(buf[:0], src, dst, srcPort, dstPort, seq, ack, window, payload)
		want := referenceTCPSegment(src, dst, srcPort, dstPort, seq, ack, window, payload)
		if !bytes.Equal(buf, want) {
			t.Fatalf("seed %d, case %d: segment = %x, want %x", seed, i, buf, want)
		}
	}
}

func TestAppendTCPSegmentUnmapsAddresses(t *testing.T) {
	src, dst := netip.MustParseAddr("192.0.2.1"), netip.MustParseAddr("198.51.100.2")
	mappedSrc, mappedDst := netip.AddrFrom16(src.As16()), netip.AddrFrom16(dst.As16())
	if !mappedSrc.Is4In6() || !mappedDst.Is4In6() {
		t.Fatal("test addresses are not IPv4-mapped")
	}
	want := appendTCPSegment(nil, src, dst, 40000, 443, 1, 2, 0x8000, []byte("payload"))
	for _, pair := range [][2]netip.Addr{{mappedSrc, dst}, {src, mappedDst}, {mappedSrc, mappedDst}} {
		got := appendTCPSegment(nil, pair[0], pair[1], 40000, 443, 1, 2, 0x8000, []byte("payload"))
		if !bytes.Equal(got, want) {
			t.Errorf("segment from %s to %s = %x, want %x", pair[0], pair[1], got, want)
		}
	}
}

func TestAppendTCPSegmentKeepsPrefix(t *testing.T) {
	src, dst := netip.MustParseAddr("192.0.2.1"), netip.MustParseAddr("198.51.100.2")
	want := appendTCPSegment(nil, src, dst, 40000, 443, 1, 2, 0x8000, []byte("payload"))
	got := appendTCPSegment([]byte("abc"), src, dst, 40000, 443, 1, 2, 0x8000, []byte("payload"))
	if !bytes.HasPrefix(got, []byte("abc")) {
		t.Fatalf("prefix was overwritten: %x", got)
	}
	if !bytes.Equal(got[3:], want) {
		t.Errorf("segment = %x, want %x", got[3:], want)
	}
}

func TestAppendTCPSegmentDoesNotAllocate(t *testing.T) {
	payload := bytes.Repeat([]byte{0xa5}, 1400)
	for _, test := range []struct {
		name     string
		src, dst netip.Addr
	}{
		{"IPv4", netip.MustParseAddr("192.0.2.1"), netip.MustParseAddr("198.51.100.2")},
		{"IPv6", netip.MustParseAddr("2001:db8:1::a"), netip.MustParseAddr("2001:db8:2::b")},
	} {
		t.Run(test.name, func(t *testing.T) {
			buf := make([]byte, 0, 20+len(payload))
			allocs := testing.AllocsPerRun(1000, func() {
				buf = appendTCPSegment(buf[:0], test.src, test.dst, 40000, 443, 1, 2, 0x8000, payload)
			})
			if allocs != 0 {
				t.Errorf("allocations = %v, want 0", allocs)
			}
			if len(buf) != 20+len(payload) {
				t.Errorf("segment length = %d, want %d", len(buf), 20+len(payload))
			}
		})
	}
}

func TestParseTCPSegment(t *testing.T) {
	payload := []byte("payload")

	t.Run("too short", func(t *testing.T) {
		segment := newTestSegment(0x18, nil, nil)
		for size := 0; size < len(segment); size++ {
			if _, ok := parseTCPSegment(segment[:size]); ok {
				t.Errorf("accepted a segment of %d bytes", size)
			}
		}
		if _, ok := parseTCPSegment(nil); ok {
			t.Error("accepted a nil segment")
		}
	})

	t.Run("data offset too small", func(t *testing.T) {
		segment := newTestSegment(0x18, nil, payload)
		for offset := byte(0); offset < 5; offset++ {
			segment[12] = offset << 4
			if _, ok := parseTCPSegment(segment); ok {
				t.Errorf("accepted data offset %d", offset)
			}
		}
	})

	t.Run("data offset out of range", func(t *testing.T) {
		segment := newTestSegment(0x18, make([]byte, 40), nil)
		if len(segment) != 60 {
			t.Fatalf("test segment has %d bytes, want 60", len(segment))
		}
		for size := 20; size < len(segment); size++ {
			if _, ok := parseTCPSegment(segment[:size]); ok {
				t.Errorf("accepted a 60 byte header in %d bytes", size)
			}
		}
		got, ok := parseTCPSegment(segment)
		if !ok {
			t.Fatal("rejected a header that fills the whole segment")
		}
		checkTestSegment(t, got, nil)
	})

	for _, test := range []struct {
		name    string
		options []byte
	}{
		{"no options", nil},
		{"valid options", []byte{
			2, 4, 0x05, 0xb4, // maximum segment size
			1, 1, // padding
			8, 10, 0, 0, 0, 1, 0, 0, 0, 2, // timestamps
		}},
		{"end of options", []byte{0, 0, 0, 0}},
		{"option length zero", []byte{2, 0, 0x05, 0xb4}},
		{"option length one", []byte{2, 1, 0x05, 0xb4}},
		{"option length too large", []byte{2, 40, 0x05, 0xb4}},
		{"option length missing", []byte{1, 1, 1, 2}},
	} {
		t.Run(test.name, func(t *testing.T) {
			segment := newTestSegment(0x18, test.options, payload)
			got, ok := parseTCPSegment(segment)
			if !ok {
				t.Fatal("segment was rejected")
			}
			checkTestSegment(t, got, payload)
			if got.SYN || !got.ACK || !got.PSH {
				t.Errorf("SYN, ACK, PSH = %t, %t, %t, want false, true, true", got.SYN, got.ACK, got.PSH)
			}
			if &got.Payload[0] != &segment[20+len(test.options)] {
				t.Error("payload was copied")
			}
		})
	}

	t.Run("flags", func(t *testing.T) {
		for flags := 0; flags <= 0xff; flags++ {
			got, ok := parseTCPSegment(newTestSegment(byte(flags), nil, payload))
			if !ok {
				t.Fatalf("rejected flags %#x", flags)
			}
			if got.SYN != (flags&0x02 != 0) || got.PSH != (flags&0x08 != 0) || got.ACK != (flags&0x10 != 0) {
				t.Errorf("flags %#x: SYN, ACK, PSH = %t, %t, %t", flags, got.SYN, got.ACK, got.PSH)
			}
		}
	})

	t.Run("reserved bits", func(t *testing.T) {
		segment := newTestSegment(0x18, nil, payload)
		segment[12] |= 0x0f
		got, ok := parseTCPSegment(segment)
		if !ok {
			t.Fatal("segment was rejected")
		}
		checkTestSegment(t, got, payload)
	})

	t.Run("round trip", func(t *testing.T) {
		src, dst := netip.MustParseAddr("2001:db8:1::a"), netip.MustParseAddr("2001:db8:2::b")
		for _, size := range []int{0, 1, 777, 1400} {
			want := bytes.Repeat([]byte{0x5a}, size)
			segment := appendTCPSegment(nil, src, dst, 40000, 443, 0x01020304, 0x05060708, 0x8001, want)
			got, ok := parseTCPSegment(segment)
			if !ok {
				t.Fatalf("rejected a segment with %d bytes of payload", size)
			}
			checkTestSegment(t, got, want)
			if got.SYN || !got.ACK || !got.PSH {
				t.Errorf("SYN, ACK, PSH = %t, %t, %t, want false, true, true", got.SYN, got.ACK, got.PSH)
			}
		}
	})
}

func FuzzParseTCPSegment(f *testing.F) {
	f.Add([]byte(nil))
	f.Add(make([]byte, 19))
	f.Add(make([]byte, 20))
	f.Add(newTestSegment(0x18, nil, nil))
	f.Add(newTestSegment(0x02, []byte{2, 4, 0x05, 0xb4}, nil))
	f.Add(newTestSegment(0x18, []byte{2, 0, 0x05, 0xb4}, []byte("payload")))
	f.Add(newTestSegment(0x18, make([]byte, 40), []byte("payload"))[:40])

	f.Fuzz(func(t *testing.T, b []byte) {
		segment, ok := parseTCPSegment(b)
		if len(b) < 20 {
			if ok {
				t.Fatalf("accepted a segment of %d bytes", len(b))
			}
			return
		}
		headerLen := int(b[12]>>4) * 4
		if want := headerLen >= 20 && headerLen <= len(b); ok != want {
			t.Fatalf("ok = %t, want %t for a %d byte header in %d bytes", ok, want, headerLen, len(b))
		}
		if ok && len(segment.Payload) != len(b)-headerLen {
			t.Fatalf("payload length = %d, want %d", len(segment.Payload), len(b)-headerLen)
		}
		if !ok && segment.Payload != nil {
			t.Fatal("rejected segment has a payload")
		}
	})
}
