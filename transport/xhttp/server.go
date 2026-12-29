package xhttp

import (
	"bytes"
	"cmp"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Miku0139oao/aster-core/common/httputils"
	N "github.com/Miku0139oao/aster-core/common/net"

	"github.com/metacubex/http"
)

type ServerOption struct {
	Config
	ConnHandler func(net.Conn)
	HttpHandler http.Handler
}

type httpServerConn struct {
	mu       sync.Mutex
	w        http.ResponseWriter
	flusher  http.Flusher
	reader   io.ReadCloser
	closed   atomic.Bool
	done     chan struct{}
	once     sync.Once
	closeErr error
}

func newHTTPServerConn(w http.ResponseWriter, r io.ReadCloser) *httpServerConn {
	flusher, _ := w.(http.Flusher)
	return &httpServerConn{
		w:       w,
		flusher: flusher,
		reader:  r,
		done:    make(chan struct{}),
	}
}

func (c *httpServerConn) Read(b []byte) (int, error) {
	return c.reader.Read(b)
}

func (c *httpServerConn) Write(b []byte) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()

	if c.closed.Load() {
		return 0, io.ErrClosedPipe
	}

	n, err := c.w.Write(b)
	if err == nil && c.flusher != nil {
		c.flusher.Flush()
	}
	return n, err
}

func (c *httpServerConn) Close() error {
	c.once.Do(func() {
		c.closed.Store(true)
		close(c.done)

		now := time.Now()
		control := http.NewResponseController(c.w)

		// Closing an HTTP/1 request body waits for a Read in progress and then
		// discards what the client still has to send. Expire the read deadline
		// first, so that neither of them waits for the client. An empty body
		// gets no deadline: the server is already watching the connection for a
		// disconnect by then, and that read must not time out.
		if c.reader != http.NoBody {
			_ = control.SetReadDeadline(now)
		}

		// Write holds mu while using the ResponseWriter. Expire its write
		// deadline before waiting for mu so a blocked HTTP/1 or HTTP/2 write
		// is interrupted, then drain the writer before ServeHTTP can return.
		_ = control.SetWriteDeadline(now)
		c.mu.Lock()
		//nolint:staticcheck // The empty critical section waits for an in-flight writer to release mu.
		c.mu.Unlock()

		if c.reader != nil {
			c.closeErr = c.reader.Close()
		}
	})
	return c.closeErr
}

func (c *httpServerConn) Wait() <-chan struct{} {
	return c.done
}

// uploadBody bounds how long a client may take to send a request body. Every read
// that makes progress moves the read deadline forward, up to a fixed end.
type uploadBody struct {
	io.Reader
	control *http.ResponseController // nil when the body is empty
	idle    time.Duration
	total   time.Duration
	end     time.Time
}

// setDeadline does nothing for an empty body: an HTTP/1 server is already
// watching the connection for a disconnect by then, and that read must keep its
// own deadline. The error is ignored because not every ResponseWriter supports
// read deadlines. The upload still works without one.
func (b *uploadBody) setDeadline(deadline time.Time) {
	if b.control != nil {
		_ = b.control.SetReadDeadline(deadline)
	}
}

// start gives the client the full time to send the body, counted from now.
func (b *uploadBody) start() {
	b.end = time.Now().Add(b.total)
	b.extend()
}

func (b *uploadBody) extend() {
	deadline := time.Now().Add(b.idle)
	if deadline.After(b.end) {
		deadline = b.end
	}
	b.setDeadline(deadline)
}

// release lifts the limit from a body that is accepted as a stream. Call it
// before anything else can read or close the stream: closing one expires the
// read deadline, and lifting the limit after that would undo it.
func (b *uploadBody) release() {
	b.setDeadline(time.Time{})
}

// expire gives up on the rest of the body, so that the server does not wait for
// it before it finishes the request.
func (b *uploadBody) expire() {
	b.setDeadline(time.Now())
}

// Read clears the deadline only at the end of the body. After a failed or
// oversized upload the deadline has to stay, because an HTTP/1 server discards
// the rest of the body before it finishes the request.
func (b *uploadBody) Read(p []byte) (int, error) {
	n, err := b.Reader.Read(p)
	if err == io.EOF {
		b.setDeadline(time.Time{})
	} else if err == nil && n > 0 {
		b.extend()
	}
	return n, err
}

// firstWriteNotifier calls notify once, before the first write.
type firstWriteNotifier struct {
	io.WriteCloser
	once   sync.Once
	notify func()
}

