package openvpn

import (
	"bytes"
	"context"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/metacubex/tls"
	"golang.org/x/sync/semaphore"
)

const (
	ControlRetransmitDelay = time.Second

	// renegotiateTimeout is the maximum time allowed for a TLS renegotiation
	// (rekey) cycle. OpenVPN servers typically rekey every hour; the
	// renegotiation itself should complete in seconds.
	renegotiateTimeout = 30 * time.Second

	// tokenPushReadTimeout is how long a rekey waits for a new auth token after
	// the new keys are in use. Most servers do not send one.
	tokenPushReadTimeout = 300 * time.Millisecond
)

type Client struct {
	config *ClientConfig
	mux    *PacketMux

	control *ControlChannel
	// controlConn carries the TLS session of the current key epoch.
	controlConn *ControlConn
	// tlsConn is the TLS session of the current key epoch. Close reads it while
	// the control goroutine may be replacing it.
	tlsConn atomic.Pointer[tls.Conn]

	// data is the data channel of the newest key epoch. retiring is the one it
	// replaced: it decrypts packets until retiringExpiry and may still encrypt
	// them until retiringSendUntil. dataLock protects the four fields, since a
	// rekey replaces them together.
	data              *DataChannel
	retiring          *DataChannel
	retiringExpiry    time.Time
	retiringSendUntil time.Time
	dataLock          sync.RWMutex

	// push is the reply of the initial handshake. Rekeys reuse it, because a
	// server sends the tunnel options only once. Only the goroutine running the
	// key exchange uses it.
	push *PushReply

	// authUser and authPass are the credentials of the next key exchange. They
	// start as the configured ones, and an auth token from the server replaces
	// them. Only the goroutine running the key exchange uses them.
	authUser string
	authPass string

	// controlEstablishedAt is when the server's key method 2 record of the
	// current TLS session was read. AUTH_PENDING timeouts count from it. Only
	// the goroutine running the key exchange uses it.
	controlEstablishedAt time.Time
	// leftoverTLS is TLS plaintext read past the last parsed control message.
	// Only the goroutine running the key exchange uses it.
	leftoverTLS []byte

	// negotiatedCipher is the data channel cipher selected during the most
	// recent key exchange.
	negotiatedCipher string

	// rekeyTimeout bounds one rekey, from the server's soft reset to the new
	// data channel.
	rekeyTimeout time.Duration
	// lastRekeyErr is why the control goroutine closed the link.
	lastRekeyErr atomic.Pointer[error]

	runCtx context.Context
	cancel context.CancelFunc

	writeSem *semaphore.Weighted

	lastSendNano    atomic.Int64
	lastReceiveNano atomic.Int64
}

func NewClient(config *ClientConfig, io PacketIO) (*Client, error) {
	if config == nil {
		return nil, errors.New("nil openvpn client config")
	}
	if io == nil {
		return nil, errors.New("nil openvpn packet io")
	}
	var crypt ControlCryptor
	if len(config.TLSCryptV2Key) > 0 || len(config.TLSCryptV2WrappedKey) > 0 {
		var err error
		crypt, err = NewTLSCryptV2(config.TLSCryptV2Key, config.TLSCryptV2WrappedKey)
		if err != nil {
			return nil, err
		}
	} else if len(config.TLSCryptKey) > 0 {
		var err error
		crypt, err = NewTLSCrypt(config.TLSCryptKey, true)
		if err != nil {
			return nil, err
		}
	} else if len(config.TLSAuthKey) > 0 {
		var err error
		crypt, err = NewTLSAuth(config.TLSAuthKey, config.KeyDirection, config.Auth)
		if err != nil {
			return nil, err
		}
	}
	local, err := NewSessionID()
	if err != nil {
		return nil, err
	}
	runCtx, cancel := context.WithCancel(context.Background())
	mux := NewPacketMux(io)
	go mux.Run(runCtx)
	control := NewControlChannel(mux, crypt, local)
	client := &Client{
		config:       config,
		mux:          mux,
		control:      control,
		controlConn:  NewControlConn(control),
		authUser:     strings.TrimSpace(config.Username),
		authPass:     config.Password,
		rekeyTimeout: renegotiateTimeout,
		runCtx:       runCtx,
		cancel:       cancel,
		writeSem:     semaphore.NewWeighted(1),
	}
	client.markSend()
	client.markReceive()
	return client, nil
}

func (c *Client) Handshake(ctx context.Context) (*PushReply, error) {
	if c == nil {
		return nil, errors.New("nil openvpn client")
	}
	if err := c.control.SendReset(ctx); err != nil {
		return nil, fmt.Errorf("send hard reset: %w", err)
	}
	if err := c.waitServerReset(ctx); err != nil {
		return nil, err
	}
	if err := c.negotiateEpoch(ctx, time.Now()); err != nil {
		return nil, err
	}
	push := c.push
	go c.watchControl()
	return push, nil
}

