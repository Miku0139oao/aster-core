package xhttp

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/metacubex/http"
	"github.com/stretchr/testify/require"
)

type packetUpTestTransport struct {
	mu    sync.Mutex
	posts [][]byte
}

func (t *packetUpTestTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	var body []byte
	if req.Body != nil {
		var err error
		body, err = io.ReadAll(req.Body)
		_ = req.Body.Close()
		if err != nil {
			return nil, err
		}
	}
	t.mu.Lock()
	t.posts = append(t.posts, body)
	t.mu.Unlock()
	return &http.Response{
		StatusCode: http.StatusOK,
		Status:     "200 OK",
		Body:       io.NopCloser(strings.NewReader("")),
		Request:    req,
	}, nil
}

func (t *packetUpTestTransport) posted() [][]byte {
	t.mu.Lock()
	defer t.mu.Unlock()
	out := make([][]byte, len(t.posts))
	copy(out, t.posts)
	return out
}

func newPacketUpTestWriter(transport http.RoundTripper, maxEachPostBytes int, intervalMs Range) *PacketUpWriter {
	w := &PacketUpWriter{
		ctx:                  context.Background(),
		cfg:                  &Config{Host: "example.com", Path: "/xhttp"},
		scMaxEachPostBytes:   maxEachPostBytes,
		scMinPostsIntervalMs: intervalMs,
		transport:            transport,
	}
	w.writeCond = sync.Cond{L: &w.writeMu}
	return w
}

func TestPacketUpWriterChunksWritesWithoutBufferWrapper(t *testing.T) {
	transport := &packetUpTestTransport{}
	w := newPacketUpTestWriter(transport, 4, Range{Min: 0, Max: 0})
	payload := []byte("abcdefghij")
	n, err := w.Write(payload)
	require.NoError(t, err)
	require.Equal(t, len(payload), n)

	var got []byte
	require.Eventually(t, func() bool {
		posts := transport.posted()
		if len(posts) < 3 {
			return false
		}
		got = bytes.Join(posts, nil)
		return true
	}, time.Second, time.Millisecond)
	require.Equal(t, payload, got)
	require.Equal(t, [][]byte{[]byte("abcd"), []byte("efgh"), []byte("ij")}, transport.posted())
}

func TestPacketUpWriterRejectsOversizedRetainedBufferAfterFlush(t *testing.T) {
	transport := &packetUpTestTransport{}
	w := newPacketUpTestWriter(transport, 1<<20, Range{Min: 1 << 30, Max: 1 << 30})
	payload := bytes.Repeat([]byte{0x5a}, 128<<10)
	n, err := w.Write(payload)
	require.NoError(t, err)
	require.Equal(t, len(payload), n)
	require.Greater(t, cap(w.buf), maxRetainedPacketUpBuffer)

	w.flush()
	require.Nil(t, w.buf)
	posts := transport.posted()
	require.Len(t, posts, 1)
	require.Equal(t, payload, posts[0])
}

func BenchmarkPacketUpWriterWrite(b *testing.B) {
	w := &PacketUpWriter{
		scMaxEachPostBytes:   1 << 20,
		scMinPostsIntervalMs: Range{Min: 1 << 30, Max: 1 << 30},
		buf:                  make([]byte, 0, 1<<20),
	}
	w.writeCond = sync.Cond{L: &w.writeMu}
	payload := make([]byte, 1024)

	b.SetBytes(int64(len(payload)))
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		w.buf = w.buf[:0]
		if _, err := w.Write(payload); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkPacketUpWriterWriteGrowingBuffer(b *testing.B) {
	w := &PacketUpWriter{
		scMaxEachPostBytes:   1 << 20,
		scMinPostsIntervalMs: Range{Min: 1 << 30, Max: 1 << 30},
	}
	w.writeCond = sync.Cond{L: &w.writeMu}
	payload := make([]byte, 1024)

	b.SetBytes(int64(len(payload)))
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		w.buf = w.buf[:0]
		if _, err := w.Write(payload); err != nil {
			b.Fatal(err)
		}
	}
}

type scriptedStatusTransport struct {
	mu       sync.Mutex
	statuses []int
	paths    []string
	payloads [][]byte
}

func (t *scriptedStatusTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	var body []byte
	if req.Body != nil {
		var err error
		body, err = io.ReadAll(req.Body)
		_ = req.Body.Close()
		if err != nil {
			return nil, err
		}
	}
	t.mu.Lock()
	status := http.StatusOK
	if len(t.statuses) > 0 {
		status = t.statuses[0]
		t.statuses = t.statuses[1:]
	}
	t.paths = append(t.paths, req.URL.Path)
	t.payloads = append(t.payloads, body)
	t.mu.Unlock()
	return &http.Response{
		StatusCode: status,
		Status:     fmt.Sprintf("%d %s", status, http.StatusText(status)),
		Body:       io.NopCloser(strings.NewReader("")),
		Request:    req,
	}, nil
}

func (t *scriptedStatusTransport) recorded() ([]string, [][]byte) {
	t.mu.Lock()
	defer t.mu.Unlock()
	paths := append([]string(nil), t.paths...)
	payloads := make([][]byte, len(t.payloads))
	copy(payloads, t.payloads)
	return paths, payloads
}

func TestPacketUpWriterRetriesThrottledResponses(t *testing.T) {
	transport := &scriptedStatusTransport{
		statuses: []int{http.StatusTooManyRequests, http.StatusServiceUnavailable, http.StatusOK},
	}
	w := newPacketUpTestWriter(transport, 4, Range{Min: 0, Max: 0})
	payload := []byte("abcd")
	n, err := w.Write(payload)
	require.NoError(t, err)
	require.Equal(t, len(payload), n)

	paths, payloads := transport.recorded()
	require.Equal(t, []string{"/xhttp/0", "/xhttp/0", "/xhttp/0"}, paths)
	require.Equal(t, [][]byte{payload, payload, payload}, payloads)

	n, err = w.Write(payload)
	require.NoError(t, err)
	require.Equal(t, len(payload), n)
	paths, _ = transport.recorded()
	require.Equal(t, "/xhttp/1", paths[len(paths)-1])
}

func TestPacketUpWriterDoesNotRetryPermanentStatus(t *testing.T) {
	transport := &scriptedStatusTransport{statuses: []int{http.StatusBadRequest}}
	w := newPacketUpTestWriter(transport, 4, Range{Min: 0, Max: 0})
	_, err := w.Write([]byte("abcd"))
	require.Error(t, err)
	paths, _ := transport.recorded()
	require.Len(t, paths, 1)
}

func TestPacketUpWriterRetryStopsOnContextCancel(t *testing.T) {
	transport := &scriptedStatusTransport{
		statuses: []int{http.StatusTooManyRequests, http.StatusTooManyRequests, http.StatusTooManyRequests},
	}
	w := newPacketUpTestWriter(transport, 4, Range{Min: 0, Max: 0})
	ctx, cancel := context.WithCancel(context.Background())
	w.ctx = ctx
	w.cancel = cancel

	done := make(chan error, 1)
	go func() {
		_, err := w.Write([]byte("abcd"))
		done <- err
	}()
	require.Eventually(t, func() bool {
		paths, _ := transport.recorded()
		return len(paths) >= 1
	}, time.Second, 10*time.Millisecond)
	cancel()
	select {
	case err := <-done:
		require.ErrorIs(t, err, context.Canceled)
	case <-time.After(time.Second):
		t.Fatal("retry did not stop after context cancel")
	}
}
