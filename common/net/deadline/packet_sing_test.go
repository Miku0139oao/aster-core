package deadline

import (
	"bytes"
	"errors"
	"io"
	"net"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/metacubex/sing/common/buf"
	M "github.com/metacubex/sing/common/metadata"
)

type singPacketConnStub struct {
	payload     []byte
	destination M.Socksaddr
}

func (c *singPacketConnStub) ReadPacket(buffer *buf.Buffer) (M.Socksaddr, error) {
	if _, err := buffer.Write(c.payload); err != nil {
		return M.Socksaddr{}, err
	}
	return c.destination, nil
}

func (*singPacketConnStub) WritePacket(*buf.Buffer, M.Socksaddr) error { return nil }
func (*singPacketConnStub) ReadFrom([]byte) (int, net.Addr, error)     { return 0, nil, net.ErrClosed }
func (*singPacketConnStub) WriteTo(p []byte, _ net.Addr) (int, error)  { return len(p), nil }
func (*singPacketConnStub) Close() error                               { return nil }
func (*singPacketConnStub) LocalAddr() net.Addr                        { return &net.UDPAddr{} }
func (*singPacketConnStub) SetDeadline(time.Time) error                { return nil }
func (*singPacketConnStub) SetReadDeadline(time.Time) error            { return nil }
func (*singPacketConnStub) SetWriteDeadline(time.Time) error           { return nil }

func TestSingPacketDeadlineReadKeepsPipeBuffer(t *testing.T) {
	stub := &singPacketConnStub{
		payload:     []byte("deadline packet"),
		destination: M.ParseSocksaddr("198.51.100.1:53"),
	}
	conn := NewSingPacketConn(stub)
	if err := conn.SetReadDeadline(time.Now().Add(time.Second)); err != nil {
		t.Fatal(err)
	}

	buffer := buf.NewSize(64)
	defer buffer.Release()
	destination, err := conn.ReadPacket(buffer)
	if err != nil {
		t.Fatal(err)
	}
	if destination != stub.destination {
		t.Fatalf("destination = %v, want %v", destination, stub.destination)
	}
	if got := string(buffer.Bytes()); got != string(stub.payload) {
		t.Fatalf("payload = %q, want %q", got, stub.payload)
	}
}

// blockingSingPacketConn blocks in ReadPacket until Close is called so a
// piped read can stay pending after the caller's deadline expires.
type blockingSingPacketConn struct {
	singPacketConnStub
	release chan struct{}
	once    sync.Once
}

func (c *blockingSingPacketConn) ReadPacket(buffer *buf.Buffer) (M.Socksaddr, error) {
	<-c.release
	return c.singPacketConnStub.ReadPacket(buffer)
}

func (c *blockingSingPacketConn) Close() error {
	c.once.Do(func() { close(c.release) })
	return nil
}

// primePendingSingResult returns a conn with a timed-out pipeReadPacket result
// parked in resultCh and the read deadline cleared.
func primePendingSingResult(t *testing.T, payload []byte) *SingPacketConn {
	t.Helper()
	stub := &blockingSingPacketConn{
		singPacketConnStub: singPacketConnStub{
			payload:     payload,
			destination: M.ParseSocksaddr("198.51.100.1:53"),
		},
		release: make(chan struct{}),
	}
	conn := NewSingPacketConn(stub).(*SingPacketConn)
	if err := conn.SetReadDeadline(time.Now().Add(20 * time.Millisecond)); err != nil {
		t.Fatal(err)
	}
	big := buf.NewSize(128)
	_, err := conn.ReadPacket(big)
	big.Release()
	if err != os.ErrDeadlineExceeded {
		t.Fatalf("first ReadPacket err = %v, want os.ErrDeadlineExceeded", err)
	}
	_ = stub.Close()

	var pending any
	select {
	case pending = <-conn.netPacketConn.resultCh:
	case <-time.After(2 * time.Second):
		t.Fatal("pipe read did not deliver a result")
	}
	conn.netPacketConn.resultCh <- pending
	if err := conn.SetReadDeadline(time.Time{}); err != nil {
		t.Fatal(err)
	}
	return conn
}

type putCountingAllocator struct {
	buf.Allocator
	mu   sync.Mutex
	puts map[int]int
}

func (a *putCountingAllocator) Put(b []byte) error {
	a.mu.Lock()
	if a.puts == nil {
		a.puts = make(map[int]int)
	}
	a.puts[cap(b)]++
	a.mu.Unlock()
	return a.Allocator.Put(b)
}

func (a *putCountingAllocator) putCount(capacity int) int {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.puts[capacity]
}

func TestSingPacketPartialReadReleasesRemainder(t *testing.T) {
	oldAllocator := buf.DefaultAllocator
	counter := &putCountingAllocator{Allocator: oldAllocator}
	buf.DefaultAllocator = counter
	t.Cleanup(func() { buf.DefaultAllocator = oldAllocator })

	payload := bytes.Repeat([]byte("p"), 64)
	conn := primePendingSingResult(t, payload)
	putsBefore := counter.putCount(128)

	small := buf.NewSize(8)
	defer small.Release()
	destination, err := conn.ReadPacket(small)
	if err != nil {
		t.Fatalf("partial ReadPacket err = %v", err)
	}
	if destination != M.ParseSocksaddr("198.51.100.1:53") {
		t.Fatalf("destination = %v", destination)
	}
	if got := string(small.Bytes()); got != string(payload[:8]) {
		t.Fatalf("payload = %q, want %q", got, payload[:8])
	}
	if got := counter.putCount(128); got != putsBefore+1 {
		t.Fatalf("remainder buffer puts = %d, want %d", got, putsBefore+1)
	}
}

func TestSingPacketShortBufferReturnsWriteError(t *testing.T) {
	conn := primePendingSingResult(t, bytes.Repeat([]byte("s"), 64))
	zero := buf.NewSize(0)
	_, err := conn.ReadPacket(zero)
	if !errors.Is(err, io.ErrShortBuffer) {
		t.Fatalf("err = %v, want io.ErrShortBuffer", err)
	}
}
