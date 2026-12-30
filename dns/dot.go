package dns

import (
	"context"
	"encoding/binary"
	"fmt"
	"io"
	"net"
	"runtime"
	"sync"
	"time"

	"github.com/Miku0139oao/aster-core/common/contextutils"
	"github.com/Miku0139oao/aster-core/common/deque"
	"github.com/Miku0139oao/aster-core/common/pool"
	"github.com/Miku0139oao/aster-core/component/ca"
	"github.com/Miku0139oao/aster-core/component/resolver"
	C "github.com/Miku0139oao/aster-core/constant"

	"github.com/metacubex/tls"
	D "github.com/miekg/dns"
)

const maxOldDotConns = 8

var (
	// dotConnExchangeTimeout bounds one query on a freshly dialed connection.
	dotConnExchangeTimeout = 5 * time.Second
	// dotReusedConnTimeout bounds a query on a pooled connection before it is
	// treated as stale; a half-open connection after WAN idle/re-dial must not
	// consume the caller's entire DNS deadline before a fresh dial is tried.
	dotReusedConnTimeout = 2 * time.Second
	// maxDotConnIdle drops pooled connections that sat unused this long so a
	// router that was idle overnight never hands out a dead socket first.
	maxDotConnIdle = 30 * time.Second
)

type dotConn struct {
	conn     net.Conn
	lastUsed time.Time
}

type dnsOverTLS struct {
	port           string
	host           string
	dialer         *dnsDialer
	skipCertVerify bool
	nameCertVerify string
	disableReuse   bool
	dialFunc       func(context.Context) (net.Conn, error) // test seam; nil uses dialContext

	access      sync.Mutex
	closed      bool
	connections deque.Deque[*dotConn] // LIFO, each serves one query at a time

	// Connections shared by concurrent queries, see dot_mux.go.
	muxConns        []*dotMuxConn
	muxDial         *dotMuxDial // dial in progress, nil if there is none
	muxRejects      int         // shared connections in a row the server refused to share
	serialOnlyUntil time.Time   // until then no connection is shared
}

var _ dnsClient = (*dnsOverTLS)(nil)

// Address implements dnsClient
func (t *dnsOverTLS) Address() string {
	return fmt.Sprintf("tls://%s", net.JoinHostPort(t.host, t.port))
}

func (t *dnsOverTLS) ExchangeContext(ctx context.Context, m *D.Msg) (*D.Msg, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	t.access.Lock()
	if t.closed {
		t.access.Unlock()
		return nil, net.ErrClosed
	}
	var pooled net.Conn
	if !t.disableReuse {
		pooled = t.popPooledLocked()
	}
	shared := pooled == nil && !t.disableReuse && !t.serialOnlyLocked()
	t.access.Unlock()

	if shared {
		return t.exchangeMux(ctx, m)
	}
	return t.exchangeExclusive(ctx, m, pooled)
}

// exchangeExclusive answers m on a connection that serves no other query in the
// meantime: conn, which was taken from the pool, or a new one if conn is nil.
func (t *dnsOverTLS) exchangeExclusive(ctx context.Context, m *D.Msg, conn net.Conn) (*D.Msg, error) {
	isOldConn := conn != nil
	for { // retry loop; only retry when reusing old conn
		if conn == nil {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			if t.isClosed() {
				return nil, net.ErrClosed
			}
			var err error
			conn, err = t.dial(ctx)
			if err != nil {
				if ctx.Err() != nil {
					return nil, ctx.Err()
				}
				if t.isClosed() {
					return nil, net.ErrClosed
				}
				return nil, err
			}
			if t.isClosed() {
				_ = conn.Close()
				return nil, net.ErrClosed
			}
		}

		exchangeTimeout := dotConnExchangeTimeout
		if isOldConn {
			exchangeTimeout = reusedDotTimeout(ctx)
		}
		msg, err := exchangeLengthPrefixedConnContext(ctx, conn, m, exchangeTimeout)
		if err != nil {
			_ = conn.Close()
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			if t.isClosed() {
				return nil, net.ErrClosed
			}
			if isOldConn { // stale pooled connection: dial fresh and retry once
				conn, isOldConn = nil, false
				continue
			}
			return nil, err
		}

		if ctx.Err() != nil {
			_ = conn.Close()
			return nil, ctx.Err()
		}

		if t.disableReuse {
			_ = conn.Close()
			return msg, nil
		}

		t.access.Lock()
		if t.closed {
			t.access.Unlock()
			_ = conn.Close()
			return msg, nil
		}
		if t.connections.Len() >= maxOldDotConns {
			oldConn := t.connections.PopFront()
			if oldConn != nil && oldConn.conn != nil {
				go oldConn.conn.Close() // close in a new goroutine, not blocking the current task
			}
		}
		t.connections.PushBack(&dotConn{conn: conn, lastUsed: time.Now()})
		t.access.Unlock()
		return msg, nil
	}
}

