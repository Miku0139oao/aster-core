package multiplex

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Miku0139oao/aster-core/common/pool"
)

const (
	frameOpen  byte = 0x01
	frameData  byte = 0x02
	frameClose byte = 0x03
	frameReset byte = 0x04
	framePing  byte = 0x05
	framePong  byte = 0x06
)

const (
	headerSize = 1 + 4 + 4
	// maxQueuedBytesPerStream bounds unread payload retained by a single logical stream.
	// A stream that exceeds the limit is reset so it cannot block the shared demux loop.
	maxQueuedBytesPerStream = 4 * 1024 * 1024
	maxFrameSize            = 256 * 1024
	maxDataPayload          = 128 * 1024
	keepaliveInterval       = 15 * time.Second

	// Frames of at most coalesceMaxPayload bytes are queued and written together with the
	// frames of other streams; larger ones are written directly behind the queue. A sender
	// that finds coalesceMaxPending bytes queued waits for its turn to write.
	coalesceMaxPayload = 4 * 1024
	coalesceMaxPending = 64 * 1024
)

var (
	errMuxReceiveQueueFull        = errors.New("mux receive queue full")
	errMuxSessionReceiveQueueFull = errors.New("mux session receive queue full")
	errMuxResetQueueFull          = errors.New("mux reset queue full")
)

type acceptEvent struct {
	stream  *stream
	payload []byte
}

type resetRequest struct {
	streamID uint32
	msg      string
}

type Session struct {
	conn net.Conn

	// writeMu is held by whichever goroutine is writing to conn. Small frames wait in
	// pending (guarded by pendMu) so that one write can carry the frames of several streams.
	writeMu sync.Mutex
	pendMu  sync.Mutex
	pending *bytes.Buffer

	streamsMu sync.Mutex
	streams   map[uint32]*stream
	nextID    uint32
	// peerStreams counts the streams opened by the peer that are registered or still
	// waiting for AcceptStream. Guarded by streamsMu.
	peerStreams int

	acceptCh chan acceptEvent

	// resetCh feeds resetLoop. Both are created by the first reset, and only readLoop
	// touches the field.
	resetCh chan resetRequest

	// queuedBytes is the unread payload retained by all streams together.
	queuedBytes atomic.Int64
	limits      sessionLimits

	closed    chan struct{}
	closeOnce sync.Once
	closeErr  error

	// wroteSinceTick is set by sendFrame and consumed by the idle keepalive tick.
	wroteSinceTick atomic.Bool
	keepaliveOnce  sync.Once
	// pongRequests counts the pings the running pong goroutine has not answered yet. Zero
	// means that no such goroutine exists.
	pongRequests atomic.Uint64
}

func NewClientSession(conn net.Conn) (*Session, error) {
	if conn == nil {
		return nil, fmt.Errorf("nil conn")
	}
	s := &Session{
		conn:    conn,
		streams: make(map[uint32]*stream),
		closed:  make(chan struct{}),
	}
	go s.readLoop()
	s.startKeepalive(keepaliveInterval)
	return s, nil
}

func NewServerSession(conn net.Conn) (*Session, error) {
	if conn == nil {
		return nil, fmt.Errorf("nil conn")
	}
	s := &Session{
		conn:     conn,
		streams:  make(map[uint32]*stream),
		acceptCh: make(chan acceptEvent, 256),
		closed:   make(chan struct{}),
	}
	go s.readLoop()
	s.startKeepalive(keepaliveInterval)
	return s, nil
}

func (s *Session) IsClosed() bool {
	if s == nil {
		return true
	}
	select {
	case <-s.closed:
		return true
	default:
		return false
	}
}

func (s *Session) Done() <-chan struct{} {
	if s == nil {
		ch := make(chan struct{})
		close(ch)
		return ch
	}
	return s.closed
}

func (s *Session) closedErr() error {
	s.streamsMu.Lock()
	err := s.closeErr
	s.streamsMu.Unlock()
	if err == nil {
		return io.ErrClosedPipe
	}
	return err
}

