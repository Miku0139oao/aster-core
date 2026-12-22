//go:build linux

package tproxy

import (
	"bytes"
	"fmt"
	"net"
	"net/netip"
	"sync/atomic"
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

	for _, size := range []int{1, 200, 2048, 2049, pool.UDPBufferSize - 1, pool.UDPBufferSize} {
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

type readLocalResult struct {
	data []byte
	err  error
}

// TestReadLocalUDPIdleAndLargeDatagram pins the transparent reply read helper:
// an idle reader blocked waiting for readability must not hold a pooled 16 KiB
// slab, and datagrams up to pool.UDPBufferSize must arrive intact and
// right-sized. It uses an ordinary connected loopback socket so it does not
// need transparent proxy privileges.
func TestReadLocalUDPIdleAndLargeDatagram(t *testing.T) {
	server, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = server.Close() })
	client, err := net.DialUDP("udp4", nil, server.LocalAddr().(*net.UDPAddr))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = client.Close() })
	rc, err := server.SyscallConn()
	if err != nil {
		t.Fatal(err)
	}

	var outstanding atomic.Int64
	var acquires atomic.Int64
	acquire := func() []byte {
		acquires.Add(1)
		outstanding.Add(1)
		return pool.Get(pool.UDPBufferSize)
	}
	release := func(buf []byte) {
		outstanding.Add(-1)
		_ = pool.Put(buf)
	}
	// waitReaderIdle waits for the reader to settle back into its poll wait.
	// Each readLocalUDP attempt acquires a pooled buffer inside the RawConn
	// callback and releases it again on EAGAIN before returning to wait, so
	// outstanding is transiently 1 while that callback runs; a single sample
	// right after the previous result was released can catch the next attempt
	// mid-cycle.
	waitReaderIdle := func(what string) {
		t.Helper()
		deadline := time.Now().Add(5 * time.Second)
		for {
			got := outstanding.Load()
			if got == 0 {
				return
			}
			if time.Now().After(deadline) {
				t.Fatalf("%s: outstanding buffers = %d, want 0", what, got)
			}
			time.Sleep(time.Millisecond)
		}
	}
	results := make(chan readLocalResult, 8)
	go func() {
		for {
			data, err := readLocalUDP(rc, acquire, release)
			results <- readLocalResult{data: data, err: err}
			if err != nil {
				return
			}
		}
	}()

	// Let the reader reach its wait with no queued data.
	time.Sleep(100 * time.Millisecond)
	waitReaderIdle("idle local reader")
	if got := acquires.Load(); got > 2 {
		t.Fatalf("idle local reader acquired %d buffers while waiting, want at most 2", got)
	}

	for _, size := range []int{1, 200, 2048, 2049, pool.UDPBufferSize} {
		payload := make([]byte, size)
		for i := range payload {
			payload[i] = byte(i*13 + size)
		}
		if _, err := client.Write(payload); err != nil {
			t.Fatalf("size=%d: write: %v", size, err)
		}
		var res readLocalResult
		select {
		case res = <-results:
		case <-time.After(5 * time.Second):
			t.Fatalf("size=%d: timed out waiting for local read", size)
		}
		if res.err != nil {
			t.Fatalf("size=%d: read error: %v", size, res.err)
		}
		if !bytes.Equal(res.data, payload) {
			t.Fatalf("size=%d: payload mismatch: got %d bytes", size, len(res.data))
		}
		wantCap := pool.UDPBufferSize
		if size <= 2048 {
			wantCap = rightSizeClassCap(size)
		}
		if cap(res.data) != wantCap {
			t.Fatalf("size=%d: cap=%d, want %d", size, cap(res.data), wantCap)
		}
		release(res.data)
		waitReaderIdle(fmt.Sprintf("size=%d", size))
	}
}
