package net

import (
	"encoding/binary"
	"net"
	"sync"
	"sync/atomic"
	"time"
)

// Types of TLS records.
const (
	TLSRecordChangeCipherSpec = 20
	TLSRecordAlert            = 21
	TLSRecordHandshake        = 22
	TLSRecordApplicationData  = 23
)

// TLSRecordMaxPayload is the longest payload that crypto/tls and the libraries
// derived from it read. They reject a record that announces more right away.
const TLSRecordMaxPayload = 16384 + 2048

const (
	tlsRecordHeaderLen    = 5
	tlsRecordMajorVersion = 0x03

	// Limits of crypto/tls that make a server stop waiting for a ClientHello.
	tlsMaxPlaintext     = 16384
	tlsMaxHandshake     = 65536
	tlsMaxIgnoredAlerts = 16

	tlsAlertWarning     = 1
	tlsAlertCloseNotify = 0
)

// clientHelloTimeout is what NewHandleContextListener gives its connections. It
// only differs from HandshakeTimeout in tests.
var clientHelloTimeout = HandshakeTimeout

// TLSRecordHeader is the header in front of the payload of a TLS record.
type TLSRecordHeader [tlsRecordHeaderLen]byte

func (h TLSRecordHeader) Type() byte {
	return h[0]
}

func (h TLSRecordHeader) Version() uint16 {
	return binary.BigEndian.Uint16(h[1:])
}

func (h TLSRecordHeader) PayloadLen() int {
	return int(binary.BigEndian.Uint16(h[3:]))
}

// NotTLSHandshake reports whether header cannot belong to a ClientHello.
func NotTLSHandshake(header TLSRecordHeader) bool {
	return header.Type() != TLSRecordHandshake || header[1] != tlsRecordMajorVersion
}

// ClientHelloRule describes how a handler reads the beginning of a connection. It
// has to match the handler exactly. If the deadline is removed while the handler
// still waits for its peer, the peer can hold the connection forever; if it is
// removed too late, it cuts off a connection that is already being relayed.
//
// The zero value fits a handler that always reads one complete record before it
// does anything else, no matter what the header of the record says.
type ClientHelloRule struct {
	// HeaderEndsWait reports whether the handler does not wait for the payload
	// of a record with this header, because it relays from here on. It may be nil
	// when there are no such headers.
	HeaderEndsWait func(header TLSRecordHeader) bool

	// WholeMessage is set for handlers that run a TLS server derived from
	// crypto/tls. Such a server collects the ClientHello from as many records as
	// it takes and skips warning alerts in between.
	WholeMessage bool
}

// clientHelloProgress follows the beginning of a stream like the handler that
// rule describes.
type clientHelloProgress struct {
	rule ClientHelloRule

	header      TLSRecordHeader // of the current record
	headerRead  int             // header bytes seen so far
	payloadRead int             // payload bytes of the current record seen so far

	// The remaining fields are only used for rules with WholeMessage.
	message       [4]byte // type and 24-bit length of the handshake message
	messageRead   int     // bytes of the message seen so far, in all records
	alert         [2]byte // level and description of the current alert record
	ignoredAlerts int     // alerts since the last handshake record
}

// advance accounts for data, the next bytes of the stream, and reports whether
// the handler has nothing left to wait for. It must not be called again then.
func (p *clientHelloProgress) advance(data []byte) bool {
	for len(data) > 0 {
		if p.headerRead < tlsRecordHeaderLen {
			n := copy(p.header[p.headerRead:], data)
			p.headerRead += n
			data = data[n:]
			if p.headerRead < tlsRecordHeaderLen {
				return false
			}
			if p.rule.HeaderEndsWait != nil && p.rule.HeaderEndsWait(p.header) {
				return true
			}
		}
		n := min(len(data), p.header.PayloadLen()-p.payloadRead)
		p.readPayload(data[:n])
		data = data[n:]
		if p.payloadRead < p.header.PayloadLen() {
			return false
		}
		if p.recordEndsWait() {
			return true
		}
		p.headerRead, p.payloadRead = 0, 0
	}
	return false
}

// readPayload accounts for the next payload bytes of the current record and keeps
// the few that recordEndsWait looks at.
func (p *clientHelloProgress) readPayload(payload []byte) {
	if p.rule.WholeMessage {
		switch p.header.Type() {
		case TLSRecordHandshake:
			if p.messageRead < len(p.message) {
				copy(p.message[p.messageRead:], payload)
			}
			p.messageRead += len(payload)
		case TLSRecordAlert:
			if p.payloadRead < len(p.alert) {
				copy(p.alert[p.payloadRead:], payload)
			}
		}
	}
	p.payloadRead += len(payload)
}

