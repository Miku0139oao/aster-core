package outbound

import (
	"context"
	"errors"
	"io"
	"net"
	"net/netip"
	"os"
	"testing"
	"time"

	N "github.com/Miku0139oao/aster-core/common/net"
	"github.com/Miku0139oao/aster-core/common/net/deadline"
	C "github.com/Miku0139oao/aster-core/constant"
	"github.com/Miku0139oao/aster-core/constant/features"
)

// plainConn and plainPacketConn hide every optional method of the wrapped connection.
type plainConn struct{ net.Conn }

type plainPacketConn struct{ net.PacketConn }

// readWithBufferConn looks like a connection of a userspace IP stack.
type readWithBufferConn struct{ net.Conn }

func (readWithBufferConn) ReadWithBuffer(func(sizeHint int) []byte) (int, error) {
	return 0, io.EOF
}

func TestNewConnDeadlineWrapper(t *testing.T) {
	client, server := net.Pipe()
	defer client.Close()
	defer server.Close()
	proxy := NewBase(BaseOption{Name: "test", Type: C.WireGuard})

	testCases := []struct {
		name        string
		conn        net.Conn
		wantWrapped bool
	}{
		{"ordinary connection", plainConn{client}, true},
		{"IP stack connection", readWithBufferConn{client}, false},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			if wrapped := deadline.IsConn(NewConn(tc.conn, proxy).(*conn).ExtendedConn); wrapped != tc.wantWrapped {
				t.Fatalf("deadline wrapper = %v, want %v", wrapped, tc.wantWrapped)
			}
		})
	}
}

// TestIPStackUDPReadDeadline runs the same reads on the UDP sockets of both IP stacks,
// once with their native deadlines and once with the deadline wrapper that other outbounds use.
func TestIPStackUDPReadDeadline(t *testing.T) {
	proxy := NewBase(BaseOption{Name: "test", Type: C.WireGuard})
	variants := []struct {
		name string
		wrap func(t *testing.T, pc net.PacketConn) N.EnhancePacketConn
	}{
		{"native", func(t *testing.T, pc net.PacketConn) N.EnhancePacketConn {
			c := NewPacketConn(pc, proxy)
			if _, wrapped := c.(*packetConn).EnhancePacketConn.(*deadline.EnhancePacketConn); wrapped {
				t.Fatalf("%T got a deadline wrapper", pc)
			}
			return c
		}},
		{"wrapped", func(t *testing.T, pc net.PacketConn) N.EnhancePacketConn {
			c := NewPacketConn(plainPacketConn{pc}, proxy)
			if _, wrapped := c.(*packetConn).EnhancePacketConn.(*deadline.EnhancePacketConn); !wrapped {
				t.Fatal("an ordinary packet connection got no deadline wrapper")
			}
			return c
		}},
	}
	for _, mode := range []string{ipStackMips, ipStackGVisor} {
		t.Run(mode, func(t *testing.T) {
			if mode == ipStackGVisor && !features.WithGVisor {
				t.Skip("built without gVisor")
			}
			localAddr := netip.MustParseAddr("172.16.0.2")
			stack, err := newIPStack(IPStackOption{Mode: mode}, []netip.Prefix{netip.PrefixFrom(localAddr, localAddr.BitLen())}, 1280)
			if err != nil {
				t.Fatalf("newIPStack: %v", err)
			}
			t.Cleanup(func() { _ = stack.Close() })
			if err = stack.Start(); err != nil {
				t.Fatalf("Start: %v", err)
			}

			for _, variant := range variants {
				t.Run(variant.name, func(t *testing.T) {
					testIPStackUDPReadDeadline(t, stack, localAddr, variant.wrap)
				})
			}
		})
	}
}

func testIPStackUDPReadDeadline(t *testing.T, stack ipStack, localAddr netip.Addr, wrap func(t *testing.T, pc net.PacketConn) N.EnhancePacketConn) {
	const (
		readTimeout = 200 * time.Millisecond
		testTimeout = 5 * time.Second
	)
	ctx, cancel := context.WithTimeout(context.Background(), testTimeout)
	defer cancel()

	// listen returns a socket and the address that reaches it from within the stack.
	listen := func() (net.PacketConn, *net.UDPAddr) {
		pc, err := stack.ListenUDP(ctx, "udp", netip.AddrPort{})
		if err != nil {
			t.Fatalf("ListenUDP: %v", err)
		}
		t.Cleanup(func() { _ = pc.Close() })
		port := pc.LocalAddr().(*net.UDPAddr).Port
		return pc, net.UDPAddrFromAddrPort(netip.AddrPortFrom(localAddr, uint16(port)))
	}
	rawConn, connAddr := listen()
	peer, peerAddr := listen()
	pc := wrap(t, rawConn)

	type udpRead struct {
		data string
		addr net.Addr
		err  error
	}
	reads := []struct {
		name string
		read func() udpRead
	}{
		{"WaitReadFrom", func() udpRead {
			data, put, addr, err := pc.WaitReadFrom()
			read := udpRead{string(data), addr, err}
			if put != nil {
				put()
			}
			return read
		}},
		{"ReadFrom", func() udpRead {
			buf := make([]byte, 64)
			n, addr, err := pc.ReadFrom(buf)
			return udpRead{string(buf[:n]), addr, err}
		}},
	}
	for _, tc := range reads {
		// start begins a read, the returned function waits for its result.
		start := func() (result func() udpRead) {
			done := make(chan udpRead, 1)
			go func() { done <- tc.read() }()
			return func() udpRead {
				select {
				case read := <-done:
					return read
				case <-ctx.Done():
					t.Fatalf("%s did not return in time", tc.name)
					return udpRead{}
				}
			}
		}

		if err := pc.SetReadDeadline(time.Now().Add(readTimeout)); err != nil {
			t.Fatalf("SetReadDeadline: %v", err)
		}
		if read := start()(); !errors.Is(read.err, os.ErrDeadlineExceeded) {
			t.Fatalf("%s = %+v, want an expired deadline", tc.name, read)
		}
		if read := start()(); !errors.Is(read.err, os.ErrDeadlineExceeded) {
			t.Fatalf("%s = %+v, want the deadline to stay expired", tc.name, read)
		}

		if err := pc.SetReadDeadline(time.Time{}); err != nil {
			t.Fatalf("clear the read deadline: %v", err)
		}
		result := start()
		payload := "answer for " + tc.name
		if _, err := peer.WriteTo([]byte(payload), connAddr); err != nil {
			t.Fatalf("WriteTo: %v", err)
		}
		read := result()
		if read.err != nil || read.data != payload {
			t.Fatalf("%s after the deadline was cleared = %+v, want %q", tc.name, read, payload)
		}
		if read.addr == nil || read.addr.String() != peerAddr.String() {
			t.Fatalf("%s source = %v, want %v", tc.name, read.addr, peerAddr)
		}
	}
}
