package dns

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"os"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Miku0139oao/aster-core/common/contextutils"
	"github.com/Miku0139oao/aster-core/common/pool"

	D "github.com/miekg/dns"
)

const (
	// maxDotMuxConns is how many shared connections one server may have.
	maxDotMuxConns = 2
	// maxDotMuxPending is how many queries may wait on one shared connection
	// before another one is opened.
	maxDotMuxPending = 32
	// maxDotMuxAbandoned is how many given-up queries may stay unanswered on a
	// shared connection before it is replaced.
	maxDotMuxAbandoned = 1024
	// maxDotMuxRejects is how many shared connections in a row the server may
	// close on waiting queries before it is taken to not support sharing.
	maxDotMuxRejects = 2
	// dotSerialOnlyPeriod is how long such a server gets one connection per
	// query before sharing is tried again.
	dotSerialOnlyPeriod = 10 * time.Minute
	// dotMuxDialTimeout bounds a shared dial, which may outlive the query that
	// started it.
	dotMuxDialTimeout = 5 * time.Second
	// dotMuxDrainTimeout is how long answers are still read after writing to
	// the connection failed.
	dotMuxDrainTimeout = 500 * time.Millisecond

	// dotFrameBufferSize fits a length prefix and any usual query.
	dotFrameBufferSize = 512
	dnsHeaderSize      = 12
)

var (
	errDotMuxTimeout     = fmt.Errorf("dns-over-tls query timed out: %w", os.ErrDeadlineExceeded)
	errDotMuxStale       = errors.New("dns-over-tls connection stopped responding")
	errDotMuxReset       = errors.New("dns-over-tls connection was reset")
	errDotMuxExhausted   = errors.New("dns-over-tls connection has too many unanswered queries")
	errDotMuxBadResponse = errors.New("invalid dns-over-tls response")
	errDotSerialOnly     = errors.New("dns-over-tls server does not support sharing a connection")
)

// dotMuxSeq orders the establishment and the loss of shared connections, so
// that a query that lost its connection is only retried on one that was
// established afterwards.
var dotMuxSeq atomic.Uint64

// dotMuxCall is one query waiting on a shared connection. All fields except
// msg and err are set before the call is registered and never change.
type dotMuxCall struct {
	done chan struct{} // closed once msg and err are set
	msg  *D.Msg
	err  error

	id          uint16 // ID on this connection
	callerID    uint16 // ID the caller expects in the answer
	question    D.Question
	hasQuestion bool
	seen        uint64 // answers the connection had received before this call
}

func (c *dotMuxCall) finish(msg *D.Msg, err error) {
	c.msg, c.err = msg, err
	close(c.done)
}

// matches reports whether msg answers this query. Servers may leave out the
// question, for example when they refuse a query.
func (c *dotMuxCall) matches(msg *D.Msg) bool {
	if !c.hasQuestion || len(msg.Question) == 0 {
		return true
	}
	q := msg.Question[0]
	return q.Qtype == c.question.Qtype && q.Qclass == c.question.Qclass && sameDNSName(q.Name, c.question.Name)
}

// dotMuxConn is a DoT connection shared by concurrent queries. A single reader
// goroutine hands every answer to its query by ID.
//
// It must not refer to the dnsOverTLS that uses it: the reader keeps this
// struct reachable, and the client is closed by a finalizer.
type dotMuxConn struct {
	conn         net.Conn
	seq          uint64 // position in dotMuxSeq when it was established
	idleTimeout  time.Duration
	writeTimeout time.Duration
	flushFunc    func()  // c.flush, stored so that starting it does not allocate
	header       [2]byte // owned by the reader

	mu        sync.Mutex
	err       error  // why the connection ended, nil while it is alive
	lostSeq   uint64 // value of dotMuxSeq when it ended
	rejected  bool   // ended by the server on queries it had skipped over
	draining  bool   // writing failed, only waiting for the reader to end
	retired   bool   // takes no new queries, ends with the last one it has
	load      int    // reserved by queries, see reserve
	answers   uint64 // answers received so far
	nextID    uint16
	abandoned int                    // nil entries in pending
	pending   map[uint16]*dotMuxCall // nil: given up, the ID stays taken until its answer arrives
	queue     [][]byte               // frames waiting to be written
	spare     [][]byte               // previous queue, kept for reuse
	flushing  bool
}

