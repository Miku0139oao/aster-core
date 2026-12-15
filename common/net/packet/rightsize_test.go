package packet

import (
	"errors"
	"fmt"
	"net"
	"runtime"
	"testing"

	"github.com/Miku0139oao/aster-core/common/pool"
)

// wantedCap is the allocator class cap a datagram of n bytes must retain after
// WaitReadFrom/RightSizeBuf: the next power-of-two class >= max(64, n) for
// n <= 2 KiB, and the full read slab above that.
func wantedCap(n int) int {
	if n <= 0 {
		return 0
	}
	if n > udpRightSizeThreshold {
		return pool.UDPBufferSize
	}
	c := 64
	for c < n {
		c <<= 1
	}
	return c
}

type failingStubPacketConn struct {
	stubPacketConn
	err error
}

func (c *failingStubPacketConn) ReadFrom([]byte) (int, net.Addr, error) {
	return 0, nil, c.err
}

func TestRightSizeBufBoundaries(t *testing.T) {
	for _, n := range []int{0, 1, 63, 64, 65, 200, 512, 1024, 1025, 1400, 2047, 2048, 2049, 4096, pool.UDPBufferSize} {
		buf := pool.Get(pool.UDPBufferSize)
		for i := range buf {
			buf[i] = byte(i)
		}
		origLen := len(buf)

		got := RightSizeBuf(buf, n)
		if n <= 0 || n > udpRightSizeThreshold || n >= origLen {
			if &got[0] != &buf[0] || len(got) != origLen {
				t.Fatalf("n=%d: expected original slab back, len=%d want %d", n, len(got), origLen)
			}
			if err := pool.Put(got); err != nil {
				t.Fatalf("n=%d: put original slab: %v", n, err)
			}
			continue
		}

		if len(got) != n {
			t.Fatalf("n=%d: len=%d", n, len(got))
		}
		if want := wantedCap(n); cap(got) != want {
			t.Fatalf("n=%d: cap=%d, want %d", n, cap(got), want)
		}
		for i := 0; i < n; i++ {
			if got[i] != byte(i) {
				t.Fatalf("n=%d: byte %d = %d, want %d", n, i, got[i], byte(i))
			}
		}
		// The right-sized slice must be a legal allocator Put argument even
		// though len < cap: the class cap survives the pool round trip.
		if err := pool.Put(got); err != nil {
			t.Fatalf("n=%d: put right-sized buffer: %v", n, err)
		}
		reused := pool.Get(wantedCap(n))
		if cap(reused) != wantedCap(n) || len(reused) != wantedCap(n) {
			t.Fatalf("n=%d: round-trip len/cap = %d/%d, want %d", n, len(reused), cap(reused), wantedCap(n))
		}
		if err := pool.Put(reused); err != nil {
			t.Fatalf("n=%d: put round-tripped buffer: %v", n, err)
		}
	}
}

func TestWaitReadFromGenericRightSizeBoundaries(t *testing.T) {
	addr := &net.UDPAddr{IP: net.IPv4(192, 0, 2, 1), Port: 53}
	for _, size := range []int{1, 64, 65, 200, 512, 1024, 1025, 1400, 2047, 2048, 2049, 4096} {
		payload := make([]byte, size)
		for i := range payload {
			payload[i] = byte(i * 7)
		}
		pc := NewEnhancePacketConn(&stubPacketConn{payload: payload, addr: addr})
		data, put, gotAddr, err := pc.WaitReadFrom()
		if err != nil {
			t.Fatalf("size=%d: %v", size, err)
		}
		if put == nil {
			t.Fatalf("size=%d: nil put", size)
		}
		if len(data) != size {
			t.Fatalf("size=%d: len(data)=%d", size, len(data))
		}
		if want := wantedCap(size); cap(data) != want {
			t.Fatalf("size=%d: cap(data)=%d, want %d", size, cap(data), want)
		}
		for i, b := range data {
			if b != payload[i] {
				t.Fatalf("size=%d: byte %d = %d, want %d", size, i, b, payload[i])
			}
		}
		if gotAddr == nil || gotAddr.String() != addr.String() {
			t.Fatalf("size=%d: addr=%v, want %v", size, gotAddr, addr)
		}
		put()
		put() // idempotent double put must not corrupt the allocator
	}
}

