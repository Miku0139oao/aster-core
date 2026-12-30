package xhttp

import (
	"context"
	"errors"
	"io"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestUploadQueueBackpressuresPacketOverflow(t *testing.T) {
	q := NewUploadQueue(2)
	require.NoError(t, q.Push(Packet{Seq: 0, Payload: []byte{'0'}}))
	require.NoError(t, q.Push(Packet{Seq: 1, Payload: []byte{'1'}}))

	done := make(chan error, 1)
	go func() { done <- q.Push(Packet{Seq: 2, Payload: []byte{'2'}}) }()
	select {
	case err := <-done:
		require.Failf(t, "overflowing producer did not wait", "err=%v", err)
	case <-time.After(50 * time.Millisecond):
	}

	buf := make([]byte, 4)
	n, err := q.Read(buf)
	require.NoError(t, err)
	require.Equal(t, "0", string(buf[:n]))
	select {
	case err := <-done:
		require.NoError(t, err)
	case <-time.After(time.Second):
		t.Fatal("producer did not resume after the reader drained a packet")
	}

	n, err = q.Read(buf)
	require.NoError(t, err)
	require.Equal(t, "1", string(buf[:n]))
	n, err = q.Read(buf)
	require.NoError(t, err)
	require.Equal(t, "2", string(buf[:n]))
	require.NoError(t, q.Close())
}

func TestUploadQueueAllowsDuplicateReplacementAtPacketLimit(t *testing.T) {
	q := NewUploadQueue(2, 4)
	require.NoError(t, q.Push(Packet{Seq: 0, Payload: []byte("aa")}))
	require.NoError(t, q.Push(Packet{Seq: 1, Payload: []byte("bb")}))
	require.NoError(t, q.Push(Packet{Seq: 1, Payload: []byte("b")}))

	done := make(chan error, 1)
	go func() { done <- q.Push(Packet{Seq: 2, Payload: []byte("c")}) }()
	select {
	case err := <-done:
		require.Failf(t, "overflowing producer did not wait", "err=%v", err)
	case <-time.After(50 * time.Millisecond):
	}

	buf := make([]byte, 4)
	n, err := q.Read(buf)
	require.NoError(t, err)
	require.Equal(t, "aa", string(buf[:n]))
	select {
	case err := <-done:
		require.NoError(t, err)
	case <-time.After(time.Second):
		t.Fatal("producer did not resume after the reader drained a packet")
	}
	n, err = q.Read(buf)
	require.NoError(t, err)
	require.Equal(t, "b", string(buf[:n]))
	n, err = q.Read(buf)
	require.NoError(t, err)
	require.Equal(t, "c", string(buf[:n]))
	require.NoError(t, q.Close())
}

func TestUploadQueueByteLimitAndCloseReleaseReferences(t *testing.T) {
	q := NewUploadQueue(4, 3)
	require.ErrorIs(t, q.Push(Packet{Seq: 0, Payload: []byte("abcd")}), ErrQueueTooLarge)
	require.NoError(t, q.Push(Packet{Seq: 0, Payload: []byte("abc")}))

	done := make(chan error, 1)
	go func() { done <- q.Push(Packet{Seq: 1, Payload: []byte("d")}) }()
	select {
	case err := <-done:
		require.Failf(t, "producer did not wait for byte backpressure", "err=%v", err)
	case <-time.After(50 * time.Millisecond):
	}

	require.NoError(t, q.Close())
	select {
	case err := <-done:
		require.ErrorIs(t, err, io.ErrClosedPipe)
	case <-time.After(time.Second):
		t.Fatal("producer did not wake when the queue closed")
	}
	require.Nil(t, q.packets)
	require.Nil(t, q.buf)
	require.False(t, q.hasReady)
	require.Zero(t, q.queuedBytes)
	require.True(t, errors.Is(q.CanPush(2), io.ErrClosedPipe))
}

func TestUploadQueueAdmitsInOrderPacketWhenFull(t *testing.T) {
	q := NewUploadQueue(2, 4)
	require.NoError(t, q.Push(Packet{Seq: 1, Payload: []byte("b")}))
	require.NoError(t, q.Push(Packet{Seq: 2, Payload: []byte("c")}))

	done := make(chan error, 1)
	go func() { done <- q.Push(Packet{Seq: 0, Payload: []byte("a")}) }()
	select {
	case err := <-done:
		require.NoError(t, err)
	case <-time.After(time.Second):
		t.Fatal("in-order packet blocked behind out-of-order packets")
	}

	buf := make([]byte, 4)
	for _, want := range []string{"a", "b", "c"} {
		n, err := q.Read(buf)
		require.NoError(t, err)
		require.Equal(t, want, string(buf[:n]))
	}
	require.NoError(t, q.Close())
}

func TestUploadQueuePushWaitHonorsContext(t *testing.T) {
	q := NewUploadQueue(1)
	require.NoError(t, q.Push(Packet{Seq: 0, Payload: []byte("a")}))

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- q.PushWithContext(ctx, Packet{Seq: 1, Payload: []byte("b")}) }()
	select {
	case err := <-done:
		require.Failf(t, "producer did not wait", "err=%v", err)
	case <-time.After(50 * time.Millisecond):
	}

	cancel()
	select {
	case err := <-done:
		require.ErrorIs(t, err, context.Canceled)
	case <-time.After(time.Second):
		t.Fatal("producer did not wake when the context was canceled")
	}
	require.NoError(t, q.Close())
}

