package dns

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"runtime"
	"strconv"
	"sync"
	"time"

	"github.com/Miku0139oao/aster-core/common/contextutils"
	"github.com/Miku0139oao/aster-core/common/pool"
	"github.com/Miku0139oao/aster-core/component/ca"
	"github.com/Miku0139oao/aster-core/component/resolver"
	C "github.com/Miku0139oao/aster-core/constant"
	"github.com/Miku0139oao/aster-core/log"

	"github.com/metacubex/quic-go"
	"github.com/metacubex/tls"
	D "github.com/miekg/dns"
)

const NextProtoDQ = "doq"
const (
	// QUICCodeNoError is used when the connection or stream needs to be closed,
	// but there is no error to signal.
	QUICCodeNoError = quic.ApplicationErrorCode(0)
	// QUICCodeInternalError signals that the DoQ implementation encountered
	// an internal error and is incapable of pursuing the transaction or the
	// connection.
	QUICCodeInternalError = quic.ApplicationErrorCode(1)
	// QUICKeepAlivePeriod is the value that we pass to *quic.Config and that
	// controls the period with with keep-alive frames are being sent to the
	// connection. We set it to 20s as it would be in the quic-go@v0.27.1 with
	// KeepAlive field set to true This value is specified in
	// https://pkg.go.dev/github.com/metacubex/quic-go/internal/protocol#MaxKeepAliveInterval.
	//
	// TODO(ameshkov):  Consider making it configurable.
	QUICKeepAlivePeriod = time.Second * 20
	DefaultTimeout      = time.Second * 5
)

// dnsOverQUIC is a struct that implements the Upstream interface for the
// DNS-over-QUIC protocol (spec: https://www.rfc-editor.org/rfc/rfc9250.html).
type dnsOverQUIC struct {
	// quicConfig is the QUIC configuration that is used for establishing
	// connections to the upstream.  This configuration includes the TokenStore
	// that needs to be stored for the lifetime of dnsOverQUIC since we can
	// re-create the connection.
	quicConfig      *quic.Config
	quicConfigGuard sync.Mutex

	// conn is the current active QUIC connection.  It can be closed and
	// re-opened when needed.
	conn   *quic.Conn
	connMu sync.RWMutex
	closed bool

	addr           string
	dialer         *dnsDialer
	skipCertVerify bool
	nameCertVerify string
}

// type check
var _ dnsClient = (*dnsOverQUIC)(nil)

// newDoQ returns the DNS-over-QUIC Upstream.
func newDoQ(addr string, resolver resolver.Resolver, params map[string]string, proxyAdapter C.ProxyAdapter, proxyName string) *dnsOverQUIC {
	doq := &dnsOverQUIC{
		addr:   addr,
		dialer: newDNSDialer(resolver, proxyAdapter, proxyName),
		quicConfig: &quic.Config{
			KeepAlivePeriod: QUICKeepAlivePeriod,
			TokenStore:      newQUICTokenStore(),
		},
	}

	if params["skip-cert-verify"] == "true" {
		doq.skipCertVerify = true
	}
	doq.nameCertVerify = params["name-cert-verify"]

	runtime.SetFinalizer(doq, (*dnsOverQUIC).Close)
	return doq
}

// Address implements the Upstream interface for *dnsOverQUIC.
func (doq *dnsOverQUIC) Address() string { return doq.addr }

