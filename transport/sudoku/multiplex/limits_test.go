package multiplex

import (
	"bytes"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"runtime"
	"sync"
	"testing"
	"time"
)

const testTimeout = 5 * time.Second

type testFrame struct {
	frameType byte
	streamID  uint32
	payload   []byte
}

// testPeer is the raw other end of a session, for sending and checking single frames.
type testPeer struct {
	conn   net.Conn
	frames chan testFrame
}

func newLimitedServer(t *testing.T, limits sessionLimits) (*Session, *testPeer) {
	t.Helper()
	sessionConn, peerConn := net.Pipe()
	session := &Session{
		conn:     sessionConn,
		streams:  make(map[uint32]*stream),
		acceptCh: make(chan acceptEvent, 256),
		closed:   make(chan struct{}),
		limits:   limits,
	}
	peer := &testPeer{conn: peerConn, frames: make(chan testFrame, 256)}
	go session.readLoop()
	go peer.readFrames()
	t.Cleanup(func() {
		_ = session.Close()
		_ = peerConn.Close()
	})
	return session, peer
}

func (p *testPeer) readFrames() {
	defer close(p.frames)
	for {
		var header [headerSize]byte
		if _, err := io.ReadFull(p.conn, header[:]); err != nil {
			return
		}
		payload := make([]byte, binary.BigEndian.Uint32(header[5:9]))
		if _, err := io.ReadFull(p.conn, payload); err != nil {
			return
		}
		p.frames <- testFrame{
			frameType: header[0],
			streamID:  binary.BigEndian.Uint32(header[1:5]),
			payload:   payload,
		}
	}
}

func (p *testPeer) send(t *testing.T, frameType byte, streamID uint32, payload []byte) {
	t.Helper()
	frame := make([]byte, headerSize, headerSize+len(payload))
	putHeader(frame, frameType, streamID, len(payload))
	_ = p.conn.SetWriteDeadline(time.Now().Add(testTimeout))
	if _, err := p.conn.Write(append(frame, payload...)); err != nil {
		t.Fatalf("send frame type %d for stream %d: %v", frameType, streamID, err)
	}
}

func (p *testPeer) expect(t *testing.T, frameType byte, streamID uint32) testFrame {
	t.Helper()
	select {
	case frame, ok := <-p.frames:
		if !ok {
			t.Fatalf("session closed, want frame type %d for stream %d", frameType, streamID)
		}
		if frame.frameType != frameType || frame.streamID != streamID {
			t.Fatalf("got frame type %d for stream %d (%q), want type %d for stream %d",
				frame.frameType, frame.streamID, frame.payload, frameType, streamID)
		}
		return frame
	case <-time.After(testTimeout):
		t.Fatalf("no frame, want type %d for stream %d", frameType, streamID)
		return testFrame{}
	}
}

func (p *testPeer) expectReset(t *testing.T, streamID uint32, reason string) {
	t.Helper()
	if frame := p.expect(t, frameReset, streamID); string(frame.payload) != reason {
		t.Fatalf("stream %d was reset with %q, want %q", streamID, frame.payload, reason)
	}
	p.expect(t, frameClose, streamID)
}

// sync returns once the session has handled every frame sent so far.
func (p *testPeer) sync(t *testing.T) {
	t.Helper()
	p.send(t, framePing, 0, nil)
	p.expect(t, framePong, 0)
}

func acceptStream(t *testing.T, session *Session) (*stream, []byte) {
	t.Helper()
	// Closing the session ends an accept that would otherwise wait forever.
	timer := time.AfterFunc(testTimeout, func() { _ = session.Close() })
	defer timer.Stop()
	conn, payload, err := session.AcceptStream()
	if err != nil {
		t.Fatalf("accept stream: %v", err)
	}
	return conn.(*stream), payload
}

// acceptStreams accepts one stream for each id, in whatever order they come.
func acceptStreams(t *testing.T, session *Session, ids ...uint32) map[uint32]*stream {
	t.Helper()
	streams := make(map[uint32]*stream, len(ids))
	for range ids {
		st, _ := acceptStream(t, session)
		streams[st.id] = st
	}
	for _, id := range ids {
		if streams[id] == nil {
			t.Fatalf("stream %d was not accepted", id)
		}
	}
	return streams
}