func newDotMuxConn(conn net.Conn) *dotMuxConn {
	c := &dotMuxConn{
		conn:         conn,
		seq:          dotMuxSeq.Add(1),
		idleTimeout:  maxDotConnIdle,
		writeTimeout: dotConnExchangeTimeout,
		pending:      make(map[uint16]*dotMuxCall),
	}
	c.flushFunc = c.flush
	_ = conn.SetReadDeadline(time.Now().Add(c.idleTimeout))
	go c.readLoop()
	return c
}

// reserve counts one more query on the connection and returns the new total.
// Every reservation is followed by exactly one exchange, which releases it.
func (c *dotMuxConn) reserve() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.load++
	return c.load
}

func (c *dotMuxConn) release() {
	c.mu.Lock()
	c.load--
	unused := c.retired && c.load == 0
	c.mu.Unlock()
	if unused {
		c.shutdown(errDotSerialOnly)
	}
}

// retire keeps new queries off the connection and ends it once no query uses it
// any more. It reports whether that is already the case.
func (c *dotMuxConn) retire() (ended bool) {
	c.mu.Lock()
	c.retired = true
	ended = c.err != nil || c.load == 0
	c.mu.Unlock()
	if ended {
		c.shutdown(errDotSerialOnly)
	}
	return ended
}

// available returns the current load, and whether new queries may be added.
func (c *dotMuxConn) available() (load int, ok bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.load, c.err == nil && !c.draining && !c.retired
}

// status reports whether the connection has ended, and whether that was the
// server refusing to share it. A connection that left too many queries
// unanswered is ended here.
func (c *dotMuxConn) status() (ended, rejected bool) {
	c.mu.Lock()
	ended, rejected = c.err != nil, c.rejected
	exhausted := c.abandoned >= maxDotMuxAbandoned
	c.mu.Unlock()
	if !ended && exhausted {
		c.shutdown(errDotMuxExhausted)
		return true, false
	}
	return ended, rejected
}

// lost returns the position in dotMuxSeq at which the connection ended.
func (c *dotMuxConn) lost() (seq uint64, ok bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.lostSeq, c.err != nil
}

// exchange sends m and waits for its answer. m is not modified. fresh tells
// that the connection was established while this query was waiting for it.
//
// Giving up on ctx only affects this query. An unanswered query takes the
// connection down only if nothing at all arrived in the meantime.
func (c *dotMuxConn) exchange(ctx context.Context, m *D.Msg, fresh bool) (*D.Msg, error) {
	defer c.release()

	frame, err := packDoTFrame(m)
	if err != nil {
		return nil, err
	}
	call, err := c.start(m, frame)
	if err != nil {
		return nil, err
	}

	timeout := reusedDotTimeout(ctx)
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	for {
		select {
		case <-call.done:
			return call.msg, call.err
		case <-ctx.Done():
			if c.abandon(call) {
				return nil, ctx.Err()
			}
		case <-timer.C:
			if fresh && timeout < dotConnExchangeTimeout && c.silentSince(call) {
				// A new connection is not suspicious yet, its first answer may
				// just be slow.
				timer.Reset(dotConnExchangeTimeout - timeout)
				timeout = dotConnExchangeTimeout
				continue
			}
			// A caller that is short on time gives up early. That says nothing
			// about the connection the others are waiting on.
			if c.expire(call, timeout >= dotReusedConnTimeout) {
				return nil, errDotMuxTimeout
			}
		}
		// The call finished just before it could be given up.
		<-call.done
		return call.msg, call.err
	}
}