func (doq *dnsOverQUIC) ExchangeContext(ctx context.Context, m *D.Msg) (msg *D.Msg, err error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	// When sending queries over a QUIC connection, the DNS Message ID MUST be
	// set to zero. Zero it in the packed wire buffer so the caller's Msg is not
	// copied or mutated.
	origID := m.Id

	// Check if there was already an active conn before sending the request.
	// We'll only attempt to re-connect if there was one.
	hasConnection := doq.hasConnection()

	// Make the first attempt to send the DNS query.
	var observed *quic.Conn
	msg, observed, err = doq.exchangeQUIC(ctx, m)

	// Make up to 2 attempts to re-open the QUIC connection and send the request
	// again.  There are several cases where this workaround is necessary to
	// make DoQ usable.  We need to make 2 attempts in the case when the
	// connection was closed (due to inactivity for example) AND the server
	// refuses to open a 0-RTT connection.
	for i := 0; hasConnection && doq.shouldRetry(err) && ctx.Err() == nil && i < 2; i++ {
		log.Debugln("re-creating the QUIC connection and retrying due to %v", err)

		// Close the active connection to make sure we'll try to re-connect.
		doq.closeConnWithError(observed, err)

		// Retry sending the request.
		msg, observed, err = doq.exchangeQUIC(ctx, m)
	}

	if err != nil && ctx.Err() == nil && !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded) && isQUICConnectionError(err, observed) {
		// A real connection-level failure: close the connection that observed
		// it (only if it is still the active one) so the next query reconnects.
		// Caller cancellation/timeout only aborts this query's stream, and a
		// stream-scoped failure (server reset, empty/malformed response) does
		// not mean the shared connection is dead; closing it here would
		// disrupt sibling queries.
		doq.closeConnWithError(observed, err)
	}

	if msg != nil {
		msg.Id = origID
	}
	return msg, err
}

// Close implements the Upstream interface for *dnsOverQUIC.
func (doq *dnsOverQUIC) Close() (err error) {
	doq.connMu.Lock()
	defer doq.connMu.Unlock()

	runtime.SetFinalizer(doq, nil)
	doq.closed = true

	if doq.conn != nil {
		err = doq.conn.CloseWithError(QUICCodeNoError, "")
		doq.conn = nil
	}

	return err
}

func (doq *dnsOverQUIC) ResetConnection() {
	doq.connMu.Lock()
	conn := doq.conn
	doq.connMu.Unlock()
	if conn != nil {
		doq.closeConnWithError(conn, nil)
	}
}

// exchangeQUIC attempts to open a QUIC connection, send the DNS message
// through it and return the response it got from the server. It also returns
// the connection used for the exchange (when one was observed) so callers can
// close it only if it is still the active connection.
func (doq *dnsOverQUIC) exchangeQUIC(ctx context.Context, msg *D.Msg) (resp *D.Msg, observed *quic.Conn, err error) {
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	// All DNS messages (queries and responses) sent over DoQ connections MUST
	// be encoded as a 2-octet length field followed by the message content as
	// specified in [RFC1035].
	// Note: we do not support receiving multiple messages over a single connection.
	buf := pool.Get(2 + MaxMsgSize)
	defer pool.Put(buf)

	for attempt := 0; ; attempt++ {
		// Re-pack per attempt because reading the response reuses buf.
		packed, _, packErr := packDNSQueryID0(msg, buf[2:])
		if packErr != nil {
			return nil, nil, fmt.Errorf("failed to pack DNS message for DoQ: %w", packErr)
		}
		if len(packed) > MaxMsgSize {
			return nil, nil, fmt.Errorf("DNS message is too large: %d > %d", len(packed), MaxMsgSize)
		}
		if putErr := putLengthPrefixed(buf, packed); putErr != nil {
			return nil, nil, putErr
		}

		var conn *quic.Conn
		conn, err = doq.getConnection(ctx, true)
		if err != nil {
			return nil, nil, err
		}

		resp, conn, err = doq.exchangeStream(ctx, conn, buf, 2+len(packed))
		observed = conn
		if err == nil {
			return resp, observed, nil
		}

		// A stream-scoped failure (server reset one stream, empty/truncated or
		// malformed reply) does not mean the shared connection is dead: retry
		// once on a new stream instead of closing it for sibling queries.
		if attempt == 0 && ctx.Err() == nil && !isQUICConnectionError(err, conn) {
			log.Debugln("retrying DoQ query on a new stream due to %v", err)
			continue
		}

		return nil, observed, err
	}
}

