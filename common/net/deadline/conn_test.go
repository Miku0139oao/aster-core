package deadline

import (
	"io"
	"net"
	"os"
	"runtime"
	"sync"
	"testing"
	"time"
)

// blockingPkgConn is a net.Conn that ignores deadlines and blocks in Read
// until Close is called.
type blockingPkgConn struct {
	release chan struct{}
	once    sync.Once

	mu               sync.Mutex
	writeDeadlineSet bool
}

func newBlockingPkgConn() *blockingPkgConn {
	return &blockingPkgConn{release: make(chan struct{})}
}

func (c *blockingPkgConn) Read([]byte) (int, error) {
	<-c.release
	return 0, io.EOF
}

func (c *blockingPkgConn) Write(p []byte) (int, error) { return len(p), nil }

func (c *blockingPkgConn) Close() error {
	c.once.Do(func() { close(c.release) })
	return nil
}

func (c *blockingPkgConn) LocalAddr() net.Addr  { return &net.TCPAddr{} }
func (c *blockingPkgConn) RemoteAddr() net.Addr { return &net.TCPAddr{} }

func (c *blockingPkgConn) SetDeadline(time.Time) error     { return nil }
func (c *blockingPkgConn) SetReadDeadline(time.Time) error { return nil }
func (c *blockingPkgConn) SetWriteDeadline(time.Time) error {
	c.mu.Lock()
	c.writeDeadlineSet = true
	c.mu.Unlock()
	return nil
}

func TestConnSetDeadlineEmulatesReadDeadline(t *testing.T) {
	stub := newBlockingPkgConn()
	t.Cleanup(func() { _ = stub.Close() })
	conn := NewConn(stub)

	if err := conn.SetDeadline(time.Now().Add(-time.Second)); err != nil {
		t.Fatal(err)
	}
	stub.mu.Lock()
	writeSet := stub.writeDeadlineSet
	stub.mu.Unlock()
	if !writeSet {
		t.Fatal("SetDeadline did not forward the write deadline")
	}

	done := make(chan error, 1)
	go func() {
		_, err := conn.Read(make([]byte, 16))
		done <- err
	}()
	select {
	case err := <-done:
		if err != os.ErrDeadlineExceeded {
			t.Fatalf("Read error = %v, want os.ErrDeadlineExceeded", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Read ignored a past deadline set through SetDeadline")
	}
}

// blockingPkgPacketConn is a net.PacketConn that ignores deadlines and blocks
// in ReadFrom until Close is called.
type blockingPkgPacketConn struct {
	release chan struct{}
	once    sync.Once
}

func newBlockingPkgPacketConn() *blockingPkgPacketConn {
	return &blockingPkgPacketConn{release: make(chan struct{})}
}

func (c *blockingPkgPacketConn) ReadFrom([]byte) (int, net.Addr, error) {
	<-c.release
	return 0, nil, io.EOF
}

func (c *blockingPkgPacketConn) WriteTo(p []byte, _ net.Addr) (int, error) { return len(p), nil }
func (c *blockingPkgPacketConn) Close() error {
	c.once.Do(func() { close(c.release) })
	return nil
}
func (c *blockingPkgPacketConn) LocalAddr() net.Addr              { return &net.UDPAddr{} }
func (c *blockingPkgPacketConn) SetDeadline(time.Time) error      { return nil }
func (c *blockingPkgPacketConn) SetReadDeadline(time.Time) error  { return nil }
func (c *blockingPkgPacketConn) SetWriteDeadline(time.Time) error { return nil }

func TestNetPacketConnSetDeadlineEmulatesReadDeadline(t *testing.T) {
	stub := newBlockingPkgPacketConn()
	t.Cleanup(func() { _ = stub.Close() })
	conn := NewNetPacketConn(stub)

	if err := conn.SetDeadline(time.Now().Add(-time.Second)); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		_, _, err := conn.ReadFrom(make([]byte, 16))
		done <- err
	}()
	select {
	case err := <-done:
		if err != os.ErrDeadlineExceeded {
			t.Fatalf("ReadFrom error = %v, want os.ErrDeadlineExceeded", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("ReadFrom ignored a past deadline set through SetDeadline")
	}
}

// deadlineStubConn is a net.Conn whose Read honours a read deadline only when
// SetReadDeadline is actually called on it.
type deadlineStubConn struct {
	mu       sync.Mutex
	deadline time.Time
	notify   chan struct{}
	release  chan struct{}
	once     sync.Once
}

func newDeadlineStubConn() *deadlineStubConn {
	return &deadlineStubConn{
		notify:  make(chan struct{}),
		release: make(chan struct{}),
	}
}

func (c *deadlineStubConn) Read([]byte) (int, error) {
	for {
		c.mu.Lock()
		notify := c.notify
		deadline := c.deadline
		c.mu.Unlock()
		if !deadline.IsZero() && !time.Now().Before(deadline) {
			return 0, os.ErrDeadlineExceeded
		}
		var timer *time.Timer
		var timerCh <-chan time.Time
		if !deadline.IsZero() {
			timer = time.NewTimer(time.Until(deadline))
			timerCh = timer.C
		}
		select {
		case <-c.release:
			if timer != nil {
				timer.Stop()
			}
			return 0, io.EOF
		case <-timerCh:
			return 0, os.ErrDeadlineExceeded
		case <-notify:
			if timer != nil {
				timer.Stop()
			}
		}
	}
}

func (c *deadlineStubConn) Write(p []byte) (int, error) { return len(p), nil }
func (c *deadlineStubConn) Close() error {
	c.once.Do(func() { close(c.release) })
	return nil
}
func (c *deadlineStubConn) LocalAddr() net.Addr  { return &net.TCPAddr{} }
func (c *deadlineStubConn) RemoteAddr() net.Addr { return &net.TCPAddr{} }
func (c *deadlineStubConn) SetDeadline(t time.Time) error {
	return c.SetReadDeadline(t)
}

func (c *deadlineStubConn) SetReadDeadline(t time.Time) error {
	c.mu.Lock()
	c.deadline = t
	close(c.notify)
	c.notify = make(chan struct{})
	c.mu.Unlock()
	return nil
}
func (c *deadlineStubConn) SetWriteDeadline(time.Time) error { return nil }

// TestConnSetReadDeadlineRacingRead stresses a deadline set concurrently with
// the start of Read: the deadline must be observed either by the pipe path or
// by forwarding it to the underlying conn.
func TestConnSetReadDeadlineRacingRead(t *testing.T) {
	for i := 0; i < 300; i++ {
		stub := newDeadlineStubConn()
		conn := NewConn(stub)
		done := make(chan error, 1)
		go func() {
			_, err := conn.Read(make([]byte, 16))
			done <- err
		}()
		if i%2 == 0 {
			runtime.Gosched()
		}
		if err := conn.SetReadDeadline(time.Now().Add(time.Millisecond)); err != nil {
			t.Fatal(err)
		}
		select {
		case err := <-done:
			if err != os.ErrDeadlineExceeded {
				_ = stub.Close()
				t.Fatalf("iteration %d: Read error = %v, want os.ErrDeadlineExceeded", i, err)
			}
		case <-time.After(2 * time.Second):
			_ = stub.Close()
			t.Fatalf("iteration %d: Read ignored a concurrent SetReadDeadline", i)
		}
		_ = stub.Close()
	}
}
