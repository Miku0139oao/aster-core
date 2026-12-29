package xhttp

import (
	"context"
	"errors"
	"io"
	"sync"
)

var (
	ErrQueueTooLarge = errors.New("packet queue is too large")
	// errQueueBudget signals that the process-wide queued byte budget is
	// exhausted. Callers may reclaim idle sessions or wait for bytes to drain
	// and then retry the same packet.
	errQueueBudget = errors.New("packet queue byte budget exhausted")
)

type Packet struct {
	Seq     uint64
	Payload []byte // UploadQueue will hold Payload, so never reuse it after UploadQueue.Push
	Reader  io.ReadCloser
}

type UploadQueue struct {
	mu           sync.Mutex
	condPushed   sync.Cond
	condPopped   sync.Cond
	packets      map[uint64][]byte
	nextSeq      uint64
	buf          []byte
	ready        []byte
	hasReady     bool
	closed       bool
	maxPackets   int
	maxBytes     int
	queuedBytes  int
	reserveBytes func(int) bool
	releaseBytes func(int)
	reader       io.ReadCloser
}

func NewUploadQueue(maxPackets int, maxBytes ...int) *UploadQueue {
	byteLimit := defaultMaxUploadQueueBytes
	if len(maxBytes) > 0 {
		byteLimit = maxBytes[0]
	}
	q := &UploadQueue{
		maxPackets: maxPackets,
		maxBytes:   byteLimit,
	}
	q.condPushed = sync.Cond{L: &q.mu}
	q.condPopped = sync.Cond{L: &q.mu}
	return q
}

func (q *UploadQueue) SetByteBudget(reserve func(int) bool, release func(int)) {
	q.mu.Lock()
	q.reserveBytes = reserve
	q.releaseBytes = release
	q.mu.Unlock()
}

func (q *UploadQueue) storedPackets() int {
	n := len(q.packets)
	if q.hasReady {
		n++
	}
	return n
}

func (q *UploadQueue) hasSeq(sequence uint64) bool {
	if sequence == q.nextSeq {
		return q.hasReady
	}
	_, exists := q.packets[sequence]
	return exists
}

// QueuedBytes reports the number of payload bytes currently buffered.
func (q *UploadQueue) QueuedBytes() int {
	q.mu.Lock()
	defer q.mu.Unlock()
	return q.queuedBytes
}

// CanPush reports whether Push would accept the packet without waiting for the
// reader to drain the queue.
func (q *UploadQueue) CanPush(sequence uint64) error {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.closed {
		return io.ErrClosedPipe
	}
	if sequence < q.nextSeq {
		return nil
	}
	if !q.hasSeq(sequence) && sequence != q.nextSeq && q.maxPackets > 0 && q.storedPackets() >= q.maxPackets {
		return ErrQueueTooLarge
	}
	return nil
}

// Push enqueues p and applies backpressure while the per-session packet or
// byte limit is full. Use PushWithContext to bound the wait with a context.
func (q *UploadQueue) Push(p Packet) error {
	return q.PushWithContext(context.Background(), p)
}

