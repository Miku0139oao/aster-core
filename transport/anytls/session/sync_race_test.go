package session

import (
	"context"
	"encoding/binary"
	"io"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Miku0139oao/aster-core/transport/anytls/padding"

	"github.com/stretchr/testify/require"
)

// testDuplexConn is an in-memory net.Conn whose peer side is driven by a parser
// goroutine consuming Write calls, so tests never block on pipe backpressure.
type testDuplexConn struct {
	readCh  chan []byte
	writeCh chan []byte
	done    chan struct{}

	closeOnce sync.Once
	mu        sync.Mutex
	pending   []byte
}

func newTestDuplexConn() *testDuplexConn {
	return &testDuplexConn{
		readCh:  make(chan []byte, 1024),
		writeCh: make(chan []byte, 1024),
		done:    make(chan struct{}),
	}
}

func (c *testDuplexConn) Read(p []byte) (int, error) {
	c.mu.Lock()
	if len(c.pending) > 0 {
		n := copy(p, c.pending)
		c.pending = c.pending[n:]
		c.mu.Unlock()
		return n, nil
	}
	c.mu.Unlock()

	select {
	case chunk := <-c.readCh:
		c.mu.Lock()
		n := copy(p, chunk)
		if n < len(chunk) {
			c.pending = chunk[n:]
		}
		c.mu.Unlock()
		return n, nil
	default:
	}

	for {
		select {
		case chunk := <-c.readCh:
			c.mu.Lock()
			n := copy(p, chunk)
			if n < len(chunk) {
				c.pending = chunk[n:]
			}
			c.mu.Unlock()
			return n, nil
		case <-c.done:
			select {
			case chunk := <-c.readCh:
				c.mu.Lock()
				n := copy(p, chunk)
				if n < len(chunk) {
					c.pending = chunk[n:]
				}
				c.mu.Unlock()
				return n, nil
			default:
				return 0, io.ErrClosedPipe
			}
		}
	}
}

func (c *testDuplexConn) Write(p []byte) (int, error) {
	select {
	case <-c.done:
		return 0, io.ErrClosedPipe
	default:
	}
	cp := append([]byte(nil), p...)
	select {
	case c.writeCh <- cp:
		return len(p), nil
	case <-c.done:
		return 0, io.ErrClosedPipe
	}
}

func (c *testDuplexConn) Close() error {
	c.closeOnce.Do(func() { close(c.done) })
	return nil
}

func (c *testDuplexConn) push(chunk []byte) {
	select {
	case c.readCh <- chunk:
	case <-c.done:
	}
}

func (c *testDuplexConn) pushFrame(cmd byte, sid uint32) {
	c.push(appendSessionTestFrame(nil, cmd, sid, nil))
}

func (c *testDuplexConn) LocalAddr() net.Addr              { return nil }
func (c *testDuplexConn) RemoteAddr() net.Addr             { return nil }
func (c *testDuplexConn) SetDeadline(time.Time) error      { return nil }
func (c *testDuplexConn) SetReadDeadline(time.Time) error  { return nil }
func (c *testDuplexConn) SetWriteDeadline(time.Time) error { return nil }

type testPeerOptions struct {
	finOnSYN  bool
	heartbeat bool
}

func runTestPeer(conn *testDuplexConn, opts testPeerOptions, wg *sync.WaitGroup) {
	defer wg.Done()
	var leftover []byte
	for {
		select {
		case <-conn.done:
			return
		case chunk := <-conn.writeCh:
			leftover = append(leftover, chunk...)
			for len(leftover) >= headerOverHeadSize {
				length := int(binary.BigEndian.Uint16(leftover[5:7]))
				if len(leftover) < headerOverHeadSize+length {
					break
				}
				cmd := leftover[0]
				sid := binary.BigEndian.Uint32(leftover[1:5])
				leftover = leftover[headerOverHeadSize+length:]
				if cmd == cmdSYN && opts.finOnSYN {
					conn.pushFrame(cmdFIN, sid)
				}
				if opts.heartbeat {
					conn.pushFrame(cmdHeartRequest, 0)
				}
			}
		}
	}
}

func waitForWG(t *testing.T, wg *sync.WaitGroup) {
	t.Helper()
	done := make(chan struct{})
	go func() {
		wg.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for peer goroutines")
	}
}

func isSessionRecycled(client *Client, sess *Session) bool {
	if sess.IsClosed() {
		return true
	}
	client.idleSessionLock.Lock()
	defer client.idleSessionLock.Unlock()
	it := client.idleSession.Iterate()
	for it.IsNotEnd() {
		if it.Value() == sess {
			return true
		}
		it.MoveToNext()
	}
	return false
}

func waitSessionRecycled(t *testing.T, client *Client, sess *Session) {
	t.Helper()
	deadline := time.NewTimer(3 * time.Second)
	defer deadline.Stop()
	ticker := time.NewTicker(100 * time.Microsecond)
	defer ticker.Stop()
	for {
		if isSessionRecycled(client, sess) {
			return
		}
		select {
		case <-deadline.C:
			t.Fatal("session was not recycled after stream close")
		case <-ticker.C:
		}
	}
}

