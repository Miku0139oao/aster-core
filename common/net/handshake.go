package net

import (
	"context"
	"net"
	"time"
)

const (
	// HandshakeTimeout bounds how long an inbound connection may take to finish
	// its handshake and authentication before it is closed.
	HandshakeTimeout = 15 * time.Second

	// ReadHeaderTimeout bounds how long HTTP based inbounds wait for the headers
	// of one request. Do not pair it with a read or write timeout: streaming
	// transports keep a single request open for the whole session.
	ReadHeaderTimeout = 10 * time.Second
)

// SetHandshakeDeadline arms a read deadline on conn and returns a function that
// removes it. The caller must invoke the returned function once authentication
// has finished and before the connection is handed over for relaying. Calling
// it more than once is safe.
func SetHandshakeDeadline(conn net.Conn, timeout time.Duration) (finish func()) {
	_ = conn.SetReadDeadline(time.Now().Add(timeout))
	return func() {
		_ = conn.SetReadDeadline(time.Time{})
	}
}

type handshakeTimerKey struct{}

// HandshakeConnContext returns a function for the ConnContext hook of an HTTP
// server. Every accepted connection is closed after timeout unless
// FinishHandshake is called with a context derived from the returned one.
// next, when not nil, is the hook the server already used; it is chained.
func HandshakeConnContext(timeout time.Duration, next func(context.Context, net.Conn) context.Context) func(context.Context, net.Conn) context.Context {
	return func(ctx context.Context, conn net.Conn) context.Context {
		if next != nil {
			ctx = next(ctx, conn)
		}
		timer := time.AfterFunc(timeout, func() {
			_ = conn.Close()
		})
		return context.WithValue(ctx, handshakeTimerKey{}, timer)
	}
}

// FinishHandshake stops the timer started by HandshakeConnContext. HTTP
// handlers call it with the request context as their first step. It is a no-op
// for contexts without a timer and safe to call for every request.
func FinishHandshake(ctx context.Context) {
	if timer, ok := ctx.Value(handshakeTimerKey{}).(*time.Timer); ok {
		timer.Stop()
	}
}