func TestSessionLimitsDefaultToConstants(t *testing.T) {
	var limits sessionLimits
	if got := limits.streamLimit(); got != maxStreams {
		t.Errorf("stream limit = %d, want %d", got, maxStreams)
	}
	if got := limits.openPayloadLimit(); got != maxOpenPayload {
		t.Errorf("open payload limit = %d, want %d", got, maxOpenPayload)
	}
	if got := limits.queuedBytesLimit(); got != maxQueuedBytesPerSession {
		t.Errorf("queued bytes limit = %d, want %d", got, maxQueuedBytesPerSession)
	}
}

func TestSessionLimitsStreams(t *testing.T) {
	session, peer := newLimitedServer(t, sessionLimits{streams: 3})

	for id := uint32(1); id <= 4; id++ {
		peer.send(t, frameOpen, id, nil)
	}
	peer.expectReset(t, 4, "too many streams")

	// Stream 1 is still waiting to be accepted, so resetting it makes no room.
	peer.send(t, frameReset, 1, []byte("cancelled"))
	peer.send(t, frameOpen, 5, nil)
	peer.expectReset(t, 5, "too many streams")

	// Once accepted it no longer counts, unlike the two streams that are still open.
	streams := acceptStreams(t, session, 1, 2, 3)
	peer.send(t, frameOpen, 6, nil)
	peer.send(t, frameOpen, 7, nil)
	peer.expectReset(t, 7, "too many streams")

	if err := streams[2].Close(); err != nil {
		t.Fatalf("close stream: %v", err)
	}
	peer.expectReset(t, 2, "stream closed")
	peer.send(t, frameOpen, 8, nil)
	acceptStreams(t, session, 6, 8)
	if session.IsClosed() {
		t.Fatal("rejected opens closed the session")
	}
}

func TestSessionStreamLimitIgnoresLocalStreams(t *testing.T) {
	session, peer := newLimitedServer(t, sessionLimits{streams: 1})

	for id := uint32(1); id <= 3; id++ {
		if _, err := session.OpenStream([]byte("target")); err != nil {
			t.Fatalf("open stream %d: %v", id, err)
		}
		peer.expect(t, frameOpen, id)
	}
	peer.send(t, frameOpen, 100, nil)
	acceptStreams(t, session, 100)
	peer.send(t, frameOpen, 101, nil)
	peer.expectReset(t, 101, "too many streams")
}

func TestSessionLimitsOpenPayload(t *testing.T) {
	session, peer := newLimitedServer(t, sessionLimits{})

	peer.send(t, frameOpen, 1, make([]byte, maxOpenPayload+1))
	peer.expectReset(t, 1, "open payload too large")

	payload := bytes.Repeat([]byte{0x5a}, maxOpenPayload)
	peer.send(t, frameOpen, 2, payload)
	st, got := acceptStream(t, session)
	if st.id != 2 || !bytes.Equal(got, payload) {
		t.Fatalf("accepted stream %d with a %d-byte payload, want stream 2 with %d bytes", st.id, len(got), len(payload))
	}
}

func TestSessionReceiveBudget(t *testing.T) {
	const budget = 1000
	session, peer := newLimitedServer(t, sessionLimits{queuedBytes: budget})
	wantQueued := func(want int64) {
		t.Helper()
		if got := session.queuedBytes.Load(); got != want {
			t.Fatalf("session holds %d unread bytes, want %d", got, want)
		}
	}
	readBytes := func(st *stream, n int) {
		t.Helper()
		if _, err := io.ReadFull(st, make([]byte, n)); err != nil {
			t.Fatalf("read %d bytes from stream %d: %v", n, st.id, err)
		}
	}

	for id := uint32(1); id <= 4; id++ {
		peer.send(t, frameOpen, id, nil)
	}
	streams := acceptStreams(t, session, 1, 2, 3, 4)

	// Only the stream that goes over the shared budget is reset.
	peer.send(t, frameData, 1, make([]byte, 600))
	peer.send(t, frameData, 2, make([]byte, 400))
	peer.send(t, frameData, 2, make([]byte, 1))
	peer.expectReset(t, 2, errMuxSessionReceiveQueueFull.Error())
	wantQueued(budget)

	// What it had received before can still be read.
	readBytes(streams[2], 400)
	if _, err := streams[2].Read(make([]byte, 1)); !errors.Is(err, errMuxSessionReceiveQueueFull) {
		t.Fatalf("read after reset: err = %v, want %v", err, errMuxSessionReceiveQueueFull)
	}
	wantQueued(600)
	readBytes(streams[1], 600)
	wantQueued(0)

	// The whole budget is available again. Closing the read side returns it and drops the
	// data that still arrives.
	peer.send(t, frameData, 1, make([]byte, budget))
	peer.sync(t)
	wantQueued(budget)
	if err := streams[1].CloseRead(); err != nil {
		t.Fatalf("close read: %v", err)
	}
	wantQueued(0)
	peer.send(t, frameData, 1, make([]byte, 10))
	peer.sync(t)
	wantQueued(0)
	if err := streams[1].Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	peer.expectReset(t, 1, "stream closed")
	wantQueued(0)

	// A stream that the peer reset holds its unread bytes until the reader gives them up, and
	// returns each of them once.
	for _, tt := range []struct {
		id     uint32
		giveUp func(*stream) error
	}{
		{id: 3, giveUp: (*stream).Close},
		{id: 4, giveUp: (*stream).CloseRead},
	} {
		st := streams[tt.id]
		peer.send(t, frameData, tt.id, make([]byte, 500))
		peer.send(t, frameReset, tt.id, nil)
		peer.sync(t)
		wantQueued(500)
		readBytes(st, 100)
		wantQueued(400)
		if err := tt.giveUp(st); err != nil {
			t.Fatalf("give up stream %d: %v", tt.id, err)
		}
		wantQueued(0)
		_ = st.Close()
		_ = st.CloseRead()
		wantQueued(0)
	}
}