func TestStreamDieHookAfterDeath(t *testing.T) {
	tests := []struct {
		name string
		die  func(s *Stream) error
	}{
		{"closeLocally", func(s *Stream) error { s.closeLocally(); return nil }},
		{"closeWithError", func(s *Stream) error { return s.closeWithError(io.ErrClosedPipe) }},
		{"streamClose", func(s *Stream) error { return s.Close() }},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			sess := NewClientSession(discardConn{}, nil, "")
			sess.sendPadding = false
			stream, err := sess.OpenStream()
			require.NoError(t, err)
			require.NoError(t, tc.die(stream))

			var count atomic.Int32
			stream.setDieHook(func() { count.Add(1) })
			require.Equal(t, int32(1), count.Load(), "hook set after stream death must run once")

			stream.closeLocally()
			_ = stream.Close()
			require.Equal(t, int32(1), count.Load(), "hook must not run twice")
		})
	}
}

func TestStreamDieHookBeforeClose(t *testing.T) {
	sess := NewClientSession(discardConn{}, nil, "")
	sess.sendPadding = false
	stream, err := sess.OpenStream()
	require.NoError(t, err)

	var count atomic.Int32
	stream.setDieHook(func() { count.Add(1) })
	require.Equal(t, int32(0), count.Load())

	stream.closeLocally()
	require.Equal(t, int32(1), count.Load())

	stream.closeLocally()
	_ = stream.Close()
	require.Equal(t, int32(1), count.Load())
}

func TestStreamDieHookConcurrentWithClose(t *testing.T) {
	for i := 0; i < 200; i++ {
		sess := NewClientSession(discardConn{}, nil, "")
		sess.sendPadding = false
		stream, err := sess.OpenStream()
		require.NoError(t, err)

		var count atomic.Int32
		start := make(chan struct{})
		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			<-start
			stream.setDieHook(func() { count.Add(1) })
		}()
		go func() {
			defer wg.Done()
			<-start
			stream.closeLocally()
		}()
		close(start)
		wg.Wait()
		require.Equal(t, int32(1), count.Load())
	}
}

func TestOpenStreamConcurrentWithWriteConn(t *testing.T) {
	s := NewClientSession(discardConn{}, nil, "")
	s.sendPadding = false
	s.connLock.Lock()
	s.buffering = true
	s.connLock.Unlock()

	stop := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		frame := make([]byte, headerOverHeadSize)
		frame[0] = cmdHeartResponse
		for {
			select {
			case <-stop:
				return
			default:
			}
			_, _ = s.writeConn(frame)
		}
	}()

	for i := 0; i < 500; i++ {
		stream, err := s.OpenStream()
		require.NoError(t, err)
		s.streamLock.Lock()
		delete(s.streams, stream.id)
		s.streamLock.Unlock()
	}
	close(stop)
	wg.Wait()

	s.connLock.Lock()
	require.False(t, s.buffering)
	s.connLock.Unlock()
}

func TestClientCreateStreamEarlyFINRecycles(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var paddingPtr atomic.Pointer[padding.PaddingFactory]
	paddingPtr.Store(padding.NewPaddingFactory(padding.DefaultPaddingScheme))

	var peers sync.WaitGroup
	dialOut := func(context.Context) (net.Conn, error) {
		conn := newTestDuplexConn()
		peers.Add(1)
		go runTestPeer(conn, testPeerOptions{finOnSYN: true}, &peers)
		return conn, nil
	}
	client := NewClient(ctx, dialOut, &paddingPtr, "", time.Minute, time.Minute, 0, false)
	defer client.Close()

	for i := 0; i < 50; i++ {
		stream, err := client.CreateStream(ctx)
		require.NoError(t, err, "iteration %d", i)
		sess := stream.(*Stream).sess
		_ = stream.Close()
		waitSessionRecycled(t, client, sess)
	}

	require.NoError(t, client.Close())
	waitForWG(t, &peers)
}

func TestClientCreateStreamWithHeartbeatPeer(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var paddingPtr atomic.Pointer[padding.PaddingFactory]
	paddingPtr.Store(padding.NewPaddingFactory(padding.DefaultPaddingScheme))

	var peers sync.WaitGroup
	dialOut := func(context.Context) (net.Conn, error) {
		conn := newTestDuplexConn()
		peers.Add(1)
		go runTestPeer(conn, testPeerOptions{heartbeat: true}, &peers)
		return conn, nil
	}
	client := NewClient(ctx, dialOut, &paddingPtr, "", time.Minute, time.Minute, 0, false)
	defer client.Close()

	for i := 0; i < 30; i++ {
		stream, err := client.CreateStream(ctx)
		require.NoError(t, err, "iteration %d", i)
		sess := stream.(*Stream).sess
		_, err = stream.Write([]byte("ping"))
		require.NoError(t, err, "iteration %d write", i)
		require.NoError(t, stream.Close(), "iteration %d close", i)
		waitSessionRecycled(t, client, sess)
	}

	require.NoError(t, client.Close())
	waitForWG(t, &peers)
}