func TestWaitReadFromGenericZeroLength(t *testing.T) {
	addr := &net.UDPAddr{IP: net.IPv4(192, 0, 2, 1), Port: 53}
	pc := NewEnhancePacketConn(&stubPacketConn{payload: nil, addr: addr})
	data, put, gotAddr, err := pc.WaitReadFrom()
	if err != nil {
		t.Fatalf("err = %v", err)
	}
	if data != nil || len(data) != 0 {
		t.Fatalf("data = %v, want nil", data)
	}
	if put != nil {
		t.Fatal("expected nil put for zero-length datagram")
	}
	if gotAddr == nil || gotAddr.String() != addr.String() {
		t.Fatalf("addr = %v, want %v", gotAddr, addr)
	}
}

func TestWaitReadFromGenericErrorPreserved(t *testing.T) {
	sentinel := errors.New("read failed")
	pc := NewEnhancePacketConn(&failingStubPacketConn{err: sentinel})
	data, put, _, err := pc.WaitReadFrom()
	if !errors.Is(err, sentinel) {
		t.Fatalf("err = %v, want %v", err, sentinel)
	}
	if data != nil {
		t.Fatalf("data=%v, want nil", data)
	}
	if put != nil {
		t.Fatal("put is non-nil, want nil")
	}
}

func TestRightSizeBufCapSurvivesPut(t *testing.T) {
	addr := &net.UDPAddr{IP: net.IPv4(192, 0, 2, 1), Port: 53}
	for _, tc := range []struct{ size, wantCap int }{
		{1, 64}, {64, 64}, {200, 256}, {1024, 1024}, {1400, 2048}, {2048, 2048},
	} {
		payload := make([]byte, tc.size)
		for i := range payload {
			payload[i] = byte(i)
		}
		pc := NewEnhancePacketConn(&stubPacketConn{payload: payload, addr: addr})
		for i := 0; i < 8; i++ {
			data, put, _, err := pc.WaitReadFrom()
			if err != nil {
				t.Fatalf("size=%d iter=%d: %v", tc.size, i, err)
			}
			if cap(data) != tc.wantCap {
				t.Fatalf("size=%d iter=%d: cap=%d, want %d", tc.size, i, cap(data), tc.wantCap)
			}
			// In-place consumers write up to len(data) within cap; cap >= len
			// is the contract that must survive the Put/Get round trip.
			if cap(data) < len(data) {
				t.Fatalf("size=%d iter=%d: cap %d < len %d", tc.size, i, cap(data), len(data))
			}
			put()
			got := pool.Get(tc.wantCap)
			if cap(got) != tc.wantCap {
				t.Fatalf("size=%d iter=%d: reused cap=%d, want %d", tc.size, i, cap(got), tc.wantCap)
			}
			if err := pool.Put(got); err != nil {
				t.Fatalf("size=%d iter=%d: %v", tc.size, i, err)
			}
		}
	}
}

// TestEnhanceUDPConnRightSize exercises the raw path (Windows raw on Windows,
// POSIX raw on Linux) over loopback UDP.
func TestEnhanceUDPConnRightSize(t *testing.T) {
	server, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 0})
	if err != nil {
		t.Fatal(err)
	}
	defer server.Close()
	client, err := net.DialUDP("udp", nil, server.LocalAddr().(*net.UDPAddr))
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()

	conn := NewEnhancePacketConn(server)
	for _, size := range []int{1, 64, 200, 512, 1400, 2047, 2048, 2049} {
		payload := make([]byte, size)
		for i := range payload {
			payload[i] = byte(i*31 + size)
		}
		if _, err := client.Write(payload); err != nil {
			t.Fatalf("size=%d: write: %v", size, err)
		}
		data, put, addr, err := conn.WaitReadFrom()
		if err != nil {
			t.Fatalf("size=%d: %v", size, err)
		}
		if len(data) != size {
			t.Fatalf("size=%d: len=%d", size, len(data))
		}
		if want := wantedCap(size); cap(data) != want {
			t.Fatalf("size=%d: cap=%d, want %d", size, cap(data), want)
		}
		for i, b := range data {
			if b != payload[i] {
				t.Fatalf("size=%d: byte %d = %d, want %d", size, i, b, payload[i])
			}
		}
		if addr == nil {
			t.Fatalf("size=%d: nil addr", size)
		}
		put()
		put()
	}
}

