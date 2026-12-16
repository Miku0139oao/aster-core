//go:build linux

package tproxy

import (
	"net/netip"
	"testing"
	"unsafe"

	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
)

func TestParseDSCPSkipsNonTOSControlMessages(t *testing.T) {
	_, err := parseDSCP(&unix.SocketControlMessage{
		Header: unix.Cmsghdr{Level: unix.SOL_IP, Type: unix.IP_RECVORIGDSTADDR},
		Data:   []byte{0},
	})
	require.Error(t, err)

	dscp, err := parseDSCP(&unix.SocketControlMessage{
		Header: unix.Cmsghdr{Level: unix.SOL_IP, Type: unix.IP_TOS},
		Data:   []byte{0xB8},
	})
	require.NoError(t, err)
	require.Equal(t, uint8(0x2e), dscp)
}

func appendControlMessage(buf []byte, level, typ int32, data []byte) []byte {
	start := len(buf)
	size := unix.CmsgSpace(len(data))
	buf = append(buf, make([]byte, size)...)
	hdr := (*unix.Cmsghdr)(unsafe.Pointer(&buf[start]))
	hdr.Level = level
	hdr.Type = typ
	hdr.SetLen(unix.CmsgLen(len(data)))
	copy(buf[start+unix.CmsgLen(0):], data)
	return buf
}

func rawSockaddrInet4(ip [4]byte, port uint16) []byte {
	data := make([]byte, unix.SizeofSockaddrInet4)
	sa := (*unix.RawSockaddrInet4)(unsafe.Pointer(&data[0]))
	sa.Family = unix.AF_INET
	p := (*[2]byte)(unsafe.Pointer(&sa.Port))
	p[0], p[1] = byte(port>>8), byte(port)
	sa.Addr = ip
	return data
}

func rawSockaddrInet6(ip [16]byte, port uint16) []byte {
	data := make([]byte, unix.SizeofSockaddrInet6)
	sa := (*unix.RawSockaddrInet6)(unsafe.Pointer(&data[0]))
	sa.Family = unix.AF_INET6
	p := (*[2]byte)(unsafe.Pointer(&sa.Port))
	p[0], p[1] = byte(port>>8), byte(port)
	sa.Addr = ip
	return data
}

func ipv4OrigDstOOB(ipv4 [4]byte, port uint16, tos byte, dscpFirst bool) []byte {
	orig := appendControlMessage(nil, unix.SOL_IP, unix.IP_ORIGDSTADDR, rawSockaddrInet4(ipv4, port))
	tosMsg := appendControlMessage(nil, unix.SOL_IP, unix.IP_TOS, []byte{tos})
	if dscpFirst {
		return append(tosMsg, orig...)
	}
	return append(orig, tosMsg...)
}

func TestParseUDPOOBExtractsOrigDstAndDSCPInOneWalk(t *testing.T) {
	ipv4 := [4]byte{198, 51, 100, 1}
	for _, dscpFirst := range []bool{false, true} {
		oob := ipv4OrigDstOOB(ipv4, 53, 0xB8, dscpFirst)
		got, dscp, err := parseUDPOOB(oob)
		require.NoError(t, err)
		require.Equal(t, netip.AddrPortFrom(netip.AddrFrom4(ipv4), 53), got)
		require.Equal(t, uint8(0x2e), dscp)
	}

	ipv6 := [16]byte{0x20, 0x01, 0x0d, 0xb8, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0x01}
	oob := appendControlMessage(nil, unix.SOL_IPV6, unix.IPV6_ORIGDSTADDR, rawSockaddrInet6(ipv6, 443))
	oob = appendControlMessage(oob, unix.SOL_IPV6, unix.IPV6_TCLASS, []byte{0x28})
	got, dscp, err := parseUDPOOB(oob)
	require.NoError(t, err)
	require.Equal(t, netip.AddrPortFrom(netip.AddrFrom16(ipv6), 443), got)
	require.Equal(t, uint8(0x0a), dscp)

	// Non-TOS control messages are skipped without allocating an error.
	oob = appendControlMessage(nil, unix.SOL_IP, unix.IP_ORIGDSTADDR, rawSockaddrInet4(ipv4, 53))
	oob = appendControlMessage(oob, unix.SOL_IP, unix.IP_RECVORIGDSTADDR, []byte{0})
	got, dscp, err = parseUDPOOB(oob)
	require.NoError(t, err)
	require.Equal(t, netip.AddrPortFrom(netip.AddrFrom4(ipv4), 53), got)
	require.Zero(t, dscp)

	// Missing origdst or malformed oob fails.
	_, _, err = parseUDPOOB(appendControlMessage(nil, unix.SOL_IP, unix.IP_TOS, []byte{0xB8}))
	require.Error(t, err)
	_, _, err = parseUDPOOB([]byte{1, 2, 3})
	require.Error(t, err)
}

func TestParseUDPOOBDoesNotAllocate(t *testing.T) {
	oob := ipv4OrigDstOOB([4]byte{198, 51, 100, 1}, 53, 0xB8, false)
	want := netip.AddrPortFrom(netip.AddrFrom4([4]byte{198, 51, 100, 1}), 53)
	var got netip.AddrPort
	var dscp uint8
	var err error
	allocs := testing.AllocsPerRun(200, func() {
		got, dscp, err = parseUDPOOB(oob)
	})
	require.NoError(t, err)
	require.Equal(t, want, got)
	require.Equal(t, uint8(0x2e), dscp)
	require.Zero(t, allocs)
}

func BenchmarkParseUDPOOB(b *testing.B) {
	oob := ipv4OrigDstOOB([4]byte{198, 51, 100, 1}, 53, 0xB8, false)
	want := netip.AddrPortFrom(netip.AddrFrom4([4]byte{198, 51, 100, 1}), 53)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		got, dscp, err := parseUDPOOB(oob)
		if err != nil || got != want || dscp != 0x2e {
			b.Fatalf("got=%v dscp=%d err=%v", got, dscp, err)
		}
	}
}
