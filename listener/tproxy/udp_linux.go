//go:build linux

package tproxy

import (
	"fmt"
	"net"
	"net/netip"
	"os"
	"strconv"
	"syscall"
	"unsafe"

	PK "github.com/Miku0139oao/aster-core/common/net/packet"

	"golang.org/x/sys/unix"
)

const (
	IPV6_TRANSPARENT     = 0x4b
	IPV6_RECVORIGDSTADDR = 0x4a
)

// dialUDP acts like net.DialUDP for transparent proxy.
// It binds to a non-local address(`lAddr`).
func dialUDP(network string, lAddr, rAddr netip.AddrPort) (uc *net.UDPConn, err error) {
	rSockAddr, err := udpAddrToSockAddr(rAddr)
	if err != nil {
		return nil, err
	}

	lSockAddr, err := udpAddrToSockAddr(lAddr)
	if err != nil {
		return nil, err
	}

	fd, err := syscall.Socket(udpAddrFamily(network, lAddr, rAddr), syscall.SOCK_DGRAM, 0)
	if err != nil {
		return nil, err
	}

	defer func() {
		if err != nil && fd >= 0 {
			syscall.Close(fd)
		}
	}()

	if err = syscall.SetsockoptInt(fd, syscall.SOL_SOCKET, syscall.SO_REUSEADDR, 1); err != nil {
		return nil, err
	}

	if err = syscall.SetsockoptInt(fd, syscall.SOL_IP, syscall.IP_TRANSPARENT, 1); err != nil {
		return nil, err
	}

	if err = syscall.Bind(fd, lSockAddr); err != nil {
		return nil, err
	}

	if err = syscall.Connect(fd, rSockAddr); err != nil {
		return nil, err
	}

	fdFile := os.NewFile(uintptr(fd), fmt.Sprintf("net-udp-dial-%s", rAddr.String()))
	// fdFile now owns fd; clear the raw descriptor so the early-return cleanup
	// cannot close the same numeric descriptor a second time after fdFile.Close.
	fd = -1
	defer fdFile.Close()

	c, err := net.FileConn(fdFile)
	if err != nil {
		return nil, err
	}

	return c.(*net.UDPConn), nil
}

func udpAddrToSockAddr(addr netip.AddrPort) (syscall.Sockaddr, error) {
	if addr.Addr().Is4() {
		return &syscall.SockaddrInet4{Addr: addr.Addr().As4(), Port: int(addr.Port())}, nil
	}

	zoneID, err := strconv.ParseUint(addr.Addr().Zone(), 10, 32)
	if err != nil {
		zoneID = 0
	}

	return &syscall.SockaddrInet6{Addr: addr.Addr().As16(), Port: int(addr.Port()), ZoneId: uint32(zoneID)}, nil
}

func udpAddrFamily(net string, lAddr, rAddr netip.AddrPort) int {
	switch net[len(net)-1] {
	case '4':
		return syscall.AF_INET
	case '6':
		return syscall.AF_INET6
	}

	if lAddr.Addr().Is4() && rAddr.Addr().Is4() {
		return syscall.AF_INET
	}
	return syscall.AF_INET6
}

