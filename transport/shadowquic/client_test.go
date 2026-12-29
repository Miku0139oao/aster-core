package shadowquic

import (
	"context"
	"errors"
	"net"
	"sync/atomic"
	"testing"
	"time"

	"github.com/metacubex/jls-quic-go"
)

func TestClientGetConnWaiterRespectsContext(t *testing.T) {
	started := make(chan struct{})
	var calls atomic.Int32
	c := NewClient(&ClientOption{Dial: func(ctx context.Context) (*quic.Conn, error) {
		if calls.Add(1) == 1 {
			close(started)
		}
		<-ctx.Done()
		return nil, ctx.Err()
	}})

	ctxA, cancelA := context.WithCancel(context.Background())
	defer cancelA()
	errCh := make(chan error, 1)
	go func() {
		_, err := c.getConn(ctxA)
		errCh <- err
	}()
	<-started

	ctxB, cancelB := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancelB()
	start := time.Now()
	waiterErr := make(chan error, 1)
	go func() {
		_, err := c.getConn(ctxB)
		waiterErr <- err
	}()
	select {
	case err := <-waiterErr:
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("waiter error = %v, want %v", err, context.DeadlineExceeded)
		}
	case <-time.After(time.Second):
		cancelA()
		t.Fatal("waiter did not observe its own context deadline")
	}
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("waiter blocked for %v, want prompt cancellation", elapsed)
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("dial calls = %d, want 1 while the first dial is in flight", got)
	}

	cancelA()
	select {
	case err := <-errCh:
		if err == nil {
			t.Fatal("dialer unexpectedly succeeded")
		}
	case <-time.After(time.Second):
		t.Fatal("dialer did not return after its context was canceled")
	}
}

func TestClientCloseCancelsInFlightDial(t *testing.T) {
	started := make(chan struct{})
	c := NewClient(&ClientOption{Dial: func(ctx context.Context) (*quic.Conn, error) {
		close(started)
		<-ctx.Done()
		return nil, ctx.Err()
	}})

	errCh := make(chan error, 1)
	go func() {
		_, err := c.getConn(context.Background())
		errCh <- err
	}()
	<-started

	closed := make(chan error, 1)
	go func() { closed <- c.Close() }()
	select {
	case err := <-closed:
		if err != nil {
			t.Fatalf("Close error: %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("Close blocked on an in-flight dial")
	}

	select {
	case err := <-errCh:
		if !errors.Is(err, net.ErrClosed) {
			t.Fatalf("getConn error = %v, want %v", err, net.ErrClosed)
		}
	case <-time.After(time.Second):
		t.Fatal("in-flight dial was not canceled by Close")
	}

	if _, err := c.getConn(context.Background()); !errors.Is(err, net.ErrClosed) {
		t.Fatalf("getConn after Close = %v, want %v", err, net.ErrClosed)
	}
}
