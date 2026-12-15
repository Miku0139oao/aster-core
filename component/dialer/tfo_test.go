package dialer

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

const tfoTestTimeout = 5 * time.Second

type trackedTFOConn struct {
	mu        sync.Mutex
	written   bytes.Buffer
	closed    atomic.Bool
	closeOnce sync.Once
	closedCh  chan struct{}
}

func newTrackedTFOConn() *trackedTFOConn {
	return &trackedTFOConn{closedCh: make(chan struct{})}
}

func (c *trackedTFOConn) Read([]byte) (int, error) { return 0, io.EOF }

func (c *trackedTFOConn) Write(p []byte) (int, error) {
	if c.closed.Load() {
		return 0, net.ErrClosed
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.written.Write(p)
}

func (c *trackedTFOConn) Close() error {
	c.closed.Store(true)
	c.closeOnce.Do(func() { close(c.closedCh) })
	return nil
}

func (c *trackedTFOConn) LocalAddr() net.Addr              { return &net.TCPAddr{} }
func (c *trackedTFOConn) RemoteAddr() net.Addr             { return &net.TCPAddr{} }
func (c *trackedTFOConn) SetDeadline(time.Time) error      { return nil }
func (c *trackedTFOConn) SetReadDeadline(time.Time) error  { return nil }
func (c *trackedTFOConn) SetWriteDeadline(time.Time) error { return nil }

func (c *trackedTFOConn) Written() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.written.String()
}

func newTestTFOConn(t *testing.T, dialFn func(context.Context, []byte) (net.Conn, error)) (*tfoConn, context.CancelFunc) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	return &tfoConn{
		dialed: make(chan struct{}),
		cancel: cancel,
		ctx:    ctx,
		dialFn: dialFn,
	}, cancel
}

type tfoReadResult struct {
	n   int
	err error
}

type tfoWriteResult struct {
	n   int
	err error
}

func awaitRead(t *testing.T, ch <-chan tfoReadResult) tfoReadResult {
	t.Helper()
	select {
	case r := <-ch:
		return r
	case <-time.After(tfoTestTimeout):
		t.Fatal("Read did not return")
		return tfoReadResult{}
	}
}

func awaitWrite(t *testing.T, ch <-chan tfoWriteResult) tfoWriteResult {
	t.Helper()
	select {
	case r := <-ch:
		return r
	case <-time.After(tfoTestTimeout):
		t.Fatal("Write did not return")
		return tfoWriteResult{}
	}
}

func awaitClosed(t *testing.T, conn *trackedTFOConn) {
	t.Helper()
	select {
	case <-conn.closedCh:
	case <-time.After(tfoTestTimeout):
		t.Fatal("dialed connection was not closed")
	}
}

// TestTFOConnCloseDuringDialClosesNewConn covers the leak where Close observed
// a nil Conn while the dial was in flight, then the successful dial published
// and leaked the connection.
func TestTFOConnCloseDuringDialClosesNewConn(t *testing.T) {
	dialStarted := make(chan struct{})
	releaseDial := make(chan struct{})
	fake := newTrackedTFOConn()
	c, cancel := newTestTFOConn(t, func(context.Context, []byte) (net.Conn, error) {
		close(dialStarted)
		<-releaseDial
		return fake, nil
	})
	defer cancel()

	readCh := make(chan tfoReadResult, 1)
	go func() {
		n, err := c.Read(make([]byte, 8))
		readCh <- tfoReadResult{n: n, err: err}
	}()

	writeCh := make(chan tfoWriteResult, 1)
	go func() {
		n, err := c.Write([]byte("early"))
		writeCh <- tfoWriteResult{n: n, err: err}
	}()

	select {
	case <-dialStarted:
	case <-time.After(tfoTestTimeout):
		t.Fatal("dial did not start")
	}
	if err := c.Close(); err != nil {
		t.Fatalf("Close() = %v, want nil", err)
	}
	close(releaseDial)

	if wr := awaitWrite(t, writeCh); wr.err == nil {
		t.Fatalf("Write() = (%d, nil), want an error after Close during dial", wr.n)
	}
	if rr := awaitRead(t, readCh); rr.err == nil {
		t.Fatalf("Read() = (%d, nil), want an error after Close during dial", rr.n)
	}
	awaitClosed(t, fake)
	if conn := c.conn(); conn != nil {
		t.Fatalf("closed tfoConn published dialed connection %T", conn)
	}
}

