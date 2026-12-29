package route

import (
	"bytes"
	"encoding/json"
	"errors"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Miku0139oao/aster-core/tunnel/statistic"

	"github.com/metacubex/chi"
	"github.com/metacubex/chi/render"
	"github.com/metacubex/http"
)

func connectionRouter() http.Handler {
	r := chi.NewRouter()
	r.Get("/", getConnections)
	r.Delete("/{id}", closeConnection)
	return r
}

func getConnections(w http.ResponseWriter, r *http.Request) {
	if !isWebSocketRequest(r) {
		snapshot := normalizedConnectionSnapshot(statistic.DefaultManager.Snapshot())
		render.JSON(w, r, snapshot)
		return
	}

	interval, err := connectionInterval(r)
	if err != nil {
		render.Status(r, http.StatusBadRequest)
		render.JSON(w, r, newError(err.Error()))
		return
	}

	conn, _, err := wsUpgrade(r, w)
	if err != nil {
		if conn != nil {
			_ = conn.Close()
		}
		return
	}
	defer conn.Close()
	defer trackHijackedConn(conn, hijackedGeneration(r))()
	wsDone := wsReadPump(conn)

	// The first snapshot is sent immediately for this client; subsequent
	// snapshots come from the shared hub, which builds and encodes the whole
	// connection table once per tick for all subscribed clients.
	initial, err := encodeConnectionSnapshot()
	if err != nil {
		return
	}
	if err := wsWriteServerTextWithDeadline(conn, initial); err != nil {
		return
	}

	sub := liveConnectionsHub.subscribe(interval)
	defer liveConnectionsHub.unsubscribe(sub)
	for {
		select {
		case <-r.Context().Done():
			return
		case <-wsDone:
			return
		case <-sub.notify:
			snapshot := sub.pending.Swap(nil)
			if snapshot == nil {
				continue
			}
			if err := wsWriteServerTextWithDeadline(conn, snapshot.data); err != nil {
				return
			}
		}
	}
}

func encodeConnectionSnapshot() ([]byte, error) {
	buf := &bytes.Buffer{}
	snapshot := normalizedConnectionSnapshot(statistic.DefaultManager.Snapshot())
	if err := json.NewEncoder(buf).Encode(snapshot); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

const (
	defaultConnectionInterval = time.Second
	// Clients may not ask for a faster refresh than this: every refresh scans
	// the whole connection table for all subscribed dashboards.
	minConnectionInterval                   = 250 * time.Millisecond
	maxConnectionIntervalMilliseconds int64 = (1<<63 - 1) / int64(time.Millisecond)
)

type connectionSnapshot struct {
	data []byte
}

type connectionSubscriber struct {
	interval time.Duration
	lastSent time.Time // guarded by connectionHub.mu
	pending  atomic.Pointer[connectionSnapshot]
	notify   chan struct{}
}

// connectionHub shares snapshot building and JSON encoding across every
// /connections WebSocket client, so CPU and allocation cost per tick scales
// with active connections rather than clients times connections.
type connectionHub struct {
	tick    time.Duration // how often run looks for due subscribers
	mu      sync.Mutex
	clients map[*connectionSubscriber]struct{}
	started bool // guarded by mu; true while run is active
}

var liveConnectionsHub = &connectionHub{
	tick:    minConnectionInterval,
	clients: make(map[*connectionSubscriber]struct{}),
}

func (h *connectionHub) subscribe(interval time.Duration) *connectionSubscriber {
	sub := &connectionSubscriber{interval: interval, notify: make(chan struct{}, 1)}
	h.mu.Lock()
	h.clients[sub] = struct{}{}
	if !h.started {
		h.started = true
		go h.run()
	}
	h.mu.Unlock()
	return sub
}

func (h *connectionHub) unsubscribe(sub *connectionSubscriber) {
	h.mu.Lock()
	delete(h.clients, sub)
	h.mu.Unlock()
}

// run publishes snapshots until the last subscriber has left. The next call to
// subscribe starts it again.
func (h *connectionHub) run() {
	ticker := time.NewTicker(h.tick)
	defer ticker.Stop()
	for now := range ticker.C {
		if h.stopIfIdle() {
			return
		}
		h.publishDue(now)
	}
}

// stopIfIdle clears started when there are no subscribers. Both happen under one
// lock, so a new subscriber either keeps the current publisher or starts another.
func (h *connectionHub) stopIfIdle() bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	if len(h.clients) > 0 {
		return false
	}
	h.started = false
	return true
}

// publishDue builds one snapshot if any subscriber is due, then hands the same
// immutable bytes to every due subscriber. A slow client keeps only its latest
// pending snapshot instead of blocking the ticker or other clients.
func (h *connectionHub) publishDue(now time.Time) {
	h.mu.Lock()
	due := false
	for client := range h.clients {
		if client.lastSent.IsZero() || !now.Before(client.lastSent.Add(client.interval)) {
			due = true
			break
		}
	}
	h.mu.Unlock()
	if !due {
		return
	}
	data, err := encodeConnectionSnapshot()
	if err != nil {
		return
	}
	snapshot := &connectionSnapshot{data: data}
	h.mu.Lock()
	for client := range h.clients {
		if !client.lastSent.IsZero() && now.Before(client.lastSent.Add(client.interval)) {
			continue
		}
		client.lastSent = now
		client.pending.Store(snapshot)
		select {
		case client.notify <- struct{}{}:
		default:
		}
	}
	h.mu.Unlock()
}

func connectionInterval(r *http.Request) (time.Duration, error) {
	interval := int64(defaultConnectionInterval / time.Millisecond)
	if value := r.URL.Query().Get("interval"); value != "" {
		parsed, err := strconv.ParseInt(value, 10, 64)
		if err != nil {
			return 0, errors.New("interval must be a positive integer in milliseconds")
		}
		interval = parsed
	}
	if interval <= 0 || interval > maxConnectionIntervalMilliseconds {
		return 0, errors.New("interval must be a positive integer in milliseconds")
	}
	requested := time.Duration(interval) * time.Millisecond
	if requested < minConnectionInterval {
		return minConnectionInterval, nil
	}
	return requested, nil
}

func normalizedConnectionSnapshot(snapshot *statistic.Snapshot) *statistic.Snapshot {
	if snapshot.Connections == nil {
		snapshot.Connections = make([]*statistic.TrackerInfo, 0)
	}
	return snapshot
}

func closeConnection(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	if c := statistic.DefaultManager.Get(id); c != nil {
		_ = c.Close()
	}
	render.NoContent(w, r)
}