// exchangeStream opens a new stream on conn (reconnecting first if conn turns
// out to be stale), sends the length-prefixed query in buf[:payloadLen] and
// reads one length-prefixed response into buf. It returns the connection that
// actually served the attempt.
func (doq *dnsOverQUIC) exchangeStream(ctx context.Context, conn *quic.Conn, buf []byte, payloadLen int) (resp *D.Msg, observed *quic.Conn, err error) {
	stream, conn, err := doq.openStream(ctx, conn)
	if err != nil {
		return nil, conn, err
	}
	observed = conn
	defer func() {
		if err != nil {
			// Release this query's stream without touching sibling streams on
			// the shared connection.
			stream.CancelRead(0)
			stream.CancelWrite(0)
		}
	}()

	stop := contextutils.AfterFunc(ctx, func() {
		_ = stream.SetDeadline(time.Now()) // cancel any read or write operation on this stream
	})
	defer stop()

	_, err = stream.Write(buf[:payloadLen])
	if err != nil {
		return nil, observed, fmt.Errorf("failed to write to a QUIC stream: %w", err)
	}

	// The client MUST send the DNS query over the selected stream, and MUST
	// indicate through the STREAM FIN mechanism that no further data will
	// be sent on that stream. Note, that stream.Close() closes the
	// write-direction of the stream, but does not prevent reading from it.
	_ = stream.Close()

	// -- reading the response ---
	_, err = io.ReadFull(stream, buf[:2])
	if err != nil {
		return nil, observed, fmt.Errorf("reading response length from %s: %w", doq.Address(), err)
	}
	respLen := binary.BigEndian.Uint16(buf[:2])
	if respLen == 0 {
		return nil, observed, fmt.Errorf("received empty response from %s", doq.Address())
	}
	if respLen > MaxMsgSize {
		return nil, observed, fmt.Errorf("received response that is too large: %d > %d", respLen, MaxMsgSize)
	}

	_, err = io.ReadFull(stream, buf[:respLen])
	if err != nil {
		return nil, observed, fmt.Errorf("reading response from %s: %w", doq.Address(), err)
	}

	resp = new(D.Msg)
	err = resp.Unpack(buf[:respLen])
	if err != nil {
		return nil, observed, fmt.Errorf("unpacking response from %s: %w", doq.Address(), err)
	}
	// RFC 9250: the DNS message ID MUST be zero on DoQ messages.
	if resp.Id != 0 {
		return nil, observed, D.ErrId
	}

	return resp, observed, nil
}

// shouldRetry checks what error we received and decides whether it is required
// to re-open the connection and retry sending the request.
func (doq *dnsOverQUIC) shouldRetry(err error) (ok bool) {
	return isQUICRetryError(err)
}

// getConnection opens or returns an existing *quic.Conn. useCached
// argument controls whether we should try to use the existing cached
// connection.  If it is false, we will forcibly create a new connection and
// close the existing one if needed.
func (doq *dnsOverQUIC) getConnection(ctx context.Context, useCached bool) (*quic.Conn, error) {
	return doq.getConnectionObserved(ctx, useCached, nil)
}

func (doq *dnsOverQUIC) getConnectionObserved(ctx context.Context, useCached bool, observed *quic.Conn) (*quic.Conn, error) {
	if observed == nil {
		doq.connMu.RLock()
		if doq.closed {
			doq.connMu.RUnlock()
			return nil, net.ErrClosed
		}
		observed = doq.conn
		if useCached && observed != nil {
			doq.connMu.RUnlock()
			return observed, nil
		}
		doq.connMu.RUnlock()
	} else {
		doq.connMu.RLock()
		closed := doq.closed
		doq.connMu.RUnlock()
		if closed {
			return nil, net.ErrClosed
		}
	}

	doq.connMu.Lock()
	defer doq.connMu.Unlock()

	if doq.closed {
		return nil, net.ErrClosed
	}
	if doq.conn != nil {
		// Another caller published a NEW conn while we waited for the write
		// lock: reuse that winner even for concurrent useCached=false recreation.
		if useCached || doq.conn != observed {
			return doq.conn, nil
		}
		_ = doq.conn.CloseWithError(QUICCodeNoError, "")
		doq.conn = nil
	}

	conn, err := doq.openConnection(ctx)
	if err != nil {
		return nil, err
	}
	doq.conn = conn
	return conn, nil
}

// hasConnection returns true if there's an active QUIC connection.
func (doq *dnsOverQUIC) hasConnection() (ok bool) {
	doq.connMu.RLock()
	ok = doq.conn != nil
	doq.connMu.RUnlock()
	return
}

// getQUICConfig returns the QUIC config in a thread-safe manner.  Note, that
// this method returns a pointer, it is forbidden to change its properties.
func (doq *dnsOverQUIC) getQUICConfig() (c *quic.Config) {
	doq.quicConfigGuard.Lock()
	defer doq.quicConfigGuard.Unlock()

	return doq.quicConfig
}