func (s *Session) closeWithError(err error) {
	if err == nil {
		err = io.ErrClosedPipe
	}
	s.closeOnce.Do(func() {
		s.streamsMu.Lock()
		if s.closeErr == nil {
			s.closeErr = err
		}
		streams := make([]*stream, 0, len(s.streams))
		for _, st := range s.streams {
			streams = append(streams, st)
		}
		s.streams = make(map[uint32]*stream)
		s.streamsMu.Unlock()

		for _, st := range streams {
			st.closeNoSend(err)
		}

		close(s.closed)
		_ = s.conn.Close()

		s.pendMu.Lock()
		if s.pending != nil {
			pool.PutBuffer(s.pending)
			s.pending = nil
		}
		s.pendMu.Unlock()
	})
}

func (s *Session) Close() error {
	if s == nil {
		return nil
	}
	s.closeWithError(io.ErrClosedPipe)
	return nil
}

// registerStream adds st unless the session is closing (or already closed). A
// stream registered after closeWithError's snapshot would never be closed, so it
// is refused instead.
func (s *Session) registerStream(st *stream) bool {
	s.streamsMu.Lock()
	defer s.streamsMu.Unlock()
	if s.closeErr != nil || s.IsClosed() {
		return false
	}
	s.streams[st.id] = st
	return true
}

func (s *Session) getStream(id uint32) *stream {
	s.streamsMu.Lock()
	st := s.streams[id]
	s.streamsMu.Unlock()
	return st
}

func (s *Session) removeStream(st *stream) {
	s.streamsMu.Lock()
	if s.streams[st.id] == st {
		delete(s.streams, st.id)
		s.releasePeerStreamLocked(st)
	}
	s.streamsMu.Unlock()
}

// registerPeerStream creates the stream for an open frame. When the open has to be rejected
// it returns the reason instead. The stream counts towards the limit until it is both
// unregistered and out of the accept queue, so streams that are reset before anyone accepts
// them cannot pile up.
func (s *Session) registerPeerStream(id uint32) (st *stream, reject string) {
	s.streamsMu.Lock()
	defer s.streamsMu.Unlock()
	switch {
	case s.closeErr != nil:
		return nil, "session closed"
	case s.streams[id] != nil:
		return nil, "stream already exists"
	case s.peerStreams >= s.limits.streamLimit():
		return nil, "too many streams"
	}
	st = newStream(s, id)
	st.peerRefs = 2
	s.peerStreams++
	s.streams[id] = st
	return st, ""
}

// leaveAcceptQueue records that AcceptStream has taken the stream.
func (s *Session) leaveAcceptQueue(st *stream) {
	s.streamsMu.Lock()
	s.releasePeerStreamLocked(st)
	s.streamsMu.Unlock()
}

// releasePeerStreamLocked drops one reference to a stream opened by the peer. Streams opened
// locally hold none and are not counted.
func (s *Session) releasePeerStreamLocked(st *stream) {
	if st.peerRefs == 0 {
		return
	}
	st.peerRefs--
	if st.peerRefs == 0 {
		s.peerStreams--
	}
}

// reserveQueuedBytes takes n bytes from the session's receive budget and reports whether they
// were available. releaseQueuedBytes returns them.
func (s *Session) reserveQueuedBytes(n int) bool {
	if s.queuedBytes.Add(int64(n)) > s.limits.queuedBytesLimit() {
		s.queuedBytes.Add(-int64(n))
		return false
	}
	return true
}

func (s *Session) releaseQueuedBytes(n int) {
	s.queuedBytes.Add(-int64(n))
}

func (s *Session) nextStreamID() uint32 {
	s.streamsMu.Lock()
	s.nextID++
	id := s.nextID
	if id == 0 {
		s.nextID++
		id = s.nextID
	}
	s.streamsMu.Unlock()
	return id
}