// start registers a call for m and queues frame, which it takes over.
func (c *dotMuxConn) start(m *D.Msg, frame []byte) (*dotMuxCall, error) {
	call := &dotMuxCall{done: make(chan struct{}), callerID: m.Id}
	if len(m.Question) > 0 {
		call.question, call.hasQuestion = m.Question[0], true
	}

	c.mu.Lock()
	defer c.mu.Unlock()
	err := c.err
	if err == nil && len(c.pending) > math.MaxUint16 {
		err = errDotMuxExhausted
	}
	if err != nil {
		_ = pool.Put(frame)
		return nil, err
	}

	for {
		c.nextID++
		if _, taken := c.pending[c.nextID]; !taken {
			break
		}
	}
	call.id = c.nextID
	call.seen = c.answers
	binary.BigEndian.PutUint16(frame[2:], call.id)

	if len(c.pending) == 0 {
		// The connection was idle until now. While queries are outstanding,
		// only answers extend the deadline.
		c.extendReadDeadlineLocked()
	}
	c.pending[call.id] = call

	if c.draining {
		// Too late to send. The reader is about to end the connection, which
		// also ends this call.
		_ = pool.Put(frame)
		return call, nil
	}
	c.queue = append(c.queue, frame)
	if !c.flushing {
		c.flushing = true
		go c.flushFunc()
	}
	return call, nil
}

// abandon gives up on call without disturbing the others. It returns false if
// the call has already finished.
func (c *dotMuxConn) abandon(call *dotMuxCall) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.pending[call.id] != call {
		return false
	}
	c.pending[call.id] = nil
	c.abandoned++
	return true
}

// silentSince reports whether nothing was answered since call was registered.
func (c *dotMuxConn) silentSince(call *dotMuxCall) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.answers == call.seen
}

// expire gives up on call like abandon. If condemn is set and the connection
// was silent the whole time, it is considered dead and closed.
func (c *dotMuxConn) expire(call *dotMuxCall, condemn bool) bool {
	if !c.abandon(call) {
		return false
	}
	if condemn && c.silentSince(call) {
		c.shutdown(errDotMuxStale)
	}
	return true
}

// shutdown ends the connection from this side and wakes every waiting query.
func (c *dotMuxConn) shutdown(err error) {
	if c.fail(err, false) {
		go c.conn.Close() // close in a new goroutine, a TLS close may block
	}
}

// fail records why the connection ended and wakes every waiting query. It
// returns false if the connection had already ended.
func (c *dotMuxConn) fail(err error, closedByServer bool) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.err != nil {
		return false
	}
	c.err = err
	c.lostSeq = dotMuxSeq.Load()
	for _, call := range c.pending {
		if call == nil {
			continue
		}
		if closedByServer && !c.retired && call.seen < c.answers {
			// The server answered another query while this one was waiting, and
			// then hung up instead of answering it. On a retired connection that
			// is nothing new.
			c.rejected = true
		}
		call.finish(nil, err)
	}
	c.pending = nil
	c.dropQueueLocked()
	return true
}

func (c *dotMuxConn) dropQueueLocked() {
	for _, frame := range c.queue {
		_ = pool.Put(frame)
	}
	c.queue = nil
	c.spare = nil
}

func (c *dotMuxConn) extendReadDeadlineLocked() {
	if !c.draining {
		_ = c.conn.SetReadDeadline(time.Now().Add(c.idleTimeout))
	}
}

// flush writes queued frames until none are left. It runs in its own goroutine
// so that a slow write never holds up a caller whose context ends.
func (c *dotMuxConn) flush() {
	c.mu.Lock()
	defer c.mu.Unlock()
	for c.err == nil && !c.draining && len(c.queue) > 0 {
		batch := c.queue
		c.queue = c.spare[:0]
		c.spare = nil

		c.mu.Unlock()
		err := c.writeFrames(batch)
		c.mu.Lock()

		if err != nil {
			c.drainLocked()
			break
		}
		c.spare = batch[:0]
	}
	c.flushing = false
}