// negotiateEpoch opens a new TLS session for the current key epoch and runs the
// key exchange on it. resetAt is when the epoch started. A finished tls.Conn
// cannot shake hands again, so every epoch needs its own one; the session it
// replaces is dropped without Close, which would send an alert in the new epoch.
//
// The end of ctx, or a transport failure while resending control messages,
// interrupts the negotiation wherever it waits.
func (c *Client) negotiateEpoch(ctx context.Context, resetAt time.Time) error {
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	stopRetransmit := c.startControlRetransmit(ctx, cancel)
	defer stopRetransmit()

	tlsConfig, err := c.tlsConfig()
	if err != nil {
		return err
	}
	c.controlConn.Reset()
	c.leftoverTLS = nil
	c.controlEstablishedAt = time.Time{}

	interrupted := make(chan struct{})
	stopInterrupt := context.AfterFunc(ctx, func() {
		_ = c.controlConn.Close()
		close(interrupted)
	})
	err = c.openEpoch(ctx, tlsConfig, resetAt)
	if stopInterrupt() {
		return err
	}
	// Wait, so that the interruption cannot close the next epoch.
	<-interrupted
	cause := context.Cause(ctx)
	switch {
	case err == nil:
		return cause
	case errors.Is(err, cause):
		return err
	default:
		return fmt.Errorf("%w: %w", err, cause)
	}
}

// openEpoch is the part of negotiateEpoch that talks to the server. The control
// deadlines are cleared again when it succeeds.
func (c *Client) openEpoch(ctx context.Context, tlsConfig *tls.Config, resetAt time.Time) error {
	tlsConn := tls.Client(c.controlConn, tlsConfig)
	c.tlsConn.Store(tlsConn)
	if deadline, ok := ctx.Deadline(); ok {
		_ = tlsConn.SetDeadline(deadline)
	}
	if err := tlsConn.HandshakeContext(ctx); err != nil {
		return fmt.Errorf("openvpn tls handshake: %w", err)
	}
	if err := c.doKeyExchange(ctx, resetAt); err != nil {
		return err
	}
	_ = tlsConn.SetDeadline(time.Time{})
	return nil
}

// doKeyExchange performs the OpenVPN key method 2 exchange over the TLS
// control channel and installs a fresh data channel. It is used both for the
// initial handshake, which also requests the tunnel options, and for rekeys,
// which reuse them.
func (c *Client) doKeyExchange(ctx context.Context, resetAt time.Time) error {
	primaryCipher := c.config.Cipher
	if len(c.config.DataCiphers) > 0 {
		primaryCipher = normalizeCipher(c.config.DataCiphers[0])
	}

	clientRecord, err := NewClientKeyMethod2Record(
		InstallScriptOptionsString(c.config.Proto, primaryCipher, c.config.Auth, c.config.CompLZO),
		InstallScriptPeerInfo(primaryCipher, c.config.DataCiphers, c.config.CompLZO, c.config.PeerInfo),
		c.authUser,
		c.authPass,
	)
	if err != nil {
		return err
	}
	clientBytes, err := clientRecord.MarshalClient()
	if err != nil {
		return err
	}
	tlsConn := c.tlsConn.Load()
	if _, err := tlsConn.Write(clientBytes); err != nil {
		return fmt.Errorf("write key method 2 client record: %w", err)
	}
	serverRecord, err := c.readServerKeyMethod(ctx)
	if err != nil {
		return err
	}

	// Derive keys using the maximum cipher key length (32 bytes). The actual
	// cipher is determined after the push reply, and keys are sliced to the
	// correct length at that point.
	sources := clientRecord.Sources
	sources.Server = serverRecord.Sources.Server
	keys, err := DeriveClientKeyMaterial(sources, c.control.LocalSessionID(), c.control.RemoteSessionID(), 32)
	if err != nil {
		return fmt.Errorf("derive data channel keys: %w", err)
	}

	if c.push == nil {
		if _, err := tlsConn.Write([]byte(PushRequest + "\x00")); err != nil {
			return fmt.Errorf("write push request: %w", err)
		}
		push, err := c.readPushReply(ctx)
		if err != nil {
			return err
		}
		c.applyAuthToken(push)
		c.push = push
	}

	// Negotiate the data channel cipher based on the push reply.
	negotiatedCipher, err := c.config.NegotiateCipher(c.push.DataCiphers, c.push.Cipher)
	if err != nil {
		return fmt.Errorf("negotiate data cipher: %w", err)
	}
	c.negotiatedCipher = negotiatedCipher

	// Slice the derived keys to the negotiated cipher's key length.
	cipherKeyLen := CipherKeyLength(negotiatedCipher)
	keys.SendCipherKey = keys.SendCipherKey[:cipherKeyLen]
	keys.RecvCipherKey = keys.RecvCipherKey[:cipherKeyLen]

	newData, err := NewDataChannel(keys, negotiatedCipher, c.config.Auth, c.push.PeerID, c.control.KeyID())
	if err != nil {
		return err
	}
	c.installDataChannel(newData, resetAt)
	c.markSend()
	c.markReceive()
	return nil
}

