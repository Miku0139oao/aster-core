package obfs

import (
	"bytes"
	"fmt"
	"io"
	"net"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

const obfsTestTimeout = 5 * time.Second

const httpObfsTestRequest = "GET / HTTP/1.1\r\nHost: example.com\r\nUpgrade: websocket\r\nConnection: Upgrade\r\n"

// readerConn serves reads from r and counts the bytes that were taken.
type readerConn struct {
	net.Conn
	r    io.Reader
	read int
}

func (c *readerConn) Read(b []byte) (int, error) {
	n, err := c.r.Read(b)
	c.read += n
	return n, err
}

// repeatReader returns pattern over and over.
type repeatReader struct {
	pattern string
	offset  int
}

func (r *repeatReader) Read(b []byte) (int, error) {
	for i := range b {
		b[i] = r.pattern[r.offset]
		r.offset = (r.offset + 1) % len(r.pattern)
	}
	return len(b), nil
}

func newObfsPipe(t *testing.T) (client, server net.Conn) {
	t.Helper()
	client, server = net.Pipe()
	t.Cleanup(func() {
		_ = client.Close()
		_ = server.Close()
	})
	deadline := time.Now().Add(obfsTestTimeout)
	require.NoError(t, client.SetDeadline(deadline))
	require.NoError(t, server.SetDeadline(deadline))
	return client, server
}

func newHTTPObfsPair(t *testing.T) (client, server net.Conn) {
	t.Helper()
	clientConn, serverConn := newObfsPipe(t)
	return NewHTTPObfs(clientConn, "example.com", "80"), NewHTTPObfsServer(serverConn)
}

func writeObfsChunks(conn net.Conn, chunks ...[]byte) <-chan error {
	written := make(chan error, 1)
	go func() {
		for _, chunk := range chunks {
			if _, err := conn.Write(chunk); err != nil {
				written <- err
				return
			}
		}
		written <- nil
	}()
	return written
}

func obfsTestPayload(size int) []byte {
	payload := make([]byte, size)
	for i := range payload {
		payload[i] = byte(i*7 + i>>8)
	}
	return payload
}

func TestHTTPObfsServerLimitsFirstRequest(t *testing.T) {
	// More than any limit, yet small enough to end a reader without one.
	const supply = 1 << 20

	for _, tc := range []struct {
		name    string
		request string
		filler  string
		wantErr error
	}{
		{
			name:    "declared body of one TiB",
			request: httpObfsTestRequest + "Content-Length: 1099511627776\r\n\r\n",
			filler:  "a",
			wantErr: errHTTPObfsBodySize,
		},
		{
			name:    "declared body just above the limit",
			request: httpObfsTestRequest + fmt.Sprintf("Content-Length: %d\r\n\r\n", maxHTTPObfsBodySize+1),
			filler:  "a",
			wantErr: errHTTPObfsBodySize,
		},
		{
			name:    "chunked body",
			request: httpObfsTestRequest + "Transfer-Encoding: chunked\r\n\r\n",
			filler:  "1\r\na\r\n",
			wantErr: errHTTPObfsBodySize,
		},
		{
			name:    "long header line",
			request: httpObfsTestRequest + "X-Padding: ",
			filler:  "a",
			wantErr: errHTTPObfsHeaderTooLarge,
		},
		{
			name:    "many header lines",
			request: httpObfsTestRequest,
			filler:  "X-Padding: a\r\n",
			wantErr: errHTTPObfsHeaderTooLarge,
		},
		{
			name:    "long request line",
			request: "GET /",
			filler:  "a",
			wantErr: errHTTPObfsHeaderTooLarge,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			conn := &readerConn{r: io.MultiReader(
				strings.NewReader(tc.request),
				io.LimitReader(&repeatReader{pattern: tc.filler}, supply),
			)}

			n, err := NewHTTPObfsServer(conn).Read(make([]byte, 32<<10))
			require.ErrorIs(t, err, tc.wantErr)
			require.Zero(t, n)
			require.LessOrEqual(t, conn.read, maxHTTPObfsHeaderSize)
		})
	}

	t.Run("body shorter than declared", func(t *testing.T) {
		conn := &readerConn{r: strings.NewReader(httpObfsTestRequest + "Content-Length: 10\r\n\r\nabc")}
		n, err := NewHTTPObfsServer(conn).Read(make([]byte, 64))
		require.ErrorIs(t, err, io.ErrUnexpectedEOF)
		require.Zero(t, n)
	})
}

func TestHTTPObfsServerAcceptsNormalRequest(t *testing.T) {
	first := obfsTestPayload(32 << 10)

	t.Run("first packet and following data", func(t *testing.T) {
		// Longer than the header limit, which must not apply any more.
		following := obfsTestPayload(3 * maxHTTPObfsHeaderSize)
		client, server := newHTTPObfsPair(t)

		written := writeObfsChunks(client, first, following)
		got := make([]byte, len(first)+len(following))
		_, err := io.ReadFull(server, got)
		require.NoError(t, err)
		require.NoError(t, <-written)
		require.True(t, bytes.Equal(slices.Concat(first, following), got))

		written = writeObfsChunks(server, []byte("reply"))
		got = make([]byte, len("reply"))
		_, err = io.ReadFull(client, got)
		require.NoError(t, err)
		require.NoError(t, <-written)
		require.Equal(t, "reply", string(got))
	})

	t.Run("largest first packet", func(t *testing.T) {
		largest := obfsTestPayload(maxHTTPObfsBodySize)
		client, server := newHTTPObfsPair(t)

		written := writeObfsChunks(client, largest)
		got := make([]byte, len(largest))
		_, err := io.ReadFull(server, got)
		require.NoError(t, err)
		require.NoError(t, <-written)
		require.True(t, bytes.Equal(largest, got))
	})

	t.Run("empty first packet", func(t *testing.T) {
		client, server := newHTTPObfsPair(t)

		written := writeObfsChunks(client, nil, []byte("payload"))
		buf := make([]byte, 64)
		n, err := server.Read(buf)
		require.NoError(t, err)
		require.NoError(t, <-written)
		require.Equal(t, "payload", string(buf[:n]))
	})

	t.Run("declared empty body with data in the same segment", func(t *testing.T) {
		server := NewHTTPObfsServer(&readerConn{
			r: strings.NewReader(httpObfsTestRequest + "Content-Length: 0\r\n\r\npayload"),
		})
		buf := make([]byte, 64)
		n, err := server.Read(buf)
		require.NoError(t, err)
		require.Equal(t, "payload", string(buf[:n]))
	})

	t.Run("small reads", func(t *testing.T) {
		following := []byte("following data")
		client, server := newHTTPObfsPair(t)

		written := writeObfsChunks(client, first, following)
		want := slices.Concat(first, following)
		got := make([]byte, 0, len(want))
		buf := make([]byte, 1000)
		for len(got) < len(want) {
			n, err := server.Read(buf)
			require.NoError(t, err)
			require.Positive(t, n)
			got = append(got, buf[:n]...)
		}
		require.NoError(t, <-written)
		require.True(t, bytes.Equal(want, got))
	})
}