// writeFrames writes and releases frames. The frames after a failed one are
// released without being written.
func (c *dotMuxConn) writeFrames(frames [][]byte) error {
	err := c.conn.SetWriteDeadline(time.Now().Add(c.writeTimeout))
	for i, frame := range frames {
		if err == nil {
			_, err = c.conn.Write(frame)
		}
		frames[i] = nil
		_ = pool.Put(frame)
	}
	if err == nil {
		err = c.conn.SetWriteDeadline(time.Time{})
	}
	return err
}

// drainLocked stops writing after a failed write. The reader still gets a
// moment to deliver answers that already arrived, and to find out how the
// connection ended.
func (c *dotMuxConn) drainLocked() {
	if c.err != nil || c.draining {
		return
	}
	c.draining = true
	c.dropQueueLocked()
	_ = c.conn.SetReadDeadline(time.Now().Add(dotMuxDrainTimeout))
}

func (c *dotMuxConn) readLoop() {
	err := c.readAnswers()
	var netErr net.Error
	timedOut := errors.As(err, &netErr) && netErr.Timeout()
	c.fail(err, !timedOut && !errors.Is(err, errDotMuxBadResponse))
	_ = c.conn.Close()
}

// readAnswers dispatches answers until the connection fails or has been idle
// for too long. It always returns an error.
func (c *dotMuxConn) readAnswers() error {
	for {
		if _, err := io.ReadFull(c.conn, c.header[:]); err != nil {
			return err
		}
		size := int(binary.BigEndian.Uint16(c.header[:]))
		if size < dnsHeaderSize {
			return fmt.Errorf("%w: only %d bytes", errDotMuxBadResponse, size)
		}
		buf := pool.Get(size)
		_, err := io.ReadFull(c.conn, buf)
		if err == nil {
			c.dispatch(buf)
		}
		_ = pool.Put(buf)
		if err != nil {
			return err
		}
	}
}

// dispatch hands one answer to its query. Answers nobody asked for are dropped.
func (c *dotMuxConn) dispatch(wire []byte) {
	id := binary.BigEndian.Uint16(wire)
	c.mu.Lock()
	call, known := c.pending[id]
	c.mu.Unlock()
	if !known {
		return
	}

	var msg *D.Msg
	var err error
	matched := true
	if call != nil {
		msg = new(D.Msg)
		if err = msg.Unpack(wire); err != nil {
			msg, err = nil, fmt.Errorf("%w: %w", errDotMuxBadResponse, err)
		} else if matched = call.matches(msg); matched {
			msg.Id = call.callerID
		}
	}

	c.mu.Lock()
	defer c.mu.Unlock()
	if c.err != nil {
		return
	}
	c.answers++
	c.extendReadDeadlineLocked()
	if !matched {
		return // the query keeps waiting for the right answer
	}
	call = c.pending[id] // may have been given up in the meantime
	delete(c.pending, id)
	if call == nil {
		c.abandoned--
		return
	}
	call.finish(msg, err)
}

// packDoTFrame packs m with its length prefix into a pooled buffer.
func packDoTFrame(m *D.Msg) ([]byte, error) {
	buf := pool.Get(dotFrameBufferSize)
	packed, err := packMsg(m, buf[2:])
	if err == nil && (len(packed) < dnsHeaderSize || len(packed) > MaxMsgSize) {
		err = fmt.Errorf("invalid DNS message size: %d", len(packed))
	}
	if err != nil {
		_ = pool.Put(buf)
		return nil, err
	}
	size := 2 + len(packed)
	if size > len(buf) { // packed is a new buffer in this case
		_ = pool.Put(buf)
		buf = pool.Get(size)
	}
	if err = putLengthPrefixed(buf, packed); err != nil {
		_ = pool.Put(buf)
		return nil, err
	}
	return buf[:size], nil
}

// sameDNSName compares two fully qualified names in presentation format.
func sameDNSName(a, b string) bool {
	if equalFoldASCII(a, b) {
		return true
	}
	// The same name can be escaped in different ways, its wire format is unique.
	var wireA, wireB [255]byte
	sizeA, err := D.PackDomainName(a, wireA[:], 0, nil, false)
	if err != nil {
		return false
	}
	sizeB, err := D.PackDomainName(b, wireB[:], 0, nil, false)
	if err != nil {
		return false
	}
	return equalFoldASCII(wireA[:sizeA], wireB[:sizeB])
}