// TestTFOConnConcurrentWritesDialOnce asserts two writers racing with the
// first dial only establish one connection, both wake up without blocking,
// and later writes use the established connection.
func TestTFOConnConcurrentWritesDialOnce(t *testing.T) {
	oldProcs := runtime.GOMAXPROCS(1)
	defer runtime.GOMAXPROCS(oldProcs)

	var dialCalls atomic.Int32
	dialStarted := make(chan struct{})
	releaseDial := make(chan struct{})
	fake := newTrackedTFOConn()
	c, cancel := newTestTFOConn(t, func(context.Context, []byte) (net.Conn, error) {
		if dialCalls.Add(1) == 1 {
			close(dialStarted)
		}
		<-releaseDial
		return fake, nil
	})
	defer cancel()

	firstCh := make(chan tfoWriteResult, 1)
	go func() {
		n, err := c.Write([]byte("early"))
		firstCh <- tfoWriteResult{n: n, err: err}
	}()
	select {
	case <-dialStarted:
	case <-time.After(tfoTestTimeout):
		t.Fatal("first dial did not start")
	}

	secondEntered := make(chan struct{})
	secondCh := make(chan tfoWriteResult, 1)
	go func() {
		close(secondEntered)
		n, err := c.Write([]byte("second"))
		secondCh <- tfoWriteResult{n: n, err: err}
	}()
	<-secondEntered
	// With a single P, yielding after secondEntered lets the second writer run
	// into c.Write and block waiting for the in-flight dial before we release it.
	runtime.Gosched()
	close(releaseDial)

	first := awaitWrite(t, firstCh)
	if first.err != nil || first.n != len("early") {
		t.Fatalf("first Write() = (%d, %v), want (%d, nil)", first.n, first.err, len("early"))
	}
	second := awaitWrite(t, secondCh)
	if second.err != nil || second.n != len("second") {
		t.Fatalf("second Write() = (%d, %v), want (%d, nil)", second.n, second.err, len("second"))
	}
	if got := dialCalls.Load(); got != 1 {
		t.Fatalf("dialFn called %d times, want 1", got)
	}
	if got := fake.Written(); got != "second" {
		t.Fatalf("established conn wrote %q, want %q", got, "second")
	}

	if n, err := c.Write([]byte("third")); err != nil || n != len("third") {
		t.Fatalf("subsequent Write() = (%d, %v), want (%d, nil)", n, err, len("third"))
	}
	if got := fake.Written(); got != "secondthird" {
		t.Fatalf("established conn wrote %q, want %q", got, "secondthird")
	}
	if got := dialCalls.Load(); got != 1 {
		t.Fatalf("dialFn called %d times after reuse, want 1", got)
	}
}

// TestTFOConnDialErrorPropagatesToReadAndWrite asserts a failed dial wakes
// waiting readers and writers with the dial error instead of hanging or
// dereferencing a nil Conn, and that the failure is not retried.
func TestTFOConnDialErrorPropagatesToReadAndWrite(t *testing.T) {
	dialErr := errors.New("dial failed")
	var dialCalls atomic.Int32
	c, cancel := newTestTFOConn(t, func(context.Context, []byte) (net.Conn, error) {
		dialCalls.Add(1)
		return nil, dialErr
	})
	defer cancel()

	readCh := make(chan tfoReadResult, 1)
	go func() {
		n, err := c.Read(make([]byte, 8))
		readCh <- tfoReadResult{n: n, err: err}
	}()

	writeCh := make(chan tfoWriteResult, 1)
	go func() {
		n, err := c.Write([]byte("early"))
		writeCh <- tfoWriteResult{n: n, err: err}
	}()

	if wr := awaitWrite(t, writeCh); !errors.Is(wr.err, dialErr) || wr.n != 0 {
		t.Fatalf("Write() = (%d, %v), want (0, %v)", wr.n, wr.err, dialErr)
	}
	if rr := awaitRead(t, readCh); !errors.Is(rr.err, dialErr) || rr.n != 0 {
		t.Fatalf("Read() = (%d, %v), want (0, %v)", rr.n, rr.err, dialErr)
	}
	if _, err := c.Write([]byte("again")); !errors.Is(err, dialErr) {
		t.Fatalf("later Write() error = %v, want %v", err, dialErr)
	}
	if _, err := c.Read(make([]byte, 8)); !errors.Is(err, dialErr) {
		t.Fatalf("later Read() error = %v, want %v", err, dialErr)
	}
	if got := dialCalls.Load(); got != 1 {
		t.Fatalf("dialFn called %d times, want 1 (failed dial is not retried)", got)
	}
}
