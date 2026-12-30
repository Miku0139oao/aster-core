package net

import (
	"context"
	"errors"
	"net"
	"reflect"
	"sync"
	"time"
)

const (
	acceptBackoffMin = 5 * time.Millisecond
	acceptBackoffMax = time.Second
)

func nextAcceptBackoff(delay time.Duration) time.Duration {
	delay *= 2
	if delay > acceptBackoffMax {
		return acceptBackoffMax
	}
	return delay
}

// AcceptWithBackoff wraps l.Accept with exponential backoff on non-terminal
// errors so a persistent failure (EMFILE/ENOBUFS, a wrapped listener that has
// permanently failed) cannot spin an accept loop at 100% CPU. It returns
// ok=false when the listener is closed or returns net.ErrClosed. The healthy
// path adds only a closure check and Accept call.
func AcceptWithBackoff(l net.Listener, isClosed func() bool) (net.Conn, bool) {
	delay := acceptBackoffMin
	for {
		if isClosed != nil && isClosed() {
			return nil, false
		}
		c, err := l.Accept()
		if err == nil {
			if isClosed != nil && isClosed() {
				_ = c.Close()
				return nil, false
			}
			return c, true
		}
		if errors.Is(err, net.ErrClosed) || (isClosed != nil && isClosed()) {
			return nil, false
		}
		time.Sleep(delay)
		delay = nextAcceptBackoff(delay)
	}
}

type handleContextListener struct {
	net.Listener
	ctx       context.Context
	cancel    context.CancelFunc
	conns     chan handledConn
	handle    func(context.Context, net.Conn) (net.Conn, error)
	panicLog  func(any)
	startOnce sync.Once
	closeOnce sync.Once
	handlers  sync.WaitGroup
	mu        sync.Mutex
	err       error
	closeErr  error
	closed    bool
	nextID    uint64
	inFlight  map[uint64]net.Conn

	clientHelloTimeout time.Duration
	clientHelloRule    ClientHelloRule
}

type handledConn struct {
	conn  net.Conn
	raw   net.Conn
	rawID uint64
}

func (l *handleContextListener) init() {
	go func() {
		delay := acceptBackoffMin
		for {
			c, err := l.Listener.Accept()
			if err != nil {
				closed := l.terminateOnAcceptError(err)
				if closed {
					break
				}
				timer := time.NewTimer(delay)
				select {
				case <-timer.C:
				case <-l.ctx.Done():
					timer.Stop()
					l.terminate()
					break
				}
				if l.ctx.Err() != nil {
					break
				}
				delay = nextAcceptBackoff(delay)
				continue
			}
			delay = acceptBackoffMin
			l.mu.Lock()
			if l.closed {
				l.mu.Unlock()
				_ = c.Close()
				continue
			}
			l.nextID++
			id := l.nextID
			l.inFlight[id] = c
			l.handlers.Add(1)
			l.mu.Unlock()
			go func(id uint64, c net.Conn) {
				var conn net.Conn
				defer l.handlers.Done()
				defer func() {
					r := recover()
					l.mu.Lock()
					delete(l.inFlight, id)
					l.mu.Unlock()
					if r != nil {
						closeHandledConns(conn, c)
						if l.panicLog != nil {
							l.panicLog(r)
						}
					}
				}()
				// Bound the wait for the ClientHello with a read deadline. The
				// context must stay without one: handlers relay to the
				// camouflage website with it for as long as the peer stays.
				hello := newClientHelloConn(c, l.clientHelloTimeout, l.clientHelloRule)
				var err error
				conn, err = l.handle(l.ctx, hello)
				if err != nil || conn == nil {
					closeHandledConns(conn, c)
					return
				}
				hello.finish()
				select {
				case l.conns <- handledConn{conn: conn, raw: c, rawID: id}:
				case <-l.ctx.Done():
					closeHandledConns(conn, c)
				}
			}(id, c)
		}
		l.handlers.Wait()
		close(l.conns)
	}()
}

// terminateOnAcceptError records a terminal accept failure and tears down the
// wrapper so Accept callers observe net.ErrClosed instead of spinning forever.
// Transient errors are recorded for diagnostics and return false so init keeps
// retrying with backoff.
func (l *handleContextListener) terminateOnAcceptError(err error) bool {
	l.mu.Lock()
	if l.closed {
		l.mu.Unlock()
		return true
	}
	if !errors.Is(err, net.ErrClosed) {
		l.err = err
		l.mu.Unlock()
		return false
	}
	l.closed = true
	l.err = errors.Join(net.ErrClosed, err)
	inFlight := make([]net.Conn, 0, len(l.inFlight))
	for _, c := range l.inFlight {
		inFlight = append(inFlight, c)
	}
	l.mu.Unlock()
	l.cancel()
	for _, c := range inFlight {
		_ = c.Close()
	}
	return true
}

func (l *handleContextListener) terminate() {
	l.mu.Lock()
	if l.closed {
		l.mu.Unlock()
		return
	}
	l.closed = true
	if l.err == nil {
		l.err = net.ErrClosed
	}
	inFlight := make([]net.Conn, 0, len(l.inFlight))
	for _, c := range l.inFlight {
		inFlight = append(inFlight, c)
	}
	l.mu.Unlock()
	l.cancel()
	for _, c := range inFlight {
		_ = c.Close()
	}
}