func (s *Session) sendFrame(frameType byte, streamID uint32, payload []byte) error {
	if s.IsClosed() {
		return s.closedErr()
	}
	if len(payload) > maxFrameSize {
		return fmt.Errorf("mux payload too large: %d", len(payload))
	}

	var err error
	if len(payload) <= coalesceMaxPayload {
		err = s.sendQueued(frameType, streamID, payload)
	} else {
		err = s.sendDirect(frameType, streamID, payload)
	}
	if err != nil {
		return err
	}
	// Load first: the store only happens once per keepalive interval, so the hot path
	// never writes the shared cache line.
	if !s.wroteSinceTick.Load() {
		s.wroteSinceTick.Store(true)
	}
	return nil
}

func putHeader(header []byte, frameType byte, streamID uint32, payloadLen int) {
	header[0] = frameType
	binary.BigEndian.PutUint32(header[1:5], streamID)
	binary.BigEndian.PutUint32(header[5:9], uint32(payloadLen))
}

// sendQueued appends the frame to the pending batch, then writes the batch unless another
// goroutine is already writing, which picks the frame up when it finishes its current write.
func (s *Session) sendQueued(frameType byte, streamID uint32, payload []byte) error {
	var header [headerSize]byte
	putHeader(header[:], frameType, streamID, len(payload))

	s.pendMu.Lock()
	if s.pending == nil {
		s.pending = pool.GetBuffer()
	}
	s.pending.Write(header[:])
	s.pending.Write(payload)
	full := s.pending.Len() >= coalesceMaxPending
	s.pendMu.Unlock()
	return s.flushPending(full)
}

// flushPending writes the pending batch. Unless wait is set it gives up when another
// goroutine holds the write role; that goroutine rechecks the batch after each write, so
// no frame is stranded.
func (s *Session) flushPending(wait bool) error {
	for {
		if wait {
			s.writeMu.Lock()
		} else if !s.writeMu.TryLock() {
			return nil
		}
		err := s.writeBatch(nil)
		s.writeMu.Unlock()
		if err != nil {
			return err
		}
		wait = false

		s.pendMu.Lock()
		empty := s.pending == nil
		s.pendMu.Unlock()
		if empty {
			return nil
		}
	}
}

// writeBatch writes the pending batch, followed by header when it is not nil, with one
// write. writeMu must be held.
func (s *Session) writeBatch(header []byte) error {
	s.pendMu.Lock()
	batch := s.pending
	s.pending = nil
	s.pendMu.Unlock()

	var err error
	switch {
	case batch == nil && header == nil:
		return nil
	case batch == nil:
		_, err = s.conn.Write(header)
	default:
		batch.Write(header)
		_, err = s.conn.Write(batch.Bytes())
		pool.PutBuffer(batch)
	}
	if err != nil {
		s.closeWithError(err)
	}
	return err
}

// sendDirect writes a large frame behind any batch that is already pending, which keeps the
// frames of a stream in order. The header travels with the batch; nothing can be queued in
// front of the payload because writeMu is held until it is written.
func (s *Session) sendDirect(frameType byte, streamID uint32, payload []byte) error {
	var header [headerSize]byte
	putHeader(header[:], frameType, streamID, len(payload))

	s.writeMu.Lock()
	err := s.writeBatch(header[:])
	if err == nil {
		if _, err = s.conn.Write(payload); err != nil {
			s.closeWithError(err)
		}
	}
	s.writeMu.Unlock()
	if err != nil {
		return err
	}
	// Frames queued while this one was being written still need a writer.
	_ = s.flushPending(false)
	return nil
}

// requestPong answers a ping off the read loop, which must not block on a write. At most one
// goroutine sends pongs. Pings that arrive while it is sending share the pong it sends next.
func (s *Session) requestPong() {
	if s.pongRequests.Add(1) != 1 {
		return
	}
	go func() {
		for {
			requests := s.pongRequests.Load()
			if s.sendFrame(framePong, 0, nil) != nil {
				// The session is closed. Leaving the count alone keeps later pings from
				// starting another goroutine.
				return
			}
			// The swap fails when another ping arrived since the load.
			if s.pongRequests.CompareAndSwap(requests, 0) {
				return
			}
		}
	}()
}