// recordEndsWait reports whether the handler does not wait for another record
// after the current one, which is complete.
func (p *clientHelloProgress) recordEndsWait() bool {
	if !p.rule.WholeMessage {
		return true
	}
	payloadLen := p.header.PayloadLen()
	switch p.header.Type() {
	case TLSRecordHandshake:
		if payloadLen == 0 || payloadLen > tlsMaxPlaintext {
			return true // rejected
		}
		p.ignoredAlerts = 0
		if p.messageRead < len(p.message) {
			return false
		}
		messageLen := int(p.message[1])<<16 | int(p.message[2])<<8 | int(p.message[3])
		return messageLen > tlsMaxHandshake || p.messageRead >= len(p.message)+messageLen
	case TLSRecordAlert:
		if payloadLen != len(p.alert) || p.alert[0] != tlsAlertWarning || p.alert[1] == tlsAlertCloseNotify {
			return true // ends the handshake
		}
		p.ignoredAlerts++
		return p.ignoredAlerts > tlsMaxIgnoredAlerts
	default:
		return true // unexpected before the handshake has finished
	}
}

var (
	_ ReaderWithUpstream = (*clientHelloConn)(nil)
	_ WriterWithUpstream = (*clientHelloConn)(nil)
	_ WithUpstream       = (*clientHelloConn)(nil)
)

// clientHelloConn bounds how long a peer may take to send its ClientHello. The
// camouflage handlers relay unauthenticated peers to a real website from inside
// their libraries, without telling anyone that the handshake is over, so the read
// deadline has to go away by itself: it is removed as soon as the handler has
// received everything it waits for before it answers or relays. What that is
// differs between the handlers and is described by a ClientHelloRule.
//
// Reads are only counted, never buffered or extended, which keeps the wrapper
// transparent to relays and to code that looks for the underlying connection.
type clientHelloConn struct {
	net.Conn

	// finished reports that this wrapper no longer owns the read deadline. It
	// is only set with mu held, so that removing the deadline cannot overwrite
	// one that was set by the user of the connection.
	finished atomic.Bool

	mu            sync.Mutex
	clearDeadline func()
	progress      clientHelloProgress
}

func newClientHelloConn(conn net.Conn, timeout time.Duration, rule ClientHelloRule) *clientHelloConn {
	return &clientHelloConn{
		Conn:          conn,
		clearDeadline: SetHandshakeDeadline(conn, timeout),
		progress:      clientHelloProgress{rule: rule},
	}
}

func (c *clientHelloConn) Read(p []byte) (int, error) {
	n, err := c.Conn.Read(p)
	if n > 0 && !c.finished.Load() {
		c.observe(p[:n])
	}
	return n, err
}

// SetDeadline hands the read deadline over to the caller.
func (c *clientHelloConn) SetDeadline(t time.Time) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.finished.Store(true)
	return c.Conn.SetDeadline(t)
}

// SetReadDeadline hands the read deadline over to the caller.
func (c *clientHelloConn) SetReadDeadline(t time.Time) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.finished.Store(true)
	return c.Conn.SetReadDeadline(t)
}

// finish removes the deadline unless that already happened or the user of the
// connection has set one of its own.
func (c *clientHelloConn) finish() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.finishLocked()
}

func (c *clientHelloConn) finishLocked() {
	if c.finished.Load() {
		return
	}
	c.clearDeadline()
	c.finished.Store(true)
}

func (c *clientHelloConn) observe(p []byte) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.finished.Load() && c.progress.advance(p) {
		c.finishLocked()
	}
}

// CloseWrite half-closes the underlying connection, or closes it when it cannot
// be half-closed.
func (c *clientHelloConn) CloseWrite() error {
	return closeWrite(c.Conn)
}

func (c *clientHelloConn) Upstream() any {
	return c.Conn
}

// ReaderReplaceable reports whether reads may bypass this wrapper. As long as the
// deadline is in place they have to be counted.
func (c *clientHelloConn) ReaderReplaceable() bool {
	return c.finished.Load()
}

func (c *clientHelloConn) WriterReplaceable() bool {
	return true
}
