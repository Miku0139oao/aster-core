package session

import (
	"bytes"
	"io"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Miku0139oao/aster-core/transport/anytls/padding"
	"github.com/Miku0139oao/aster-core/transport/anytls/util"

	"github.com/stretchr/testify/require"
)

func TestStreamDeathCancelsSYNWatcher(t *testing.T) {
	tests := []struct {
		name string
		kill func(*Stream)
	}{
		{"Close", func(s *Stream) { _ = s.Close() }},
		{"closeLocally", func(s *Stream) { s.closeLocally() }},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			conn := &sessionTestConn{reader: bytes.NewReader(nil)}
			s := NewClientSession(conn, nil, "")
			s.sendPadding = false
			s.buffering = false
			s.peerVersion.Store(2)
			s.streamId.Store(1)

			stream, err := s.OpenStream()
			require.NoError(t, err)
			require.Equal(t, uint32(2), stream.id)

			s.synDoneLock.Lock()
			require.Contains(t, s.synDone, uint32(2))
			s.synDoneLock.Unlock()

			tc.kill(stream)

			// The watcher must be gone: synDoneTimeout only closes the
			// session if its sid is still registered.
			s.synDoneLock.Lock()
			require.NotContains(t, s.synDone, uint32(2))
			s.synDoneLock.Unlock()

			require.NoError(t, s.Close())
		})
	}
}

type feedConn struct {
	mu        sync.Mutex
	data      []byte
	drained   chan struct{}
	done      chan struct{}
	closeOnce sync.Once
}

func newFeedConn(data []byte) *feedConn {
	c := &feedConn{
		data:    data,
		drained: make(chan struct{}),
		done:    make(chan struct{}),
	}
	if len(data) == 0 {
		close(c.drained)
	}
	return c
}

func (c *feedConn) Read(p []byte) (int, error) {
	c.mu.Lock()
	if len(c.data) == 0 {
		c.mu.Unlock()
		<-c.done
		return 0, io.EOF
	}
	n := copy(p, c.data)
	c.data = c.data[n:]
	empty := len(c.data) == 0
	c.mu.Unlock()
	if empty {
		close(c.drained)
	}
	return n, nil
}

func (c *feedConn) Write(p []byte) (int, error) { return len(p), nil }

func (c *feedConn) Close() error {
	c.closeOnce.Do(func() { close(c.done) })
	return nil
}

func (c *feedConn) LocalAddr() net.Addr              { return nil }
func (c *feedConn) RemoteAddr() net.Addr             { return nil }
func (c *feedConn) SetDeadline(time.Time) error      { return nil }
func (c *feedConn) SetReadDeadline(time.Time) error  { return nil }
func (c *feedConn) SetWriteDeadline(time.Time) error { return nil }

func TestServerSYNDoesNotRegisterAfterCloseSweep(t *testing.T) {
	paddingFactory := padding.NewPaddingFactory(padding.DefaultPaddingScheme)
	var paddingPtr atomic.Pointer[padding.PaddingFactory]
	paddingPtr.Store(paddingFactory)

	settings := util.StringMap{
		"v":           "2",
		"padding-md5": paddingFactory.Md5,
	}.ToBytes()
	var input []byte
	input = appendSessionTestFrame(input, cmdSettings, 0, settings)
	input = appendSessionTestFrame(input, cmdSYN, 1, nil)

	conn := newFeedConn(input)
	streams := make(chan *Stream, 1)
	s := NewServerSession(conn, func(stream *Stream) {
		streams <- stream
	}, &paddingPtr)

	// Hold streamLock so recvLoop stops after reading the SYN frame, inside
	// the window between its loop-top IsClosed check and registration.
	s.streamLock.Lock()
	recvDone := make(chan struct{})
	go func() {
		s.recvLoop()
		close(recvDone)
	}()
	<-conn.drained
	// Let recvLoop advance from the final header read to streamLock.Lock.
	time.Sleep(50 * time.Millisecond)

	hookReached := make(chan struct{})
	releaseHook := make(chan struct{})
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(releaseHook) }) }
	defer release()
	s.dieHook = func() {
		close(hookReached)
		<-releaseHook
	}

	closeDone := make(chan error, 1)
	go func() { closeDone <- s.Close() }()
	<-hookReached

	// Session.Close has closed s.die but has not swept the stream map yet.
	s.streamLock.Unlock()

	select {
	case <-recvDone:
	case <-time.After(time.Second):
		t.Fatal("recvLoop did not exit after session close")
	}

	s.streamLock.Lock()
	require.Empty(t, s.streams, "closed session must not register a new stream")
	s.streamLock.Unlock()

	release()
	require.NoError(t, <-closeDone)

	select {
	case stream := <-streams:
		t.Fatalf("onNewStream called with stream %d after session close", stream.id)
	case <-time.After(50 * time.Millisecond):
	}
}

