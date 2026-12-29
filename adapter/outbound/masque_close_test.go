package outbound

import (
	"context"
	"errors"
	"net"
	"net/netip"
	"sync"
	"testing"
	"time"

	"golang.org/x/sync/semaphore"
)

// masqueRaceStack is a minimal ipStack that records whether it was started
// after being closed.
type masqueRaceStack struct {
	mu       sync.Mutex
	started  bool
	closed   bool
	badStart bool
}

func (s *masqueRaceStack) Start() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		s.badStart = true
		return errors.New("Start called after Close")
	}
	s.started = true
	return nil
}

func (s *masqueRaceStack) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.closed = true
	return nil
}

func (s *masqueRaceStack) DialTCP(context.Context, string, netip.AddrPort, netip.AddrPort) (net.Conn, error) {
	return nil, errors.New("not implemented")
}

func (s *masqueRaceStack) DialUDP(context.Context, string, netip.AddrPort, netip.AddrPort) (net.Conn, error) {
	return nil, errors.New("not implemented")
}

func (s *masqueRaceStack) ListenUDP(context.Context, string, netip.AddrPort) (net.PacketConn, error) {
	return nil, errors.New("not implemented")
}

func (s *masqueRaceStack) Read([][]byte, []int, int) (int, error) { return 0, net.ErrClosed }
func (s *masqueRaceStack) Write([][]byte, int) (int, error)       { return 0, errors.New("not implemented") }
func (s *masqueRaceStack) MTU() (int, error)                      { return 1280, nil }
func (s *masqueRaceStack) Name() (string, error)                  { return "race", nil }
func (s *masqueRaceStack) BatchSize() int                         { return 1 }

// TestMasqueCloseSerializesWithStartLocked covers the handshake-timeout window:
// the detached startLocked goroutine owns runLock before it starts the TUN
// stack. Close must wait for it instead of closing the stack underneath it, and
// startLocked must not start the stack once the adapter is closed.
func TestMasqueCloseSerializesWithStartLocked(t *testing.T) {
	runCtx, runCancel := context.WithCancel(context.Background())
	stack := &masqueRaceStack{}
	w := &Masque{
		Base:      NewBase(BaseOption{Name: "masque"}),
		runCtx:    runCtx,
		runCancel: runCancel,
		runLock:   semaphore.NewWeighted(1),
		tunDevice: stack,
	}

	// The detached handshake goroutine owns runLock before entering startLocked.
	if err := w.runLock.Acquire(context.Background(), 1); err != nil {
		t.Fatalf("acquire runLock: %v", err)
	}

	closeDone := make(chan struct{})
	go func() {
		_ = w.Close()
		close(closeDone)
	}()

	select {
	case <-runCtx.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("Close did not cancel the run context")
	}

	select {
	case <-closeDone:
		t.Fatal("Close returned and closed the TUN stack while startLocked still held runLock")
	case <-time.After(50 * time.Millisecond):
	}

	// The goroutine now enters startLocked with a context derived from the
	// canceled adapter context.
	handshakeCtx, handshakeCancel := context.WithCancel(runCtx)
	defer handshakeCancel()
	if err := w.startLocked(handshakeCtx); !errors.Is(err, context.Canceled) {
		t.Fatalf("startLocked error = %v, want context.Canceled", err)
	}

	w.runLock.Release(1)
	select {
	case <-closeDone:
	case <-time.After(5 * time.Second):
		t.Fatal("Close did not finish after runLock was released")
	}

	stack.mu.Lock()
	defer stack.mu.Unlock()
	if stack.badStart || stack.started {
		t.Fatal("startLocked started the TUN stack after Close canceled the adapter")
	}
	if !stack.closed {
		t.Fatal("Close did not close the TUN stack")
	}
}