// resetQUICConfig re-creates the tokens store as we may need to use a new one
// if we failed to connect.
func (doq *dnsOverQUIC) resetQUICConfig() {
	doq.quicConfigGuard.Lock()
	defer doq.quicConfigGuard.Unlock()

	doq.quicConfig = doq.quicConfig.Clone()
	doq.quicConfig.TokenStore = newQUICTokenStore()
}

// openStream opens a new QUIC stream for the specified connection, returning
// the connection the stream actually belongs to.
func (doq *dnsOverQUIC) openStream(ctx context.Context, conn *quic.Conn) (*quic.Stream, *quic.Conn, error) {
	stream, err := conn.OpenStreamSync(ctx)
	if err == nil {
		return stream, conn, nil
	}

	// A canceled or expired query context says nothing about the health of the
	// shared connection: returning its error must not close conn or attempt a
	// reconnect with the already-ended context.
	if ctxErr := ctx.Err(); ctxErr != nil {
		return nil, conn, ctxErr
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return nil, conn, err
	}

	// We can get here if the old QUIC connection is not valid anymore.  We
	// should try to re-create the connection again in this case. Pass the
	// failed conn as the observed pointer so concurrent recreators reuse a
	// winner instead of closing it.
	newConn, err := doq.getConnectionObserved(ctx, false, conn)
	if err != nil {
		return nil, conn, err
	}
	// Open a new stream.
	stream, err = newConn.OpenStreamSync(ctx)
	if err != nil {
		return nil, newConn, err
	}
	return stream, newConn, nil
}

// openConnection opens a new QUIC connection.
func (doq *dnsOverQUIC) openConnection(ctx context.Context) (quicConn *quic.Conn, err error) {
	// we're using bootstrapped address instead of what's passed to the function
	// it does not create an actual connection, but it helps us determine
	// what IP is actually reachable (when there're v4/v6 addresses).
	rawConn, err := doq.dialer.DialContext(ctx, "udp", doq.addr)
	if err != nil {
		return nil, fmt.Errorf("failed to open a QUIC connection: %w", err)
	}
	addr := rawConn.RemoteAddr().String()
	// It's never actually used
	_ = rawConn.Close()

	ip, port, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, err
	}

	p, err := strconv.Atoi(port)
	if err != nil {
		return nil, err
	}
	udpAddr := net.UDPAddr{IP: net.ParseIP(ip), Port: p}
	packetConn, err := doq.dialer.ListenPacket(ctx, "udp", addr)
	if err != nil {
		return nil, err
	}
	defer func() {
		if quicConn == nil {
			_ = packetConn.Close()
		}
	}()

	host, _, err := net.SplitHostPort(doq.addr)
	if err != nil {
		return nil, err
	}

	tlsConfig, err := ca.GetTLSConfig(ca.Option{
		TLSConfig: &tls.Config{
			ServerName:         host,
			InsecureSkipVerify: doq.skipCertVerify,
			NextProtos: []string{
				NextProtoDQ,
			},
			SessionTicketsDisabled: false,
		},
		NameCertVerify: doq.nameCertVerify,
	})
	if err != nil {
		return nil, err
	}

	transport := quic.Transport{Conn: packetConn}
	transport.SetCreatedConn(true) // auto close conn
	transport.SetSingleUse(true)   // auto close transport
	quicConn, err = transport.Dial(ctx, &udpAddr, tlsConfig, doq.getQUICConfig())
	if err != nil {
		return nil, fmt.Errorf("opening quic connection to %s: %w", doq.addr, err)
	}

	return quicConn, nil
}

// closeConnWithError closes the active connection with error to make sure that
// new queries were processed in another connection.  We can do that in the case
// of a fatal error. The connection is closed only if observed is non-nil and
// still the active one, so a delayed failure from a stale query cannot tear
// down a newer healthy connection.
func (doq *dnsOverQUIC) closeConnWithError(observed *quic.Conn, err error) {
	doq.connMu.Lock()
	defer doq.connMu.Unlock()

	if doq.conn == nil || observed == nil || doq.conn != observed {
		// Do nothing, there's no matching active conn anyways.
		return
	}

	code := QUICCodeNoError
	if err != nil {
		code = QUICCodeInternalError
	}

	if errors.Is(err, quic.Err0RTTRejected) {
		// Reset the TokenStore only if 0-RTT was rejected.
		doq.resetQUICConfig()
	}

	err = doq.conn.CloseWithError(code, "")
	if err != nil {
		log.Errorln("failed to close the conn: %v", err)
	}
	doq.conn = nil
}