func (w *firstWriteNotifier) Write(b []byte) (int, error) {
	w.once.Do(w.notify)
	return w.WriteCloser.Write(b)
}

type httpSession struct {
	uploadQueue  *UploadQueue
	lastActivity atomic.Int64
	connected    atomic.Bool

	// source is the address this session is counted against. It is the zero Addr
	// when the session is not counted. Guarded by requestHandler.mu.
	source netip.Addr
}

func newHTTPSession(maxPackets, maxBytes int) *httpSession {
	session := &httpSession{
		uploadQueue: NewUploadQueue(maxPackets, maxBytes),
	}
	session.touch()
	return session
}

func (s *httpSession) touch() {
	s.lastActivity.Store(time.Now().UnixNano())
}

func (s *httpSession) markConnected() {
	s.connected.Store(true)
}

// sourceUsage is what one client address currently occupies.
type sourceUsage struct {
	uploads  int // upload slots in use
	sessions int // sessions the upper layer has not answered yet
}

type requestHandler struct {
	config      Config
	connHandler func(net.Conn)
	httpHandler http.Handler

	xPaddingBytes        Range
	scMaxEachPostBytes   Range
	scStreamUpServerSecs Range
	scMaxBufferedPosts   Range

	uploadIdleTimeout    time.Duration
	uploadTotalTimeout   time.Duration
	sessionIdleTimeout   time.Duration // zero means xhttpOrphanIdle
	reapInterval         time.Duration // zero means xhttpReapInterval
	maxUploadsPerSource  int
	maxSessionsPerSource int

	// uploadQueueWaitTimeout bounds the wait for an upload slot and the wait for
	// queue space. Zero means xhttpUploadQueueWaitTimeout.
	uploadQueueWaitTimeout time.Duration

	mu                sync.Mutex
	sessions          map[string]*httpSession
	sources           map[netip.Addr]sourceUsage // created on first use, idle entries are removed
	lastReap          time.Time
	uploadSlots       chan struct{}
	globalQueuedBytes atomic.Int64
	budgetGeneration  atomic.Uint64
	budgetWaitMu      sync.Mutex
	budgetWait        chan struct{}
}

const (
	maxXHTTPSessions          = 4096
	maxXHTTPSessionIDBytes    = 256
	maxXHTTPPostBytes         = 8 << 20
	maxXHTTPBufferedPosts     = 256
	maxXHTTPConcurrentUploads = 256

	// The HTTP library parses at most this many cookies per request.
	maxXHTTPCookies = 3000

	// One address may use at most half of the shared limits, so it cannot lock
	// out everyone else.
	maxXHTTPUploadsPerSource  = maxXHTTPConcurrentUploads / 2
	maxXHTTPSessionsPerSource = maxXHTTPSessions / 2

	xhttpUploadIdle   = 15 * time.Second // without receiving any body data
	xhttpUploadTotal  = time.Minute      // for the whole body
	xhttpOrphanIdle   = 30 * time.Second // for a session without a download
	xhttpReapInterval = 5 * time.Second

	// xhttpUploadQueueWaitTimeout bounds how long a packet-up upload handler
	// waits for a slot, and then for queue or byte-budget space, before it asks
	// the client to retry the same sequence number. Without it, an upload slot
	// could be pinned indefinitely by an unconnected session whose queue never
	// drains.
	xhttpUploadQueueWaitTimeout = 30 * time.Second
)

var (
	errXHTTPSessionLimit       = fmt.Errorf("xhttp: active session limit reached")
	errXHTTPSourceSessionLimit = errors.New("xhttp: too many pending sessions from this address")
)