func TestUploadQueueCancelDoesNotLoseWakeup(t *testing.T) {
	for i := 0; i < 200; i++ {
		q := NewUploadQueue(1)
		require.NoError(t, q.Push(Packet{Seq: 0, Payload: []byte("a")}))

		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan error, 1)
		go func() {
			done <- q.PushWithContext(ctx, Packet{Seq: 1, Payload: []byte("b")})
		}()
		cancel()
		select {
		case err := <-done:
			require.ErrorIs(t, err, context.Canceled)
		case <-time.After(time.Second):
			t.Fatal("canceled push lost its wakeup")
		}
		require.NoError(t, q.Close())
	}
}

func TestUploadQueueAcknowledgesConsumedDuplicate(t *testing.T) {
	q := NewUploadQueue(1)
	require.NoError(t, q.Push(Packet{Seq: 0, Payload: []byte("a")}))

	buf := make([]byte, 1)
	n, err := q.Read(buf)
	require.NoError(t, err)
	require.Equal(t, "a", string(buf[:n]))

	require.NoError(t, q.Push(Packet{Seq: 0, Payload: []byte("a")}))
	require.Zero(t, q.QueuedBytes())
	require.NoError(t, q.Push(Packet{Seq: 1, Payload: []byte("b")}))
	n, err = q.Read(buf)
	require.NoError(t, err)
	require.Equal(t, "b", string(buf[:n]))
	require.NoError(t, q.Close())
}

func TestUploadQueueReassemblesOutOfOrder(t *testing.T) {
	q := NewUploadQueue(8, 64)
	require.NoError(t, q.Push(Packet{Seq: 2, Payload: []byte("c")}))
	require.NoError(t, q.Push(Packet{Seq: 0, Payload: []byte("a")}))
	require.NoError(t, q.Push(Packet{Seq: 1, Payload: []byte("b")}))

	buf := make([]byte, 8)
	n, err := q.Read(buf)
	require.NoError(t, err)
	require.Equal(t, "a", string(buf[:n]))
	n, err = q.Read(buf)
	require.NoError(t, err)
	require.Equal(t, "b", string(buf[:n]))
	n, err = q.Read(buf)
	require.NoError(t, err)
	require.Equal(t, "c", string(buf[:n]))
	require.NoError(t, q.Close())
}