// applyAuthToken makes the next key exchange log in with the credentials that
// the server pushed, if it pushed any.
func (c *Client) applyAuthToken(reply *PushReply) {
	user, pass, ok := reply.AuthToken()
	if !ok {
		return
	}
	if user != "" {
		c.authUser = user
	}
	c.authPass = pass
}

// readControlMessages handles the control messages that arrive on the current
// TLS session within wait, or until a complete PUSH_REPLY arrived. A wait of
// zero only handles what was already received. An incomplete message stays in
// leftoverTLS. It returns an error when the server ended the session.
func (c *Client) readControlMessages(wait time.Duration) error {
	conn := c.tlsConn.Load()
	_ = conn.SetReadDeadline(time.Now().Add(wait))
	defer func() { _ = conn.SetReadDeadline(time.Time{}) }()

	buf := c.leftoverTLS
	c.leftoverTLS = nil
	tmp := make([]byte, 4096)
	var readErr error
	for {
		reply, rest, complete, err := consumeControlMessages(buf)
		if err != nil {
			return err
		}
		c.applyAuthToken(reply)
		switch {
		case readErr == nil:
		case errors.Is(readErr, context.DeadlineExceeded), errors.Is(readErr, io.EOF):
			// After EOF only this TLS session is over. The tunnel goes on, and
			// the next rekey opens a new session.
			c.leftoverTLS = bytes.Clone(rest)
			return nil
		default:
			return fmt.Errorf("read control message: %w", readErr)
		}
		if complete {
			_ = conn.SetReadDeadline(time.Now())
		}

		// Read may return data together with an error. Handle the data first.
		n, err := conn.Read(tmp)
		readErr = err
		if buf, err = appendTLSControl(rest, tmp[:n]); err != nil {
			return err
		}
	}
}

// consumeParkedTLS handles the control messages of the current key epoch that
// were received outside of a key exchange.
func (c *Client) consumeParkedTLS() error {
	packets := c.control.ReadAll()
	if c.tlsConn.Load() == nil {
		return nil
	}
	for _, packet := range packets {
		if packet.Opcode == PControlV1 {
			c.controlConn.UnsafeFeed(packet.Payload)
		}
	}
	return c.readControlMessages(0)
}

func (c *Client) WriteIPPacket(ctx context.Context, packet []byte) error {
	return c.writeDataPacket(ctx, packet)
}

// WritePing sends a keepalive. OpenVPN frames it like any other data packet, so
// it also carries the comp-lzo header when compression is on.
func (c *Client) WritePing(ctx context.Context) error {
	return c.writeDataPacket(ctx, openVPNPingPacket)
}

// watchControl runs the control channel after the initial handshake. It handles
// late control messages, and answers every server soft reset with a rekey: a new
// TLS session, a new key method 2 exchange and a fresh DataChannel. If a rekey
// fails, the server ends the session, or the control channel stops, the client
// is terminated.
func (c *Client) watchControl() {
	for {
		if err := c.consumeParkedTLS(); err != nil {
			c.failControl(err)
			return
		}
		reset, err := c.control.waitForSoftReset(c.runCtx)
		if errors.Is(err, errParkedTLS) {
			continue
		}
		if err != nil {
			// The transport is gone. This says nothing about a rekey.
			c.cancel()
			_ = c.mux.Close()
			return
		}
		if err := c.renegotiate(reset); err != nil {
			c.failControl(err)
			return
		}
	}
}

// failControl closes the link because of err. The reason is stored first, so
// that a reader that is woken up by the close already sees it. An error that
// was caused by Close is not a reason.
func (c *Client) failControl(err error) {
	if c.runCtx.Err() == nil {
		c.lastRekeyErr.Store(&err)
	}
	c.cancel()
	_ = c.mux.Close()
}

// LastRekeyError returns why the control channel closed the link: a failed
// rekey, or a message of the server that ended the session. It is nil while the
// link is up and after any other kind of close.
func (c *Client) LastRekeyError() error {
	if err := c.lastRekeyErr.Load(); err != nil {
		return *err
	}
	return nil
}

