package net

import (
	"bufio"
	"bytes"
	"io"
	stdnet "net"
	"testing"

	"github.com/stretchr/testify/require"
)

// readLimitConn serves an in-memory stream and counts the bytes taken from it.
type readLimitConn struct {
	stdnet.Conn
	reader io.Reader
	taken  int
}

func (c *readLimitConn) Read(p []byte) (int, error) {
	n, err := c.reader.Read(p)
	c.taken += n
	return n, err
}

func (*readLimitConn) Close() error { return nil }

func readLimitData(size int) []byte {
	data := make([]byte, size)
	for i := range data {
		data[i] = byte(i * 7)
	}
	return data
}

func newReadLimitConn(data []byte) (*BufferedConn, *readLimitConn) {
	source := &readLimitConn{reader: bytes.NewReader(data)}
	return NewBufferedConn(source), source
}

func TestBufferedConnReadLimit(t *testing.T) {
	data := readLimitData(64 << 10)

	t.Run("unlimited by default", func(t *testing.T) {
		conn, source := newReadLimitConn(data)
		got, err := io.ReadAll(conn)
		require.NoError(t, err)
		require.Equal(t, data, got)
		require.Equal(t, len(data), source.taken)
	})

	t.Run("stops at the limit until it is cleared", func(t *testing.T) {
		const limit = 1000
		conn, source := newReadLimitConn(data)
		conn.SetReadLimit(limit)

		got, err := io.ReadAll(conn.Reader())
		require.ErrorIs(t, err, ErrReadLimitExceeded)
		require.Equal(t, data[:limit], got)
		require.Equal(t, limit, source.taken)

		_, err = conn.Peek(1)
		require.ErrorIs(t, err, ErrReadLimitExceeded, "the limit must hold for later reads")
		require.Equal(t, limit, source.taken)

		conn.ClearReadLimit()
		got, err = io.ReadAll(conn)
		require.NoError(t, err)
		require.Equal(t, data[limit:], got)
	})

	t.Run("allows exactly the limit", func(t *testing.T) {
		conn, _ := newReadLimitConn([]byte("hello\nworld"))
		conn.SetReadLimit(int64(len("hello\n")))
		line, err := conn.Reader().ReadString('\n')
		require.NoError(t, err)
		require.Equal(t, "hello\n", line)
	})

	t.Run("does not count buffered bytes", func(t *testing.T) {
		const limit = 10
		conn, source := newReadLimitConn(data)
		_, err := conn.Peek(1)
		require.NoError(t, err)
		buffered := conn.Buffered()
		require.Positive(t, buffered)

		conn.SetReadLimit(limit)
		got, err := io.ReadAll(conn)
		require.ErrorIs(t, err, ErrReadLimitExceeded)
		require.Equal(t, data[:buffered+limit], got)
		require.Equal(t, buffered+limit, source.taken)
	})

	t.Run("a new limit replaces the previous one", func(t *testing.T) {
		conn, _ := newReadLimitConn(data)
		conn.SetReadLimit(10)
		got, err := io.ReadAll(conn)
		require.ErrorIs(t, err, ErrReadLimitExceeded)
		require.Equal(t, data[:10], got)

		conn.SetReadLimit(20)
		got, err = io.ReadAll(conn)
		require.ErrorIs(t, err, ErrReadLimitExceeded)
		require.Equal(t, data[10:30], got)
	})

	t.Run("wrapping again keeps the limit", func(t *testing.T) {
		conn, _ := newReadLimitConn(data)
		conn.SetReadLimit(10)
		got, err := io.ReadAll(NewBufferedConn(conn))
		require.ErrorIs(t, err, ErrReadLimitExceeded)
		require.Equal(t, data[:10], got)
	})

	t.Run("foreign reader is not limited", func(t *testing.T) {
		br := bufio.NewReader(bytes.NewReader(data))
		_, err := br.Peek(1)
		require.NoError(t, err)
		conn, ok := WarpConnWithBioReader(&readLimitConn{reader: bytes.NewReader(nil)}, br).(*BufferedConn)
		require.True(t, ok)

		conn.SetReadLimit(1)
		got, err := io.ReadAll(conn)
		require.NoError(t, err)
		require.Equal(t, data, got)
		conn.ClearReadLimit()
	})
}