func equalFoldASCII[T string | []byte](a, b T) bool {
	if len(a) != len(b) {
		return false
	}
	for i := 0; i < len(a); i++ {
		if a[i] == b[i] {
			continue
		}
		lower := a[i] | 0x20
		if lower != b[i]|0x20 || lower < 'a' || lower > 'z' {
			return false
		}
	}
	return true
}

// dotMuxDial is a dial in progress that any number of queries wait for. conn
// or err is set before done is closed.
type dotMuxDial struct {
	done   chan struct{}
	cancel context.CancelFunc
	conn   *dotMuxConn
	err    error
}

// exchangeMux answers m over a shared connection. A query that loses its
// connection is sent once more, on a connection established after the loss.
func (t *dnsOverTLS) exchangeMux(ctx context.Context, m *D.Msg) (*D.Msg, error) {
	var newerThan uint64
	retried := false
	for {
		conn, fresh, err := t.acquireMux(ctx, newerThan)
		if err != nil {
			if errors.Is(err, errDotSerialOnly) {
				return t.exchangeExclusive(ctx, m, nil)
			}
			if errors.Is(err, errDotMuxReset) && !retried {
				retried = true
				continue
			}
			return nil, err
		}

		msg, err := conn.exchange(ctx, m, fresh)
		if err == nil {
			return msg, nil
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}

		lostSeq, lost := conn.lost()
		switch {
		case lost && !retried:
			retried = true
			newerThan = lostSeq
		case lost && t.isSerialOnly():
			// Both connections were lost because the server does not support
			// sharing them, so this query was never really tried.
			return t.exchangeExclusive(ctx, m, nil)
		case !lost && !retried && (errors.Is(err, errDotMuxTimeout) || errors.Is(err, errDotMuxBadResponse)):
			// The connection works for others. Leave it alone and ask again on
			// a separate one.
			return t.exchangeExclusive(ctx, m, nil)
		default:
			return nil, err
		}
	}
}

// acquireMux reserves a shared connection established after newerThan, dialing
// one if necessary. fresh reports whether the query waited for that dial.
func (t *dnsOverTLS) acquireMux(ctx context.Context, newerThan uint64) (conn *dotMuxConn, fresh bool, err error) {
	t.access.Lock()
	if t.closed {
		t.access.Unlock()
		return nil, false, net.ErrClosed
	}
	t.pruneMuxLocked()
	if t.serialOnlyLocked() {
		t.access.Unlock()
		return nil, false, errDotSerialOnly
	}
	if conn = t.pickMuxLocked(newerThan); conn != nil {
		t.reserveMuxLocked(ctx, conn)
		t.access.Unlock()
		return conn, false, nil
	}
	// Without a usable connection there is always room for a new one: the lost
	// connection a retry comes from no longer counts, so at most one older
	// connection is left.
	dial := t.muxDial
	if dial == nil {
		dial = t.startMuxDialLocked(ctx)
	}
	t.access.Unlock()

	select {
	case <-dial.done:
	case <-ctx.Done():
		return nil, false, ctx.Err()
	}
	if dial.err != nil {
		return nil, false, dial.err
	}

	// Use this connection even if it has ended already. Dialing again right here
	// would go on forever with a server that hangs up immediately.
	t.access.Lock()
	t.reserveMuxLocked(ctx, dial.conn)
	t.access.Unlock()
	return dial.conn, true, nil
}

// pickMuxLocked returns the least loaded connection established after newerThan.
func (t *dnsOverTLS) pickMuxLocked(newerThan uint64) (best *dotMuxConn) {
	bestLoad := 0
	for _, c := range t.muxConns {
		load, ok := c.available()
		if !ok || c.seq <= newerThan {
			continue
		}
		if best == nil || load < bestLoad {
			best, bestLoad = c, load
		}
	}
	return best
}