// PushWithContext enqueues p, waiting for the reader to drain the queue when
// the per-session packet or byte limit is full. The wait ends when ctx is done
// or the queue is closed. A packet larger than the whole byte limit, or a
// failed byte budget reservation, returns immediately.
func (q *UploadQueue) PushWithContext(ctx context.Context, p Packet) error {
	if ctx == nil {
		ctx = context.Background()
	}
	q.mu.Lock()
	defer q.mu.Unlock()

	if q.reader != nil {
		return errors.New("uploadQueue.reader already exists")
	}

	if p.Reader != nil {
		if q.closed {
			return io.ErrClosedPipe
		}
		q.reader = p.Reader
		q.condPushed.Broadcast()
		return nil
	}

	stop := func() bool { return false }
	if ctx.Done() != nil {
		stop = context.AfterFunc(ctx, func() {
			// Take q.mu before broadcasting: the producer holds q.mu from its
			// ctx.Err() check until condPopped.Wait has registered, so locking
			// here prevents the broadcast from being lost between the check and
			// the wait (sync.Cond does not remember broadcasts).
			q.mu.Lock()
			q.condPopped.Broadcast()
			q.mu.Unlock()
		})
	}
	defer stop()

	var previous []byte
	for {
		if q.closed {
			return io.ErrClosedPipe
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if p.Seq < q.nextSeq {
			// Duplicate for an already consumed sequence. Acknowledge it without
			// storing anything so retries cannot pin stale entries in the map.
			return nil
		}

		exists := false
		previous = nil
		if p.Seq == q.nextSeq {
			previous = q.ready
			exists = q.hasReady
		} else {
			previous, exists = q.packets[p.Seq]
		}
		delta := len(p.Payload) - len(previous)
		if q.maxBytes > 0 && delta > q.maxBytes {
			// A single packet bigger than the whole queue can never fit.
			return ErrQueueTooLarge
		}
		packetLimitReached := !exists && q.maxPackets > 0 && q.storedPackets() >= q.maxPackets
		byteLimitReached := q.maxBytes > 0 && q.queuedBytes+delta > q.maxBytes
		if packetLimitReached || byteLimitReached {
			if p.Seq == q.nextSeq && !exists {
				// The in-order packet is required before any out-of-order packet
				// can be read. Admit it even when the queue is nominally full so
				// the reader and producers cannot deadlock (at most one extra
				// packet over the limit).
				break
			}
			q.condPopped.Wait()
			continue
		}
		break
	}

	delta := len(p.Payload) - len(previous)
	if delta > 0 && q.reserveBytes != nil && !q.reserveBytes(delta) {
		return errQueueBudget
	}
	if delta < 0 && q.releaseBytes != nil {
		q.releaseBytes(-delta)
	}
	if p.Seq == q.nextSeq {
		q.ready = p.Payload
		q.hasReady = true
	} else {
		if q.packets == nil {
			q.packets = make(map[uint64][]byte)
		}
		q.packets[p.Seq] = p.Payload
	}
	q.queuedBytes += delta
	if delta < 0 {
		q.condPopped.Broadcast()
	}
	q.condPushed.Broadcast()
	return nil
}

func (q *UploadQueue) takeBuf(payload []byte) {
	if len(payload) == 0 {
		q.buf = nil
		return
	}
	q.buf = payload
}

func (q *UploadQueue) Read(b []byte) (int, error) {
	q.mu.Lock()

	for {
		if len(q.buf) > 0 {
			n := copy(b, q.buf)
			q.buf = q.buf[n:]
			if len(q.buf) == 0 {
				q.buf = nil
			}
			q.queuedBytes -= n
			if q.releaseBytes != nil {
				q.releaseBytes(n)
			}
			q.condPopped.Broadcast()
			q.mu.Unlock()
			return n, nil
		}

		if q.hasReady {
			q.takeBuf(q.ready)
			q.ready = nil
			q.hasReady = false
			q.nextSeq++
			q.condPopped.Broadcast()
			continue
		}

		if payload, ok := q.packets[q.nextSeq]; ok {
			delete(q.packets, q.nextSeq)
			q.nextSeq++
			q.takeBuf(payload)
			q.condPopped.Broadcast()
			continue
		}

		if reader := q.reader; reader != nil {
			q.mu.Unlock() // unlock before calling q.reader.Read
			return reader.Read(b)
		}

		if q.closed {
			q.mu.Unlock()
			return 0, io.EOF
		}

		q.condPushed.Wait()
	}
}

func (q *UploadQueue) Close() error {
	q.mu.Lock()
	reader := q.reader
	q.reader = nil
	q.packets = nil
	q.buf = nil
	q.ready = nil
	q.hasReady = false
	if q.queuedBytes > 0 && q.releaseBytes != nil {
		q.releaseBytes(q.queuedBytes)
	}
	q.queuedBytes = 0
	q.closed = true
	q.condPushed.Broadcast()
	q.condPopped.Broadcast()
	q.mu.Unlock()

	if reader != nil {
		// Close the reader after releasing q.mu so a slow reader Close cannot
		// stall concurrent queue operations or the caller's session lock.
		return reader.Close()
	}
	return nil
}
