package xhttp

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net"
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

		rc := http.NewResponseController(c.w)
		// Write holds mu while using the ResponseWriter. Expire its write
		// deadline before waiting for mu so a blocked HTTP/1 or HTTP/2 write
		// is interrupted, then drain the writer before ServeHTTP can return.
		_ = rc.SetWriteDeadline(time.Now())
		c.mu.Lock()
		//nolint:staticcheck // The empty critical section waits for an in-flight writer to release mu.
		c.mu.Unlock()

		// Expire the read deadline before closing the request body. HTTP/1's
		// body Close synchronously drains unread data, which would otherwise
		// block on a stalled client upload while the queue is being closed.
		_ = rc.SetReadDeadline(time.Now())
		if c.reader != nil {
			c.closeErr = c.reader.Close()
		}
	})
	return c.closeErr
}

func (c *httpServerConn) Wait() <-chan struct{} {
	return c.done
}

type httpSession struct {
	uploadQueue  *UploadQueue
	lastActivity atomic.Int64
	connected    atomic.Bool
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

type requestHandler struct {
	config      Config
	connHandler func(net.Conn)
	httpHandler http.Handler

	xPaddingBytes        Range
	scMaxEachPostBytes   Range
	scStreamUpServerSecs Range
	scMaxBufferedPosts   Range

	mu                     sync.Mutex
	uploadQueueWaitTimeout time.Duration
	sessions               map[string]*httpSession
	lastReap               time.Time
	uploadSlots            chan struct{}
	globalQueuedBytes      atomic.Int64
	budgetGeneration       atomic.Uint64
	budgetWaitMu           sync.Mutex
	budgetWait             chan struct{}
}

const (
	maxXHTTPSessions          = 4096
	maxXHTTPSessionIDBytes    = 256
	maxXHTTPPostBytes         = 8 << 20
	maxXHTTPBufferedPosts     = 256
	maxXHTTPConcurrentUploads = 256
	xhttpOrphanIdle           = 2 * time.Minute
	// xhttpUploadBodyTimeout bounds how long a packet-up upload handler waits
	// for the client to deliver its request body, so stalled POST bodies cannot
	// hold upload slots or connections forever.
	xhttpUploadBodyTimeout = time.Minute
	// xhttpUploadQueueWaitTimeout bounds how long a packet-up upload handler
	// waits for queue or byte-budget space before answering 503 so the client
	// retries the same sequence number. Without it, an upload slot could be
	// pinned indefinitely by an unconnected session whose queue never drains.
	xhttpUploadQueueWaitTimeout = 30 * time.Second
)

var errXHTTPSessionLimit = fmt.Errorf("xhttp: active session limit reached")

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
		sessions:             map[string]*httpSession{},
		lastReap:             time.Now(),
		uploadSlots:          make(chan struct{}, maxXHTTPConcurrentUploads),
	}, nil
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

// reapOrphansLocked removes idle unconnected sessions from the map and returns
// them so the caller can close their queues after releasing h.mu.
func (h *requestHandler) reapOrphansLocked(now time.Time) []*httpSession {
	if now.Sub(h.lastReap) < 30*time.Second {
		return nil
	}
	h.lastReap = now
	cutoff := now.Add(-xhttpOrphanIdle).UnixNano()
	var expired []*httpSession
	for id, session := range h.sessions {
		if session.connected.Load() || session.lastActivity.Load() >= cutoff {
			continue
		}
		expired = append(expired, session)
		delete(h.sessions, id)
	}
	return expired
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
		delete(h.sessions, victimID)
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
	var expired []*httpSession
	h.mu.Lock()
	expired = append(expired, h.reapOrphansLocked(time.Now())...)

	if session, ok := h.sessions[sessionID]; ok {
		session.touch()
		h.mu.Unlock()
		closeHTTPSessions(expired)
		return session, nil
	}
	if len(h.sessions) >= maxXHTTPSessions {
		// Evict the oldest unconnected session instead of failing all new
		// clients when unauthenticated session state fills the table.
		victimID, victim := h.oldestUnconnectedLocked(false, nil)
		if victim == nil {
			h.mu.Unlock()
			closeHTTPSessions(expired)
			return nil, errXHTTPSessionLimit
		}
		delete(h.sessions, victimID)
		expired = append(expired, victim)
	}
	session := newHTTPSession(h.scMaxBufferedPosts.Max, maxXHTTPSessionQueuedBytes)
	session.uploadQueue.SetByteBudget(h.reserveQueueBytes, h.releaseQueueBytes)
	h.sessions[sessionID] = session
	h.mu.Unlock()
	closeHTTPSessions(expired)
	return session, nil
}

func (h *requestHandler) deleteSession(sessionID string, expected *httpSession) {
	h.mu.Lock()
	s, ok := h.sessions[sessionID]
	if ok && s == expected {
		delete(h.sessions, sessionID)
	}
	h.mu.Unlock()
	if ok && s == expected {
		// Close after releasing h.mu so a blocking reader Close cannot stall
		// every other session request.
		_ = s.uploadQueue.Close()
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
		currentSession, err := h.upsertSession(sessionId)
		if err != nil {
			http.Error(w, err.Error(), http.StatusServiceUnavailable)
			return
		}
		httpSC := newHTTPServerConn(w, r.Body)
		err = currentSession.uploadQueue.Push(Packet{
			Reader: httpSC,
		})
		if err != nil {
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
		select {
		case h.uploadSlots <- struct{}{}:
			defer func() { <-h.uploadSlots }()
		case <-r.Context().Done():
			return
		}
		currentSession, err := h.upsertSession(sessionId)
		if err != nil {
			http.Error(w, err.Error(), http.StatusServiceUnavailable)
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
			rc := http.NewResponseController(w)
			_ = rc.SetReadDeadline(time.Now().Add(xhttpUploadBodyTimeout))
			if r.ContentLength > int64(scMaxEachPostBytes) {
				// Expire the deadline so the post-handler body drain cannot
				// block on a client that never sends the body.
				_ = rc.SetReadDeadline(time.Now())
				http.Error(w, "body too large", http.StatusRequestEntityTooLarge)
				return
			}
			bodyPayload, err = io.ReadAll(io.LimitReader(r.Body, int64(scMaxEachPostBytes)+1))
			if err != nil {
				_ = rc.SetReadDeadline(time.Now())
				http.Error(w, "failed to read body", http.StatusBadRequest)
				return
			}
			if len(bodyPayload) > scMaxEachPostBytes {
				_ = rc.SetReadDeadline(time.Now())
				http.Error(w, "body too large", http.StatusRequestEntityTooLarge)
				return
			}
			// Clear the deadline only once the body has been fully consumed. On
			// error or oversize the unread remainder is drained by net/http
			// after the handler returns, and must fail fast on the expired
			// deadline instead of blocking on a stalled client.
			_ = rc.SetReadDeadline(time.Time{})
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
		currentSession, err := h.upsertSession(sessionId)
		if err != nil {
			http.Error(w, err.Error(), http.StatusServiceUnavailable)
			return
		}
		currentSession.markConnected()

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
			writer: httpSC,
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
