//go:build linux

package process

import (
	"errors"
	"net"
	"net/netip"
	"os"
	"syscall"
	"testing"
	"time"
)

const socketTestTimeout = 5 * time.Second

func TestFindProcessDualStackSocket(t *testing.T) {
	t.Run("tcp", func(t *testing.T) {
		listener, err := net.ListenTCP("tcp", &net.TCPAddr{IP: net.IPv6unspecified})
		if err != nil {
			t.Skipf("IPv6 is not available: %v", err)
		}
		defer listener.Close()
		if err = listener.SetDeadline(time.Now().Add(socketTestTimeout)); err != nil {
			t.Fatal(err)
		}

		target := netip.AddrPortFrom(netip.MustParseAddr("127.0.0.1"), listener.Addr().(*net.TCPAddr).AddrPort().Port())
		client, err := net.DialTimeout("tcp4", target.String(), socketTestTimeout)
		if err != nil {
			t.Skipf("dual-stack sockets are not available: %v", err)
		}
		defer client.Close()
		server, err := listener.Accept()
		if err != nil {
			t.Fatal(err)
		}
		defer server.Close()

		requireSocketDiag(t, TCP, client.LocalAddr().(*net.TCPAddr).AddrPort())
		requireOwnSocket(t, TCP, target)
	})

	t.Run("udp", func(t *testing.T) {
		receiver := listenIPv4UDP(t)
		sender, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv6unspecified})
		if err != nil {
			t.Skipf("IPv6 is not available: %v", err)
		}
		defer sender.Close()
		if _, err = sender.WriteTo([]byte("ping"), receiver.LocalAddr()); err != nil {
			t.Skipf("dual-stack sockets are not available: %v", err)
		}

		if err = receiver.SetReadDeadline(time.Now().Add(socketTestTimeout)); err != nil {
			t.Fatal(err)
		}
		// The receiver sees the dual-stack sender as a plain IPv4 source, which
		// is what a rule lookup gets as well.
		_, source, err := receiver.ReadFromUDPAddrPort(make([]byte, 16))
		if err != nil {
			t.Fatal(err)
		}

		requireSocketDiag(t, UDP, receiver.LocalAddr().(*net.UDPAddr).AddrPort())
		requireOwnSocket(t, UDP, source)
	})
}

// An IPv4 socket must win over an IPv6 socket that uses the same port.
func TestFindProcessPrefersIPv4Socket(t *testing.T) {
	ipv4 := listenIPv4UDP(t)
	source := ipv4.LocalAddr().(*net.UDPAddr).AddrPort()
	requireSocketDiag(t, UDP, source)

	ipv6, err := net.ListenUDP("udp6", &net.UDPAddr{IP: net.IPv6unspecified, Port: int(source.Port())})
	if err != nil {
		t.Skipf("cannot listen on the same IPv6 port: %v", err)
	}
	defer ipv6.Close()

	_, inode, err := resolveSocketByNetlink(UDP, source.Addr().Unmap(), int(source.Port()))
	if err != nil {
		t.Fatal(err)
	}
	if want := socketInode(t, ipv4); inode != want {
		t.Fatalf("inode = %d, want the IPv4 socket %d", inode, want)
	}
}

// A socket bound to a native IPv6 address cannot send IPv4 packets, so it must
// not be reported for an IPv4 source that happens to use the same port.
func TestFindProcessIgnoresNativeIPv6Socket(t *testing.T) {
	conn, err := net.ListenUDP("udp6", &net.UDPAddr{IP: net.IPv6loopback})
	if err != nil {
		t.Skipf("IPv6 is not available: %v", err)
	}
	defer conn.Close()
	port := int(conn.LocalAddr().(*net.UDPAddr).AddrPort().Port())

	// The IPv6 lookup has to find the socket, otherwise the IPv4 lookup below
	// would prove nothing.
	_, inode, err := resolveSocketByNetlink(UDP, netip.IPv6Loopback(), port)
	if errors.Is(err, ErrNotFound) {
		t.Fatalf("IPv6 socket [::1]:%d not found", port)
	}
	if err != nil {
		t.Skipf("socket lookup is not available: %v", err)
	}
	if want := socketInode(t, conn); inode != want {
		t.Fatalf("inode = %d, want the IPv6 socket %d", inode, want)
	}

	_, inode, err = resolveSocketByNetlink(UDP, netip.MustParseAddr("127.0.0.1"), port)
	if !errors.Is(err, ErrNotFound) {
		t.Fatalf("IPv4 lookup of port %d returned inode %d, error %v, want %v", port, inode, err, ErrNotFound)
	}
}

func TestFindProcessUnusedPortIsNotFound(t *testing.T) {
	requireSocketDiag(t, UDP, listenIPv4UDP(t).LocalAddr().(*net.UDPAddr).AddrPort())

	// Another program may take a port right after it is released, so a few
	// ports are tried before giving up.
	var lastErr error
	for i := 0; i < 5; i++ {
		conn, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
		if err != nil {
			t.Fatal(err)
		}
		source := conn.LocalAddr().(*net.UDPAddr).AddrPort()
		if err = conn.Close(); err != nil {
			t.Fatal(err)
		}

		_, _, lastErr = FindProcessName(UDP, source.Addr().Unmap(), int(source.Port()))
		if errors.Is(lastErr, ErrNotFound) {
			return
		}
	}
	t.Fatalf("lookup of an unused port returned %v, want %v", lastErr, ErrNotFound)
}

func listenIPv4UDP(t *testing.T) *net.UDPConn {
	t.Helper()
	conn, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	return conn
}

// requireSocketDiag looks up a plain IPv4 socket of this process. It skips the
// test when the system does not allow socket lookups at all.
func requireSocketDiag(t *testing.T, network string, source netip.AddrPort) {
	t.Helper()
	_, _, err := FindProcessName(network, source.Addr().Unmap(), int(source.Port()))
	if errors.Is(err, ErrNotFound) {
		t.Fatalf("IPv4 %s socket %s not found", network, source)
	}
	if err != nil {
		t.Skipf("socket lookup is not available: %v", err)
	}
}

func requireOwnSocket(t *testing.T, network string, source netip.AddrPort) {
	t.Helper()
	want, err := os.Readlink("/proc/self/exe")
	if err != nil {
		t.Skipf("/proc is not available: %v", err)
	}

	uid, name, err := FindProcessName(network, source.Addr().Unmap(), int(source.Port()))
	if err != nil {
		t.Fatalf("find process of %s %s: %v", network, source, err)
	}
	if name != want {
		t.Fatalf("process of %s %s = %q, want %q", network, source, name, want)
	}
	if wantUID := uint32(os.Geteuid()); uid != wantUID {
		t.Fatalf("uid of %s %s = %d, want %d", network, source, uid, wantUID)
	}
}

func socketInode(t *testing.T, conn syscall.Conn) uint32 {
	t.Helper()
	raw, err := conn.SyscallConn()
	if err != nil {
		t.Fatal(err)
	}
	var (
		stat    syscall.Stat_t
		statErr error
	)
	if err = raw.Control(func(fd uintptr) { statErr = syscall.Fstat(int(fd), &stat) }); err != nil {
		t.Fatal(err)
	}
	if statErr != nil {
		t.Fatal(statErr)
	}
	return uint32(stat.Ino)
}