// popPooledLocked takes the most recently used pooled connection, and closes
// those that were idle for too long. It returns nil if none is left.
func (t *dnsOverTLS) popPooledLocked() net.Conn {
	for t.connections.Len() > 0 {
		pooled := t.connections.PopBack()
		if pooled == nil || pooled.conn == nil {
			continue
		}
		if time.Since(pooled.lastUsed) > maxDotConnIdle {
			_ = pooled.conn.Close()
			continue
		}
		return pooled.conn
	}
	return nil
}

func (t *dnsOverTLS) isClosed() bool {
	t.access.Lock()
	defer t.access.Unlock()
	return t.closed
}

func (t *dnsOverTLS) dial(ctx context.Context) (net.Conn, error) {
	if t.dialFunc != nil {
		return t.dialFunc(ctx)
	}
	return t.dialContext(ctx)
}

// reusedDotTimeout returns how long a query waits on a connection that was
// established earlier. It leaves at least half of a caller-imposed deadline for
// a fresh dial if that connection turns out to be half-open.
func reusedDotTimeout(ctx context.Context) time.Duration {
	timeout := dotReusedConnTimeout
	if deadline, ok := ctx.Deadline(); ok {
		if remaining := time.Until(deadline); remaining > 0 && remaining/2 < timeout {
			timeout = remaining / 2
		}
	}
	if timeout <= 0 {
		timeout = time.Millisecond
	}
	return timeout
}

// exchangeLengthPrefixedConn is a Background wrapper around
// exchangeLengthPrefixedConnContext for identical-source helper benches/tests.
func exchangeLengthPrefixedConn(conn net.Conn, m *D.Msg, timeout time.Duration) (*D.Msg, error) {
	return exchangeLengthPrefixedConnContext(context.Background(), conn, m, timeout)
}