// TestQueuedDatagramsAreRightSized pins the memory bound for datagrams held in
// the tunnel UDP queues: 1,000 flows x 32 queued 200-byte datagrams must retain
// class-sized buffers (~8 MiB) instead of one 16 KiB slab each (~500 MiB).
func TestQueuedDatagramsAreRightSized(t *testing.T) {
	const (
		flows       = 1000
		perFlow     = 32
		payloadSize = 200
	)
	addr := &net.UDPAddr{IP: net.IPv4(192, 0, 2, 1), Port: 53}
	payload := make([]byte, payloadSize)
	for i := range payload {
		payload[i] = byte(i)
	}
	pc := NewEnhancePacketConn(&stubPacketConn{payload: payload, addr: addr})
	total := flows * perFlow

	// Unshrunk baseline: each queued datagram would pin a full read slab.
	unshrunkCapSum := total * pool.UDPBufferSize

	type queued struct {
		data []byte
		put  func()
	}
	held := make([]queued, 0, total)

	runtime.GC()
	runtime.GC()
	var before runtime.MemStats
	runtime.ReadMemStats(&before)

	for f := 0; f < flows; f++ {
		for p := 0; p < perFlow; p++ {
			data, put, _, err := pc.WaitReadFrom()
			if err != nil {
				t.Fatalf("flow=%d pkt=%d: %v", f, p, err)
			}
			if put == nil {
				t.Fatalf("flow=%d pkt=%d: nil put", f, p)
			}
			held = append(held, queued{data: data, put: put})
		}
	}

	var capSum int
	for i := range held {
		data := held[i].data
		if len(data) != payloadSize {
			t.Fatalf("queued[%d]: len=%d", i, len(data))
		}
		if cap(data) != 256 {
			t.Fatalf("queued[%d]: cap=%d, want 256", i, cap(data))
		}
		if data[0] != payload[0] || data[payloadSize-1] != payload[payloadSize-1] {
			t.Fatalf("queued[%d]: payload corrupted", i)
		}
		capSum += cap(data)
	}

	runtime.GC()
	runtime.GC()
	var after runtime.MemStats
	runtime.ReadMemStats(&after)
	var retained int64
	if after.HeapAlloc > before.HeapAlloc {
		retained = int64(after.HeapAlloc - before.HeapAlloc)
	}

	if capSum > 20<<20 {
		t.Fatalf("retained cap sum = %d bytes, want <= %d", capSum, 20<<20)
	}
	if capSum*8 > unshrunkCapSum {
		t.Fatalf("cap sum %d did not shrink against unshrunk %d", capSum, unshrunkCapSum)
	}
	if retained > 128<<20 {
		t.Fatalf("retained heap = %d bytes for %d queued datagrams, want <= %d", retained, total, 128<<20)
	}
	t.Logf("queued=%d capSum=%d (unshrunk=%d) retainedHeap=%d", total, capSum, unshrunkCapSum, retained)

	for i := range held {
		held[i].put()
	}
	held = nil
}

func BenchmarkWaitReadFromStubSizes(b *testing.B) {
	addr := &net.UDPAddr{IP: net.IPv4(192, 0, 2, 1), Port: 53}
	for _, size := range []int{64, 200, 512, 1024, 1400, 2047, 2048, 2049, 4096} {
		b.Run(fmt.Sprintf("%dB", size), func(b *testing.B) {
			payload := make([]byte, size)
			for i := range payload {
				payload[i] = byte(i)
			}
			pc := NewEnhancePacketConn(&stubPacketConn{payload: payload, addr: addr})
			b.ReportAllocs()
			b.SetBytes(int64(size))
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				data, put, gotAddr, err := pc.WaitReadFrom()
				if err != nil {
					b.Fatal(err)
				}
				if len(data) != size || gotAddr == nil {
					b.Fatalf("bad read len=%d addr=%v", len(data), gotAddr)
				}
				put()
			}
		})
	}
}

func BenchmarkEnhanceUDPConnWaitReadFromSizes(b *testing.B) {
	server, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 0})
	if err != nil {
		b.Fatal(err)
	}
	defer server.Close()
	client, err := net.DialUDP("udp", nil, server.LocalAddr().(*net.UDPAddr))
	if err != nil {
		b.Fatal(err)
	}
	defer client.Close()
	conn := NewEnhancePacketConn(server)

	for _, size := range []int{64, 200, 512, 1024, 1400, 2047, 2048, 2049, 4096} {
		b.Run(fmt.Sprintf("%dB", size), func(b *testing.B) {
			payload := make([]byte, size)
			for i := range payload {
				payload[i] = byte(i)
			}
			b.ReportAllocs()
			b.SetBytes(int64(size))
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				if _, err := client.Write(payload); err != nil {
					b.Fatal(err)
				}
				data, put, addr, err := conn.WaitReadFrom()
				if err != nil {
					b.Fatal(err)
				}
				if len(data) != size || addr == nil {
					b.Fatalf("bad read len=%d addr=%v", len(data), addr)
				}
				put()
			}
		})
	}
}
