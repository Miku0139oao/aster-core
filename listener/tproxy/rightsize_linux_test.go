//go:build linux

package tproxy

import (
	"bytes"
	"net"
	"net/netip"
	"testing"
	"time"

	"github.com/Miku0139oao/aster-core/common/pool"
	C "github.com/Miku0139oao/aster-core/constant"
)

type rightSizeCaptureTunnel struct {
	packets chan C.UDPPacket
}

func (rightSizeCaptureTunnel) HandleTCPConn(net.Conn, *C.Metadata) {}
func (t rightSizeCaptureTunnel) HandleUDPPacket(p C.UDPPacket, _ *C.Metadata) {
	t.packets <- p
}
func (rightSizeCaptureTunnel) NatTable() C.NatTable { return nil }

func rightSizeClassCap(n int) int {
	c := 64
	for c < n {
		c <<= 1
	}
	return c
}

// TestListenLocalConnRightSizesReads drives the local reply socket read loop in
// listenLocalConn over loopback and pins the buffer class handed to
// handlePacketConn, mirroring the tunnel.NatTable reply path. It skips when the
// environment cannot create a transparent UDP socket.
func TestListenLocalConnRightSizesReads(t *testing.T) {
	// The client socket owns lAddr: listenLocalConn binds the spoofed remote
	// address (rAddr, port 0 lets the kernel pick) and connects to lAddr, so
	// packets written by the client arrive from the connected peer.
	client, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 0})
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()

	lAddr := client.LocalAddr().(*net.UDPAddr).AddrPort()
	rAddr := netip.MustParseAddrPort("127.0.0.1:0")
	tunnel := rightSizeCaptureTunnel{packets: make(chan C.UDPPacket, 1)}
	lc, err := listenLocalConn(rAddr, lAddr, tunnel)
	if err != nil {
		t.Skipf("transparent UDP socket unavailable: %v", err)
	}
	t.Cleanup(func() { _ = lc.Close() })
	lcAddr := lc.LocalAddr()

	for _, size := range []int{1, 200, 2048, 2049} {
		payload := make([]byte, size)
		for i := range payload {
			payload[i] = byte(i*17 + size)
		}
		if _, err := client.WriteTo(payload, lcAddr); err != nil {
			t.Fatalf("size=%d: write: %v", size, err)
		}

		var pkt C.UDPPacket
		select {
		case pkt = <-tunnel.packets:
		case <-time.After(5 * time.Second):
			t.Fatalf("size=%d: timed out waiting for packet", size)
		}
		data := pkt.Data()
		if !bytes.Equal(data, payload) {
			t.Fatalf("size=%d: payload mismatch: got %d bytes", size, len(data))
		}
		wantCap := pool.UDPBufferSize
		if size <= 2048 {
			wantCap = rightSizeClassCap(size)
		}
		if cap(data) != wantCap {
			t.Fatalf("size=%d: cap=%d, want %d", size, cap(data), wantCap)
		}
		pkt.Drop()

		reused := pool.Get(wantCap)
		if cap(reused) != wantCap {
			t.Fatalf("size=%d: reused cap=%d, want %d", size, cap(reused), wantCap)
		}
		if err := pool.Put(reused); err != nil {
			t.Fatalf("size=%d: pool put: %v", size, err)
		}
	}
}