func NewServerHandler(opt ServerOption) (http.Handler, error) {
	xPaddingBytes, err := opt.Config.GetNormalizedXPaddingBytes()
	if err != nil {
		return nil, err
	}
	scMaxEachPostBytes, err := opt.Config.GetNormalizedScMaxEachPostBytes()
	if err != nil {
		return nil, err
	}
	scStreamUpServerSecs, err := opt.Config.GetNormalizedScStreamUpServerSecs()
	if err != nil {
		return nil, err
	}
	scMaxBufferedPosts, err := opt.Config.GetNormalizedScMaxBufferedPosts()
	if err != nil {
		return nil, err
	}
	if scMaxEachPostBytes.Max > maxXHTTPPostBytes {
		return nil, fmt.Errorf("sc-max-each-post-bytes exceeds %d", maxXHTTPPostBytes)
	}
	if scMaxBufferedPosts.Max > maxXHTTPBufferedPosts {
		return nil, fmt.Errorf("sc-max-buffered-posts exceeds %d", maxXHTTPBufferedPosts)
	}
	return &requestHandler{
		config:               opt.Config,
		connHandler:          opt.ConnHandler,
		httpHandler:          opt.HttpHandler,
		xPaddingBytes:        xPaddingBytes,
		scMaxEachPostBytes:   scMaxEachPostBytes,
		scStreamUpServerSecs: scStreamUpServerSecs,
		scMaxBufferedPosts:   scMaxBufferedPosts,
		uploadIdleTimeout:    xhttpUploadIdle,
		uploadTotalTimeout:   xhttpUploadTotal,
		sessionIdleTimeout:   xhttpOrphanIdle,
		reapInterval:         xhttpReapInterval,
		maxUploadsPerSource:  maxXHTTPUploadsPerSource,
		maxSessionsPerSource: maxXHTTPSessionsPerSource,
		sessions:             map[string]*httpSession{},
		lastReap:             time.Now(),
		uploadSlots:          make(chan struct{}, maxXHTTPConcurrentUploads),
	}, nil
}

// limitedSource returns the client address that the per-source limits apply to.
// It returns the zero Addr, meaning unlimited, when the address does not parse
// or usually belongs to a reverse proxy that carries many clients.
func limitedSource(remoteAddr string) netip.Addr {
	addrPort, err := netip.ParseAddrPort(remoteAddr)
	if err != nil {
		return netip.Addr{}
	}
	addr := addrPort.Addr().Unmap()
	if addr.IsLoopback() || addr.IsPrivate() || addr.IsLinkLocalUnicast() {
		return netip.Addr{}
	}
	return addr
}

func (h *requestHandler) setSourceLocked(source netip.Addr, usage sourceUsage) {
	if usage == (sourceUsage{}) {
		delete(h.sources, source)
		return
	}
	if h.sources == nil {
		h.sources = make(map[netip.Addr]sourceUsage)
	}
	h.sources[source] = usage
}

// acquireUpload takes an upload slot and waits for one while all of them are in
// use. An address that has reached its own limit does not wait. Every successful
// call needs a matching releaseUpload.
func (h *requestHandler) acquireUpload(ctx context.Context, source netip.Addr, body *uploadBody) bool {
	if !h.acquireSourceUpload(source) {
		return false
	}
	select {
	case h.uploadSlots <- struct{}{}:
		return true
	default:
	}

	// Nobody reads the body during the wait, so that time must not count against
	// the client. An expired HTTP/2 body could not be read any more.
	body.release()
	defer body.start()
	timer := time.NewTimer(h.pushWaitTimeout())
	defer timer.Stop()
	select {
	case h.uploadSlots <- struct{}{}:
		return true
	case <-ctx.Done():
	case <-timer.C:
	}
	h.releaseSourceUpload(source)
	return false
}

func (h *requestHandler) releaseUpload(source netip.Addr) {
	<-h.uploadSlots
	h.releaseSourceUpload(source)
}

