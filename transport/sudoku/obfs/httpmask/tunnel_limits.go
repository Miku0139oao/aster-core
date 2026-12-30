package httpmask

import (
	"errors"
	"time"
)

const (
	// maxTunnelSessions bounds the stream and poll sessions one TunnelServer
	// keeps. Requests for a new session are answered with 503 beyond it.
	maxTunnelSessions = 4096

	// uploadBodyTimeout bounds how long the body of one upload request may take
	// to arrive. It has to be longer than splitRequestTimeout, which limits one
	// request of the client, otherwise a slow upload that still makes progress
	// would time out and be sent again forever.
	uploadBodyTimeout = 75 * time.Second

	// handshakeSessionTTL is how long a session may exist without having finished
	// its handshake. It has to be longer than the handshake timeout of tunneled
	// connections, otherwise the session disappears before the handshake can
	// report its own error.
	handshakeSessionTTL = 20 * time.Second

	// handshakeSessionGrace is added to a configured handshake timeout for the
	// same reason.
	handshakeSessionGrace = 5 * time.Second
)

var errTooManySessions = errors.New("too many tunnel sessions")

// HandshakeAborter is implemented by the connections HandleConn returns for
// stream and poll sessions. AbortHandshake removes the session at once instead
// of waiting for its TTL. Call it only when the protocol handshake failed and
// the connection is not relayed to a fallback; a regular Close must leave the
// session in place because the client may still be pulling buffered data. It is
// safe to call more than once.
type HandshakeAborter interface {
	AbortHandshake()
}

var (
	_ HandshakeAborter = (*tunnelSessionConn)(nil)
	_ HandshakeAborter = (*earlyHandshakeConn)(nil)
)

// tunnelSessionConn is the application end of a stream or poll session whose
// handshake still has to run. Everything but AbortHandshake is the pipe itself.
type tunnelSessionConn struct {
	*halfPipeConn
	abort func()
}

func (c *tunnelSessionConn) AbortHandshake() { c.abort() }

// handshakeTTLFor returns how long a session may stay without a finished
// handshake when the handshake itself is limited to timeout.
func handshakeTTLFor(timeout time.Duration) time.Duration {
	return max(handshakeSessionTTL, timeout+handshakeSessionGrace)
}