// parseUDPOOB extracts the original destination and DSCP from the control
// messages received with a TPROXY datagram in one zero-allocation walk over the
// oob buffer. DSCP is 0 when the kernel did not report an IP_TOS/IPV6_TCLASS
// control message. It replaces the previous ParseSocketControlMessage loop
// that allocated a slice, Sockaddr values and an error per control message.
func parseUDPOOB(oob []byte) (rAddr netip.AddrPort, dscp uint8, err error) {
	var (
		haveDst  bool
		haveDSCP bool
		dstErr   error
	)
	for len(oob) > 0 {
		if len(oob) < unix.SizeofCmsghdr {
			break
		}
		hdr, data, rest, parseErr := unix.ParseOneSocketControlMessage(oob)
		if parseErr != nil {
			return netip.AddrPort{}, dscp, fmt.Errorf("parse control message: %w", parseErr)
		}
		oob = rest
		if !haveDst {
			switch {
			case hdr.Level == unix.SOL_IP && hdr.Type == unix.IP_ORIGDSTADDR:
				if len(data) < unix.SizeofSockaddrInet4 {
					if dstErr == nil {
						dstErr = unix.EINVAL
					}
					continue
				}
				sa := (*unix.RawSockaddrInet4)(unsafe.Pointer(&data[0]))
				p := (*[2]byte)(unsafe.Pointer(&sa.Port))
				rAddr = netip.AddrPortFrom(netip.AddrFrom4(sa.Addr), uint16(p[0])<<8|uint16(p[1]))
				haveDst = true
				continue
			case hdr.Level == unix.SOL_IPV6 && hdr.Type == unix.IPV6_ORIGDSTADDR:
				if len(data) < unix.SizeofSockaddrInet6 {
					if dstErr == nil {
						dstErr = unix.EINVAL
					}
					continue
				}
				sa := (*unix.RawSockaddrInet6)(unsafe.Pointer(&data[0]))
				p := (*[2]byte)(unsafe.Pointer(&sa.Port))
				rAddr = netip.AddrPortFrom(netip.AddrFrom16(sa.Addr), uint16(p[0])<<8|uint16(p[1]))
				haveDst = true
				continue
			}
		}
		if !haveDSCP && isDSCPControlMessage(hdr.Level, hdr.Type) {
			if d, ok := dscpFromData(data); ok {
				dscp = d
				haveDSCP = true
			}
		}
	}
	if !haveDst {
		if dstErr != nil {
			return netip.AddrPort{}, dscp, fmt.Errorf("retrieve destination: %w", dstErr)
		}
		return netip.AddrPort{}, dscp, fmt.Errorf("retrieve destination: %w", unix.ENOMSG)
	}
	return rAddr, dscp, nil
}

func isDSCPControlMessage(level, typ int32) bool {
	return (level == unix.SOL_IP && typ == unix.IP_TOS) ||
		(level == unix.SOL_IPV6 && typ == unix.IPV6_TCLASS)
}

func dscpFromData(data []byte) (uint8, bool) {
	if len(data) < 1 {
		return 0, false
	}
	return data[0] >> 2, true
}

func parseDSCP(m *unix.SocketControlMessage) (uint8, error) {
	if m != nil && isDSCPControlMessage(m.Header.Level, m.Header.Type) {
		if dscp, ok := dscpFromData(m.Data); ok {
			return dscp, nil
		}
	}
	return 0, fmt.Errorf("not a DSCP control message")
}

// readLocalUDP waits for rc to become readable and reads one datagram from the
// connected transparent local socket into a pooled buffer. The buffer is
// acquired inside the RawConn callback and returned on EAGAIN before the
// callback waits for readability, so an idle socket does not pin a 16 KiB slab
// while blocked. The returned slice is right-sized and owned by the caller.
func readLocalUDP(rc syscall.RawConn, acquire func() []byte, release func([]byte)) ([]byte, error) {
	var (
		buf     []byte
		readN   int
		readErr error
	)
	err := rc.Read(func(fd uintptr) bool {
		buf = acquire()
		var (
			n    int
			rerr error
		)
		for {
			n, rerr = unix.Read(int(fd), buf)
			if rerr != unix.EINTR {
				break
			}
		}
		if rerr == unix.EAGAIN || rerr == unix.EWOULDBLOCK || rerr == unix.EINTR {
			release(buf)
			buf = nil
			return false
		}
		if rerr != nil {
			release(buf)
			buf = nil
			readErr = rerr
			return true
		}
		readN = n
		return true
	})
	if err != nil {
		if buf != nil {
			release(buf)
		}
		return nil, err
	}
	if readErr != nil {
		if readErr == unix.EBADF {
			return nil, net.ErrClosed
		}
		return nil, readErr
	}
	buf = PK.RightSizeBuf(buf, readN)
	return buf[:readN], nil
}