func (h *requestHandler) acquireSourceUpload(source netip.Addr) bool {
	if !source.IsValid() {
		return true
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	usage := h.sources[source]
	if usage.uploads >= h.maxUploadsPerSource {
		return false
	}
	usage.uploads++
	h.setSourceLocked(source, usage)
	return true
}

func (h *requestHandler) releaseSourceUpload(source netip.Addr) {
	if !source.IsValid() {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	usage := h.sources[source]
	usage.uploads--
	h.setSourceLocked(source, usage)
}

// limitUploadBody puts a deadline on receiving body, unless body is empty.
func (h *requestHandler) limitUploadBody(w http.ResponseWriter, body io.Reader) *uploadBody {
	limited := &uploadBody{
		Reader: body,
		idle:   h.uploadIdleTimeout,
		total:  h.uploadTotalTimeout,
	}
	if body != nil && body != http.NoBody {
		limited.control = http.NewResponseController(w)
	}
	limited.start()
	return limited
}

func validXHTTPSessionID(sessionID string) bool {
	if len(sessionID) == 0 || len(sessionID) > maxXHTTPSessionIDBytes {
		return false
	}
	for i := range sessionID {
		if sessionID[i] < 0x20 || sessionID[i] >= 0x7f {
			return false
		}
	}
	return true
}

// tooManyCookies reports whether a request has more cookies than the HTTP library
// parses. The library then returns none of them and no error, so a session, a
// sequence number or data sent in cookies looks as if it was never sent. It has
// to count like the library: a line holds one cookie more than it has separators.
func tooManyCookies(header http.Header) bool {
	count := 0
	for _, line := range header["Cookie"] {
		count += strings.Count(line, ";") + 1
	}
	return count > maxXHTTPCookies
}

// reapOrphansLocked removes the sessions that have been idle without a download
// and returns them. The caller has to close their upload queues after it has
// released mu.
func (h *requestHandler) reapOrphansLocked(now time.Time) []*httpSession {
	if now.Sub(h.lastReap) < cmp.Or(h.reapInterval, xhttpReapInterval) {
		return nil
	}
	h.lastReap = now
	cutoff := now.Add(-cmp.Or(h.sessionIdleTimeout, xhttpOrphanIdle)).UnixNano()
	var orphans []*httpSession
	for id, session := range h.sessions {
		if session.connected.Load() || session.lastActivity.Load() >= cutoff {
			continue
		}
		h.removeSessionLocked(id, session)
		orphans = append(orphans, session)
	}
	return orphans
}

func closeHTTPSessions(sessions []*httpSession) {
	for _, session := range sessions {
		_ = session.uploadQueue.Close()
	}
}

// reapOrphans detaches idle orphan sessions and closes their queues after
// releasing h.mu. It runs independently of upload slot acquisition so sessions
// held by blocked upload handlers can still be reaped.
func (h *requestHandler) reapOrphans() {
	h.mu.Lock()
	expired := h.reapOrphansLocked(time.Now())
	h.mu.Unlock()
	closeHTTPSessions(expired)
}

func (h *requestHandler) pushWaitTimeout() time.Duration {
	if h.uploadQueueWaitTimeout > 0 {
		return h.uploadQueueWaitTimeout
	}
	return xhttpUploadQueueWaitTimeout
}

// oldestUnconnectedLocked returns the least recently active unconnected
// session. When requireQueuedBytes is set only sessions holding queued upload
// bytes are considered.
func (h *requestHandler) oldestUnconnectedLocked(requireQueuedBytes bool, exclude *httpSession) (string, *httpSession) {
	var victimID string
	var victim *httpSession
	var victimActivity int64
	for id, session := range h.sessions {
		if session == exclude || session.connected.Load() {
			continue
		}
		if requireQueuedBytes && session.uploadQueue.QueuedBytes() == 0 {
			continue
		}
		activity := session.lastActivity.Load()
		if victim == nil || activity < victimActivity {
			victimID, victim, victimActivity = id, session, activity
		}
	}
	return victimID, victim
}

// removeSessionLocked only takes session out of the handler. Its upload queue
// may be reading from a client, and closing that stream must not hold up every
// other request, so the caller closes the queue after it has released mu.
func (h *requestHandler) removeSessionLocked(sessionID string, session *httpSession) {
	delete(h.sessions, sessionID)
	h.releaseSourceSessionLocked(session)
}

// releaseSourceSessionLocked stops counting session against its source. Calling
// it again does nothing.
func (h *requestHandler) releaseSourceSessionLocked(session *httpSession) {
	source := session.source
	if !source.IsValid() {
		return
	}
	session.source = netip.Addr{}
	usage := h.sources[source]
	usage.sessions--
	h.setSourceLocked(source, usage)
}

// markAuthenticated is called when the upper layer first answers on session. The
// XHTTP layer cannot see the result of the inner authentication, and the upper
// layer sends nothing before it has accepted the client.
func (h *requestHandler) markAuthenticated(session *httpSession) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.releaseSourceSessionLocked(session)
}

func (h *requestHandler) reserveQueueBytes(size int) bool {
	for {
		current := h.globalQueuedBytes.Load()
		if int64(size) > maxXHTTPGlobalQueuedBytes-current {
			return false
		}
		if h.globalQueuedBytes.CompareAndSwap(current, current+int64(size)) {
			return true
		}
	}
}

func (h *requestHandler) releaseQueueBytes(size int) {
	if size > 0 {
		h.globalQueuedBytes.Add(-int64(size))
		h.notifyQueueBudget()
	}
}

func (h *requestHandler) notifyQueueBudget() {
	h.budgetWaitMu.Lock()
	h.budgetGeneration.Add(1)
	if h.budgetWait != nil {
		close(h.budgetWait)
		h.budgetWait = nil
	}
	h.budgetWaitMu.Unlock()
}

// waitQueueBudget waits until queued bytes are released after generation gen
// or ctx ends. If a release already happened since gen was observed it returns
// immediately without waiting.
func (h *requestHandler) waitQueueBudget(ctx context.Context, gen uint64) error {
	h.budgetWaitMu.Lock()
	if h.budgetGeneration.Load() != gen {
		h.budgetWaitMu.Unlock()
		return nil
	}
	wait := h.budgetWait
	if wait == nil {
		wait = make(chan struct{})
		h.budgetWait = wait
	}
	h.budgetWaitMu.Unlock()

	select {
	case <-wait:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// evictUnconnectedSessionWithQueuedBytes removes the oldest unconnected
// session holding queued bytes and closes its queue, reclaiming global budget
// memory that cannot be drained until a download request arrives.
func (h *requestHandler) evictUnconnectedSessionWithQueuedBytes(exclude *httpSession) bool {
	h.mu.Lock()
	victimID, victim := h.oldestUnconnectedLocked(true, exclude)
	if victim != nil {
		h.removeSessionLocked(victimID, victim)
	}
	h.mu.Unlock()
	if victim == nil {
		return false
	}
	_ = victim.uploadQueue.Close()
	return true
}

// pushPacket enqueues p with backpressure. When the process-wide queue budget
// is exhausted it reclaims idle unconnected sessions first and otherwise waits
// for active readers to drain instead of failing the session.
func (h *requestHandler) pushPacket(ctx context.Context, session *httpSession, p Packet) error {
	for {
		gen := h.budgetGeneration.Load()
		err := session.uploadQueue.PushWithContext(ctx, p)
		if !errors.Is(err, errQueueBudget) {
			return err
		}
		if h.evictUnconnectedSessionWithQueuedBytes(session) {
			continue
		}
		if err := h.waitQueueBudget(ctx, gen); err != nil {
			return err
		}
	}
}

func (h *requestHandler) upsertSession(sessionID string) (*httpSession, error) {
	return h.upsertSessionFrom(sessionID, netip.Addr{})
}

// upsertSessionFrom returns the session with sessionID. A new session counts
// against source until the upper layer answers on it, unless source is the zero
// Addr.
func (h *requestHandler) upsertSessionFrom(sessionID string, source netip.Addr) (*httpSession, error) {
	h.mu.Lock()
	removed := h.reapOrphansLocked(time.Now())
	session, evicted, err := h.upsertSessionLocked(sessionID, source)
	h.mu.Unlock()

	if evicted != nil {
		removed = append(removed, evicted)
	}
	closeHTTPSessions(removed)
	return session, err
}

// upsertSessionLocked also returns the session that was removed to make room, if
// any. The caller has to close its upload queue after it has released mu.
func (h *requestHandler) upsertSessionLocked(sessionID string, source netip.Addr) (session, evicted *httpSession, err error) {
	if session, ok := h.sessions[sessionID]; ok {
		session.touch()
		return session, nil, nil
	}
	if source.IsValid() && h.sources[source].sessions >= h.maxSessionsPerSource {
		return nil, nil, errXHTTPSourceSessionLimit
	}
	if len(h.sessions) >= maxXHTTPSessions {
		// Evict the oldest unconnected session instead of failing all new
		// clients when unauthenticated session state fills the table.
		evictedID, oldest := h.oldestUnconnectedLocked(false, nil)
		if oldest == nil {
			return nil, nil, errXHTTPSessionLimit
		}
		h.removeSessionLocked(evictedID, oldest)
		evicted = oldest
	}
	session = newHTTPSession(h.scMaxBufferedPosts.Max, maxXHTTPSessionQueuedBytes)
	session.uploadQueue.SetByteBudget(h.reserveQueueBytes, h.releaseQueueBytes)
	if source.IsValid() {
		session.source = source
		usage := h.sources[source]
		usage.sessions++
		h.setSourceLocked(source, usage)
	}
	h.sessions[sessionID] = session
	return session, evicted, nil
}

func sessionErrorStatus(err error) int {
	if errors.Is(err, errXHTTPSourceSessionLimit) {
		return http.StatusTooManyRequests
	}
	return http.StatusServiceUnavailable
}

func (h *requestHandler) deleteSession(sessionID string, expected *httpSession) {
	h.mu.Lock()
	session, ok := h.sessions[sessionID]
	ok = ok && session == expected
	if ok {
		h.removeSessionLocked(sessionID, session)
	}
	h.mu.Unlock()

	if ok {
		_ = session.uploadQueue.Close()
	}
}

func (h *requestHandler) getSession(sessionID string) *httpSession {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.sessions[sessionID]
}

func (h *requestHandler) normalizedMode() string {
	if h.config.Mode == "" {
		return "auto"
	}
	return h.config.Mode
}

func (h *requestHandler) allowStreamOne() bool {
	switch h.normalizedMode() {
	case "auto", "stream-one", "stream-up":
		return true
	default:
		return false
	}
}

func (h *requestHandler) allowSessionDownload() bool {
	switch h.normalizedMode() {
	case "auto", "stream-up", "packet-up":
		return true
	default:
		return false
	}
}

func (h *requestHandler) allowStreamUpUpload() bool {
	switch h.normalizedMode() {
	case "auto", "stream-up":
		return true
	default:
		return false
	}
}

func (h *requestHandler) allowPacketUpUpload() bool {
	switch h.normalizedMode() {
	case "auto", "packet-up":
		return true
	default:
		return false
	}
}

func (h *requestHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	path := h.config.NormalizedPath()
	if h.httpHandler != nil && !strings.HasPrefix(r.URL.Path, path) {
		h.httpHandler.ServeHTTP(w, r)
		return
	}

	// Most answers below leave the body unread, and an HTTP/1 server reads the
	// rest of it before it sends them. Limit the body before any check, so that a
	// rejected request cannot keep the server waiting for its client. A stream has
	// no limit once it is accepted.
	body := h.limitUploadBody(w, r.Body)

	if h.config.Host != "" && !equalHost(r.Host, h.config.Host) {
		http.NotFound(w, r)
		return
	}

	if !strings.HasPrefix(r.URL.Path, path) {
		http.NotFound(w, r)
		return
	}

	h.config.WriteResponseHeader(w, r.Method, r.Header)
	length := h.xPaddingBytes.Rand()
	config := XPaddingConfig{Length: length}

	if h.config.XPaddingObfsMode {
		config.Placement = XPaddingPlacement{
			Placement: h.config.XPaddingPlacement,
			Key:       h.config.XPaddingKey,
			Header:    h.config.XPaddingHeader,
		}
		config.Method = PaddingMethod(h.config.XPaddingMethod)
	} else {
		config.Placement = XPaddingPlacement{
			Placement: PlacementHeader,
			Header:    "X-Padding",
		}
	}

	h.config.ApplyXPaddingToResponse(w, config)

	if r.Method == "OPTIONS" {
		w.WriteHeader(http.StatusOK)
		return
	}

	// Check this before anything reads a cookie.
	if tooManyCookies(r.Header) {
		http.Error(w, "too many cookies", http.StatusRequestHeaderFieldsTooLarge)
		return
	}

	paddingValue, _ := h.config.ExtractXPaddingFromRequest(r, h.config.XPaddingObfsMode)
	if !h.config.IsPaddingValid(paddingValue, h.xPaddingBytes.Min, h.xPaddingBytes.Max, PaddingMethod(h.config.XPaddingMethod)) {
		http.Error(w, "invalid xpadding", http.StatusBadRequest)
		return
	}
	obfsPaddingAccepted := h.config.XPaddingObfsMode && paddingValue != ""
	sessionId, seqStr := h.config.ExtractMetaFromRequest(r, path)

	if sessionId != "" && !validXHTTPSessionID(sessionId) {
		http.Error(w, "invalid xhttp session", http.StatusBadRequest)
		return
	}

	// stream-up upload: POST /path/{session}
	if r.Method != http.MethodGet && sessionId != "" && seqStr == "" && h.allowStreamUpUpload() {
		currentSession, err := h.upsertSessionFrom(sessionId, limitedSource(r.RemoteAddr))
		if err != nil {
			http.Error(w, err.Error(), sessionErrorStatus(err))
			return
		}
		body.release()
		httpSC := newHTTPServerConn(w, r.Body)
		err = currentSession.uploadQueue.Push(Packet{
			Reader: httpSC,
		})
		if err != nil {
			body.extend() // rejected after all
			http.Error(w, err.Error(), http.StatusConflict)
			return
		}

		// magic header instructs nginx + apache to not buffer response body
		w.Header().Set("X-Accel-Buffering", "no")
		// A web-compliant header telling all middleboxes to disable caching.
		// Should be able to prevent overloading the cache, or stop CDNs from
		// teeing the response stream into their cache, causing slowdowns.
		w.Header().Set("Cache-Control", "no-store")
		if !h.config.NoSSEHeader {
			// magic header to make the HTTP middle box consider this as SSE to disable buffer
			w.Header().Set("Content-Type", "text/event-stream")
		}
		w.WriteHeader(http.StatusOK)

		rc := http.NewResponseController(w)
		_ = rc.EnableFullDuplex() // http1 need to enable full duplex manually
		_ = rc.Flush()            // force flush the response header

		hasLegacyRefererCompatMarker := r.Header.Get("Referer") != ""
		if (hasLegacyRefererCompatMarker || obfsPaddingAccepted) && h.scStreamUpServerSecs.Max > 0 {
			go func() {
				for {
					_, err := httpSC.Write(bytes.Repeat([]byte{'X'}, int(h.xPaddingBytes.Rand())))
					if err != nil {
						break
					}
					time.Sleep(time.Duration(h.scStreamUpServerSecs.Rand()) * time.Second)
				}
			}()
		}

		select {
		case <-r.Context().Done():
		case <-httpSC.Wait():
		}

		_ = httpSC.Close()
		return
	}

	// packet-up upload: POST /path/{session}/{seq}
	if r.Method != http.MethodGet && sessionId != "" && seqStr != "" && h.allowPacketUpUpload() {
		seq, err := strconv.ParseUint(seqStr, 10, 64)
		if err != nil {
			http.Error(w, "invalid xhttp seq", http.StatusBadRequest)
			return
		}
		// Reap idle orphan sessions even while every upload slot is held, so a
		// blocked upload handler's session is still closed and its slot freed.
		h.reapOrphans()
		source := limitedSource(r.RemoteAddr)
		if !h.acquireUpload(r.Context(), source, body) {
			if r.Context().Err() != nil {
				return
			}
			http.Error(w, "too many concurrent uploads", http.StatusTooManyRequests)
			return
		}
		defer h.releaseUpload(source)
		currentSession, err := h.upsertSessionFrom(sessionId, source)
		if err != nil {
			http.Error(w, err.Error(), sessionErrorStatus(err))
			return
		}
		scMaxEachPostBytes := h.scMaxEachPostBytes.Max
		dataPlacement := h.config.GetNormalizedUplinkDataPlacement()
		uplinkDataKey := h.config.UplinkDataKey
		var headerPayload []byte
		if dataPlacement == PlacementAuto || dataPlacement == PlacementHeader {
			var headerPayloadChunks []string
			for i := 0; true; i++ {
				chunk := r.Header.Get(fmt.Sprintf("%s-%d", uplinkDataKey, i))
				if chunk == "" {
					break
				}
				headerPayloadChunks = append(headerPayloadChunks, chunk)
			}
			headerPayloadEncoded := strings.Join(headerPayloadChunks, "")
			headerPayload, err = base64.RawURLEncoding.DecodeString(headerPayloadEncoded)
			if err != nil {
				http.Error(w, "invalid base64 in header's payload", http.StatusBadRequest)
				return
			}
		}

		var cookiePayload []byte
		if dataPlacement == PlacementAuto || dataPlacement == PlacementCookie {
			var cookiePayloadChunks []string
			for i := 0; true; i++ {
				cookieName := fmt.Sprintf("%s_%d", uplinkDataKey, i)
				if c, _ := r.Cookie(cookieName); c != nil {
					cookiePayloadChunks = append(cookiePayloadChunks, c.Value)
				} else {
					break
				}
			}
			cookiePayloadEncoded := strings.Join(cookiePayloadChunks, "")
			cookiePayload, err = base64.RawURLEncoding.DecodeString(cookiePayloadEncoded)
			if err != nil {
				http.Error(w, "invalid base64 in cookies' payload", http.StatusBadRequest)
				return
			}
		}

		var bodyPayload []byte
		if dataPlacement == PlacementAuto || dataPlacement == PlacementBody {
			if r.ContentLength > int64(scMaxEachPostBytes) {
				body.expire()
				http.Error(w, "body too large", http.StatusRequestEntityTooLarge)
				return
			}
			bodyPayload, err = io.ReadAll(io.LimitReader(body, int64(scMaxEachPostBytes)+1))
			if err != nil {
				body.expire()
				http.Error(w, "failed to read body", http.StatusBadRequest)
				return
			}
			if len(bodyPayload) > scMaxEachPostBytes {
				body.expire()
				http.Error(w, "body too large", http.StatusRequestEntityTooLarge)
				return
			}
		}

		var payload []byte
		switch dataPlacement {
		case PlacementHeader:
			payload = headerPayload
		case PlacementCookie:
			payload = cookiePayload
		case PlacementBody:
			payload = bodyPayload
		case PlacementAuto:
			payload = headerPayload
			payload = append(payload, cookiePayload...)
			payload = append(payload, bodyPayload...)
		}

		if len(payload) > h.scMaxEachPostBytes.Max {
			http.Error(w, "body too large", http.StatusRequestEntityTooLarge)
			return
		}

		pushCtx, cancelPush := context.WithTimeout(r.Context(), h.pushWaitTimeout())
		err = h.pushPacket(pushCtx, currentSession, Packet{
			Seq:     seq,
			Payload: payload,
		})
		cancelPush()
		if err != nil {
			if errors.Is(err, context.Canceled) {
				return
			}
			if errors.Is(err, context.DeadlineExceeded) {
				if r.Context().Err() != nil {
					return
				}
				// The queue stayed full too long; ask the client to retry the
				// same sequence number instead of failing the tunnel.
				http.Error(w, "upload queue busy", http.StatusServiceUnavailable)
				return
			}
			status := http.StatusConflict
			if errors.Is(err, ErrQueueTooLarge) {
				status = http.StatusRequestEntityTooLarge
			}
			http.Error(w, err.Error(), status)
			return
		}

		if len(payload) == 0 {
			// Methods without a body are usually cached by default.
			w.Header().Set("Cache-Control", "no-store")
		}
		w.WriteHeader(http.StatusOK)
		return
	}

	// stream-up/packet-up download: GET /path/{session}
	if r.Method == http.MethodGet && sessionId != "" && seqStr == "" && h.allowSessionDownload() {
		currentSession, err := h.upsertSessionFrom(sessionId, limitedSource(r.RemoteAddr))
		if err != nil {
			http.Error(w, err.Error(), sessionErrorStatus(err))
			return
		}
		currentSession.markConnected()
		body.release()

		// magic header instructs nginx + apache to not buffer response body
		w.Header().Set("X-Accel-Buffering", "no")
		// A web-compliant header telling all middleboxes to disable caching.
		// Should be able to prevent overloading the cache, or stop CDNs from
		// teeing the response stream into their cache, causing slowdowns.
		w.Header().Set("Cache-Control", "no-store")
		if !h.config.NoSSEHeader {
			// magic header to make the HTTP middle box consider this as SSE to disable buffer
			w.Header().Set("Content-Type", "text/event-stream")
		}
		w.WriteHeader(http.StatusOK)

		rc := http.NewResponseController(w)
		_ = rc.EnableFullDuplex() // http1 need to enable full duplex manually
		_ = rc.Flush()            // force flush the response header

		httpSC := newHTTPServerConn(w, r.Body)
		conn := &Conn{
			writer: &firstWriteNotifier{
				WriteCloser: httpSC,
				notify:      func() { h.markAuthenticated(currentSession) },
			},
			reader: currentSession.uploadQueue,
			onClose: func() {
				h.deleteSession(sessionId, currentSession)
			},
		}
		httputils.SetAddrFromRequest(&conn.NetAddr, r)

		go h.connHandler(N.NewDeadlineConn(conn))

		select {
		case <-r.Context().Done():
		case <-httpSC.Wait():
		}

		_ = conn.Close()
		return
	}

	// stream-one: POST /path
	if r.Method != http.MethodGet && sessionId == "" && seqStr == "" && h.allowStreamOne() {
		body.release()

		w.Header().Set("X-Accel-Buffering", "no")
		w.Header().Set("Cache-Control", "no-store")
		w.WriteHeader(http.StatusOK)

		rc := http.NewResponseController(w)
		_ = rc.EnableFullDuplex() // http1 need to enable full duplex manually
		_ = rc.Flush()            // force flush the response header

		httpSC := newHTTPServerConn(w, r.Body)
		conn := &Conn{
			writer: httpSC,
			reader: httpSC,
		}
		httputils.SetAddrFromRequest(&conn.NetAddr, r)

		go h.connHandler(N.NewDeadlineConn(conn))

		select {
		case <-r.Context().Done():
		case <-httpSC.Wait():
		}

		_ = conn.Close()
		return
	}

	http.NotFound(w, r)
}

func splitNonEmpty(s string) []string {
	raw := strings.Split(s, "/")
	out := make([]string, 0, len(raw))
	for _, v := range raw {
		if v != "" {
			out = append(out, v)
		}
	}
	return out
}

func equalHost(a, b string) bool {
	a = strings.ToLower(a)
	b = strings.ToLower(b)

	if ah, _, err := net.SplitHostPort(a); err == nil {
		a = ah
	}
	if bh, _, err := net.SplitHostPort(b); err == nil {
		b = bh
	}

	return a == b
}