func (s *Session) startKeepalive(interval time.Duration) {
	if s == nil || interval <= 0 {
		return
	}
	s.keepaliveOnce.Do(func() {
		go func() {
			ticker := time.NewTicker(interval)
			defer ticker.Stop()
			for {
				select {
				case <-ticker.C:
					if s.wroteSinceTick.Swap(false) {
						continue
					}
					// Stream zero is never allocated. v0.4.7 peers ignore DATA
					// frames for unknown streams, so this remains compatible.
					if err := s.sendFrame(frameData, 0, nil); err != nil {
						return
					}
					// The keepalive itself is not traffic.
					s.wroteSinceTick.Store(false)
				case <-s.closed:
					return
				}
			}
		}()
	})
}

func (s *Session) sendReset(streamID uint32, msg string) {
	if msg == "" {
		msg = "reset"
	}
	_ = s.sendFrame(frameReset, streamID, []byte(msg))
	_ = s.sendFrame(frameClose, streamID, nil)
}

// queueReset hands a reset to resetLoop, because the read loop must not block on a write. It
// closes the session and returns false when too many resets are waiting. Only readLoop may
// call it.
func (s *Session) queueReset(streamID uint32, msg string) bool {
	select {
	case s.resetQueue() <- resetRequest{streamID: streamID, msg: msg}:
		return true
	default:
		s.closeWithError(errMuxResetQueueFull)
		return false
	}
}

// queueUnknownStreamReset tells the peer that a stream it still writes to is gone. A stream
// closed here may have any number of its frames in flight, so unlike in queueReset a queue
// that is filling up is no reason to close the session: the reset is skipped and the next
// frame of the stream asks for another one. Only readLoop may call it.
func (s *Session) queueUnknownStreamReset(streamID uint32) {
	if queue := s.resetQueue(); len(queue) < maxQueuedResets/2 {
		queue <- resetRequest{streamID: streamID, msg: "unknown stream"}
	}
}

// resetQueue returns resetCh and starts resetLoop on first use. Only readLoop may call it.
func (s *Session) resetQueue() chan<- resetRequest {
	if s.resetCh == nil {
		s.resetCh = make(chan resetRequest, maxQueuedResets)
		go s.resetLoop(s.resetCh)
	}
	return s.resetCh
}

func (s *Session) resetLoop(requests <-chan resetRequest) {
	for {
		select {
		case r := <-requests:
			s.sendReset(r.streamID, r.msg)
		case <-s.closed:
			return
		}
	}
}

func (s *Session) OpenStream(openPayload []byte) (net.Conn, error) {
	return s.OpenStreamContext(context.Background(), openPayload)
}