// reserveMuxLocked reserves conn. If it is crowded, another connection is
// dialed in the background for later queries.
func (t *dnsOverTLS) reserveMuxLocked(ctx context.Context, conn *dotMuxConn) {
	if conn.reserve() <= maxDotMuxPending || t.closed || t.muxDial != nil || t.serialOnlyLocked() {
		return
	}
	usable := 0
	for _, c := range t.muxConns {
		if _, ok := c.available(); ok {
			usable++
		}
	}
	if usable < maxDotMuxConns {
		t.startMuxDialLocked(ctx)
	}
}

// startMuxDialLocked starts the dial shared by all queries. It does not end
// with ctx, because other queries may be waiting for it too.
func (t *dnsOverTLS) startMuxDialLocked(ctx context.Context) *dotMuxDial {
	dialCtx, cancel := context.WithTimeout(contextutils.WithoutCancel(ctx), dotMuxDialTimeout)
	dial := &dotMuxDial{done: make(chan struct{}), cancel: cancel}
	t.muxDial = dial
	go t.runMuxDial(dialCtx, dial)
	return dial
}

func (t *dnsOverTLS) runMuxDial(ctx context.Context, dial *dotMuxDial) {
	defer dial.cancel()
	conn, err := t.dial(ctx)

	t.access.Lock()
	defer t.access.Unlock()
	if t.muxDial != dial { // reset or closed in the meantime
		if err == nil {
			go conn.Close() // close in a new goroutine, not blocking under the lock
		}
		return
	}
	t.muxDial = nil
	if err != nil {
		dial.err = err
	} else {
		dial.conn = newDotMuxConn(conn)
		t.muxConns = append(t.muxConns, dial.conn)
	}
	close(dial.done)
}

// pruneMuxLocked forgets ended connections, and learns from how they ended
// whether the server supports sharing.
func (t *dnsOverTLS) pruneMuxLocked() {
	kept := t.muxConns[:0]
	for _, c := range t.muxConns {
		ended, rejected := c.status()
		switch {
		case !ended:
			kept = append(kept, c)
		case rejected:
			t.muxRejects++
		default:
			t.muxRejects = 0
		}
	}
	clear(t.muxConns[len(kept):])
	t.muxConns = kept

	if t.muxRejects >= maxDotMuxRejects {
		t.muxRejects = 0
		t.serialOnlyUntil = time.Now().Add(dotSerialOnlyPeriod)
		t.stopSharingLocked()
	}
}

// stopSharingLocked gives up the shared connections that are left once the
// server is known to not support them. Queries already on one may still get
// their answer there, queries waiting for a dial get a connection of their own.
func (t *dnsOverTLS) stopSharingLocked() {
	t.endMuxDialLocked(errDotSerialOnly)
	kept := t.muxConns[:0]
	for _, c := range t.muxConns {
		if !c.retire() {
			kept = append(kept, c) // still needed by closeMuxLocked
		}
	}
	clear(t.muxConns[len(kept):])
	t.muxConns = kept
}

// endMuxDialLocked stops a dial in progress and wakes its waiters with err.
func (t *dnsOverTLS) endMuxDialLocked(err error) {
	dial := t.muxDial
	if dial == nil {
		return
	}
	t.muxDial = nil
	dial.cancel()
	dial.err = err
	close(dial.done)
}

func (t *dnsOverTLS) serialOnlyLocked() bool {
	return !t.serialOnlyUntil.IsZero() && time.Now().Before(t.serialOnlyUntil)
}

func (t *dnsOverTLS) isSerialOnly() bool {
	t.access.Lock()
	defer t.access.Unlock()
	t.pruneMuxLocked()
	return t.serialOnlyLocked()
}

// closeMuxLocked closes the shared connections, stops a dial in progress, wakes
// everyone waiting on either with err, and forgets what was learned about the
// server.
func (t *dnsOverTLS) closeMuxLocked(err error) {
	t.endMuxDialLocked(err)
	for _, c := range t.muxConns {
		c.shutdown(err)
	}
	t.muxConns = nil
	t.muxRejects = 0
	t.serialOnlyUntil = time.Time{}
}