func exchangeLengthPrefixedConnContext(ctx context.Context, conn net.Conn, m *D.Msg, timeout time.Duration) (*D.Msg, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	applyDeadline := timeout > 0
	if deadline, ok := ctx.Deadline(); ok {
		d := time.Until(deadline)
		if d <= 0 {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			return nil, context.DeadlineExceeded
		}
		if !applyDeadline || d < timeout {
			timeout = d
			applyDeadline = true
		}
	}

	// Install the exchange deadline before AfterFunc so a late cancel cannot
	// race with the initial SetDeadline and leave a now-deadline on a reused conn.
	if applyDeadline {
		if err := conn.SetDeadline(time.Now().Add(timeout)); err != nil {
			return nil, err
		}
	}

	// Background (Done()==nil) must not allocate AfterFunc/callbackDone, and
	// timeout=0 must not touch a pre-existing deadline. Only cancelable ctx
	// installs a wakeup callback; join it before clearing the deadline.
	if ctx.Done() != nil {
		callbackDone := make(chan struct{})
		stop := contextutils.AfterFunc(ctx, func() {
			defer close(callbackDone)
			_ = conn.SetDeadline(time.Now()) // cancel any read or write operation on this conn
		})
		defer func() {
			// Stop does not join an already-running callback. Wait before clearing
			// the deadline so a late SetDeadline(now) cannot poison the next borrower.
			if !stop() {
				<-callbackDone
			}
			_ = conn.SetDeadline(time.Time{})
		}()
	} else if applyDeadline {
		defer conn.SetDeadline(time.Time{})
	}

	buf := pool.Get(2 + MaxMsgSize)
	defer pool.Put(buf)

	packed, err := packMsg(m, buf[2:])
	if err != nil {
		return nil, errWithCtx(ctx, err)
	}
	if err = putLengthPrefixed(buf, packed); err != nil {
		return nil, errWithCtx(ctx, err)
	}
	if _, err = conn.Write(buf[:2+len(packed)]); err != nil {
		return nil, errWithCtx(ctx, err)
	}

	if _, err = io.ReadFull(conn, buf[:2]); err != nil {
		return nil, errWithCtx(ctx, err)
	}
	respLen := binary.BigEndian.Uint16(buf[:2])
	if respLen == 0 {
		return nil, errWithCtx(ctx, fmt.Errorf("received empty DNS response"))
	}
	if int(respLen) > MaxMsgSize {
		return nil, errWithCtx(ctx, fmt.Errorf("received response that is too large: %d > %d", respLen, MaxMsgSize))
	}
	if _, err = io.ReadFull(conn, buf[:respLen]); err != nil {
		return nil, errWithCtx(ctx, err)
	}

	resp := new(D.Msg)
	if err = resp.Unpack(buf[:respLen]); err != nil {
		return nil, errWithCtx(ctx, err)
	}
	if resp.Id != m.Id {
		return resp, D.ErrId
	}
	return resp, nil
}

func errWithCtx(ctx context.Context, err error) error {
	if ctxErr := ctx.Err(); ctxErr != nil {
		return ctxErr
	}
	return err
}

func (t *dnsOverTLS) dialContext(ctx context.Context) (net.Conn, error) {
	conn, err := t.dialer.DialContext(ctx, "tcp", net.JoinHostPort(t.host, t.port))
	if err != nil {
		return nil, err
	}

	tlsConfig, err := ca.GetTLSConfig(ca.Option{
		TLSConfig: &tls.Config{
			ServerName:         t.host,
			InsecureSkipVerify: t.skipCertVerify,
		},
		NameCertVerify: t.nameCertVerify,
	})
	if err != nil {
		_ = conn.Close()
		return nil, err
	}
	tlsConn := tls.Client(conn, tlsConfig)
	if err = tlsConn.HandshakeContext(ctx); err != nil {
		_ = conn.Close()
		return nil, err
	}
	conn = tlsConn

	return conn, nil
}

func (t *dnsOverTLS) ResetConnection() {
	t.access.Lock()
	t.closeMuxLocked(errDotMuxReset)
	t.drainConnsLocked()
	t.access.Unlock()
}

func (t *dnsOverTLS) Close() error {
	runtime.SetFinalizer(t, nil)
	t.access.Lock()
	t.closed = true
	t.closeMuxLocked(net.ErrClosed)
	t.drainConnsLocked()
	t.access.Unlock()
	return nil
}

func (t *dnsOverTLS) drainConnsLocked() {
	if t.disableReuse {
		return
	}
	for t.connections.Len() > 0 {
		oldConn := t.connections.PopFront()
		if oldConn != nil && oldConn.conn != nil {
			go oldConn.conn.Close() // close in a new goroutine, not blocking the current task
		}
	}
}

func newDoTClient(addr string, resolver resolver.Resolver, params map[string]string, proxyAdapter C.ProxyAdapter, proxyName string) *dnsOverTLS {
	host, port, _ := net.SplitHostPort(addr)
	c := &dnsOverTLS{
		port:   port,
		host:   host,
		dialer: newDNSDialer(resolver, proxyAdapter, proxyName),
	}
	c.connections.SetBaseCap(maxOldDotConns)
	if params["skip-cert-verify"] == "true" {
		c.skipCertVerify = true
	}
	c.nameCertVerify = params["name-cert-verify"]
	if params["disable-reuse"] == "true" {
		c.disableReuse = true
	}
	runtime.SetFinalizer(c, (*dnsOverTLS).Close)
	return c
}
