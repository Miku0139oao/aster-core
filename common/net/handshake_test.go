package net

import (
	"context"
	"io"
	stdnet "net"
	"os"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
)

const handshakeCtxTimeout = time.Second

type handshakeCtxKey struct{}

// handshakeCtxPipe returns an in-memory connection. Call it inside a synctest
// bubble; the deadline on the client side only ends reads of a broken test.
func handshakeCtxPipe(t *testing.T) (client, server stdnet.Conn) {
	t.Helper()
	client, server = stdnet.Pipe()
	t.Cleanup(func() {
		_ = client.Close()
		_ = server.Close()
	})
	require.NoError(t, client.SetDeadline(time.Now().Add(time.Hour)))
	return client, server
}

// handshakeCtxRequireOpen checks that server still receives what client sends.
func handshakeCtxRequireOpen(t *testing.T, client, server stdnet.Conn) {
	t.Helper()
	go func() {
		_, _ = client.Write([]byte("ping"))
	}()
	got := make([]byte, 4)
	_, err := io.ReadFull(server, got)
	require.NoError(t, err)
	require.Equal(t, "ping", string(got))
}

func TestHandshakeConnContext(t *testing.T) {
	t.Run("closes an unfinished connection", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			client, server := handshakeCtxPipe(t)
			start := time.Now()
			HandshakeConnContext(handshakeCtxTimeout, nil)(context.Background(), server)

			_, err := client.Read(make([]byte, 1))
			require.ErrorIs(t, err, io.EOF)
			require.Equal(t, handshakeCtxTimeout, time.Since(start))
		})
	})

	t.Run("keeps a finished connection", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			client, server := handshakeCtxPipe(t)
			connCtx := HandshakeConnContext(handshakeCtxTimeout, nil)(context.Background(), server)
			requestCtx, cancel := context.WithCancel(connCtx)
			defer cancel()

			FinishHandshake(requestCtx)
			FinishHandshake(requestCtx)
			time.Sleep(10 * handshakeCtxTimeout)
			handshakeCtxRequireOpen(t, client, server)
		})
	})

	t.Run("chains the existing hook", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			client, server := handshakeCtxPipe(t)
			var hooked stdnet.Conn
			next := func(ctx context.Context, conn stdnet.Conn) context.Context {
				hooked = conn
				return context.WithValue(ctx, handshakeCtxKey{}, "kept")
			}

			ctx := HandshakeConnContext(handshakeCtxTimeout, next)(context.Background(), server)
			require.True(t, hooked == server)
			require.Equal(t, "kept", ctx.Value(handshakeCtxKey{}))

			FinishHandshake(ctx)
			time.Sleep(10 * handshakeCtxTimeout)
			handshakeCtxRequireOpen(t, client, server)
		})
	})

	t.Run("ignores a context without a timer", func(t *testing.T) {
		require.NotPanics(t, func() { FinishHandshake(context.Background()) })
	})
}

func TestSetHandshakeDeadlineExpiresAndClears(t *testing.T) {
	t.Run("expires", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			_, server := handshakeCtxPipe(t)
			start := time.Now()
			SetHandshakeDeadline(server, handshakeCtxTimeout)

			_, err := server.Read(make([]byte, 1))
			require.ErrorIs(t, err, os.ErrDeadlineExceeded)
			require.Equal(t, handshakeCtxTimeout, time.Since(start))
		})
	})

	t.Run("clears", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			client, server := handshakeCtxPipe(t)
			finish := SetHandshakeDeadline(server, handshakeCtxTimeout)
			finish()
			finish()
			time.Sleep(10 * handshakeCtxTimeout)
			handshakeCtxRequireOpen(t, client, server)
		})
	})
}