func TestUploadQueueReplacesInOrderPacket(t *testing.T) {
	q := NewUploadQueue(2, 8)
	require.NoError(t, q.Push(Packet{Seq: 0, Payload: []byte("aa")}))
	require.NoError(t, q.Push(Packet{Seq: 0, Payload: []byte("b")}))

	buf := make([]byte, 8)
	n, err := q.Read(buf)
	require.NoError(t, err)
	require.Equal(t, "b", string(buf[:n]))
	require.NoError(t, q.Close())
}

func TestUploadQueueSequentialLeavesPacketsNil(t *testing.T) {
	q := NewUploadQueue(8, 1<<20)
	require.Nil(t, q.packets)

	payload := make([]byte, 1024, 1<<20)
	require.NoError(t, q.Push(Packet{Seq: 0, Payload: payload}))
	require.Nil(t, q.packets)

	out := make([]byte, 1024)
	n, err := q.Read(out)
	require.NoError(t, err)
	require.Equal(t, 1024, n)
	require.Nil(t, q.buf)
	require.Nil(t, q.packets)
	require.Equal(t, uint64(1), q.nextSeq)
	require.False(t, q.hasReady)
	require.NoError(t, q.Close())
}

func TestUploadQueueDropsEmptyLargeCapPayload(t *testing.T) {
	q := NewUploadQueue(4, 1<<20)
	empty := make([]byte, 0, 1<<20)
	require.NoError(t, q.Push(Packet{Seq: 0, Payload: empty}))
	require.Nil(t, q.packets)
	require.NoError(t, q.Push(Packet{Seq: 1, Payload: []byte("x")}))

	buf := make([]byte, 8)
	n, err := q.Read(buf)
	require.NoError(t, err)
	require.Equal(t, "x", string(buf[:n]))
	require.Nil(t, q.buf)
	require.Nil(t, q.ready)
	require.False(t, q.hasReady)
	require.Equal(t, uint64(2), q.nextSeq)
	require.NoError(t, q.Close())
}

func TestUploadQueuePartialReadKeepsRemainderThenDrops(t *testing.T) {
	q := NewUploadQueue(2, 64)
	require.NoError(t, q.Push(Packet{Seq: 0, Payload: []byte("abcd")}))

	buf := make([]byte, 2)
	n, err := q.Read(buf)
	require.NoError(t, err)
	require.Equal(t, "ab", string(buf[:n]))
	require.Equal(t, []byte("cd"), q.buf)

	n, err = q.Read(buf)
	require.NoError(t, err)
	require.Equal(t, "cd", string(buf[:n]))
	require.Nil(t, q.buf)
	require.Equal(t, uint64(1), q.nextSeq)
	require.NoError(t, q.Close())
}

func TestUploadQueueRetainsPacketsMapAfterOOODrain(t *testing.T) {
	q := NewUploadQueue(8, 64)
	require.Nil(t, q.packets)
	require.NoError(t, q.Push(Packet{Seq: 2, Payload: []byte("c")}))
	require.NotNil(t, q.packets)

	empty := make([]byte, 0, 1024)
	require.NoError(t, q.Push(Packet{Seq: 0, Payload: []byte("a")}))
	require.NoError(t, q.Push(Packet{Seq: 1, Payload: empty}))

	buf := make([]byte, 8)
	n, err := q.Read(buf)
	require.NoError(t, err)
	require.Equal(t, "a", string(buf[:n]))

	n, err = q.Read(buf)
	require.NoError(t, err)
	require.Equal(t, "c", string(buf[:n]))
	require.Nil(t, q.buf)
	require.NotNil(t, q.packets)
	require.Empty(t, q.packets)
	require.Equal(t, uint64(3), q.nextSeq)
	require.NoError(t, q.Close())
}

