package mkcp

import (
	"container/list"
	"context"
	"io"
	"net"
	"net/netip"
	"slices"
	"sync"
	"time"

	"github.com/Miku0139oao/aster-core/log"
)

type Listener struct {
	pc             net.PacketConn
	cfg            Config
	reader         packetReader
	securityWriter func(ioWriter) packetWriter
	packets        chan packetPayload
	accept         chan net.Conn
	closed         chan struct{}
	once           sync.Once

	// mu guards the fields below. Terminating a Conn calls back into remove, so
	// it must never happen while mu is held.
	mu       sync.Mutex
	sessions map[sessionID]*session
	// unverified and sources hold sessions in the order they were opened. A
	// session that has become verified is only dropped from them when a limit is
	// checked.
	unverified list.List
	sources    map[netip.Addr][]*session

	maxSessions                    int
	maxUnverifiedSessionsPerSource int
	unverifiedTimeout              time.Duration
}

type session struct {
	id     sessionID
	conn   *Conn
	source netip.Addr    // zero when the limit per source does not apply
	queued *list.Element // position in Listener.unverified, nil when not in it
}

type ioWriter interface {
	Write([]byte) (int, error)
}

type sessionID struct {
	addr string
	conv uint16
}

type packetPayload struct {
	payload []byte
	addr    net.Addr
}

func Listen(ctx context.Context, pc net.PacketConn, cfg Config) (*Listener, error) {
	security, err := cfg.security()
	if err != nil {
		return nil, err
	}
	if _, ok := pc.LocalAddr().(*net.UDPAddr); ok && cfg.Seed == "" {
		log.Warnln("[mKCP] %s has no seed, so packets are not authenticated. Set the same seed on the server and its clients", pc.LocalAddr())
	}
	l := &Listener{
		pc:       pc,
		cfg:      cfg,
		reader:   packetReader{security: security, header: cfg.packetHeader()},
		packets:  make(chan packetPayload, 1024),
		accept:   make(chan net.Conn, 1024),
		closed:   make(chan struct{}),
		sessions: make(map[sessionID]*session),
		sources:  make(map[netip.Addr][]*session),

		maxSessions:                    maxSessions,
		maxUnverifiedSessionsPerSource: maxUnverifiedSessionsPerSource,
		unverifiedTimeout:              unverifiedSessionTimeout,
	}
	l.securityWriter = func(w ioWriter) packetWriter {
		return packetWriter{security: security, header: cfg.packetHeader(), writer: w}
	}
	go l.readLoop()
	go l.packetLoop()
	go func() {
		select {
		case <-ctx.Done():
			_ = l.Close()
		case <-l.closed:
		}
	}()
	return l, nil
}

func (l *Listener) readLoop() {
	buf := make([]byte, 64*1024)
	for {
		n, addr, err := l.pc.ReadFrom(buf)
		if err != nil {
			_ = l.Close()
			return
		}
		payload := append([]byte(nil), buf[:n]...)
		select {
		case l.packets <- packetPayload{payload: payload, addr: addr}:
		case <-l.closed:
			return
		default:
		}
	}
}

func (l *Listener) packetLoop() {
	for {
		select {
		case packet := <-l.packets:
			l.onReceive(packet.payload, packet.addr)
		case <-l.closed:
			return
		}
	}
}

func (l *Listener) onReceive(payload []byte, addr net.Addr) {
	segments := l.reader.read(payload)
	if len(segments) == 0 {
		return
	}
	conv := segments[0].conversation()
	id := sessionID{addr: addr.String(), conv: conv}

	l.mu.Lock()
	if l.sessions == nil {
		l.mu.Unlock()
		return
	}
	s := l.sessions[id]
	var evicted *session
	if s == nil {
		if segments[0].command() == commandTerminate {
			l.mu.Unlock()
			return
		}
		s, evicted = l.openSessionLocked(id, addr)
		if s == nil {
			l.mu.Unlock()
			return
		}
	}
	l.mu.Unlock()
	if evicted != nil {
		evicted.conn.terminate()
	}
	s.conn.Input(segments)
}