// OpenStreamContext opens a logical stream and sends the OPEN frame. If ctx is
// canceled while the OPEN frame is still blocked on the shared session conn, the
// session is closed so the blocked write can return; session owners that manage
// reconnection (MultiplexDialer) then establish a fresh session.
func (s *Session) OpenStreamContext(ctx context.Context, openPayload []byte) (net.Conn, error) {
	if s == nil {
		return nil, fmt.Errorf("nil session")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if s.IsClosed() {
		return nil, s.closedErr()
	}

	streamID := s.nextStreamID()
	st := newStream(s, streamID)
	if !s.registerStream(st) {
		return nil, s.closedErr()
	}
	fail := func(err error) (net.Conn, error) {
		st.closeNoSend(err)
		s.removeStream(st)
		return nil, fmt.Errorf("mux open failed: %w", err)
	}
	abortCanceled := func(ctxErr error) (net.Conn, error) {
		st.closeNoSend(ctxErr)
		s.removeStream(st)
		go s.sendReset(streamID, "open canceled")
		return nil, fmt.Errorf("mux open failed: %w", ctxErr)
	}

	if ctx.Done() == nil {
		if err := s.sendFrame(frameOpen, streamID, openPayload); err != nil {
			return fail(err)
		}
		return st, nil
	}

	sendDone := make(chan error, 1)
	go func() {
		sendDone <- s.sendFrame(frameOpen, streamID, openPayload)
	}()
	select {
	case err := <-sendDone:
		if err != nil {
			return fail(err)
		}
		if ctxErr := ctx.Err(); ctxErr != nil {
			return abortCanceled(ctxErr)
		}
		return st, nil
	case <-ctx.Done():
		select {
		case err := <-sendDone:
			if err != nil {
				return fail(err)
			}
			// OPEN reached the peer before the cancellation was observed; abort the stream.
			return abortCanceled(ctx.Err())
		default:
		}
		// The OPEN write is still blocked inside the shared session conn and no
		// per-write deadline is available on every transport, so close the session
		// to unblock the writer and fail the dial.
		s.closeWithError(ctx.Err())
		return fail(ctx.Err())
	}
}

func (s *Session) AcceptStream() (net.Conn, []byte, error) {
	if s == nil {
		return nil, nil, fmt.Errorf("nil session")
	}
	if s.acceptCh == nil {
		return nil, nil, fmt.Errorf("accept is not supported on client sessions")
	}
	select {
	case ev := <-s.acceptCh:
		s.leaveAcceptQueue(ev.stream)
		if s.IsClosed() {
			err := s.closedErr()
			ev.stream.closeNoSend(err)
			return nil, nil, err
		}
		return ev.stream, ev.payload, nil
	case <-s.closed:
		return nil, nil, s.closedErr()
	}
}

func (s *Session) readLoop() {
	var header [headerSize]byte
	for {
		if _, err := io.ReadFull(s.conn, header[:]); err != nil {
			s.closeWithError(err)
			return
		}
		frameType := header[0]
		streamID := binary.BigEndian.Uint32(header[1:5])
		n := int(binary.BigEndian.Uint32(header[5:9]))
		if n < 0 || n > maxFrameSize {
			s.closeWithError(fmt.Errorf("invalid mux frame length: %d", n))
			return
		}

		var payload []byte
		if n > 0 {
			payload = make([]byte, n)
			if _, err := io.ReadFull(s.conn, payload); err != nil {
				s.closeWithError(err)
				return
			}
		}
		switch frameType {
		case framePing:
			if streamID != 0 || len(payload) != 0 {
				s.closeWithError(errors.New("invalid mux ping frame"))
				return
			}
			s.requestPong()

		case framePong:
			if streamID != 0 || len(payload) != 0 {
				s.closeWithError(errors.New("invalid mux pong frame"))
				return
			}

		case frameOpen:
			var st *stream
			var reject string
			switch {
			case s.acceptCh == nil:
				reject = "unexpected open"
			case streamID == 0:
				reject = "invalid stream id"
			case len(payload) > s.limits.openPayloadLimit():
				reject = "open payload too large"
			default:
				st, reject = s.registerPeerStream(streamID)
			}
			if st == nil {
				if !s.queueReset(streamID, reject) {
					return
				}
				continue
			}
			go func() {
				select {
				case s.acceptCh <- acceptEvent{stream: st, payload: payload}:
				case <-s.closed:
					st.closeNoSend(io.ErrClosedPipe)
					s.removeStream(st)
				}
			}()

		case frameData:
			st := s.getStream(streamID)
			if st == nil {
				// The sender may still be writing to a stream that was closed or reset
				// locally. Reset non-zero streams so it learns the stream is gone;
				// stream 0 is the v0.4.7 keepalive probe and stays ignored.
				if streamID != 0 {
					s.queueUnknownStreamReset(streamID)
				}
				continue
			}
			if len(payload) == 0 {
				continue
			}
			if err := st.enqueue(payload); err != nil {
				st.closeNoSend(err)
				s.removeStream(st)
				if !s.queueReset(streamID, err.Error()) {
					return
				}
			}

		case frameClose:
			st := s.getStream(streamID)
			if st == nil {
				continue
			}
			if st.closeRemoteWrite() {
				s.removeStream(st)
			}

		case frameReset:
			st := s.getStream(streamID)
			if st == nil {
				continue
			}
			msg := trimASCII(payload)
			if msg == "" {
				msg = "reset"
			}
			st.closeNoSend(errors.New(msg))
			s.removeStream(st)

		default:
			s.closeWithError(fmt.Errorf("unknown mux frame type: %d", frameType))
			return
		}
	}
}

func trimASCII(b []byte) string {
	i := 0
	j := len(b)
	for i < j {
		c := b[i]
		if c != ' ' && c != '\n' && c != '\r' && c != '\t' {
			break
		}
		i++
	}
	for j > i {
		c := b[j-1]
		if c != ' ' && c != '\n' && c != '\r' && c != '\t' {
			break
		}
		j--
	}
	if i >= j {
		return ""
	}
	out := make([]byte, j-i)
	copy(out, b[i:j])
	return string(out)
}

type stream struct {
	session *Session
	id      uint32

	// peerRefs is the number of places, out of the stream table and the accept queue, that
	// hold a stream opened by the peer. Guarded by session.streamsMu.
	peerRefs int

	writeMu sync.Mutex

	mu                sync.Mutex
	cond              sync.Cond // cond.L is &mu.
	closed            bool
	localReadClosed   bool
	localWriteClosed  bool
	remoteWriteClosed bool
	closeErr          error
	readBuf           []byte
	queue             [][]byte
	// queuedBytes includes unread bytes in readBuf and queue. The same bytes are part of
	// session.queuedBytes.
	queuedBytes int
}

// streamAddr is the placeholder address every stream reports; streams have no network
// address of their own, and sharing one value saves two allocations per stream.
var streamAddr net.Addr = &net.TCPAddr{}

func newStream(session *Session, id uint32) *stream {
	st := &stream{session: session, id: id}
	st.cond.L = &st.mu
	return st
}

func (c *stream) closeNoSend(err error) {
	if err == nil {
		err = io.EOF
	}
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return
	}
	c.closed = true
	if c.closeErr == nil {
		c.closeErr = err
	}
	c.cond.Broadcast()
	c.mu.Unlock()
}