// linkError returns the error for a read that failed with err. Once the link is
// closed because of a failed rekey, the result also names that reason and still
// matches err with errors.Is.
func (c *Client) linkError(err error) error {
	reason := c.LastRekeyError()
	if reason == nil || !errors.Is(err, net.ErrClosed) {
		return err
	}
	return fmt.Errorf("%w: %v", err, reason)
}

// errRenegotiateNoTLS is returned when renegotiate() is called before a TLS
// connection has been established.
var errRenegotiateNoTLS = errors.New("cannot renegotiate: tls connection not established")

// renegotiate performs a single rekey in reply to reset, the server's soft
// reset for the next key epoch:
//  1. Adopt that epoch, and answer with our own soft reset, which also
//     acknowledges the server's
//  2. Open a new TLS session in the epoch
//  3. Exchange fresh key method 2 records and derive new data channel keys
//  4. Install the new DataChannel; the previous one retires
//  5. Give the server a moment to push a new auth token
//
// Data packets keep flowing on the previous key meanwhile. Steps 1 to 4 have to
// finish within rekeyTimeout.
func (c *Client) renegotiate(reset *ControlPacket) error {
	if c.tlsConn.Load() == nil {
		return errRenegotiateNoTLS
	}
	ctx, cancel := context.WithTimeout(c.runCtx, c.rekeyTimeout)
	defer cancel()
	resetAt := reset.receivedAt
	if resetAt.IsZero() {
		resetAt = time.Now()
	}

	c.control.AdoptKeyID(reset.KeyID)
	c.control.MarkReceived(reset.MessageID)
	c.control.QueueAck(reset.MessageID)
	if _, err := c.control.Send(ctx, PControlSoftResetV1, nil); err != nil {
		return fmt.Errorf("openvpn rekey: send soft reset: %w", err)
	}
	if err := c.negotiateEpoch(ctx, resetAt); err != nil {
		return fmt.Errorf("openvpn rekey: %w", err)
	}
	// The rekey is complete, so its deadline does not apply here.
	if err := c.readControlMessages(tokenPushReadTimeout); err != nil {
		return fmt.Errorf("openvpn rekey: %w", err)
	}
	return nil
}

func (c *Client) SinceSend() time.Duration {
	return time.Duration(int64(time.Since(start)) - c.lastSendNano.Load())
}

func (c *Client) SinceReceive() time.Duration {
	return time.Duration(int64(time.Since(start)) - c.lastReceiveNano.Load())
}

func (c *Client) markSend() {
	c.lastSendNano.Store(int64(time.Since(start)))
}

func (c *Client) markReceive() {
	c.lastReceiveNano.Store(int64(time.Since(start)))
}

// The absolute value doesn't matter, but it should be in the past,
// so that every timestamp obtained with Now() is non-zero,
// even on systems with low timer resolutions (e.g. Windows).
var start = time.Now().Add(-time.Hour)

func (c *Client) Close() error {
	if c.cancel != nil {
		c.cancel()
	}
	if tlsConn := c.tlsConn.Load(); tlsConn != nil {
		_ = tlsConn.Close()
	}
	if c.mux != nil {
		return c.mux.Close()
	}
	return nil
}

func (c *Client) tlsConfig() (*tls.Config, error) {
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(c.config.CA) {
		return nil, errors.New("parse openvpn ca certificate")
	}
	verify := func(cs tls.ConnectionState) error {
		if len(cs.PeerCertificates) == 0 {
			return errors.New("openvpn server did not provide certificate")
		}
		intermediates := x509.NewCertPool()
		for _, cert := range cs.PeerCertificates[1:] {
			intermediates.AddCert(cert)
		}
		_, err := cs.PeerCertificates[0].Verify(x509.VerifyOptions{
			Roots:         roots,
			Intermediates: intermediates,
			KeyUsages:     []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		})
		return err
	}
	cfg := &tls.Config{
		InsecureSkipVerify: true,
		VerifyConnection:   verify,
		// This only concerns a TLS 1.2 renegotiation inside one session. An
		// OpenVPN rekey does not use it: it opens a new TLS session.
		Renegotiation: tls.RenegotiateFreelyAsClient,
	}
	certPEM := bytes.TrimSpace(c.config.Cert)
	keyPEM := bytes.TrimSpace(c.config.Key)
	if len(certPEM) > 0 && len(keyPEM) > 0 {
		cert, err := tls.X509KeyPair(c.config.Cert, c.config.Key)
		if err != nil {
			return nil, fmt.Errorf("parse client certificate/key: %w", err)
		}
		cfg.Certificates = []tls.Certificate{cert}
	}
	return cfg, nil
}