// newQUICTokenStore creates a new quic.TokenStore that is necessary to have
// in order to benefit from 0-RTT.
func newQUICTokenStore() (s quic.TokenStore) {
	// You can read more on address validation here:
	// https://datatracker.ietf.org/doc/html/rfc9000#section-8.1
	// Setting maxOrigins to 1 and tokensPerOrigin to 10 assuming that this is
	// more than enough for the way we use it (one connection per upstream).
	return quic.NewLRUTokenStore(1, 10)
}

// isQUICConnectionError reports whether err means the shared QUIC connection
// (rather than just this query's stream) is unusable and should be closed and
// re-established. Stream-level failures such as *quic.StreamError, truncated
// or empty replies and unpack errors leave the connection intact.
func isQUICConnectionError(err error, conn *quic.Conn) bool {
	if err == nil {
		return false
	}
	var streamErr *quic.StreamError
	if errors.As(err, &streamErr) {
		return false
	}
	var (
		appErr       *quic.ApplicationError
		transportErr *quic.TransportError
		idleErr      *quic.IdleTimeoutError
		resetErr     *quic.StatelessResetError
	)
	if errors.As(err, &appErr) ||
		errors.As(err, &transportErr) ||
		errors.As(err, &idleErr) ||
		errors.As(err, &resetErr) ||
		errors.Is(err, quic.Err0RTTRejected) ||
		errors.Is(err, net.ErrClosed) {
		return true
	}
	return conn != nil && conn.Context().Err() != nil
}

// isQUICRetryError checks the error and determines whether it may signal that
// we should re-create the QUIC connection.  This requirement is caused by
// quic-go issues, see the comments inside this function.
// TODO(ameshkov): re-test when updating quic-go.
func isQUICRetryError(err error) (ok bool) {
	var qAppErr *quic.ApplicationError
	if errors.As(err, &qAppErr) && qAppErr.ErrorCode == 0 {
		// This error is often returned when the server has been restarted,
		// and we try to use the same connection on the client-side. It seems,
		// that the old connections aren't closed immediately on the server-side
		// and that's why one can run into this.
		// In addition to that, quic-go HTTP3 client implementation does not
		// clean up dead connections (this one is specific to DoH3 upstream):
		// https://github.com/metacubex/quic-go/issues/765
		return true
	}

	var qIdleErr *quic.IdleTimeoutError
	if errors.As(err, &qIdleErr) {
		// This error means that the connection was closed due to being idle.
		// In this case we should forcibly re-create the QUIC connection.
		// Reproducing is rather simple, stop the server and wait for 30 seconds
		// then try to send another request via the same upstream.
		return true
	}

	var resetErr *quic.StatelessResetError
	if errors.As(err, &resetErr) {
		// A stateless reset is sent when a server receives a QUIC packet that
		// it doesn't know how to decrypt.  For instance, it may happen when
		// the server was recently rebooted.  We should reconnect and try again
		// in this case.
		return true
	}

	var qTransportError *quic.TransportError
	if errors.As(err, &qTransportError) && qTransportError.ErrorCode == quic.NoError {
		// A transport error with the NO_ERROR error code could be sent by the
		// server when it considers that it's time to close the connection.
		// For example, Google DNS eventually closes an active connection with
		// the NO_ERROR code and "Connection max age expired" message:
		// https://github.com/AdguardTeam/dnsproxy/issues/283
		return true
	}

	if errors.Is(err, quic.Err0RTTRejected) {
		// This error happens when we try to establish a 0-RTT connection with
		// a token the server is no more aware of.  This can be reproduced by
		// restarting the QUIC server (it will clear its tokens cache).  The
		// next connection attempt will return this error until the client's
		// tokens cache is purged.
		return true
	}

	return false
}