func (c *stream) closeRemoteWrite() bool {
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return false
	}
	c.remoteWriteClosed = true
	remove := c.localWriteClosed
	c.cond.Broadcast()
	c.mu.Unlock()
	return remove
}

// releaseQueuedLocked gives n unread bytes back to the receive budgets.
func (c *stream) releaseQueuedLocked(n int) {
	c.queuedBytes -= n
	if c.session != nil {
		c.session.releaseQueuedBytes(n)
	}
}

// dropQueuedLocked discards the unread payload.
func (c *stream) dropQueuedLocked() {
	c.readBuf = nil
	c.queue = nil
	c.releaseQueuedLocked(c.queuedBytes)
}

func (c *stream) closedErr() error {
	c.mu.Lock()
	err := c.closedErrLocked()
	c.mu.Unlock()
	return err
}

func (c *stream) closedErrLocked() error {
	if c.closeErr == nil {
		return io.ErrClosedPipe
	}
	return c.closeErr
}

func (c *stream) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()

	for len(c.readBuf) == 0 && len(c.queue) == 0 && !c.closed && !c.localReadClosed && !c.remoteWriteClosed {
		c.cond.Wait()
	}
	if len(c.readBuf) == 0 && len(c.queue) > 0 {
		c.readBuf = c.queue[0]
		c.queue[0] = nil
		c.queue = c.queue[1:]
		if len(c.queue) == 0 {
			c.queue = nil
		}
	}
	if len(c.readBuf) == 0 {
		switch {
		case c.closed:
			return 0, c.closedErrLocked()
		case c.localReadClosed:
			return 0, io.ErrClosedPipe
		case c.remoteWriteClosed:
			return 0, io.EOF
		}
	}

	n := copy(p, c.readBuf)
	c.readBuf = c.readBuf[n:]
	if len(c.readBuf) == 0 {
		c.readBuf = nil
	}
	c.releaseQueuedLocked(n)
	c.cond.Broadcast()
	return n, nil
}

