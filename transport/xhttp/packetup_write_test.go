package xhttp

import (
	"bytes"
	"context"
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