// openSessionLocked adds a session and queues its Conn for Accept. It returns
// nil when there is no room for it. The caller terminates the evicted session
// after releasing mu.
func (l *Listener) openSessionLocked(id sessionID, addr net.Addr) (opened, evicted *session) {
	source := sourceOf(addr)
	evicted = l.excessOfSourceLocked(source)
	if evicted == nil && len(l.sessions) >= l.maxSessions {
		evicted = l.oldestUnverifiedLocked()
		if evicted == nil {
			return nil, nil
		}
	}

	s := &session{id: id, source: source}
	writer := &packetConnWriter{pc: l.pc, addr: addr, remove: func() {
		l.remove(s)
	}}
	if closer, ok := addr.(io.Closer); ok {
		writer.closer = closer
	}
	s.conn = newConn(l.pc.LocalAddr(), addr, id.conv, l.securityWriter(writer), writer, l.cfg)
	s.conn.unverifiedTimeout = l.unverifiedTimeout
	select {
	case l.accept <- s.conn:
	default:
		// Nobody accepts connections fast enough. The Conn was not started yet,
		// so there is nothing to clean up.
		return nil, nil
	}

	if evicted != nil {
		l.removeLocked(evicted)
	}
	l.sessions[id] = s
	s.queued = l.unverified.PushBack(s)
	if source.IsValid() {
		l.sources[source] = append(l.sources[source], s)
	}
	go s.conn.flushLoop()
	return s, evicted
}

// sourceOf returns the IP address that the limit per source applies to. It is
// only known for UDP: other transports have session limits of their own.
func sourceOf(addr net.Addr) netip.Addr {
	udpAddr, ok := addr.(*net.UDPAddr)
	if !ok {
		return netip.Addr{}
	}
	return udpAddr.AddrPort().Addr().Unmap()
}

// excessOfSourceLocked returns the session that has to make room for another
// one from source, or nil when source is below its limit.
func (l *Listener) excessOfSourceLocked(source netip.Addr) *session {
	queue := l.sources[source]
	if len(queue) < l.maxUnverifiedSessionsPerSource {
		return nil
	}
	queue = slices.DeleteFunc(queue, func(s *session) bool {
		return s.conn.verified.Load()
	})
	l.setSourceLocked(source, queue)
	if len(queue) < l.maxUnverifiedSessionsPerSource {
		return nil
	}
	return queue[0]
}

func (l *Listener) setSourceLocked(source netip.Addr, queue []*session) {
	if len(queue) == 0 {
		delete(l.sources, source)
		return
	}
	l.sources[source] = queue
}

func (l *Listener) oldestUnverifiedLocked() *session {
	for {
		oldest := l.unverified.Front()
		if oldest == nil {
			return nil
		}
		s := oldest.Value.(*session)
		if !s.conn.verified.Load() {
			return s
		}
		l.unverified.Remove(oldest)
		s.queued = nil
	}
}

func (l *Listener) remove(s *session) {
	l.mu.Lock()
	l.removeLocked(s)
	l.mu.Unlock()
}

// removeLocked forgets s. It does nothing when s was removed before, even if
// another session with the same ID has been opened since.
func (l *Listener) removeLocked(s *session) {
	if l.sessions[s.id] != s {
		return
	}
	delete(l.sessions, s.id)
	if s.queued != nil {
		l.unverified.Remove(s.queued)
		s.queued = nil
	}
	queue := l.sources[s.source]
	if i := slices.Index(queue, s); i >= 0 {
		l.setSourceLocked(s.source, slices.Delete(queue, i, i+1))
	}
}

func (l *Listener) Accept() (net.Conn, error) {
	select {
	case conn := <-l.accept:
		return conn, nil
	case <-l.closed:
		return nil, net.ErrClosed
	}
}

func (l *Listener) Close() error {
	l.once.Do(func() {
		close(l.closed)
		_ = l.pc.Close()
		l.mu.Lock()
		sessions := l.sessions
		l.sessions = nil
		l.sources = nil
		l.unverified.Init()
		l.mu.Unlock()
		for _, s := range sessions {
			s.conn.terminate()
		}
	})
	return nil
}

func (l *Listener) Addr() net.Addr {
	return l.pc.LocalAddr()
}

type packetConnWriter struct {
	pc     net.PacketConn
	addr   net.Addr
	remove func()
	closer io.Closer
}

func (w *packetConnWriter) Write(b []byte) (int, error) {
	return w.pc.WriteTo(b, w.addr)
}

func (w *packetConnWriter) Close() error {
	if w.remove != nil {
		w.remove()
	}
	if w.closer != nil {
		return w.closer.Close()
	}
	return nil
}

var (
	_ net.Listener = (*Listener)(nil)
	_ net.Conn     = (*Conn)(nil)
)