func TestSessionReceiveBudgetSurvivesConcurrentClose(t *testing.T) {
	clientConn, serverConn := net.Pipe()
	client, err := NewClientSession(clientConn)
	if err != nil {
		t.Fatalf("new client session: %v", err)
	}
	server, err := NewServerSession(serverConn)
	if err != nil {
		t.Fatalf("new server session: %v", err)
	}
	t.Cleanup(func() {
		_ = client.Close()
		_ = server.Close()
	})

	var wg sync.WaitGroup
	for i := range 12 {
		conn, err := client.OpenStream(nil)
		if err != nil {
			t.Fatalf("open stream: %v", err)
		}
		st, _ := acceptStream(t, server)

		wg.Add(2)
		go func() {
			defer wg.Done()
			chunk := make([]byte, 50_000)
			for range 8 {
				if _, err := conn.Write(chunk); err != nil {
					// The reader below stops early, and closing its stream resets
					// this one.
					if err.Error() != "stream closed" {
						t.Errorf("write: %v", err)
					}
					return
				}
			}
			_ = conn.(*stream).CloseWrite()
		}()
		go func() {
			defer wg.Done()
			// Stop somewhere in the middle, while more data is arriving.
			if _, err := io.CopyN(io.Discard, st, int64(i)*20_000); err != nil {
				t.Errorf("read: %v", err)
			}
			if i%2 == 0 {
				_ = st.CloseRead()
			}
			_ = st.Close()
		}()
	}
	wg.Wait()

	if got := server.queuedBytes.Load(); got != 0 {
		t.Fatalf("session holds %d unread bytes after every stream was closed, want 0", got)
	}
}

func TestSessionClosesWhenResetsPileUp(t *testing.T) {
	sessionConn, peerConn := net.Pipe()
	session, err := NewServerSession(sessionConn)
	if err != nil {
		t.Fatalf("new server session: %v", err)
	}
	t.Cleanup(func() {
		_ = session.Close()
		_ = peerConn.Close()
	})
	_ = peerConn.SetWriteDeadline(time.Now().Add(testTimeout))
	before := runtime.NumGoroutine()

	// Stream 0 is never valid, so every open is answered with a reset. The peer reads none of
	// them.
	var open [headerSize]byte
	putHeader(open[:], frameOpen, 0, 0)
	for i := 0; i < maxQueuedResets/2; i++ {
		if _, err := peerConn.Write(open[:]); err != nil {
			t.Fatalf("open %d blocked the read loop: %v", i, err)
		}
	}
	if got := runtime.NumGoroutine(); got > before+1 {
		t.Fatalf("resets raised the goroutine count from %d to %d, want at most one more", before, got)
	}
	if session.IsClosed() {
		t.Fatal("session closed before the reset queue was full")
	}

	for i := 0; i < maxQueuedResets; i++ {
		if _, err := peerConn.Write(open[:]); err != nil {
			break
		}
	}
	select {
	case <-session.Done():
	case <-time.After(testTimeout):
		t.Fatal("session is still open with a full reset queue")
	}
	if err := session.closedErr(); !errors.Is(err, errMuxResetQueueFull) {
		t.Fatalf("close error = %v, want %v", err, errMuxResetQueueFull)
	}
}