func (l *handleContextListener) Accept() (net.Conn, error) {
	l.startOnce.Do(l.init)
	select {
	case result, ok := <-l.conns:
		if !ok {
			return nil, l.acceptError()
		}
		l.mu.Lock()
		closed := l.closed
		delete(l.inFlight, result.rawID)
		l.mu.Unlock()
		if !closed {
			releaseConnectionTracking(result.raw)
			return result.conn, nil
		}
		closeHandledConns(result.conn, result.raw)
	case <-l.ctx.Done():
	}
	return nil, l.acceptError()
}

func (l *handleContextListener) acceptError() error {
	l.mu.Lock()
	err := l.err
	l.mu.Unlock()
	if err == nil {
		return net.ErrClosed
	}
	if errors.Is(err, net.ErrClosed) {
		return err
	}
	return errors.Join(net.ErrClosed, err)
}

func (l *handleContextListener) Close() error {
	l.closeOnce.Do(func() {
		l.mu.Lock()
		l.closed = true
		if l.err == nil {
			l.err = net.ErrClosed
		}
		inFlight := make([]net.Conn, 0, len(l.inFlight))
		for _, c := range l.inFlight {
			inFlight = append(inFlight, c)
		}
		l.mu.Unlock()

		l.cancel()
		l.startOnce.Do(l.init)
		for _, c := range inFlight {
			_ = c.Close()
		}
		l.closeErr = l.Listener.Close()
	})
	return l.closeErr
}

// HandleContextOption changes a listener created by NewHandleContextListener.
type HandleContextOption func(*handleContextListener)

// WithClientHelloRule tells the listener how its handler reads the ClientHello.
// Without it the handler is expected to follow the zero ClientHelloRule.
func WithClientHelloRule(rule ClientHelloRule) HandleContextOption {
	return func(l *handleContextListener) {
		l.clientHelloRule = rule
	}
}

// NewHandleContextListener returns a listener that runs handle on every accepted
// connection and yields the connections it returns. handle has to receive the
// ClientHello of its peer within HandshakeTimeout, otherwise its reads fail; a
// deadline set by handle itself takes precedence. WithClientHelloRule defines
// when the ClientHello is complete. No deadline of this listener is left on a
// connection that handle has returned.
func NewHandleContextListener(ctx context.Context, l net.Listener, handle func(context.Context, net.Conn) (net.Conn, error), panicLog func(any), options ...HandleContextOption) net.Listener {
	ctx, cancel := context.WithCancel(ctx)
	listener := &handleContextListener{
		Listener: l,
		ctx:      ctx,
		cancel:   cancel,
		conns:    make(chan handledConn),
		handle:   handle,
		panicLog: panicLog,
		inFlight: make(map[uint64]net.Conn),

		clientHelloTimeout: clientHelloTimeout,
	}
	for _, option := range options {
		option(listener)
	}
	return listener
}

func closeHandledConns(conn, raw net.Conn) {
	if conn != nil {
		_ = conn.Close()
	}
	if raw == nil || sameComparableConn(conn, raw) {
		return
	}
	_ = raw.Close()
}

func sameComparableConn(left, right net.Conn) bool {
	if left == nil || right == nil {
		return left == nil && right == nil
	}
	leftType := reflect.TypeOf(left)
	return leftType == reflect.TypeOf(right) && leftType.Comparable() && left == right
}

// ConnectionTrackingListener tracks accepted connections until they are closed.
type ConnectionTrackingListener struct {
	net.Listener
	mu        sync.Mutex
	conns     map[*trackedConn]struct{}
	closed    bool
	closeOnce sync.Once
	closeErr  error
}

type trackedConn struct {
	net.Conn
	listener *ConnectionTrackingListener
	once     sync.Once
	err      error
}

type connectionTrackingReleaser interface {
	releaseConnectionTracking()
}

func releaseConnectionTracking(conn net.Conn) {
	if releaser, ok := conn.(connectionTrackingReleaser); ok {
		releaser.releaseConnectionTracking()
	}
}

func NewConnectionTrackingListener(listener net.Listener) *ConnectionTrackingListener {
	return &ConnectionTrackingListener{
		Listener: listener,
		conns:    make(map[*trackedConn]struct{}),
	}
}

func (l *ConnectionTrackingListener) Accept() (net.Conn, error) {
	conn, err := l.Listener.Accept()
	if err != nil {
		return nil, err
	}
	tracked := &trackedConn{Conn: conn, listener: l}
	l.mu.Lock()
	if l.closed {
		l.mu.Unlock()
		_ = tracked.Close()
		return nil, net.ErrClosed
	}
	l.conns[tracked] = struct{}{}
	l.mu.Unlock()
	return tracked, nil
}

func (l *ConnectionTrackingListener) CloseConnections() {
	l.mu.Lock()
	conns := make([]*trackedConn, 0, len(l.conns))
	for conn := range l.conns {
		conns = append(conns, conn)
	}
	l.mu.Unlock()
	for _, conn := range conns {
		_ = conn.Close()
	}
}

func (l *ConnectionTrackingListener) Close() error {
	l.closeOnce.Do(func() {
		l.mu.Lock()
		l.closed = true
		l.mu.Unlock()
		l.CloseConnections()
		l.closeErr = l.Listener.Close()
	})
	return l.closeErr
}

func (c *trackedConn) Close() error {
	c.once.Do(func() {
		c.err = c.Conn.Close()
		c.releaseConnectionTracking()
	})
	return c.err
}

func (c *trackedConn) releaseConnectionTracking() {
	c.listener.mu.Lock()
	delete(c.listener.conns, c)
	c.listener.mu.Unlock()
}