func (c *stream) Write(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	c.writeMu.Lock()
	defer c.writeMu.Unlock()

	if c.session == nil {
		return 0, io.ErrClosedPipe
	}
	if c.session.IsClosed() {
		return 0, c.session.closedErr()
	}

	c.mu.Lock()
	closed := c.closed
	writeClosed := c.localWriteClosed
	c.mu.Unlock()
	if closed {
		return 0, c.closedErr()
	}
	if writeClosed {
		return 0, io.ErrClosedPipe
	}

	written := 0
	for len(p) > 0 {
		chunk := p
		if len(chunk) > maxDataPayload {
			chunk = p[:maxDataPayload]
		}
		if err := c.session.sendFrame(frameData, c.id, chunk); err != nil {
			return written, err
		}
		written += len(chunk)
		p = p[len(chunk):]
	}
	return written, nil
}

func (c *stream) Close() error {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()

	c.mu.Lock()
	// A stream closed by the peer or the session keeps its unread payload for the reader,
	// who gives it up here.
	c.dropQueuedLocked()
	if c.closed {
		c.mu.Unlock()
		return nil
	}
	sendClose := !c.localWriteClosed
	peerMayWrite := !c.remoteWriteClosed
	c.closed = true
	c.localReadClosed = true
	c.localWriteClosed = true
	if c.closeErr == nil {
		c.closeErr = io.ErrClosedPipe
	}
	c.cond.Broadcast()
	c.mu.Unlock()

	if c.session != nil {
		switch {
		case peerMayWrite:
			// The peer can still write: a CLOSE would only end its reads, so its
			// writes would land on the removed stream and be discarded. Reset it.
			c.session.sendReset(c.id, "stream closed")
		case sendClose:
			_ = c.session.sendFrame(frameClose, c.id, nil)
		}
		c.session.removeStream(c)
	}
	return nil
}

func (c *stream) CloseWrite() error {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()

	c.mu.Lock()
	if c.closed || c.localWriteClosed {
		c.mu.Unlock()
		return nil
	}
	c.localWriteClosed = true
	remove := c.remoteWriteClosed || c.localReadClosed
	c.mu.Unlock()

	if c.session == nil {
		return nil
	}
	err := c.session.sendFrame(frameClose, c.id, nil)
	if remove {
		c.session.removeStream(c)
	}
	return err
}

func (c *stream) CloseRead() error {
	c.mu.Lock()
	c.dropQueuedLocked()
	if c.closed || c.localReadClosed {
		c.mu.Unlock()
		return nil
	}
	c.localReadClosed = true
	remove := c.localWriteClosed
	c.cond.Broadcast()
	c.mu.Unlock()

	if remove && c.session != nil {
		c.session.removeStream(c)
	}
	return nil
}

func (c *stream) LocalAddr() net.Addr  { return streamAddr }
func (c *stream) RemoteAddr() net.Addr { return streamAddr }

func (c *stream) SetDeadline(t time.Time) error {
	_ = c.SetReadDeadline(t)
	_ = c.SetWriteDeadline(t)
	return nil
}
func (c *stream) SetReadDeadline(time.Time) error  { return nil }
func (c *stream) SetWriteDeadline(time.Time) error { return nil }

func (c *stream) enqueue(payload []byte) error {
	c.mu.Lock()
	defer c.mu.Unlock()

	if c.closed || c.localReadClosed || c.remoteWriteClosed {
		return nil
	}
	if c.queuedBytes+len(payload) > maxQueuedBytesPerStream {
		return errMuxReceiveQueueFull
	}
	if c.session != nil && !c.session.reserveQueuedBytes(len(payload)) {
		return errMuxSessionReceiveQueueFull
	}
	c.queuedBytes += len(payload)
	if len(c.readBuf) == 0 && len(c.queue) == 0 {
		c.readBuf = payload
	} else {
		c.queue = append(c.queue, payload)
	}
	c.cond.Broadcast()
	return nil
}