func TestUploadQueueDropsStaleSequence(t *testing.T) {
	reserved := 0
	q := NewUploadQueue(2, 8)
	q.SetByteBudget(func(n int) bool {
		reserved += n
		return true
	}, func(n int) { reserved -= n })

	buf := make([]byte, 8)
	require.NoError(t, q.Push(Packet{Seq: 0, Payload: []byte("a")}))
	n, err := q.Read(buf)
	require.NoError(t, err)
	require.Equal(t, "a", string(buf[:n]))

	for range 1000 {
		require.NoError(t, q.CanPush(0))
		require.NoError(t, q.Push(Packet{Seq: 0, Payload: []byte("stale")}))
	}
	require.Zero(t, q.storedPackets())
	require.Zero(t, q.queuedBytes)
	require.Zero(t, reserved)

	// A full queue still accepts a resent packet, and only that.
	require.NoError(t, q.Push(Packet{Seq: 2, Payload: []byte("c")}))
	require.NoError(t, q.Push(Packet{Seq: 1, Payload: []byte("b")}))
	require.NoError(t, q.CanPush(0))
	require.NoError(t, q.Push(Packet{Seq: 0, Payload: []byte("stale")}))
	require.ErrorIs(t, q.CanPush(3), ErrQueueTooLarge)
	require.Equal(t, 2, reserved)

	for _, want := range []string{"b", "c"} {
		n, err = q.Read(buf)
		require.NoError(t, err)
		require.Equal(t, want, string(buf[:n]))
	}
	require.Zero(t, q.queuedBytes)
	require.Zero(t, reserved)

	require.NoError(t, q.Close())
	require.ErrorIs(t, q.CanPush(0), io.ErrClosedPipe)
	require.ErrorIs(t, q.Push(Packet{Seq: 0, Payload: []byte("stale")}), io.ErrClosedPipe)
}

func TestUploadQueueAcceptsReaderAfterPackets(t *testing.T) {
	q := NewUploadQueue(2, 8)
	require.NoError(t, q.Push(Packet{Seq: 0, Payload: []byte("a")}))
	buf := make([]byte, 8)
	n, err := q.Read(buf)
	require.NoError(t, err)
	require.Equal(t, "a", string(buf[:n]))

	// A stream has no sequence number, so it is never a resent packet.
	require.NoError(t, q.Push(Packet{Reader: io.NopCloser(strings.NewReader("stream"))}))
	n, err = q.Read(buf)
	require.NoError(t, err)
	require.Equal(t, "stream", string(buf[:n]))
	require.NoError(t, q.Close())
}

// closeHook is an upload stream without data that runs when it is closed.
type closeHook func()

func (closeHook) Read([]byte) (int, error) { return 0, io.EOF }

func (h closeHook) Close() error {
	h()
	return nil
}

func TestUploadQueueClosesReaderOutsideLock(t *testing.T) {
	q := NewUploadQueue(2, 8)
	closed := 0
	require.NoError(t, q.Push(Packet{Reader: closeHook(func() {
		closed++
		require.True(t, q.mu.TryLock(), "the queue is locked while its reader closes")
		q.mu.Unlock()
		require.ErrorIs(t, q.CanPush(0), io.ErrClosedPipe)
	})}))
	require.NoError(t, q.Close())
	require.NoError(t, q.Close())
	require.Equal(t, 1, closed)
}

func BenchmarkUploadQueueSequential(b *testing.B) {
	for _, size := range []int{1024, 16 * 1024} {
		b.Run(strconv.Itoa(size), func(b *testing.B) {
			q := NewUploadQueue(32, 1<<20)
			payload := make([]byte, size)
			buf := make([]byte, size)
			b.SetBytes(int64(size))
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				if err := q.Push(Packet{Seq: uint64(i), Payload: payload}); err != nil {
					b.Fatal(err)
				}
				n, err := q.Read(buf)
				if err != nil {
					b.Fatal(err)
				}
				if n != size {
					b.Fatalf("short read: %d", n)
				}
			}
		})
	}
}