type deadlineOrderConn struct {
	mu                sync.Mutex
	writes            int
	activeWrites      int
	deadlineWhileBusy bool
	writeDeadline     time.Time

	firstWriteStarted chan struct{}
	releaseFirstWrite chan struct{}
}

func (c *deadlineOrderConn) Write(p []byte) (int, error) {
	c.mu.Lock()
	c.writes++
	first := c.writes == 1
	if first {
		c.activeWrites++
		c.mu.Unlock()
		close(c.firstWriteStarted)
		<-c.releaseFirstWrite
		c.mu.Lock()
		c.activeWrites--
	}
	c.mu.Unlock()
	return len(p), nil
}

func (c *deadlineOrderConn) SetWriteDeadline(t time.Time) error {
	c.mu.Lock()
	if c.activeWrites > 0 {
		c.deadlineWhileBusy = true
	}
	c.writeDeadline = t
	c.mu.Unlock()
	return nil
}

func (c *deadlineOrderConn) Read([]byte) (int, error)        { return 0, io.EOF }
func (c *deadlineOrderConn) Close() error                    { return nil }
func (c *deadlineOrderConn) LocalAddr() net.Addr             { return nil }
func (c *deadlineOrderConn) RemoteAddr() net.Addr            { return nil }
func (c *deadlineOrderConn) SetDeadline(time.Time) error     { return nil }
func (c *deadlineOrderConn) SetReadDeadline(time.Time) error { return nil }

func TestWriteControlFrameSerializesDeadlineWithDataWrites(t *testing.T) {
	conn := &deadlineOrderConn{
		firstWriteStarted: make(chan struct{}),
		releaseFirstWrite: make(chan struct{}),
	}
	s := NewClientSession(conn, nil, "")
	s.sendPadding = false
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(conn.releaseFirstWrite) }) }
	defer release()

	dataDone := make(chan error, 1)
	go func() {
		_, err := s.writeDataFrame(1, []byte("payload"))
		dataDone <- err
	}()
	<-conn.firstWriteStarted

	controlDone := make(chan error, 1)
	go func() {
		_, err := s.writeControlFrame(newFrame(cmdHeartResponse, 0))
		controlDone <- err
	}()

	// The control writer must wait for connLock before touching the shared
	// write deadline; give it time to run and misbehave if it does not.
	time.Sleep(50 * time.Millisecond)
	conn.mu.Lock()
	require.False(t, conn.deadlineWhileBusy, "control frame changed the shared write deadline during a data write")
	conn.mu.Unlock()

	release()
	require.NoError(t, <-dataDone)
	require.NoError(t, <-controlDone)

	conn.mu.Lock()
	defer conn.mu.Unlock()
	require.False(t, conn.deadlineWhileBusy)
	require.Equal(t, 2, conn.writes)
	require.True(t, conn.writeDeadline.IsZero(), "control frame must clear its temporary write deadline")
}
